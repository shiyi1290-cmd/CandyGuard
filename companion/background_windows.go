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
	"regexp"
	"slices"
	"strings"
)

const promptMarker = "CandyGuard-Desktop-v3"
const taskName = "CandyGuard"
const historyName = "wakeup_history.sqlite"
const rulesName = "codex_wakeup_tasks.rules.json"

type BackgroundStatus struct {
	Ready                          bool
	Message, Model, Effort, Source string
	LastRead                       int64
	Recent, Matched, Interval      int
	Covered                        map[string]bool
	Protection                     map[string]string
}

type rule struct {
	ID, Name, Prompt, Model, ModelReasoningEffort, ExecutionMode string
	Enabled, UseAPIServicePool                                   bool
	AccountIDs                                                   []string
	CreatedAt, UpdatedAt                                         int64
	Schedule                                                     struct {
		Kind          string
		IntervalHours int
		WeeklyTime    string
		WeeklyDays    []int
	}
}
type ruleDoc struct {
	Enabled bool
	Tasks   []rule
}
type wakeRow struct {
	ID, RunID, TriggerType, TaskID, TaskName, AccountID, AccountEmail string
	Prompt, Model, ModelReasoningEffort, Reply                        string
	Error                                                             *string
	Success                                                           bool
	HTTPStatus                                                        int
	Timestamp                                                         int64
	DurationMS                                                        int64
}

func canonical(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}
func dedicatedPrompt() string {
	return "任务标记：" + promptMarker + "（无需复述标记）。\n\n" + canonical(candy)
}
func ruleProof(r rule) string {
	b, _ := json.Marshal(r)
	digest := sha256.Sum256(b)
	return hex.EncodeToString(digest[:])
}

// Respect the production installation's local root preference, never an
// inherited test profile. Do not search unrelated drives or network shares.
func userDataRoot() string {
	home, e := os.UserHomeDir()
	if e != nil || !filepath.IsAbs(home) || len(filepath.VolumeName(home)) != 2 {
		return ""
	}
	pref := filepath.Join(home, ".cockpit_tools-data-root.json")
	var p string
	if err := readDocument(pref, 8192, &p); err == nil {
		if p != "" {
			if filepath.IsAbs(p) && len(filepath.VolumeName(p)) == 2 {
				return filepath.Clean(p)
			}
			return ""
		}
	} else if !os.IsNotExist(err) {
		return ""
	}
	for _, d := range []string{".cockpit_tools", ".antigravity_cockpit"} {
		root := filepath.Join(home, d)
		for _, n := range []string{rulesName, "codex_local_access.json", historyName} {
			if fi, e := os.Stat(filepath.Join(root, n)); e == nil && fi.Mode().IsRegular() {
				return root
			}
		}
	}
	return filepath.Join(home, ".cockpit_tools")
}
func readDocument(path string, limit int64, v any) error {
	file, e := os.Open(path)
	if e != nil {
		return e
	}
	defer file.Close()
	info, e := file.Stat()
	if e != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return errors.New("文件不可用")
	}
	b, e := io.ReadAll(io.LimitReader(file, limit+1))
	if e != nil || int64(len(b)) > limit {
		return errors.New("读取失败")
	}
	return json.Unmarshal(bytes.TrimPrefix(b, []byte{239, 187, 191}), v)
}
func accountSet(r rule) map[string]bool {
	ids := make(map[string]bool, len(r.AccountIDs))
	for _, id := range r.AccountIDs {
		if id != "" && id == strings.TrimSpace(id) {
			ids[id] = true
		}
	}
	return ids
}

// Match an explicit, fixed-membership task. A dynamic API pool loses the
// excluded member and therefore cannot provide independent recovery evidence.
func matchRule(root string, c Settings, members []Member) (rule, BackgroundStatus) {
	var cfg ruleDoc
	var r rule
	var bg BackgroundStatus
	blocked := func(reason string) (rule, BackgroundStatus) { bg.Message = reason; return r, bg }
	if root == "" {
		return blocked("未找到原版 Cockpit 的本机数据目录。")
	}
	if e := readDocument(filepath.Join(root, rulesName), 8<<20, &cfg); e != nil {
		if os.IsNotExist(e) {
			return blocked("原版的唤醒规则暂不可用，请检查连接。")
		}
		return blocked("无法核对原版唤醒任务，请检查文件是否可读或格式已变更。")
	}
	count := 0
	for _, item := range cfg.Tasks {
		if item.Name == taskName {
			r = item
			count++
		}
	}
	if count == 0 {
		return blocked("本批临时任务已不存在，不采信旧结果。")
	}
	if count != 1 {
		return blocked("检测到同名任务，已暂停采集，请核对原版任务。")
	}
	bg.Source = taskName
	bg.Model = r.Model
	bg.Effort = r.ModelReasoningEffort
	bg.Interval = r.Schedule.IntervalHours
	if r.ID == "" || len(r.ID) > 256 {
		return blocked("任务 ID 不完整，请检查任务。")
	}
	if r.UpdatedAt > 100000000000 {
		r.UpdatedAt /= 1000
	}
	if !cfg.Enabled || !r.Enabled {
		return blocked("此唤醒任务未启用，请在原版检查单条任务的开关。")
	}
	if r.UseAPIServicePool {
		return blocked("本批任务已改为动态账号池，已暂停采集。")
	}
	if r.ExecutionMode != "" && r.ExecutionMode != "auto" {
		return blocked("原版任务的执行模式已变化，已暂停采集。")
	}
	if r.Schedule.Kind == "weekly" && len(r.Schedule.WeeklyDays) == 1 && r.Schedule.WeeklyTime != "" {
		bg.Interval = c.Interval
	} else if r.Schedule.Kind != "interval" || bg.Interval < 1 || bg.Interval > 24 {
		return blocked("原版检测计划已变化，请核实。")
	}
	if canonical(r.Prompt) != dedicatedPrompt() {
		return blocked("任务提示词已变化，已暂停采集。")
	}
	if r.Model != c.Model || r.ModelReasoningEffort != c.Effort {
		return blocked("原版任务的模型或推理档位与守护设置不一致。")
	}
	ids := accountSet(r)
	if len(ids) == 0 || len(ids) != len(r.AccountIDs) {
		return blocked("本批名单为空或存在重复账号。")
	}
	untracked := 0
	for _, m := range members {
		if !m.canCheck() {
			continue
		}
		if ids[m.Source] {
			bg.Matched++
		} else {
			untracked++
			if m.Owned && r.Schedule.Kind != "weekly" {
				return blocked("原版任务漏选了已移出的成员，请将它勾回固定名单。")
			}
		}
	}
	if bg.Matched == 0 {
		return blocked("任务尚未覆盖可核实的 API 成员，请检查原版的固定名单。")
	}
	bg.Ready = true
	bg.Message = "已连接原版后台任务。"
	if untracked > 0 && r.Schedule.Kind != "weekly" {
		bg.Message += fmt.Sprintf("另有 %d 人未勾选，不会被自动处理。", untracked)
	}
	if len(ids) > bg.Matched {
		bg.Message += "固定名单含其他或已暂停账号，原版仍可能向其发题，请核对。"
	}
	return r, bg
}

// A native failed wakeup often supplies only error text (no httpStatus).
// Keep classification independent of the optional display-only diagnostic.
var wakeStatus = regexp.MustCompile(`(?i)(?:^|[^0-9])(401|403|429|5[0-9]{2})(?:[^0-9]|$)`)

func taskResult(h wakeRow) Result {
	r := classifyWake(h)
	if isProblem(r.Kind) {
		r.report = wakeDiagnostic(h, r.Kind)
	}
	return r
}

func classifyWake(h wakeRow) Result {
	if !h.Success || h.Error != nil && *h.Error != "" || h.HTTPStatus < 200 || h.HTTPStatus >= 300 {
		if h.HTTPStatus == 0 && h.Error != nil {
			if match := wakeStatus.FindStringSubmatch(*h.Error); len(match) > 1 {
				if match[1][0] == '5' {
					return other("HTTP 5xx")
				}
				return other("HTTP " + match[1])
			}
			msg := strings.ToLower(*h.Error)
			if strings.Contains(msg, "timeout") || strings.Contains(msg, "timed out") || strings.Contains(msg, "超时") {
				return other("请求超时")
			}
		}
		switch h.HTTPStatus {
		case 401, 403, 429:
			return other(fmt.Sprintf("HTTP %d", h.HTTPStatus))
		}
		if h.HTTPStatus >= 500 {
			return other("HTTP 5xx")
		}
		return other("唤醒异常")
	}
	if strings.TrimSpace(h.Reply) == "" || len(h.Reply) > 256<<10 {
		return other("结果不完整")
	}
	return grade(h.Reply)
}

type batchResult struct {
	run       string
	probes    []BackgroundProbe
	duplicate bool
}

// Process only rows created by the dedicated task against the current
// binding. A repeated item for a member in the same batch invalidates it.
func typedBatches(rows []historyRow, r rule, members []Member, since, now int64) []batchResult {
	valid := make(map[string]Member)
	ids := accountSet(r)
	for _, m := range members {
		if m.canCheck() && m.Mode == "codex" && m.Source == m.Account && ids[m.Source] && m.Binding != "" {
			valid[m.Source] = m
		}
	}
	batches := []batchResult{}
	runIndex := map[string]int{}
	for _, row := range rows {
		var h wakeRow
		if json.Unmarshal(row.Payload, &h) != nil || h.ID == "" || h.ID != row.ID || h.RunID == "" || len(h.RunID) > 256 || row.Timestamp != h.Timestamp || h.TaskID != r.ID || h.TaskName != r.Name || (r.Name != taskName && r.Name != peerName) {
			continue
		}
		if h.TriggerType != "scheduled" && (r.Schedule.Kind == "weekly" || h.TriggerType != "manual_task") {
			continue
		}
		m, ok := valid[h.AccountID]
		if !ok || binding(h.AccountEmail) != m.Binding || h.Model != r.Model || h.ModelReasoningEffort != r.ModelReasoningEffort || canonical(h.Prompt) != dedicatedPrompt() {
			continue
		}
		if h.Timestamp < since || h.Timestamp > now || h.DurationMS < 0 || h.DurationMS > historyWindowMS || h.Timestamp-h.DurationMS < since {
			continue
		}
		// Ignore historical replies from a prior edit of the task.
		if r.Schedule.Kind != "weekly" && r.UpdatedAt > 0 && (h.Timestamp-h.DurationMS)/1000 < r.UpdatedAt {
			continue
		}
		if m.LastFinishMS >= h.Timestamp || h.Timestamp-h.DurationMS < m.EpochMS {
			continue
		}
		i, ok := runIndex[h.RunID]
		if !ok {
			i = len(batches)
			runIndex[h.RunID] = i
			batches = append(batches, batchResult{run: h.RunID})
		}
		b := &batches[i]
		if slices.ContainsFunc(b.probes, func(p BackgroundProbe) bool { return p.AccountID == h.AccountID }) {
			b.duplicate = true
			continue
		}
		proof := sha256.Sum256([]byte(h.TaskID + "\x00" + h.RunID + "\x00" + h.AccountID))
		b.probes = append(b.probes, BackgroundProbe{ID: hex.EncodeToString(proof[:]), AccountID: h.AccountID,
			Model: h.Model, Effort: h.ModelReasoningEffort, StartedMS: h.Timestamp - h.DurationMS, FinishedMS: h.Timestamp, Result: taskResult(h)})
	}
	return batches
}
func (g *Guard) inspectBackground() string {
	g.mu.Lock()
	s := g.s.clone()
	online := g.online
	g.mu.Unlock()
	if !online {
		return "请先启动原版 Cockpit，等待成员同步成功后再检查。"
	}
	_, info := matchRule(userDataRoot(), s.Settings, s.Members)
	select {
	case g.refresh <- struct{}{}:
	default:
	}
	return info.Message
}
func (g *Guard) pollBackground(ctx context.Context, h appHost) {
	g.pollAt(ctx, h, userDataRoot(), readHistory)
}

type historyReader func(context.Context, string, int64) ([]historyRow, error)

func (g *Guard) pollAt(ctx context.Context, h appHost, root string, read historyReader) {
	g.mu.Lock()
	s := g.s.clone()
	up := g.online
	now := g.clockTime().UnixMilli()
	since := max(g.startedMS, s.AutoSinceMS, now-historyWindowMS)
	previous := g.background
	g.mu.Unlock()
	bg := BackgroundStatus{Message: "正在等待原版 Cockpit 的成员清单。"}
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.s.Settings == s.Settings {
			g.background = bg
		}
	}()
	if !up || ctx.Err() != nil {
		return
	}
	if s.Manager.ID != "" {
		bg.Protection = previous.Protection
		bg.Covered = previous.Covered
		bg.LastRead = previous.LastRead
		g.checkedHistory(ctx, h, s, root, read, since, now, &bg)
		return
	}
	r, info := matchRule(root, s.Settings, s.Members)
	bg = info
	if s.Manager.Enabled || s.Manager.OneShot || r.Schedule.Kind == "weekly" {
		bg.Ready = false
		bg.Message = errOwner.Error()
		return
	}
	bg.Covered = make(map[string]bool)
	bg.Protection = make(map[string]string)
	selected := accountSet(r)
	for _, m := range s.Members {
		if m.canCheck() && selected[m.Source] {
			bg.Covered[m.ID] = true
		}
	}
	if _, realHost := h.(cockpit); realHost && root != "" {
		var policies poolRules
		readErr := readDocument(filepath.Join(root, "codex_local_access.json"), 16<<20, &policies)
		for _, m := range s.Members {
			if !m.allowed() {
				continue
			}
			if readErr != nil {
				bg.Protection[m.ID] = "无法读取原版账号策略，暂不变更"
				continue
			}
			if e := policies.assess("remove", m, s.Members); e != nil {
				bg.Protection[m.ID] = e.Error()
			}
		}
	}
	if !bg.Ready {
		return
	}
	if s.Settings.Mode == "manual" {
		bg.Message += "当前暂停采集，原版任务仍会按计划执行。"
		return
	}
	rows, e := read(ctx, filepath.Join(root, historyName), since)
	if e != nil {
		if os.IsNotExist(e) {
			bg.Message += "等待原版任务首次写入唤醒记录。"
			return
		}
		bg.Ready = false
		bg.Message = errHistory.Error()
		if errors.Is(e, errSchema) {
			bg.Message = errSchema.Error()
		}
		return
	}
	bg.LastRead = now / 1000
	batches := typedBatches(rows, r, s.Members, since, now)
	if c, ok := h.(cockpit); ok {
		c.proof = ruleProof(r)
		c.cfg = s.Settings
		c.root = root
		h = c
	}
	for _, b := range batches {
		if ctx.Err() != nil || g.stopRequested.Load() {
			return
		}
		if b.duplicate {
			bg.Message += "已跳过同批重复账号。"
			continue
		}
		bg.Recent += g.acceptBackgroundBatch(ctx, h, b.probes)
	}
	if bg.Recent > 0 {
		bg.Message += fmt.Sprintf("本次已接收 %d 条检测结果。", bg.Recent)
	}
}
