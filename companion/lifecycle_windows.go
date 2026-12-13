package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"
)

// The history adapter verifies task identity, prompt and completeness before
// handing us the result. No request is initiated by this consumer.
type BackgroundProbe struct {
	ID, AccountID, Model, Effort string
	StartedMS, FinishedMS        int64
	Result                       Result
}

const historyWindowMS = int64(time.Hour / time.Millisecond)

type poolPreflighter interface {
	preflight(context.Context, string, Member, []Member) error
}

// Do not persist the full email. The stable Cockpit IDs are still authoritative;
// this digest also invalidates a prior binding if its label changes in place.
func binding(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if !strings.Contains(email, "@") {
		return ""
	}
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:16])
}

func sourceEmail(labels []accountLabel, source string) string {
	email := ""
	found := 0
	for _, a := range labels {
		if a.ID == source {
			email = strings.TrimSpace(a.Email)
			found++
		}
	}
	if found != 1 || binding(email) == "" {
		return ""
	}
	for _, a := range labels {
		if a.ID != source && strings.EqualFold(strings.TrimSpace(a.Email), email) {
			return ""
		}
	}
	return email
}

func (g *Guard) fresh(p BackgroundProbe, nowMS int64) bool {
	if strings.TrimSpace(p.ID) == "" || p.AccountID == "" || p.Result.Kind == "" ||
		p.StartedMS <= 0 || p.FinishedMS < p.StartedMS || p.FinishedMS > nowMS ||
		p.FinishedMS < nowMS-historyWindowMS || !g.online || g.running != "" ||
		p.StartedMS < g.startedMS || p.StartedMS < g.s.AutoSinceMS {
		return false
	}
	c := g.s.Settings
	return (c.Mode == "auto" || c.Mode == "monitor") && p.Model == c.Model && p.Effort == c.Effort
}

func (g *Guard) acceptBackground(ctx context.Context, host appHost, p BackgroundProbe) bool {
	return g.acceptBackgroundBatch(ctx, host, []BackgroundProbe{p}) == 1
}

func (p BackgroundProbe) key() [32]byte { return sha256.Sum256([]byte(p.AccountID + "\x00" + p.ID)) }

// Each receipt has already been validated by the history adapter. Only retain
// volatile digests: restart has its own eligibility boundary.
type gradeReceipt struct {
	finishedMS   int64
	blocked      map[string]bool
	breakerUntil int64
	recordOnly   bool
}

// The most recent display result may be a user-initiated check performed
// during a cooldown. It is not evidence for advancing the isolation timer.
func (m Member) checkOriginMS() int64 {
	at := m.LastJudgedMS
	if at == 0 {
		at = m.LastFinishMS // state written by Desktop 3.0
	}
	return max(at, m.EpochMS)
}

func (m Member) tooEarly(startedMS int64) bool {
	return (m.Status == "suspected" || m.Owned) && m.Next > 0 &&
		startedMS < m.Next*1000+m.checkOriginMS()%1000
}

func (s *State) recordOnly(m Member, startedMS int64) bool {
	return s.Manager.RateLimited || s.Manager.OneShot && (!s.Manager.Enabled || s.Settings.Mode != "auto" || m.tooEarly(startedMS))
}

func (s *State) target(p BackgroundProbe, live map[string]discovery) *Member {
	var target *Member
	for i := range s.Members {
		m := &s.Members[i]
		if m.Source == p.AccountID && m.Account == m.Source && m.canCheck() && m.Mode == "codex" {
			if target != nil {
				return nil
			}
			target = m
		}
	}
	if target == nil || target.ManualHold || target.Binding == "" || binding(live[target.ID].Email) != target.Binding ||
		p.StartedMS < target.EpochMS || p.FinishedMS <= target.LastFinishMS {
		return nil
	}
	// Compare the start of the next request with the prior completion. A
	// parallel or early request must never count as the second confirmation.
	if !s.Manager.OneShot && target.tooEarly(p.StartedMS) {
		return nil
	}
	return target
}

func (g *Guard) acceptBackgroundBatch(ctx context.Context, host appHost, probes []BackgroundProbe) int {
	if len(probes) == 0 || ctx.Err() != nil {
		return 0
	}
	g.workerMu.Lock()
	defer g.workerMu.Unlock()
	g.mu.Lock()
	nowMS := g.clockTime().UnixMilli()
	for key, at := range g.seen {
		if at < nowMS-historyWindowMS {
			delete(g.seen, key)
		}
	}
	ordered := make([]BackgroundProbe, 0, len(probes))
	for _, p := range probes {
		if _, seen := g.seen[p.key()]; !seen && g.fresh(p, nowMS) {
			ordered = append(ordered, p)
		}
	}
	g.mu.Unlock()
	if len(ordered) == 0 {
		return 0
	}
	slices.SortStableFunc(ordered, func(a, b BackgroundProbe) int { return cmp.Compare(a.FinishedMS, b.FinishedMS) })
	live := g.syncRoster(ctx, host)
	if live == nil || ctx.Err() != nil {
		return 0
	}

	// Screen both lanes as a group before committing:
	// a previously good member with a new bad result must not serve as a fallback
	// for one that happened to finish a few milliseconds earlier.
	g.mu.Lock()
	preview := g.s.clone()
	if g.stopRequested.Load() || preview.Manager.ID != "" && !validDispatchTargets(preview) {
		g.mu.Unlock()
		return 0
	}
	receipt := gradeReceipt{blocked: make(map[string]bool)}
	checked := make(map[[32]byte]bool)
	for _, p := range ordered {
		key := p.key()
		if checked[key] || !g.fresh(p, nowMS) {
			continue
		}
		m := preview.target(p, live)
		if m == nil {
			continue
		}
		checked[key] = true
		if p.Result.Kind != "通过" {
			receipt.blocked[m.ID] = true
		}
		only := preview.recordOnly(*m, p.StartedMS)
		m.LastFinishMS = p.FinishedMS
		if only {
			continue
		}
		m.LastJudgedMS = p.FinishedMS
		preview.grade(m, p.Result, p.FinishedMS/1000)
	}
	receipt.breakerUntil = preview.BreakerUntil
	g.mu.Unlock()

	count := 0
	for _, p := range ordered {
		if ctx.Err() != nil || g.stopRequested.Load() {
			break
		}
		g.mu.Lock()
		key := p.key()
		_, seen := g.seen[key]
		target := g.s.target(p, live)
		if seen || target == nil || !g.fresh(p, g.clockTime().UnixMilli()) {
			g.mu.Unlock()
			continue
		}
		g.seen[key] = p.FinishedMS
		g.running = target.ID
		t := task{member: *target, cfg: g.s.Settings, source: "后台唤醒"}
		if g.s.Manager.OneShot {
			t.source = "立即检测"
		}
		receipt.recordOnly = g.s.recordOnly(*target, p.StartedMS)
		g.mu.Unlock()
		receipt.finishedMS = p.FinishedMS
		if g.complete(ctx, host, t, p.Result, p.FinishedMS/1000, p.FinishedMS-p.StartedMS, receipt) {
			count++
		}
	}
	return count
}
func planChange(ctx context.Context, h appHost, op string, target Member, members []Member) error {
	stopped := errors.New("账号信息已变动，请重新核对")
	pre, ok := h.(poolPreflighter)
	if !ok {
		return errors.New("原版成员变更预检不可用")
	}
	if err := pre.preflight(ctx, op, target, members); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return stopped
	}
	rows, labels, err := h.read(ctx)
	if err != nil || rows == nil || labels == nil {
		return errors.New("原版成员清单读取失败")
	}
	if target.Mode != "codex" || target.Account != target.Source || target.Binding == "" ||
		binding(sourceEmail(labels, target.Source)) != target.Binding {
		return stopped
	}
	if op == "remove" && !target.allowed() || op == "add" && (!target.Owned || target.Status != "isolated") {
		return stopped
	}
	remaining := make(map[string]Member)
	for _, m := range members {
		if m.Pending != "" {
			return errors.New("另有成员变更待核实")
		}
		if !m.Owned {
			remaining[m.ID] = m
		}
	}
	// Fail closed if the user removed a backup, paused a member, changed a
	// binding or re-added our target since sampling the candidate.
	for _, d := range rows {
		m, ok := remaining[d.ID]
		if !ok || m.Source != d.Source || m.Mode != d.Mode || m.Account != d.Account ||
			m.Paused != d.Paused || binding(d.Email) != m.Binding {
			return stopped
		}
		delete(remaining, d.ID)
	}
	if len(remaining) != 0 {
		return stopped
	}
	return nil
}

func editVerified(ctx context.Context, h appHost, op string, m Member, before []Member) bool {
	if ctx.Err() != nil {
		return false
	}
	if c, ok := h.(cockpit); ok && c.root != "" && !strings.EqualFold(c.root, userDataRoot()) {
		return false
	}
	ack := h.edit(ctx, op, m.Account)
	rows, labels, err := h.read(ctx)
	if !ack || err != nil || ctx.Err() != nil || rows == nil || labels == nil ||
		binding(sourceEmail(labels, m.Source)) != m.Binding {
		return false
	}
	// Compare by stable IDs, not ordering. If another member vanished or
	// changed while the gateway was restarting, do not claim an isolated
	// successful transition or issue an automatic rollback.
	expected := make(map[string]Member, len(before))
	for _, x := range before {
		if x.ID != m.ID && !x.Owned {
			expected[x.ID] = x
		}
	}
	if op == "add" {
		expected[m.ID] = m
	}
	for _, d := range rows {
		x, ok := expected[d.ID]
		if !ok || d.Account != x.Account || d.Source != x.Source || d.Mode != x.Mode || d.Paused != x.Paused || binding(d.Email) != x.Binding {
			return false
		}
		delete(expected, d.ID)
	}
	return len(expected) == 0
}
