package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// The only Cockpit file we edit is the user task rules document. Preserve
// foreign JSON byte-for-byte; never replace it with a stale client snapshot.
var (
	errBusyRules    = errors.New("原版正在保存任务，稍后再试")
	errUnknownRules = errors.New("唤醒任务配置格式不兼容，已保留原文件")
	errConflict     = errors.New("原版已有同名或旧版 CandyGuard 任务。请先核对、暂停并重命名旧任务，不会自动接管它")
	errOwner        = errors.New("原版任务已被其他操作改动，已暂停处理。请在原版核对 CandyGuard 任务")
	errGlobal       = errors.New("原版总开关已关，但仍有其他已启用的任务。为避免一并发题，请在原版先核对它们")
	errRunning      = errors.New("原版正在执行这一批，请稍后再改设置")
)

type docSpan struct{ start, end int }
type taskDoc struct {
	raw                      []byte
	enabled                  bool
	newFile, implicitPresets bool
	master, list             docSpan
	spans                    []docSpan
	tasks                    []rule
	presets                  []struct {
		Model                   string
		AllowedReasoningEfforts []string
	}
}

// A fresh installation may have no rules until the very first task.
// Only bootstrap Cockpit's native empty state for an initialized scheduler,
// never in place of an existing legacy document, backup or migration.
func emptyScheduler(root string) bool {
	for _, name := range []string{"codex_wakeup_tasks.json", "codex_wakeup_tasks.json.bak", rulesName + ".bak"} {
		if _, err := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
			return false
		}
	}
	db := filepath.Join(root, "codex_wakeup_state.sqlite")
	fi, err := os.Lstat(db)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(db)
	if err != nil {
		return false
	}
	defer f.Close()
	var header [16]byte
	_, err = io.ReadFull(f, header[:])
	return err == nil && string(header[:]) == "SQLite format 3\x00"
}

func readRules(root string) (taskDoc, error) {
	var d taskDoc
	if root == "" || !filepath.IsAbs(root) || len(filepath.VolumeName(root)) != 2 {
		return d, errors.New("找不到原版本机目录")
	}
	path := filepath.Join(root, rulesName)
	st, e := os.Lstat(path)
	var buf []byte
	if os.IsNotExist(e) {
		if !emptyScheduler(root) {
			return d, errors.New("未找到兼容的唤醒规则，请先运行正式版 Cockpit 并等待初始化")
		}
		d.newFile = true
		buf = []byte("{\"enabled\":false,\"tasks\":[]}\n")
	} else {
		if e != nil || !st.Mode().IsRegular() || st.Size() > 8<<20 {
			return d, errUnknownRules
		}
		f, e := os.Open(path)
		if e != nil {
			return d, errBusyRules
		}
		defer f.Close()
		buf, e = io.ReadAll(io.LimitReader(f, (8<<20)+1))
		if e != nil || len(buf) > 8<<20 || !json.Valid(buf) {
			return d, errUnknownRules
		}
	}
	doc, err := parseRules(buf)
	doc.newFile = d.newFile
	return doc, err
}

func parseRules(buf []byte) (taskDoc, error) {
	d := taskDoc{raw: buf}
	if !json.Valid(buf) {
		return d, errUnknownRules
	}
	dec := json.NewDecoder(bytes.NewReader(buf))
	v, e := dec.Token()
	if e != nil || v != json.Delim('{') {
		return d, errUnknownRules
	}
	fields := map[string]bool{}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || fields[strings.ToLower(name)] {
			return d, errUnknownRules
		}
		fields[strings.ToLower(name)] = true
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return d, errUnknownRules
		}
		end := int(dec.InputOffset())
		span := docSpan{end - len(raw), end}
		switch name {
		case "enabled":
			d.master = span
			if string(raw) != "true" && string(raw) != "false" {
				return d, errUnknownRules
			}
			d.enabled = string(raw) == "true"
		case "tasks":
			d.list = span
			arr := json.NewDecoder(bytes.NewReader(raw))
			op, e := arr.Token()
			if e != nil || op != json.Delim('[') {
				return d, errUnknownRules
			}
			seen := map[string]bool{}
			for arr.More() {
				var item json.RawMessage
				var job rule
				if arr.Decode(&item) != nil || json.Unmarshal(item, &job) != nil || job.ID == "" || seen[job.ID] {
					return d, errUnknownRules
				}
				seen[job.ID] = true
				pos := span.start + int(arr.InputOffset())
				d.spans = append(d.spans, docSpan{pos - len(item), pos})
				d.tasks = append(d.tasks, job)
			}
		case "modelPresets":
			if json.Unmarshal(raw, &d.presets) != nil {
				return d, errUnknownRules
			}
		}
	}
	if d.master.end == 0 || d.list.end == 0 {
		return d, errUnknownRules
	}
	d.implicitPresets = !fields["modelpresets"]
	return d, nil
}
func (d taskDoc) check(c Settings) error {
	for _, r := range d.tasks {
		if strings.EqualFold(strings.TrimSpace(r.Name), taskName) || strings.EqualFold(strings.TrimSpace(r.Name), peerName) || r.Enabled && strings.Contains(r.Prompt, promptMarker) {
			return errConflict
		}
		if !d.enabled && r.Enabled {
			return errGlobal
		}
	}
	for _, p := range d.presets {
		if p.Model == c.Model && slices.Contains(p.AllowedReasoningEfforts, c.Effort) {
			return nil
		}
	}
	// With modelPresets omitted Cockpit supplies its own defaults. Use
	// only the known compatible starter pair, never inject a preset list.
	starter := initial().Settings
	if d.implicitPresets && c.Model == starter.Model && c.Effort == starter.Effort {
		return nil
	}
	return errors.New("原版模型预设中找不到所选模型或推理强度。请在守护设置中选择原版支持的组合")
}

func signature(r rule) string {
	// Cockpit sorts account IDs and may refresh runtime timestamps on save.
	r.AccountIDs = slices.Clone(r.AccountIDs)
	slices.Sort(r.AccountIDs)
	r.UpdatedAt = 0
	r.Prompt = canonical(r.Prompt)
	return ruleProof(r)
}
func (d taskDoc) owned(plan dispatchPlan) (int, error) {
	return d.ownedReceipt(jobReceipt{plan.ID, plan.Proof, taskName})
}
func (d taskDoc) ownedReceipt(token jobReceipt) (int, error) {
	for i, r := range d.tasks {
		if r.ID != token.id {
			continue
		}
		r.Enabled = true
		if token.id == "" || r.Name != token.name || signature(r) != token.proof {
			return -1, errOwner
		}
		return i, nil
	}
	return -1, nil
}
func (d taskDoc) splice(span docSpan, body []byte, enabled bool) []byte {
	type op struct {
		docSpan
		body []byte
	}
	edits := []op{{span, body}}
	if enabled != d.enabled {
		edits = append(edits, op{d.master, []byte(fmt.Sprint(enabled))})
	}
	if len(edits) > 1 && edits[0].start < edits[1].start {
		edits[0], edits[1] = edits[1], edits[0]
	}
	data := bytes.Clone(d.raw)
	for _, o := range edits {
		data = slices.Replace(data, o.start, o.end, o.body...)
	}
	return data
}
func (d taskDoc) insert(jobs ...rule) ([]byte, error) {
	// A weekly slot names just the next local weekday/minute. The companion
	// retires this dispatch on completion. No invented run times or DB writes.
	if len(jobs) < 1 || len(jobs) > 2 {
		return nil, errUnknownRules
	}
	var encoded []json.RawMessage
	for _, job := range jobs {
		wire := map[string]any{
			"id": job.ID, "name": job.Name, "enabled": true, "useApiServicePool": false,
			"accountIds": job.AccountIDs, "model": job.Model, "modelDisplayName": job.Model,
			"modelReasoningEffort": job.ModelReasoningEffort, "executionMode": "auto",
			"prompt": job.Prompt, "createdAt": job.CreatedAt, "updatedAt": job.UpdatedAt,
			"schedule": map[string]any{"kind": "weekly", "weeklyTime": job.Schedule.WeeklyTime, "weeklyDays": job.Schedule.WeeklyDays},
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			return nil, errUnknownRules
		}
		encoded = append(encoded, raw)
	}
	b, e := json.Marshal(encoded)
	if e != nil {
		return nil, errUnknownRules
	}
	pos := d.list.start + 1
	b = b[1 : len(b)-1]
	if len(d.tasks) > 0 {
		b = append(b, ',')
	}
	return d.splice(docSpan{pos, pos}, b, true), nil
}
func (d taskDoc) without(index int, prior bool) []byte {
	span := d.spans[index]
	if index+1 < len(d.spans) {
		span.end += bytes.IndexByte(d.raw[span.end:d.spans[index+1].start], ',') + 1
	} else if index > 0 {
		prev := d.spans[index-1].end
		span.start = prev + bytes.IndexByte(d.raw[prev:span.start], ',')
	}
	enabled := d.enabled
	if !prior && enabled {
		enabled = false
		for i, r := range d.tasks {
			if i != index && r.Enabled {
				enabled = true
				break
			}
		}
	}
	return d.splice(span, nil, enabled)
}

func exclusive(path string, create bool) (func(), error) {
	if st, e := os.Lstat(path); e == nil && !st.Mode().IsRegular() {
		return nil, errUnknownRules
	}
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, e := os.OpenFile(path, flags, 0600)
	if os.IsNotExist(e) && !create {
		return func() {}, nil
	}
	if e != nil {
		return nil, errBusyRules
	}
	ov := new(syscall.Overlapped)
	ok, _, _ := kernel.NewProc("LockFileEx").Call(f.Fd(), 3, 0, 0xffffffff, 0xffffffff, uintptr(unsafe.Pointer(ov)))
	if ok == 0 {
		f.Close()
		return nil, errBusyRules
	}
	return func() {
		kernel.NewProc("UnlockFileEx").Call(f.Fd(), 0, 0xffffffff, 0xffffffff, uintptr(unsafe.Pointer(ov)))
		_ = f.Close()
	}, nil
}
func runIdle(root, id string) bool {
	hash := sha256.Sum256([]byte(id))
	release, err := exclusive(filepath.Join(root, "codex_wakeup_run_locks", hex.EncodeToString(hash[:])+".lock"), false)
	if err != nil {
		return false
	}
	release()
	return true
}
func editRules(ctx context.Context, root string, fn func(taskDoc) ([]byte, error)) error {
	if root == "" || !filepath.IsAbs(root) || len(filepath.VolumeName(root)) != 2 {
		return errUnknownRules
	}
	var unlock func()
	var e error
	for i := 0; i < 10; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		unlock, e = exclusive(filepath.Join(root, "codex_wakeup_tasks.json.lock"), true)
		if e == nil {
			break
		}
		if e != errBusyRules {
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(65 * time.Millisecond):
		}
	}
	if e != nil {
		return e
	}
	defer unlock()
	d, err := readRules(root)
	if err != nil {
		return err
	}
	after, e := fn(d)
	if e != nil || after == nil || bytes.Equal(after, d.raw) {
		return e
	}
	if !json.Valid(after) || len(after) > 8<<20 {
		return errUnknownRules
	}
	var proof ruleDoc
	if json.Unmarshal(after, &proof) != nil {
		return errUnknownRules
	}
	path := filepath.Join(root, rulesName)
	f, e := os.CreateTemp(root, ".cg-rules-*.tmp")
	if e != nil {
		return errors.New("无法在原版任务目录保存，请检查磁盘和权限")
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(after); e == nil {
		e = f.Sync()
	}
	closed := f.Close()
	if e != nil || closed != nil {
		return errors.New("保存临时规则失败")
	}
	current, e := readRules(root)
	if e != nil || current.newFile != d.newFile || !bytes.Equal(current.raw, d.raw) {
		return errBusyRules
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// MoveFile fails if another process has created the file. ReplaceFile
	// preserves existing ACLs. Both paths stay in the same directory.
	var ok uintptr
	if d.newFile {
		ok, _, _ = kernel.NewProc("MoveFileW").Call(uintptr(unsafe.Pointer(ptr(f.Name()))), uintptr(unsafe.Pointer(ptr(path))))
	} else {
		ok, _, _ = kernel.NewProc("ReplaceFileW").Call(uintptr(unsafe.Pointer(ptr(path))), uintptr(unsafe.Pointer(ptr(f.Name()))), 0, 0, 0, 0)
	}
	if ok == 0 {
		return errors.New("原版任务文件正在使用或不可替换，请稍后重试")
	}
	verified, e := readRules(root)
	if e != nil || !bytes.Equal(after, verified.raw) {
		return errors.New("写入后无法核对任务，请检查原版唤醒任务")
	}
	return nil
}
