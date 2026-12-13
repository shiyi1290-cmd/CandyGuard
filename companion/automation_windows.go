package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The durable ownership claim is private. No user-created task is adopted
// just because its name or its prompt looks like our own.
type dispatchPlan struct {
	Enabled                bool
	OneShot, CancelOnly    bool
	LastOnce               bool
	Passed, Wrong, Other   int
	Round, Queue, Received []string
	RoundMS                int64
	CollectedAt            int64
	SaveMaster             bool
	LastNote               string
	Stopping, Incomplete   bool
	Root, ID, Proof        string
	PeerID, PeerProof      string
	RateLimited            bool
	PriorEnabled           bool
	TemporaryMaster        bool
	ArmedAt, DueAt, LastAt int64
	Targets                []string
	Day                    string
	Attempts               int
}
type AutomationView struct {
	Enabled, Busy, Conflict, InFlight, Error, Incomplete bool
	OneShot                                              bool
	LastOnce                                             bool
	Passed, Wrong, Other                                 int
	Stage                                                string
	Targets, Current, Received                           []string
	StartedAt                                            int64
	Total, Completed                                     int
	Message                                              string
	NextAt, LastAt                                       int64
	Count, Daily, Reserved                               int
}
type previewMember struct{ ID, Name, Reason string }
type previewView struct {
	Once                   bool
	Token                  string
	Members                []previewMember
	Count, Daily, Interval int
	Message                string
	Settings               Settings
	TemporaryMaster        bool
}
type signedPreview struct {
	token   string
	expires int64
	hash    [32]byte
}

func (p dispatchPlan) busy() bool {
	return p.ID != "" || p.PeerID != "" || len(p.Queue) > 0 || p.Stopping
}
func (p dispatchPlan) needsCleanup(started int64) bool {
	return p.Stopping || p.busy() && ((!p.Enabled && !p.OneShot) || max(p.ArmedAt, p.RoundMS) < started)
}

func managerSettings(c *Settings) error {
	if c.Mode != "auto" && c.Mode != "monitor" {
		return errors.New("请选择仅监测或自动移出和加回")
	}
	if c.Concurrency < 1 || c.Concurrency > 2 {
		return errors.New("请选择 1 路串行或 2 路并发")
	}
	return validate(c, 0)
}
func (g *Guard) snapshot() State {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.s.clone()
}
func activeMembers(ms []Member) []Member {
	eligible := make([]Member, 0, len(ms))
	for _, m := range ms {
		if m.canCheck() && !m.ManualHold && m.Source != "" && m.Account == m.Source && m.Mode == "codex" && m.Binding != "" {
			eligible = append(eligible, m)
		}
	}
	return eligible
}
func profilePreview(s State, c Settings, root string) (previewView, [32]byte, error) {
	return previewFor(s, c, root, false)
}
func previewFor(s State, c Settings, root string, once bool) (previewView, [32]byte, error) {
	var v previewView
	var zero [32]byte
	v.Once = once
	if once {
		expected := s.Settings
		if !s.Manager.Enabled {
			expected.Mode = "monitor"
		}
		if c != expected {
			return v, zero, errors.New("检测设置已变动，请重新预览本轮")
		}
	}
	if err := managerSettings(&c); err != nil {
		return v, zero, err
	}
	if s.Manager.busy() {
		return v, zero, errRunning
	}
	if s.Manager.Enabled && !strings.EqualFold(s.Manager.Root, root) {
		return v, zero, errors.New("数据目录已切换，请先停止原计划")
	}
	d, e := readRules(root)
	if e != nil {
		return v, zero, e
	}
	if e = d.check(c); e != nil {
		return v, zero, e
	}
	var policies poolRules
	if readDocument(filepath.Join(root, "codex_local_access.json"), 16<<20, &policies) != nil || !policies.Enabled {
		return v, zero, errors.New("请先在原版启用 API 服务，再同步成员")
	}
	v.Settings = c
	v.Interval = c.Interval
	for _, m := range activeMembers(s.Members) {
		x := previewMember{ID: m.ID, Name: m.Name}
		if m.Owned {
			x.Reason = "本工具已移出，按原定时间复测"
			if once {
				x.Reason = "已移出，未到复测时间时只记录结果"
			}
		} else if blocked := policies.assess("remove", m, s.Members); blocked != nil {
			x.Reason = blocked.Error()
		}
		v.Members = append(v.Members, x)
	}
	v.Count = len(v.Members)
	if v.Count == 0 {
		return v, zero, errors.New("当前没有可检测的普通 Codex 成员")
	}
	v.Daily = v.Count * (24 / c.Interval)
	v.Message = "确认后由原版后台发出首批。名单随服务成员自动更新，复测和新增成员另计；不修改你的其他任务。"
	if s.Manager.Enabled {
		v.Message = "修改后按新设置继续；更改模型或档位将重新检测。新成员与复测另计。"
	}
	if once {
		v.Message = "本次只检测一轮，不改变自动检测开关和常规时间。分批显示结果。"
		if c.Mode == "auto" {
			v.Message += " 当前自动模式仍会按规则移出和加回；未到复测时间只记录。"
		}
	}
	v.TemporaryMaster = !d.enabled
	if v.TemporaryMaster {
		v.Message += " 原版唤醒总开关已关且没有其他启用的任务。检测时会暂时打开，结束后如无其他任务启用就恢复关闭。"
	}
	raw, _ := json.Marshal(struct {
		View     previewView
		Root     string
		Already  bool
		Accounts []Member
		Original Settings
	}{v, root, s.Manager.Enabled, s.Members, s.Settings})
	return v, sha256.Sum256(raw), nil
}
func previewKey(g *Guard, v *previewView, digest [32]byte) {
	v.Token = token(24)
	g.approval = signedPreview{v.Token, g.clockTime().Unix() + 120, digest}
}

func (g *Guard) changePlan(ctx context.Context, h appHost, root string, cmd Command) (any, error) {
	if cmd.Action == "stop" || cmd.Action == "cancel" {
		// A click during a background scan takes priority. Don't interrupt
		// a CLI membership edit that has already been submitted.
		if !g.stopRequested.CompareAndSwap(false, true) {
			return nil, errors.New("正在停止自动检测")
		}
		defer g.stopRequested.Store(false)
		g.controlMu.Lock()
	} else {
		if g.stopRequested.Load() || !g.controlMu.TryLock() {
			return nil, errors.New("正在同步账号或处理检测，请稍后重试")
		}
	}
	defer g.controlMu.Unlock()
	if g.closing {
		return nil, errors.New("糖果守护正在退出")
	}
	g.mu.Lock()
	g.automation.Busy = true
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.automation.Busy = false; g.mu.Unlock() }()
	switch cmd.Action {
	case "cancel":
		g.approval = signedPreview{}
		if !g.snapshot().Manager.OneShot {
			return nil, errors.New("本次立即检测已经结束")
		}
		return nil, g.endPlan(context.Background(), true)
	case "stop":
		g.approval = signedPreview{}
		// Closing the window after clicking Stop must not cancel cleanup.
		return nil, g.stopPlan(context.Background())
	case "save":
		if e := managerSettings(&cmd.Settings); e != nil {
			return nil, e
		}
		s := g.snapshot()
		if s.Manager.Enabled || s.Manager.busy() {
			return nil, errors.New("请在运行中预览并确认设置")
		}
		g.approval = signedPreview{}
		return nil, g.change(cmd, g.clockTime().Unix())
	case "preview", "start":
		if g.snapshot().CooldownUntil > g.clockTime().Unix() {
			return nil, errCooling
		}
		if cmd.Action == "start" && (!matches(cmd.Token, g.approval.token) || g.approval.expires < g.clockTime().Unix()) {
			return nil, errors.New("确认已失效，请重新预览检测名单")
		}
		if g.syncRoster(ctx, h) == nil {
			return nil, errors.New("请确认原版 Cockpit 正在运行")
		}
		s := g.snapshot()
		v, digest, e := previewFor(s, cmd.Settings, root, cmd.Once)
		if e != nil {
			return nil, e
		}
		if cmd.Action == "preview" {
			previewKey(g, &v, digest)
			return v, nil
		}
		approval := g.approval
		g.approval = signedPreview{}
		if approval.hash != digest {
			return nil, errors.New("名单或设置已经变动，请重新预览")
		}
		now := g.clockTime()
		if cmd.Once {
			return nil, g.startOnce(ctx, s, root, v, now)
		}
		reset := !s.Manager.Enabled || s.Settings.Model != v.Settings.Model || s.Settings.Effort != v.Settings.Effort
		modeChanged := s.Settings.Mode != v.Settings.Mode
		for i := range s.Members {
			m := &s.Members[i]
			if m.ManualHold {
				continue
			}
			// Width and cadence are not changes to the test or permission
			// boundary. Keep all evidence and its original time gate.
			if reset || modeChanged {
				s.invalidate(m, now.UnixMilli())
			}
			if reset || modeChanged && m.Status == "suspected" {
				m.resetChecks()
			}
			if reset {
				m.ScheduledAt = 0
				m.RegularAt = 0
				// Resuming must not spend a probe that target() would reject
				// as too early, or allow it to displace the real recovery.
				if m.Owned && m.Next > 0 {
					m.ScheduledAt = m.Next + 1
				}
			}
			if !reset && s.Settings.Interval != v.Settings.Interval && m.LastCheck > 0 && m.Status == "normal" {
				anchor := m.RegularAt - int64(s.Settings.Interval)*clockHour
				if anchor <= 0 {
					anchor = m.LastCheck
				}
				m.RegularAt = anchor + int64(v.Interval)*clockHour
				m.ScheduledAt = m.RegularAt
			}
		}
		s.AutoSinceMS = now.UnixMilli()
		s.Settings = v.Settings
		s.Manager.Enabled = true
		s.Manager.Root = root
		s.Manager.TemporaryMaster = v.TemporaryMaster
		if reset {
			s.Manager.LastAt = 0
			s.Manager.Incomplete = false
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e := g.persistManager(s); e != nil {
			return nil, e
		}
		if e := g.schedule(ctx, root); e != nil {
			// If a read/lock error occurred before a rule was armed, cancel this
			// start. A paid request must not silently start after a failed click.
			if reset && g.snapshot().Manager.ID == "" {
				_ = g.stopPlan(context.Background())
			}
			g.showPlanError(e)
			return nil, e
		}
		return nil, nil
	default:
		return nil, errors.New("未知检测操作")
	}
}
func (g *Guard) persistManager(s State) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.commit(s); e != nil {
		return e
	}
	g.automation.Enabled = s.Manager.Enabled
	g.automation.InFlight = s.Manager.busy()
	g.automation.OneShot = s.Manager.OneShot
	g.automation.LastAt = s.Manager.LastAt
	return nil
}
func (g *Guard) showPlanError(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.automation.Message = err.Error()
	g.automation.Stage = "error"
	g.automation.Error = true
	g.automation.Conflict = errors.Is(err, errConflict) || errors.Is(err, errOwner) || errors.Is(err, errGlobal)
}
func (g *Guard) displayPlan(message string, at int64) {
	g.displayStage("", message, at)
}
func (g *Guard) displayStage(stage, message string, at int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.s
	count := len(activeMembers(s.Members))
	p := s.Manager
	if stage == "" {
		switch {
		case p.busy():
			stage = "queued"
		case p.Incomplete:
			stage = "incomplete"
		case p.Enabled:
			stage = "waiting"
		default:
			stage = "idle"
		}
	}
	if p.Incomplete && !p.busy() && p.LastNote != "" {
		message = p.LastNote
	}
	g.automation = AutomationView{Enabled: p.Enabled, Busy: g.automation.Busy, InFlight: p.busy(), Incomplete: p.Incomplete, Message: message,
		OneShot: p.OneShot, Stage: stage, StartedAt: p.RoundMS / 1000, Total: len(p.Round), Completed: len(p.Received),
		LastOnce: p.LastOnce, Passed: p.Passed, Wrong: p.Wrong, Other: p.Other,
		NextAt: at, LastAt: s.Manager.LastAt, Count: count, Daily: count * (24 / max(1, s.Settings.Interval))}
	// Internal Cockpit IDs, task IDs and command arguments must stay private.
	for _, m := range s.Members {
		if slices.Contains(p.Round, m.Source) {
			g.automation.Targets = append(g.automation.Targets, m.ID)
		}
		if slices.Contains(p.Targets, m.Source) {
			g.automation.Current = append(g.automation.Current, m.ID)
		}
		if slices.Contains(p.Received, m.Source) {
			g.automation.Received = append(g.automation.Received, m.ID)
		}
	}
	if s.Manager.Day == day(g.clockTime().Unix()) {
		g.automation.Reserved = s.Manager.Attempts
	}
}
func (g *Guard) idleInfo(root string, s State) {
	status := BackgroundStatus{Protection: map[string]string{}, Covered: map[string]bool{}, Interval: s.Settings.Interval, Model: s.Settings.Model, Effort: s.Settings.Effort}
	var policies poolRules
	loaded := root != "" && readDocument(filepath.Join(root, "codex_local_access.json"), 16<<20, &policies) == nil
	for _, m := range activeMembers(s.Members) {
		status.Covered[m.ID] = true
		status.Matched++
		if m.Owned {
			continue
		}
		if !loaded {
			status.Protection[m.ID] = "未核实原版策略，暂不变更"
		} else if e := policies.assess("remove", m, s.Members); e != nil {
			status.Protection[m.ID] = e.Error()
		}
	}
	g.mu.Lock()
	status.LastRead = g.background.LastRead
	status.Recent = g.background.Recent
	status.Ready = s.Manager.Enabled || s.Manager.OneShot
	status.Message = g.automation.Message
	if status.Ready {
		status.Source = taskName
	}
	g.background = status
	g.mu.Unlock()
}

// Every pending dispatch has a fresh UUID. The original scheduler gets a
// local-time weekday/minute slot; there is no fabricated lastRunAt, no
// access to the token store, and no edits to the scheduler's runtime DB.
func dispatchRule(c Settings, ids []string, now time.Time) (rule, int64) {
	id := token(16)
	id = fmt.Sprintf("%s-%s-4%s-8%s-%s", id[:8], id[8:12], id[13:16], id[17:20], id[20:])
	r := rule{ID: id, Name: taskName, Enabled: true, AccountIDs: slices.Clone(ids), Prompt: dedicatedPrompt(), Model: c.Model,
		ModelReasoningEffort: c.Effort, ExecutionMode: "auto", CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	slices.Sort(r.AccountIDs)
	slot := now
	if slot.Hour() == 23 && slot.Minute() == 59 {
		slot = slot.Add(time.Minute).Truncate(time.Minute)
	}
	r.Schedule.Kind = "weekly"
	r.Schedule.WeeklyTime = slot.Format("15:04")
	r.Schedule.WeeklyDays = []int{int(slot.Weekday())}
	return r, slot.Unix()
}
func (g *Guard) arm(ctx context.Context, s State, targets []string, now time.Time) error {
	root := s.Manager.Root
	if len(targets) == 0 || s.Manager.ID != "" || s.Manager.Stopping {
		return errRunning
	}
	if err := checkTargets(s, targets); err != nil {
		return err
	}
	next := s.clone()
	p := &next.Manager
	// Cockpit awaits accounts inside a task sequentially, but starts each due
	// task separately. Publish a bounded wave of distinct one-account jobs
	// in one file replacement, without running multiple controllers.
	if s.CooldownUntil > now.Unix() {
		return errCooling
	}
	if s.Settings.Concurrency < 1 || s.Settings.Concurrency > 2 {
		return errUnknownRules
	}
	n := min(len(targets), s.Settings.Concurrency)
	if len(p.Queue) == 0 {
		p.Round = slices.Clone(targets)
		p.Passed, p.Wrong, p.Other = 0, 0, 0
		p.LastOnce = false
		p.Received = nil
		p.RoundMS = now.UnixMilli()
		p.Incomplete = false
		p.LastNote = ""
	}
	p.Queue = slices.Clone(targets[n:])
	p.CollectedAt = 0
	r, due := dispatchRule(s.Settings, targets[:1], now)
	jobs := []rule{r}
	p.PeerID, p.PeerProof = "", ""
	p.RateLimited = false
	if n == 2 {
		peer, _ := dispatchRule(s.Settings, targets[1:2], now)
		peer.Name = peerName
		p.PeerID, p.PeerProof = peer.ID, signature(peer)
		jobs = append(jobs, peer)
	}
	d, err := readRules(root)
	if err != nil {
		return err
	}
	if e := d.check(s.Settings); e != nil {
		return e
	}
	if !d.enabled && !s.Manager.TemporaryMaster {
		return errors.New("原版唤醒总开关已被关闭，已暂停发题。若要继续，请停止后重新确认计划")
	}
	// Journal ownership before publishing. Release the state lock before
	// taking Cockpit's file lock. Do not hold it across any network operation.
	p.ID = r.ID
	p.Proof = signature(r)
	p.PriorEnabled = d.enabled
	p.ArmedAt = now.UnixMilli()
	p.DueAt = due
	p.Targets = slices.Clone(targets[:n])
	if p.Day != day(now.Unix()) {
		p.Day = day(now.Unix())
		p.Attempts = 0
	}
	p.Attempts += len(p.Targets)
	if e := g.persistManager(next); e != nil {
		return e
	}
	err = editRules(ctx, root, func(fresh taskDoc) ([]byte, error) {
		if g.stopRequested.Load() {
			return nil, errors.New("已请求停止，本批未发布")
		}
		if e := fresh.check(s.Settings); e != nil {
			return nil, e
		}
		if fresh.enabled != p.PriorEnabled {
			return nil, errBusyRules
		}
		return fresh.insert(jobs...)
	})
	if err != nil {
		// A failed read-back is not proof that the write failed. Keep the
		// ownership receipt until we have positively verified absence.
		if after, e := readRules(root); e == nil {
			if !after.containsReceipt(*p) {
				_ = g.persistManager(s)
			}
		}
		return err
	}
	// Only after successful publication, for this wave (scheduled or one-shot).
	g.requestWaveQuotas(p.Targets)
	g.displayStage("queued", fmt.Sprintf("已提交 %d 个独立任务，等待 Cockpit 调度（通常约 30 秒）。", n), due)
	return nil
}
func removeOwned(ctx context.Context, p dispatchPlan) error {
	if p.ID == "" && p.PeerID == "" {
		return nil
	}
	var conflict error
	err := editRules(ctx, p.Root, func(d taskDoc) ([]byte, error) {
		// Remove all verified siblings even if someone has edited the other
		// job. Never write the intermediate document or delete the edited job.
		for _, token := range p.receipts() {
			i, e := d.ownedReceipt(token)
			if e != nil {
				conflict = e
				continue
			}
			if i < 0 {
				continue
			}
			d, e = parseRules(d.without(i, p.PriorEnabled))
			if e != nil {
				return nil, e
			}
		}
		return d.raw, nil
	})
	if err != nil {
		return err
	}
	return conflict
}
func (g *Guard) stopPlan(ctx context.Context) error {
	return g.endPlan(ctx, false)
}
func (g *Guard) endPlan(ctx context.Context, cancelOnly bool) error {
	s := g.snapshot()
	root := s.Manager.Root
	cancelOnly = cancelOnly && s.Manager.OneShot
	var conflict error
	if s.Manager.ID != "" || s.Manager.PeerID != "" {
		// Persist the stop intent before touching another application's file.
		// If the file is locked we can retry cleanup, never process more results.
		if !s.Manager.Stopping || s.Manager.CancelOnly != cancelOnly {
			s.Manager.Stopping = true
			s.Manager.CancelOnly = cancelOnly
			if err := g.persistManager(s); err != nil {
				return err
			}
		}
		if err := removeOwned(ctx, s.Manager); err != nil {
			if !errors.Is(err, errOwner) {
				pending := fmt.Errorf("已暂停检测，等待撤销临时任务：%w", err)
				g.showPlanError(pending)
				return pending
			}
			// This is no longer our task. Leave it untouched and release the
			// stale receipt so the user can resolve the conflict in Cockpit.
			conflict = errOwner
		}
	}
	prev := s.Manager
	s.Manager = dispatchPlan{Day: prev.Day, Attempts: prev.Attempts, LastAt: prev.LastAt}
	if !prev.busy() && prev.LastAt != 0 {
		s.Manager.Round, s.Manager.Received, s.Manager.RoundMS = prev.Round, prev.Received, prev.RoundMS
		s.Manager.Passed, s.Manager.Wrong, s.Manager.Other = prev.Passed, prev.Wrong, prev.Other
		s.Manager.LastOnce, s.Manager.LastNote, s.Manager.Incomplete = prev.LastOnce, prev.LastNote, prev.Incomplete
	}
	if cancelOnly && prev.Enabled && conflict == nil {
		s.Manager.Enabled = true
		s.Manager.Root = root
		s.Manager.TemporaryMaster = prev.SaveMaster
	}
	if e := g.persistManager(s); e != nil {
		return e
	}
	if cancelOnly {
		var next int64
		if s.Manager.Enabled {
			_, next = nextSubjects(s, g.clockTime().Unix())
		}
		g.displayPlan("已取消立即检测，已发出的请求可能仍会完成。", next)
	} else {
		g.displayPlan("已停止。已发出的请求可能仍会完成，不再据此变更成员。", 0)
	}
	g.idleInfo(root, s)
	if conflict != nil {
		g.showPlanError(conflict)
		return conflict
	}
	return nil
}

func nextSubjects(s State, now int64) ([]string, int64) {
	var ids []string
	var next int64
	for _, m := range activeMembers(s.Members) {
		at := m.ScheduledAt
		if (m.Owned || m.Status == "suspected") && m.Next > 0 {
			at = max(at, m.Next+1)
		}
		if at <= 0 {
			at = now
		}
		if at <= now {
			ids = append(ids, m.Source)
		}
		if next == 0 || at < next {
			next = at
		}
	}
	slices.Sort(ids)
	return ids, next
}
func (g *Guard) schedule(ctx context.Context, root string) error {
	s := g.snapshot()
	now := g.clockTime()
	if !s.Manager.Enabled || s.Manager.busy() || g.stopRequested.Load() {
		return nil
	}
	if s.CooldownUntil > now.Unix() {
		g.displayStage("waiting", errCooling.Error(), s.CooldownUntil)
		return nil
	}
	if root == "" || !strings.EqualFold(s.Manager.Root, root) {
		return errors.New("数据目录已切换，请重新确认检测计划")
	}
	ids, next := nextSubjects(s, now.Unix())
	if len(ids) == 0 {
		if next == 0 {
			g.displayPlan("暂时没有可检测的成员，将继续同步。", 0)
		} else {
			g.displayPlan("自动检测运行中，等待下一轮。", next)
		}
		return nil
	}
	return g.arm(ctx, s, ids, now)
}

func (g *Guard) startOnce(ctx context.Context, s State, root string, v previewView, now time.Time) error {
	before := s.clone()
	p := &s.Manager
	if p.busy() || p.OneShot {
		return errRunning
	}
	p.SaveMaster = p.TemporaryMaster
	p.OneShot = true
	p.Root = root
	p.TemporaryMaster = v.TemporaryMaster
	ids := []string{}
	for _, m := range activeMembers(s.Members) {
		ids = append(ids, m.Source)
	}
	slices.Sort(ids)
	if err := g.arm(ctx, s, ids, now); err != nil {
		if current := g.snapshot().Manager; current.OneShot && current.ID == "" {
			if cleanup := g.persistManager(before); cleanup != nil {
				return cleanup
			}
		}
		g.showPlanError(err)
		return err
	}
	return nil
}

// Verify every remaining target again before publishing the next group.
// Never silently add a new account to a one-shot confirmation.
func checkTargets(s State, ids []string) error {
	var policy poolRules
	if readDocument(filepath.Join(s.Manager.Root, "codex_local_access.json"), 16<<20, &policy) != nil || !policy.Enabled || policy.AccountIDs == nil {
		return errors.New("API 服务未开启或状态不可读，已暂停发题")
	}
	available := map[string]int{}
	for _, m := range activeMembers(s.Members) {
		if len(s.Manager.Queue) > 0 && m.EpochMS > s.Manager.RoundMS {
			continue
		}
		if slices.Contains(policy.AccountIDs, m.Source) != m.Owned && !slices.Contains(policy.PausedAccountIDs, m.Source) {
			available[m.Source]++
		}
	}
	for _, id := range ids {
		if available[id] != 1 {
			return errors.New("本轮成员或身份发生变化，已暂停派发，请核对名单")
		}
		delete(available, id)
	}
	return nil
}

// RegularAt is the baseline clock. ScheduledAt may point to an earlier
// confirmation or recovery, never to the time of an extra manual check.
func setNext(m *Member, p dispatchPlan, interval int, now int64) {
	if m.ManualHold || p.OneShot && !p.Enabled {
		return
	}
	if m.RegularAt == 0 {
		m.RegularAt = m.ScheduledAt
	}
	if !p.OneShot && m.RegularAt <= now {
		m.RegularAt = now + int64(interval)*clockHour
	}
	if p.OneShot && m.LastJudgedMS < p.ArmedAt {
		return
	}
	m.ScheduledAt = m.RegularAt
	if m.Next > 0 && (m.Status == "suspected" || m.Owned) && m.LastFinishMS >= p.ArmedAt {
		m.ScheduledAt = max(now+1, m.Next+1)
	}
	if m.Status == "observing" && m.LastCheck+clockHour < m.ObserveUntil && m.LastFinishMS >= p.ArmedAt {
		m.ScheduledAt = min(m.ScheduledAt, m.LastCheck+clockHour+1)
	}
}

// A queue is a continuation of this round, not a durable request to run
// hours later when Cockpit reconnects. Preserve independent periodic timers.
func dropRemainder(s *State, p *dispatchPlan, now int64) {
	if p.Enabled && !p.OneShot {
		for i := range s.Members {
			m := &s.Members[i]
			if !slices.Contains(p.Queue, m.Source) || m.ManualHold {
				continue
			}
			if m.RegularAt <= now {
				m.RegularAt = now + int64(s.Settings.Interval)*clockHour
			}
			m.ScheduledAt = max(m.RegularAt, s.CooldownUntil)
		}
	}
	p.Queue = nil
}

// The first hand-off may defer a transient file lock for one worker tick.
// A second failure or a permanent conflict must release the busy state.
func (g *Guard) continueRound(ctx context.Context, s State, first bool) error {
	err := g.arm(ctx, s, s.Manager.Queue, g.clockTime())
	if err == nil || ctx.Err() != nil || g.stopRequested.Load() {
		return err
	}
	if first && errors.Is(err, errBusyRules) && g.snapshot().Manager.ID == "" {
		return err
	}
	if stop := g.endPlan(ctx, s.Manager.OneShot); stop != nil {
		return stop
	}
	return fmt.Errorf("本轮已停止，未派发的账号已取消：%w", err)
}

func (g *Guard) finishRound(ctx context.Context, now time.Time, problem string) error {
	s := g.snapshot()
	p := s.Manager
	if err := removeOwned(ctx, p); err != nil {
		return err
	}
	sameRoster := validDispatchTargets(s)
	limited := p.RateLimited
	for i := range s.Members {
		m := &s.Members[i]
		if !slices.Contains(p.Targets, m.Source) {
			continue
		}
		if m.LastFinishMS >= p.ArmedAt {
			if m.LastResult == "HTTP 429" {
				limited = true
			}
			p.Received = append(p.Received, m.Source)
			switch m.LastResult {
			case "通过":
				p.Passed++
			case "答错":
				p.Wrong++
			default:
				p.Other++
			}
		} else if problem != "" && sameRoster && m.EpochMS <= p.ArmedAt {
			source := "后台唤醒"
			if p.OneShot {
				source = "立即检测"
			}
			s.record(Event{At: now.Unix(), ID: m.ID, Name: m.Name, Source: source, Result: "未判定", Decision: problem,
				Model: s.Settings.Model + " / " + s.Settings.Effort, Report: dispatchDiagnostic(ctx, p, *m, now.Unix())})
		}
		setNext(m, p, s.Settings.Interval, now.Unix())
	}
	if problem != "" {
		p.Incomplete = true
		p.LastNote = problem
	}
	if limited {
		applyCooldown(&s, &p, now.Unix())
	} else if problem != "" && len(p.Queue) > 0 {
		p.LastNote += fmt.Sprintf(" 已取消剩余 %d 个账号的检测。", len(p.Queue))
		dropRemainder(&s, &p, now.Unix())
	}
	p.ID, p.Proof, p.Targets = "", "", nil
	p.PeerID, p.PeerProof = "", ""
	p.RateLimited = false
	p.ArmedAt, p.DueAt, p.CollectedAt = 0, 0, 0
	p.TemporaryMaster = p.TemporaryMaster && !p.PriorEnabled
	if len(p.Queue) > 0 {
		s.Manager = p
		if e := g.persistManager(s); e != nil {
			return e
		}
		g.displayStage("queued", "本组已结束，正在核对下一组名单。", 0)
		if ctx.Err() != nil || g.stopRequested.Load() {
			return nil
		}
		return g.continueRound(ctx, s, true)
	}
	p.LastAt = now.Unix()
	p.LastOnce = p.OneShot
	if p.OneShot {
		p.OneShot = false
		p.TemporaryMaster = p.SaveMaster
		p.SaveMaster = false
		if !p.Enabled {
			p.Root = ""
		}
	}
	s.Manager = p
	if e := g.persistManager(s); e != nil {
		return e
	}
	var next int64
	if p.Enabled {
		_, next = nextSubjects(s, now.Unix())
		next = max(next, s.CooldownUntil)
	}
	stage, note := "complete", fmt.Sprintf("本轮检测结束，已收到 %d / %d 个账号的结果。", len(p.Received), len(p.Round))
	if p.Incomplete {
		stage, note = "incomplete", p.LastNote
	}
	g.displayStage(stage, note, next)
	return nil
}

// A removed, paused, relinked or ambiguous account invalidates this dispatch.
// New accounts not in the batch are eligible at the next scheduling pass.
func validDispatchTargets(s State) bool {
	p := s.Manager
	if len(p.Targets) == 0 || p.ArmedAt <= 0 {
		return false
	}
	counts := make(map[string]int, len(p.Targets))
	for _, m := range activeMembers(s.Members) {
		if m.EpochMS <= p.ArmedAt {
			counts[m.Source]++
		}
	}
	for _, id := range p.Targets {
		if counts[id] != 1 {
			return false
		}
		delete(counts, id)
	}
	return true
}

// Called only by the serial controller; the indicator remains responsive
// while a CLI command is running. The disabled state never consumes old jobs.
func (g *Guard) monitorPlan(ctx context.Context, h appHost, root string) error {
	s := g.snapshot()
	p := s.Manager
	now := g.clockTime()
	g.mu.Lock()
	online := g.online
	g.mu.Unlock()
	if p.needsCleanup(g.startedMS) {
		// A task left by a crashed instance must never be replayed on launch.
		return g.endPlan(ctx, p.CancelOnly)
	}
	if !p.Enabled && !p.OneShot {
		g.displayPlan("", 0)
		g.idleInfo(root, s)
		if root != "" && online {
			d, e := readRules(root)
			if e != nil {
				return e
			}
			if e = d.check(s.Settings); e != nil {
				return e
			}
		}
		return nil
	}
	if !online {
		// If the desktop was closed, a queued job should not fire unexpectedly
		// the next time it starts. A transient CLI failure is not an edit request.
		if p.ID == "" && len(p.Queue) > 0 {
			if stop := g.endPlan(ctx, p.OneShot); stop != nil {
				return stop
			}
			return errors.New("切换检测组时连接中断，已取消剩余检测。")
		}
		if p.ID != "" && now.Unix() > p.DueAt+int64(len(p.Targets))*180+180 {
			return g.finishRound(ctx, now, "连接中断，未收到本组完整结果，未计为答错。")
		}
		g.displayPlan("等待原版重新连接，暂不发起新检测。", 0)
		return nil
	}
	if !strings.EqualFold(root, p.Root) {
		if e := g.stopPlan(ctx); e != nil {
			return e
		}
		return errors.New("数据目录已切换，已停止原计划，请重新核对账号")
	}
	if p.ID == "" {
		g.idleInfo(root, s)
		if len(p.Queue) > 0 {
			return g.continueRound(ctx, s, false)
		}
		return g.schedule(ctx, root)
	}
	d, e := readRules(root)
	if e != nil {
		return e
	}
	if _, err := d.wave(p); err != nil {
		if stop := g.stopPlan(ctx); stop != nil {
			return stop
		}
		return err
	}
	if !validDispatchTargets(s) {
		return g.finishRound(ctx, now, "检测期间名单或身份有变化，未使用本组结果。")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	deadline := p.DueAt + 180 + 150
	if running := runningLanes(root, p); running > 0 {
		if now.Unix() >= deadline {
			g.displayStage("running", "原版执行时间较长，仍在运行，不重复提交。可停止后在 Cockpit 检查。", 0)
			return nil
		}
		g.displayStage("running", fmt.Sprintf("本组 %d 个账号，Cockpit 当前正在执行 %d 个任务。收齐本组后一起判定。", len(p.Targets), running), 0)
		return nil
	}
	status, statusErr := waveStatus(ctx, root, p)
	g.pollAt(ctx, h, root, readHistory)
	s = g.snapshot()
	finished := 0
	for _, m := range s.Members {
		if slices.Contains(p.Targets, m.Source) && m.LastFinishMS >= p.ArmedAt {
			finished++
		}
	}
	if finished == len(p.Targets) {
		return g.finishRound(ctx, now, "")
	}
	if s.Manager.RateLimited {
		return g.finishRound(ctx, now, "收到 HTTP 429，本组还有结果未返回，已停止后续派发。")
	}
	if status.LastStatus == "error" && status.LastSuccessCount == nil && status.LastFailureCount == nil {
		return g.finishRound(ctx, now, "Cockpit 报告执行失败，没有可核实的答题记录。请检查原版唤醒记录。")
	}
	if now.Unix() >= deadline {
		return g.finishRound(ctx, now, "等待本组结果超时，未计为答错，请检查原版唤醒记录。")
	}
	if status.LastStatus == "success" || status.LastStatus == "error" {
		if p.CollectedAt == 0 {
			s.Manager.CollectedAt = now.Unix()
			if e := g.persistManager(s); e != nil {
				return e
			}
		} else if now.Unix()-p.CollectedAt >= 25 {
			return g.finishRound(ctx, now, "Cockpit 已执行，但本组记录不全或核对失败，未计为答错。")
		}
		g.displayStage("collecting", "Cockpit 已执行，正在核对本组结果。", 0)
		return nil
	}
	g.mu.Lock()
	bg := g.background
	g.mu.Unlock()
	if !bg.Ready && bg.Message != "" {
		return errors.New(bg.Message)
	}
	if status.LastStatus == "running" {
		g.displayStage("running", "原版已开始执行，等待本组回传。", 0)
	} else if status.LastStatus == "pending_confirmation" {
		g.displayStage("queued", "原版正在等待确认，请检查 Cockpit 唤醒任务。", 0)
	} else if statusErr != nil {
		g.displayStage("queued", "暂时无法核对调度状态，仍在等待原版记录。", 0)
	} else if now.Unix() >= p.DueAt+120 {
		return g.finishRound(ctx, now, "Cockpit 超过两分钟未接收本组，请检查 Codex 平台和唤醒开关。")
	} else {
		g.displayStage("queued", "已提交，等待 Cockpit 调度。通常约 30 秒开始执行。", p.DueAt)
	}
	return nil
}

func (g *Guard) controller(ctx context.Context, h appHost, root string) {
	g.controlMu.Lock()
	defer g.controlMu.Unlock()
	if g.closing || ctx.Err() != nil || g.stopRequested.Load() {
		return
	}
	// Do not wait for the CLI to come online before cleaning up after a crash.
	if p := g.snapshot().Manager; p.needsCleanup(g.startedMS) {
		if err := g.endPlan(ctx, p.CancelOnly); err != nil {
			g.showPlanError(err)
		}
		return
	}
	for g.step(ctx, h) && ctx.Err() == nil && !g.stopRequested.Load() {
	}
	if ctx.Err() == nil && !g.stopRequested.Load() {
		if err := g.monitorPlan(ctx, h, root); err != nil {
			g.showPlanError(err)
		}
	}
}
func (g *Guard) finishOnExit() error {
	g.controlMu.Lock()
	defer g.controlMu.Unlock()
	g.closing = true
	if s := g.snapshot(); s.Manager.Enabled || s.Manager.busy() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return g.stopPlan(ctx)
	}
	return nil
}
