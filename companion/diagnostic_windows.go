package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This is a bounded, display-only projection. It travels with the validated
// probe into encrypted history, never into grading, retries or membership.
type diagnostic struct {
	Status                int
	Message, Note, Origin string
}

func isProblem(kind string) bool {
	switch kind {
	case "", "通过", "答错", "手动":
		return false
	}
	return true
}

func (e *Event) prepareDetail() {
	if isProblem(e.Result) && e.DetailID == "" {
		e.DetailID = token(16)
	}
}

var diagnosticHTTP = regexp.MustCompile(`(?i)(?:\bHTTP(?:/[0-9.]+)?(?:\s+status)?|\bstatus(?:\s+code)?|\brequest failed|状态码)[\s:=(：]+([45][0-9]{2})\b`)

func diagnosticStatus(status int, raw string) int {
	if status >= 100 && status <= 599 {
		return status
	}
	if m := diagnosticHTTP.FindStringSubmatch(raw[:min(len(raw), 1024)]); len(m) > 1 {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

func wakeDiagnostic(h wakeRow, kind string) *diagnostic {
	raw := ""
	if h.Error != nil {
		raw = strings.TrimSpace(*h.Error)
	}
	// Some responses carry an explicit error envelope instead of error.
	// Never expose a successful model's free-form reply or its prompt.
	if raw == "" && len(h.Reply) > 0 && len(h.Reply) <= 64<<10 {
		var obj struct{ Error json.RawMessage }
		if json.Unmarshal([]byte(h.Reply), &obj) == nil && len(obj.Error) > 0 && string(obj.Error) != "null" {
			raw = h.Reply
		} else if (!h.Success || h.HTTPStatus >= 400) && !strings.Contains(h.Reply, "candy_answer") {
			raw = h.Reply
		}
	}
	d := &diagnostic{Origin: "Cockpit", Status: diagnosticStatus(h.HTTPStatus, raw)}
	if !strings.Contains(raw, promptMarker) {
		d.Message = cleanErrorText(raw, h.AccountID, h.AccountEmail, h.TaskID, h.RunID, h.ID)
	}
	if d.Message != "" {
		return d
	}
	if raw != "" {
		d.Note = "原版报错中没有可安全显示的内容。"
		return d
	}
	d.Origin = "本地判定"
	switch kind {
	case "格式告警":
		d.Note = "已经收到回复，但没有解析出符合要求的糖果题答案。"
	case "结论冲突":
		d.Note = "回复中有互相矛盾的答案，不能确定最终结果。"
	case "结果不完整":
		d.Note = "回复为空或超出可解析长度，没有可核实的完整答案。"
	default:
		d.Origin = "Cockpit"
		d.Note = "原版记录没有附带具体错误文本。"
	}
	return d
}

// A task can fail before a per-account history row exists. Use only that
// member's own task receipt, never the merged status or the sibling lane.
func dispatchDiagnostic(ctx context.Context, p dispatchPlan, m Member, now int64) *diagnostic {
	i := slices.Index(p.Targets, m.Source)
	jobs := p.receipts()
	if i < 0 || i >= len(jobs) || len(jobs) != len(p.Targets) || p.ArmedAt <= 0 || !m.Eligible || m.Account != m.Source {
		return nil
	}
	job := jobs[i]
	var raw string
	s, err := readRun(ctx, p.Root, job.id, &raw)
	if err != nil || s.LastStatus != "error" || s.LastRunAt < p.ArmedAt/1000 || s.LastRunAt > now+60 || raw == "" || strings.Contains(raw, promptMarker) {
		return nil
	}
	msg := cleanErrorText(raw, m.Account, job.id)
	if msg == "" {
		return nil
	}
	return &diagnostic{Origin: "任务调度", Status: diagnosticStatus(0, raw), Message: msg}
}

// Old versions kept only the category, finish second and duration. On an
// explicit click, scan just that second and require a unique match. This
// never replays a request, mutates the roster or backfills a guessed error.
func legacyDiagnostic(ctx context.Context, root string, e Event, m Member) *diagnostic {
	if e.At <= 0 || e.At > 253402300799 || e.MS < 0 || e.MS > historyWindowMS || root == "" ||
		m.ID != e.ID || m.Mode != "codex" || m.Account == "" || m.Account != m.Source || m.Binding == "" {
		return nil
	}
	rows, err := historyRange(ctx, filepath.Join(root, historyName), e.At*1000, (e.At+1)*1000)
	if err != nil {
		return nil
	}
	var match *diagnostic
	for _, row := range rows {
		var h wakeRow
		if json.Unmarshal(row.Payload, &h) != nil || h.ID == "" || h.ID != row.ID || h.RunID == "" || h.TaskID == "" ||
			h.Timestamp != row.Timestamp || h.Timestamp/1000 != e.At || h.DurationMS != e.MS ||
			(h.TriggerType != "scheduled" && h.TriggerType != "manual_task") ||
			(h.TaskName != taskName && h.TaskName != peerName) || canonical(h.Prompt) != dedicatedPrompt() ||
			h.AccountID != m.Account || binding(h.AccountEmail) != m.Binding ||
			h.Model+" / "+h.ModelReasoningEffort != e.Model {
			continue
		}
		kind := classifyWake(h).Kind
		if kind != e.Result && !(e.Result == "唤醒异常" && isProblem(kind) && !h.Success) {
			continue
		}
		if match != nil {
			return nil
		}
		match = wakeDiagnostic(h, kind)
	}
	return match
}

func (g *Guard) diagnose(ctx context.Context, id string) (diagnostic, bool) {
	if len(id) != 32 {
		return diagnostic{}, false
	}
	s := g.snapshot()
	for _, e := range s.History {
		if !isProblem(e.Result) || e.DetailID != id {
			continue
		}
		if e.Report != nil {
			return *e.Report, true
		}
		if e.Result == "未判定" {
			return diagnostic{Origin: "本地判定", Note: "没有收到可核实的单账号结果。请查看下方处理说明。"}, true
		}
		if m := s.member(e.ID); m != nil {
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if d := legacyDiagnostic(ctx, userDataRoot(), e, *m); d != nil {
				return *d, true
			}
		}
		return diagnostic{Origin: "本地记录", Note: "旧版只记录了异常类型，未能在 Cockpit 中找到唯一对应的报错。"}, true
	}
	return diagnostic{}, false
}
