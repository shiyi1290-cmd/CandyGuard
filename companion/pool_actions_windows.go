package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

var errPoolUnverified = errors.New("操作未核实，请在原版检查；不自动重试")

func hasOtherMember(target Member, all []Member) bool {
	for _, m := range all {
		if m.ID != target.ID && m.Source != target.Source && m.Mode == "codex" &&
			m.Account == m.Source && m.Binding != "" && m.allowed() && !m.ManualHold && m.Status != "suspected" {
			return true
		}
	}
	return false
}

// Both manual and automatic writes use the same journal, CLI acknowledgement
// and independent roster verification. The caller owns workerMu and mu; mu is
// released for I/O, so that the desktop can still show progress.
func (g *Guard) editPoolLocked(ctx context.Context, host appHost, s *State, before Member, op string, manual bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cur := g.s.member(before.ID)
	m := s.member(before.ID)
	if cur == nil || m == nil || *cur != before || !cur.canCheck() || !g.online ||
		g.running != before.ID || (op != "add" && op != "remove") || before.Owned != (op == "add") {
		return "", errors.New("账号状态已变化，请同步后重试")
	}
	pending := s.clone()
	p := pending.member(before.ID)
	p.Pending, p.Owned, p.Status = op, before.Owned, before.Status
	if err := g.commit(pending); err != nil {
		g.online = false
		return "", err
	}
	// Once the write is journalled a disconnected window must not abort the
	// read-back in the middle of a gateway reload. Never send the edit twice.
	verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	g.mu.Unlock()
	ok := editVerified(verify, host, op, before, pending.Members)
	cancel()
	g.mu.Lock()
	if !ok {
		*s = pending
		return errPoolUnverified.Error(), errPoolUnverified
	}
	now := g.clockTime()
	sec := now.Unix()
	s.invalidate(m, now.UnixMilli())
	m.Owned = op == "remove"
	m.ManualHold = manual && m.Owned
	if m.Owned {
		m.Status, m.ObserveUntil, m.Step, m.GoodAt = "isolated", 0, 0, 0
		if manual {
			m.Next, m.ScheduledAt, m.BadAt = 0, 0, 0
			return "已从 API 服务移出，等待手动加回", nil
		}
		m.Next = sec + isolationDelay
		return "已从 API 服务移出，最早 30 分钟后采信复测", nil
	}
	if before.ManualHold {
		// This member was not isolated by an incorrect answer. Do not
		// arm the stricter one-miss relapse policy for a manual restore.
		m.resetChecks()
		if m.RegularAt <= sec {
			m.RegularAt = sec + int64(s.Settings.Interval)*clockHour
		}
		m.ScheduledAt = m.RegularAt
		return "已加回 API 服务，恢复常规检测", nil
	}
	m.restore(sec)
	if manual {
		m.ScheduledAt = sec + clockHour + 1
		if m.RegularAt > sec {
			m.ScheduledAt = min(m.ScheduledAt, m.RegularAt)
		}
	}
	return "已加回 API 服务，观察 2 小时", nil
}

// controlMu is held by the desktop handler from the moment it accepts the
// confirmed action. Never upgrade a changed member's old confirmation.
func (g *Guard) manualPool(ctx context.Context, host appHost, cmd Command) error {
	op, source := "remove", "手动移出"
	switch cmd.Action {
	case "remove":
	case "release":
		op, source = "add", "手动加回"
	default:
		return errors.New("未知的成员操作")
	}
	if cmd.ID == "" || cmd.Generation == 0 {
		return errors.New("缺少本次账号确认，请重新同步")
	}
	g.workerMu.Lock()
	defer g.workerMu.Unlock()
	if g.syncRoster(ctx, host) == nil {
		return errors.New("未能同步原版成员，请检查 Cockpit")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.s.clone()
	m := s.member(cmd.ID)
	if s.Manager.busy() || g.running != "" || g.stopRequested.Load() {
		return errors.New("本轮检测或成员操作尚未结束，请稍后再试")
	}
	if m == nil || !m.canCheck() || m.Generation != cmd.Generation || m.Binding == "" ||
		m.Account != m.Source || m.Source == "" || m.Mode != "codex" {
		return errors.New("账号或绑定已变化，请同步后重新确认")
	}
	if op == "add" && (!m.Owned || m.Status != "isolated") {
		return errors.New("只能加回本工具已确认移出的成员")
	}
	if op == "remove" && (!m.allowed() || !hasOtherMember(*m, s.Members)) {
		return errors.New("没有其他可用的普通成员，保留当前账号")
	}
	before := *m
	g.running = m.ID
	defer func() { g.running = "" }()
	g.approval = signedPreview{}
	g.mu.Unlock()
	if c, ok := host.(cockpit); ok {
		c.manual = true
		c.root = userDataRoot()
		if c.root == "" || s.Manager.Root != "" && !strings.EqualFold(c.root, s.Manager.Root) {
			g.mu.Lock()
			return errors.New("原版数据目录已变化，暂不变更成员")
		}
		host = c
	}
	err := planChange(ctx, host, op, before, s.Members)
	g.mu.Lock()
	if err != nil {
		return err
	}
	decision, err := g.editPoolLocked(ctx, host, &s, before, op, true)
	if err != nil && err != errPoolUnverified {
		return err
	}
	s.record(Event{At: g.clockTime().Unix(), ID: before.ID, Name: before.Name, Source: source, Result: "手动", Decision: decision})
	if saveErr := g.commit(s); saveErr != nil {
		g.online = false
		return saveErr
	}
	delete(g.release, before.ID)
	delete(g.pending, before.ID)
	return err
}
