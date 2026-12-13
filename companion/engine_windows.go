package main

import (
	"context"
	"slices"
	"strings"
)

type appHost interface {
	read(context.Context) ([]discovery, []accountLabel, error)
	edit(context.Context, string, string) bool
}
type cockpit struct {
	proof    string
	cfg      Settings
	root     string
	manual   bool
	wavePlan *dispatchPlan
}

func (cockpit) read(ctx context.Context) ([]discovery, []accountLabel, error) { return roster(ctx) }
func (cockpit) edit(ctx context.Context, action, id string) bool {
	if (action != "remove" && action != "add") || id == "" || strings.HasPrefix(id, "-") {
		return false
	}
	var result struct {
		RemovedAccountIDs, AddedAccountIDs []string
		Members                            []serviceMember
		SkippedAccounts                    []struct{ AccountID string }
	}
	if !cliJSON(ctx, &result, "api-service", action, id) || result.Members == nil {
		return false
	}
	found := slices.ContainsFunc(result.Members, func(x serviceMember) bool { return x.AccountID == id })
	if action == "add" {
		return found && len(result.AddedAccountIDs) == 1 && result.AddedAccountIDs[0] == id && len(result.SkippedAccounts) == 0
	}
	return !found && len(result.RemovedAccountIDs) == 1 && result.RemovedAccountIDs[0] == id
}

// Source accounts remain in the main list while excluded from API membership.
// Only a confirmed remove performed by this process confers restore ownership.
func mergePool(s *State, pool []discovery, labels []accountLabel, now int64) map[string]discovery {
	live := make(map[string]discovery)
	sources := make(map[string]int)
	for _, d := range pool {
		sources[d.Source]++
	}
	merged := make([]Member, 0, len(pool))
	for _, d := range pool {
		live[d.ID] = d
		key := binding(d.Email)
		eligible := d.Mode == "codex" && d.Source == d.Account && sources[d.Source] == 1 && key != "" && binding(sourceEmail(labels, d.Source)) == key
		m := Member{ID: d.ID, Account: d.Account, Source: d.Source, Status: "untested"}
		prev := s.member(d.ID)
		if prev != nil {
			m = *prev
		}
		if prev == nil || m.Binding != key || m.Paused != d.Paused || m.Eligible != eligible || m.Owned {
			s.invalidate(&m, now*1000)
			// A manual re-add always wins, even if followed by another manual removal.
			// An uncertain edit stays blocked until explicitly acknowledged by the user.
			m.Owned = false
			m.ManualHold = false
			m.ScheduledAt, m.RegularAt = 0, 0
			m.resetChecks()
		}
		m.Name = d.Label
		m.Paused = d.Paused
		m.Mode = d.Mode
		m.Eligible = eligible
		m.Binding = key
		if m.Status == "observing" && now >= m.ObserveUntil {
			m.Status = "normal"
			m.ObserveUntil = 0
			m.Next = 0
		}
		merged = append(merged, m)
	}
	for _, m := range s.Members {
		if (!m.Owned && m.Pending == "") || sources[m.Source] != 0 {
			continue
		}
		email := sourceEmail(labels, m.Source)
		valid := m.Owned && m.Source == m.Account && m.Mode == "codex" && m.Binding != "" && binding(email) == m.Binding
		if !valid && m.Owned && m.Pending == "" {
			// If the source disappeared or changed while excluded, a later same-name
			// registration must not inherit the old account's restore authorization.
			m.Pending = "add"
			s.invalidate(&m, now*1000)
		}
		m.Eligible = valid
		if valid {
			live[m.ID] = discovery{ID: m.ID, Label: m.Name, Mode: m.Mode, Account: m.Account, Source: m.Source, Email: email}
		}
		merged = append(merged, m)
	}
	s.Members = merged
	return live
}

func (g *Guard) syncRoster(ctx context.Context, host appHost) map[string]discovery {
	pool, labels, e := host.read(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	if e != nil || ctx.Err() != nil || pool == nil || labels == nil {
		g.online = false
		clear(g.release)
		g.syncErr = "未能同步成员，请确认原版 Cockpit 已在后台运行。"
		return nil
	}
	s := g.s.clone()
	at := g.clockTime()
	live := mergePool(&s, pool, labels, at.Unix())
	for i := range s.Members {
		m := &s.Members[i]
		if old := g.s.member(m.ID); old == nil || old.Generation != m.Generation {
			m.EpochMS = at.UnixMilli()
			delete(g.release, m.ID)
		}
	}
	if !slices.Equal(s.Members, g.s.Members) && g.commit(s) != nil {
		g.online = false
		clear(g.release)
		return nil
	}
	for id := range g.release {
		if m := s.member(id); m == nil || !m.Owned || !m.canCheck() {
			delete(g.release, id)
		}
	}
	g.online = true
	g.lastSync = at.Unix()
	g.syncErr = ""
	g.syncQuotaRosterLocked()
	return live
}

type task struct {
	member  Member
	cfg     Settings
	source  string
	release bool
}

func (g *Guard) next(now int64) (task, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.online || g.running != "" {
		return task{}, false
	}
	// This worker can only process explicit user releases. Background results
	// arrive through acceptBackground; never initiate an interactive probe here.
	for _, m := range g.s.Members {
		if g.release[m.ID] && m.Owned && m.canCheck() {
			delete(g.release, m.ID)
			g.running = m.ID
			return task{member: m, cfg: g.s.Settings, source: "手动加回", release: true}, true
		}
	}
	return task{}, false
}

func (g *Guard) complete(ctx context.Context, host appHost, t task, r Result, now, ms int64, receipt ...gradeReceipt) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running != t.member.ID {
		return false
	}
	defer func() { g.running = "" }()
	if !g.online || ctx.Err() != nil || g.s.Settings != t.cfg {
		return false
	}
	s := g.s.clone()
	m := s.member(t.member.ID)
	if m == nil || !m.canCheck() || m.Generation != t.member.Generation || m.Owned != t.member.Owned || m.Binding != t.member.Binding {
		return false
	}
	before := *m
	op, decision := "", ""
	record := func() {
		s.record(Event{At: now, ID: m.ID, Name: m.Name, Source: t.source, Result: r.Kind, Answer: r.Answer,
			Decision: decision, Model: s.Settings.Model + " / " + s.Settings.Effort, MS: ms, Report: r.report})
	}
	if t.release {
		if !m.Owned {
			return false
		}
		op = "add"
		m.restore(now)
	} else {
		if len(receipt) != 1 || receipt[0].finishedMS <= m.LastFinishMS || s.Settings.Mode == "manual" {
			return false
		}
		if m.ManualHold {
			return false
		}
		if m.LastJudgedMS == 0 && m.Next > 0 {
			m.LastJudgedMS = m.LastFinishMS
		}
		m.LastFinishMS = receipt[0].finishedMS
		s.rollover(now)
		s.Used++
		if receipt[0].recordOnly {
			m.LastCheck, m.LastResult, m.Answer = now, r.Kind, r.Answer
			decision = "本次仅记录，不调整原定检测或成员"
			if s.Manager.RateLimited {
				decision = "本组收到 HTTP 429，仅记录结果，不变更成员"
				if r.Kind != "通过" {
					m.GoodAt = 0
				}
			} else if s.Manager.Enabled && s.Settings.Mode == "auto" {
				decision = "尚未到复测时间，仅记录，不作为移出或加回依据"
			}
			record()
			if g.commit(s) != nil {
				g.online = false
				return false
			}
			return true
		}
		m.LastJudgedMS = m.LastFinishMS
		s.BreakerUntil = max(s.BreakerUntil, receipt[0].breakerUntil)
		decision = s.grade(m, r, now)
		if m.Status == "isolated" && !before.Owned && s.Settings.Mode == "auto" && r.Kind == "答错" {
			op = "remove"
		}
		if before.Owned && r.Kind == "通过" {
			if s.Settings.Mode == "auto" {
				op = "add"
			} else {
				m.Status = "isolated"
				m.Next = now + isolationDelay
				m.ObserveUntil = 0
				decision = "已通过，等待手动加回"
			}
		}
	}
	if op != "" {
		snapshot := g.s.clone()
		var blocked string
		if op == "remove" {
			for i, m := range snapshot.Members {
				if receipt[0].blocked[m.ID] && m.ID != before.ID {
					snapshot.Members[i].GoodAt = 0
				}
			}
			blocked = snapshot.canIsolate(before.ID, g.clockTime().Unix())
		}
		g.mu.Unlock()
		if blocked == "" {
			if err := planChange(ctx, host, op, before, snapshot.Members); err != nil {
				blocked = err.Error()
				if blocked == "" {
					blocked = "成员变更预检失败"
				}
			}
		}
		g.mu.Lock()
		if ctx.Err() != nil || (!t.release && g.stopRequested.Load()) {
			return false
		}
		if blocked != "" {
			m.Status = "suspected"
			if before.Owned {
				m.Status = "isolated"
			}
			m.Owned = before.Owned
			m.ObserveUntil = 0
			m.Next = now + isolationDelay
			m.Step = before.Step
			decision = "未变更成员：" + blocked
		} else {
			var err error
			decision, err = g.editPoolLocked(ctx, host, &s, before, op, t.release)
			if err != nil && err != errPoolUnverified {
				return false
			}
			m = s.member(before.ID)
		}
	}
	record()
	if g.commit(s) != nil {
		g.online = false
		return false
	}
	return true
}

func (g *Guard) step(ctx context.Context, host appHost) bool {
	g.workerMu.Lock()
	defer g.workerMu.Unlock()
	if g.syncRoster(ctx, host) == nil {
		return false
	}
	now := g.clockTime().Unix()
	t, ok := g.next(now)
	if !ok {
		return false
	}
	g.complete(ctx, host, t, other("手动"), now, 0)
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.release) > 0 && g.online
}

func (g *Guard) work(ctx context.Context) {
	done := g.startQuotaReader(ctx, cachedQuota)
	g.runWorker(ctx, cockpit{}, userDataRoot, desktopActive, desktopChanged)
	<-done
}
