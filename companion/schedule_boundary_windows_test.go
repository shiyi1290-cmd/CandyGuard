package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// An edited parallelism setting changes transport, not an answer.
func TestRetainConfirmationAcrossWidthChange(t *testing.T) {
	g, h, root, _ := managedSetup(t)
	c := g.s.Settings
	c.Mode = "auto"
	approve(t, g, h, root, c)
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), startMS+5000, map[string]string{"a": badAnswer, "b": goodAnswer})
	before := g.s.Members[0]
	at(g, startMS+100000)
	c.Concurrency = 1
	approve(t, g, h, root, c)
	m := g.s.Members[0]
	if m.BadAt != before.BadAt || m.Status != "suspected" || m.Next != before.Next || m.ScheduledAt != before.ScheduledAt || m.LastResult != "答错" {
		t.Fatal("width change erased first miss or its confirmation deadline")
	}
	at(g, m.ScheduledAt*1000)
	g.controller(context.Background(), h, root)
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), m.ScheduledAt*1000+4000, map[string]string{"a": badAnswer})
	if !slices.Equal(h.calls, []string{"remove:a"}) {
		t.Fatal("did not act on second confirmed miss")
	}
}

func TestFailedWaveDoesNotResumeItsQueue(t *testing.T) {
	for _, scenario := range []string{"offlineOnce", "offlineAuto", "unclaimedOnce", "unclaimedAuto"} {
		t.Run(scenario, func(t *testing.T) {
			g, h, root, orig := managedSetup(t)
			prepareMembers(t, g, h, root, 10)
			once := strings.HasSuffix(scenario, "Once")
			if once {
				runOne(t, g, h, root)
			} else {
				approve(t, g, h, root, g.s.Settings)
			}
			if len(g.s.Manager.Queue) != 8 {
				t.Fatal("fixture queue")
			}
			ctx := context.Background()
			at(g, startMS+600000)
			if strings.HasPrefix(scenario, "offline") {
				g.online = false
				if err := g.monitorPlan(ctx, h, root); err != nil {
					t.Fatal(err)
				}
			} else {
				g.controller(ctx, h, root)
			}
			p := g.s.Manager
			if p.busy() || p.OneShot || !p.Incomplete || p.Enabled == once || g.automation.InFlight || g.automation.Message != p.LastNote || p.LastNote == "" {
				t.Fatalf("failed wave retained %d stale tasks, busy=%v, phase=%s", len(p.Queue), p.busy(), g.automation.Stage)
			}
			for _, d := range []int64{605, 1200, 7200} {
				at(g, startMS+d*1000)
				g.controller(ctx, h, root)
				if g.s.Manager.busy() || g.s.Manager.Attempts != 2 || len(h.calls) != 0 {
					t.Fatal("old queue resubmitted upon reconnect")
				}
				requireFile(t, filepath.Join(root, rulesName), orig)
			}
			if !once {
				at(g, startMS+600000+6*3600000)
				g.controller(ctx, h, root)
				if g.automation.Total != 10 || !g.s.Manager.busy() {
					t.Fatal("lost next regular cycle")
				}
				if e := g.stopPlan(ctx); e != nil {
					t.Fatal(e)
				}
			}
		})
	}
}

func TestWaveTransitionConflictStopsOldQueue(t *testing.T) {
	for _, mode := range []string{"periodic", "once", "extra"} {
		t.Run(mode, func(t *testing.T) {
			g, h, root, orig := managedSetup(t)
			prepareMembers(t, g, h, root, 10)
			ctx := context.Background()
			if mode == "periodic" {
				approve(t, g, h, root, g.s.Settings)
			} else {
				if mode == "extra" {
					g.s.Manager.Enabled = true
					g.s.Manager.Root = root
					for i := range g.s.Members {
						g.s.Members[i].ScheduledAt = startMS/1000 + 6*clockHour
					}
				}
				runOne(t, g, h, root)
			}
			conflict := rawRules(true, strings.Replace(foreignTask, "我的定时任务", "CandyGuard", 1))
			injected := false
			g.save = func(s State) error {
				if !injected && s.Manager.ID == "" && len(s.Manager.Queue) == 8 {
					injected = true
					putFixture(t, filepath.Join(root, rulesName), conflict)
				}
				return nil
			}
			returnGroup(t, g, h, root, startMS+4000, "")
			if !injected || g.s.Manager.busy() || g.s.Manager.OneShot || g.automation.InFlight || g.s.Manager.Enabled != (mode == "extra") || g.idleDelay(false) == 5*time.Second {
				t.Fatalf("conflict trapped controller: queued=%d, idle=%v", len(g.s.Manager.Queue), g.idleDelay(false))
			}
			requireFile(t, filepath.Join(root, rulesName), conflict)
			putFixture(t, filepath.Join(root, rulesName), orig)
			at(g, startMS+20000)
			g.controller(ctx, h, root)
			requireFile(t, filepath.Join(root, rulesName), orig)
			if g.s.Manager.busy() || g.s.Manager.Attempts != 2 || len(h.calls) > 0 {
				t.Fatal("conflict clearing replayed the old queue")
			}
		})
	}
}

func TestTransitionLockRetryBounded(t *testing.T) {
	for _, releaseEarly := range []bool{true, false} {
		g, h, root, orig := managedSetup(t)
		prepareMembers(t, g, h, root, 4)
		runOne(t, g, h, root)
		var unlock func()
		g.save = func(s State) error {
			if unlock == nil && s.Manager.ID == "" && len(s.Manager.Queue) > 0 {
				var err error
				unlock, err = exclusive(filepath.Join(root, "codex_wakeup_tasks.json.lock"), true)
				return err
			}
			return nil
		}
		returnGroup(t, g, h, root, startMS+4000, "")
		if unlock == nil || len(g.s.Manager.Queue) != 2 || g.s.Manager.ID != "" {
			t.Fatal("did not defer the first short lock")
		}
		if releaseEarly {
			unlock()
		}
		at(g, startMS+9000)
		g.controller(context.Background(), h, root)
		if !releaseEarly {
			unlock()
		}
		if releaseEarly {
			if !slices.Equal(g.s.Manager.Targets, []string{"acct-002", "acct-003"}) {
				t.Fatal("retry did not resume the remaining accounts")
			}
			if err := g.stopPlan(context.Background()); err != nil {
				t.Fatal(err)
			}
		} else {
			if g.s.Manager.busy() || g.s.Manager.Attempts != 2 || g.idleDelay(false) != 0 {
				t.Fatal("busy lock caused an unbounded retry")
			}
			at(g, startMS+14000)
			g.controller(context.Background(), h, root)
		}
		requireFile(t, filepath.Join(root, rulesName), orig)
	}
}

func TestResumeHonorsPendingRecovery(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	c := g.s.Settings
	c.Mode = "auto"
	approve(t, g, h, root, c)
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), startMS+5000, map[string]string{"a": badAnswer, "b": goodAnswer})
	ctx := context.Background()
	at(g, startMS+310000)
	g.controller(ctx, h, root)
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), startMS+315000, map[string]string{"a": badAnswer})
	recovery := g.s.Members[0].ScheduledAt
	if !g.s.Members[0].Owned || recovery <= 0 {
		t.Fatal("expected automatic exclusion")
	}
	putFixture(t, filepath.Join(root, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"b\"]}"))
	if err := g.stopPlan(ctx); err != nil {
		t.Fatal(err)
	}
	at(g, startMS+375000)
	approve(t, g, h, root, c)
	if !slices.Equal(g.s.Manager.Targets, []string{"b"}) {
		t.Fatal("resume sent an early request for a member still in recovery cooldown")
	}
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), startMS+380000, map[string]string{"b": goodAnswer})
	at(g, recovery*1000-1)
	g.controller(ctx, h, root)
	requireFile(t, filepath.Join(root, rulesName), orig)
	at(g, recovery*1000)
	g.controller(ctx, h, root)
	if !slices.Equal(g.s.Manager.Targets, []string{"a"}) {
		t.Fatal("lost recovery time")
	}
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), recovery*1000+5000, map[string]string{"a": goodAnswer})
	if !slices.Equal(h.calls, []string{"remove:a", "add:a"}) {
		t.Fatal("expected exactly one restore")
	}
}

func TestInconclusiveConfirmationDoesNotLoop(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	approve(t, g, h, root, g.s.Settings)
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), startMS+5000, map[string]string{"a": badAnswer, "b": goodAnswer})
	at(g, startMS+310000)
	g.controller(context.Background(), h, root)
	fixtureOutcome(t, root, g, h, currentRule(t, g, root), startMS+315000, map[string]string{"a": "no structured answer"})
	m := g.s.Members[0]
	if m.ScheduledAt != m.RegularAt || len(h.calls) > 0 || m.LastResult != "格式告警" {
		t.Fatal("inconclusive recheck triggered repeated 5-minute probes")
	}
	at(g, startMS+630000)
	g.controller(context.Background(), h, root)
	requireFile(t, filepath.Join(root, rulesName), orig)
}
