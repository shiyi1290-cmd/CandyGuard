package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Drive the same JSON commands as the desktop, with an isolated profile
// containing a copy of the test executable in place of cockpit-cli.
func TestPoolButtonsAgainstFixtureCLI(t *testing.T) {
	g, dir, original := fixtureDesktop(t)
	ctx := context.Background()
	path := filepath.Join(dir, "codex_local_access.json")
	if g.syncRoster(ctx, cockpit{}) == nil {
		t.Fatal("fixture roster")
	}
	h := g.handler("fixture")
	click := func(op string, m Member, success bool) {
		t.Helper()
		raw, _ := json.Marshal(Command{Action: op, ID: m.ID, Generation: m.Generation})
		r := httptest.NewRequest("POST", "http://127.0.0.1:17658/control", bytes.NewReader(raw))
		r.Header.Set("Origin", "http://127.0.0.1:17658")
		r.Header.Set("X-Guard-Session", "fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if (w.Code == 200) != success {
			t.Fatalf("%s: status %d", op, w.Code)
		}
	}
	a := g.s.Members[0]
	click("release", a, false)
	bad := a
	bad.Generation++
	click("remove", bad, false)
	for _, extra := range []string{
		`"imageGenerationAccountIds":["a"]`,
		`"apiKeys":[{"accountIds":["a"]}]`,
		`"accountPools":[{"accountIds":["a"]}]`,
		`"pausedAccountIds":["b"]`,
		`"qualityQuarantinedAccountIds":["b"]`,
	} {
		body := []byte(`{"enabled":true,"accountIds":["a","b"],` + extra + "}")
		putFixture(t, path, body)
		click("remove", a, false)
		requireFile(t, path, body)
	}
	putFixture(t, path, []byte(`{"enabled":true,"accountIds":["a","b"],"apiKeys":[{"inheritAccountPool":true}]}`))
	click("remove", a, true)
	held := *g.s.member(a.ID)
	if !held.Owned || !held.ManualHold || held.Pending != "" || held.Status != "isolated" || held.Generation == a.Generation || len(activeMembers(g.s.Members)) != 1 {
		t.Fatal("manual hold not enforced")
	}
	if g.syncRoster(ctx, cockpit{}) == nil || len(g.s.Members) != 2 || !g.s.member(a.ID).ManualHold {
		t.Fatal("lost manual ownership")
	}
	var x poolRules
	if readDocument(path, 4096, &x) != nil || !slices.Equal(x.AccountIDs, []string{"b"}) {
		t.Fatal("unexpected removal")
	}
	click("release", a, false)
	click("release", held, true)
	if readDocument(path, 4096, &x) != nil || !slices.Equal(x.AccountIDs, []string{"b", "a"}) || len(x.APIKeys) != 1 {
		t.Fatal("unexpected restoration")
	}
	if m := g.s.member(a.ID); m.Owned || m.ManualHold || m.Pending != "" || m.Status != "untested" || m.Generation == held.Generation {
		t.Fatal("manual hold still active")
	}
	if len(g.s.History) != 2 || g.s.Used != 0 || g.s.History[0].Source != "手动加回" || g.s.History[1].Source != "手动移出" {
		t.Fatal("manual operations counted as probes or not recorded")
	}
	requireFile(t, filepath.Join(dir, rulesName), original)
	t.Log("desktop /control + fixture CLI: stale, protected and last-active requests refused; monitor mode: [a b] -> [b], A held -> [b a], 0 probes")
}

func TestManualHoldAndPending(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"pending", "active", "changed", "lost", "external", "normal"} {
		h := makeMock()
		s := initial()
		s.Settings.Mode = "auto"
		g := sandbox(t, s, h)
		a := g.s.Members[0]
		cmd := Command{ID: a.ID, Generation: a.Generation, Action: "remove"}
		switch scenario {
		case "pending":
			g.s.Members[1].Pending = "add"
		case "active":
			g.s.Manager.ID = "active"
		case "changed":
			h.duringPreflight = func() { h.pool = h.pool[:1] }
		case "lost":
			h.ackLost = true
		}
		err := g.manualPool(ctx, h, cmd)
		switch scenario {
		case "pending", "active", "changed":
			if err == nil || len(h.calls) != 0 {
				t.Fatal(scenario)
			}
		case "lost":
			if !errors.Is(err, errPoolUnverified) || g.s.member(a.ID).Pending != "remove" || g.s.member(a.ID).Owned {
				t.Fatal("lost ack adopted")
			}
			if g.manualPool(ctx, h, cmd) == nil || len(h.calls) != 1 {
				t.Fatal("lost ack replayed")
			}
		case "external":
			if err != nil {
				t.Fatal(err)
			}
			h.pool = append(h.pool, serviceMember{"a", "a", "codex", false})
			g.syncRoster(ctx, h)
			if m := g.s.member(a.ID); m.Owned || m.ManualHold {
				t.Fatal("external readdition ignored")
			}
		case "normal":
			if err != nil {
				t.Fatal(err)
			}
			g = sandbox(t, g.snapshot(), h)
			emitProbe(t, g, h, sample(g, "a", startMS+7200000, goodAnswer), false)
			if len(h.calls) != 1 || !g.s.member(a.ID).ManualHold {
				t.Fatal("auto undid manual hold")
			}
			cmd.Action, cmd.Generation = "release", g.s.member(a.ID).Generation
			if err := g.manualPool(ctx, h, cmd); err != nil || strings.Join(h.calls, ",") != "remove:a,add:a" {
				t.Fatal("explicit release", err)
			}
		}
	}
}

func TestOneShotDoesNotConsumeConfirmation(t *testing.T) {
	g, h, id, confirm := beforeRemove(t)
	g.s.Manager.Enabled, g.s.Manager.OneShot = true, true
	before := *g.s.member(id)
	early := sample(g, "a", confirm.StartedMS-1099, goodAnswer)
	emitProbe(t, g, h, early, true)
	current := *g.s.member(id)
	if current.LastResult != "通过" || current.LastFinishMS != early.FinishedMS || current.LastJudgedMS != before.LastFinishMS || current.Next != before.Next || current.GoodAt != before.GoodAt || current.BadAt != before.BadAt || current.Status != before.Status || g.s.History[0].Source != "立即检测" || len(h.calls) != 0 {
		t.Fatal("early one-shot altered status")
	}
	emitProbe(t, g, h, confirm, true)
	if !g.s.member(id).Owned || strings.Join(h.calls, ",") != "remove:a" {
		t.Fatal("valid confirmation at original boundary was ignored")
	}
	early = sample(g, "a", confirm.FinishedMS+1000000, goodAnswer)
	emitProbe(t, g, h, early, true)
	if !g.s.member(id).Owned || len(h.calls) != 1 {
		t.Fatal("premature restore")
	}
	emitProbe(t, g, h, sample(g, "a", confirm.FinishedMS+1801000, goodAnswer), true)
	if g.s.member(id).Owned || strings.Join(h.calls, ",") != "remove:a,add:a" {
		t.Fatal("expected auto release")
	}
	t.Log("immediate during cooldown: logged only; at the original boundary: remove -> restore")
}

func TestOneShotMonitorOrDisabledOnlyRecords(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		enabled bool
	}{{"monitor", true}, {"monitor", false}, {"auto", false}} {
		g, h, id, confirm := beforeRemove(t)
		g.s.Settings.Mode = tc.mode
		g.s.Manager.Enabled, g.s.Manager.OneShot = tc.enabled, true
		before := *g.s.member(id)
		used := g.s.Used
		emitProbe(t, g, h, confirm, true)
		cur := *g.s.member(id)
		if len(h.calls) != 0 || cur.LastFinishMS != confirm.FinishedMS || cur.Status != before.Status || cur.GoodAt != before.GoodAt || cur.BadAt != before.BadAt || cur.Next != before.Next || g.s.Used != used+1 || g.s.History[0].Source != "立即检测" || cur.LastResult != "答错" {
			t.Fatal("standalone or monitor affected isolation", tc)
		}
	}
}

func TestSkippedRestoreNotClaimed(t *testing.T) {
	g, dir, _ := fixtureDesktop(t)
	ctx := context.Background()
	if g.syncRoster(ctx, cockpit{}) == nil {
		t.Fatal("sync")
	}
	a := g.s.Members[0]
	if err := g.manualPool(ctx, cockpit{}, Command{Action: "remove", ID: a.ID, Generation: a.Generation}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CANDY_FIXTURE_SKIPPED", "1")
	cmd := Command{Action: "release", ID: a.ID, Generation: g.s.member(a.ID).Generation}
	if err := g.manualPool(ctx, cockpit{}, cmd); !errors.Is(err, errPoolUnverified) {
		t.Fatal("skipped add reported as success", err)
	}
	t.Setenv("CANDY_FIXTURE_SKIPPED", "")
	if err := g.manualPool(ctx, cockpit{}, cmd); err == nil || g.s.member(a.ID).Pending != "add" {
		t.Fatal("pending edit replay")
	}
	var x poolRules
	if readDocument(filepath.Join(dir, "codex_local_access.json"), 4096, &x) != nil || !slices.Equal(x.AccountIDs, []string{"b"}) {
		t.Fatal("restored unverified member")
	}
}

func TestPoolRequiresLiveQuotaForAutomation(t *testing.T) {
	g, dir, _ := fixtureDesktop(t)
	ctx := context.Background()
	h := cockpit{root: dir, cfg: g.s.Settings}
	if g.syncRoster(ctx, h) == nil {
		t.Fatal("mock roster")
	}
	r := fixtureRules(t, dir, h.cfg, nil)
	h.proof = ruleProof(r)
	s := g.snapshot()
	s.Members[1].Status = "normal"
	s.Members[1].GoodAt = time.Now().Unix() - 60
	a := s.Members[0]
	if e := planChange(ctx, h, "remove", a, s.Members); e != nil {
		t.Fatal("expected a live backup", e)
	}
	t.Setenv("CANDY_FIXTURE_EMPTY_QUOTA", "1")
	if e := planChange(ctx, h, "remove", a, s.Members); e == nil || !strings.Contains(e.Error(), "额度") {
		t.Fatal("exhausted backup was accepted", e)
	}
	requireFile(t, filepath.Join(dir, "codex_local_access.json"), []byte(`{"enabled":true,"accountIds":["a","b"]}`))
}

func TestPoolManagedAutoAgainstFixtureCLI(t *testing.T) {
	g, dir, orig := fixtureDesktop(t)
	ctx := context.Background()
	h := cockpit{}
	start := time.Now().Truncate(time.Hour).Add(-2 * time.Hour).UnixMilli()
	g.startedMS = start
	at(g, start)
	c := g.s.Settings
	c.Mode = "auto"
	approve(t, g, h, dir, c)
	check := func(expected ...string) {
		t.Helper()
		var x poolRules
		if readDocument(filepath.Join(dir, "codex_local_access.json"), 4096, &x) != nil || !slices.Equal(x.AccountIDs, expected) {
			t.Fatalf("fixture members %v instead of %v; events=%+v", x.AccountIDs, expected, g.s.History)
		}
	}
	finish := func(answers map[string]string) {
		t.Helper()
		matched := map[string]bool{}
		for i := 0; i < 6 && g.s.Manager.busy(); i++ {
			next := g.clockTime().UnixMilli() + 7500
			if g.s.Manager.ID != "" {
				var rows []historyRow
				for _, r := range currentWave(t, g, dir) {
					id := r.AccountIDs[0]
					answer, ok := answers[id]
					if !ok || matched[id] {
						t.Fatal("unexpected repeated recipient")
					}
					matched[id] = true
					rows = append(rows, fakeRow(t, r, id, answer, next-500))
				}
				db, e := os.ReadFile(filepath.Join(tempHistory(t, rows), historyName))
				if e != nil {
					t.Fatal(e)
				}
				putFixture(t, filepath.Join(dir, historyName), db)
			}
			at(g, next)
			g.controller(ctx, h, dir)
		}
		if g.s.Manager.busy() || g.automation.Error || len(matched) != len(answers) {
			t.Fatalf("incomplete fixture: %+v", g.automation)
		}
		requireFile(t, filepath.Join(dir, rulesName), orig)
	}
	finish(map[string]string{"a": badAnswer, "b": goodAnswer})
	check("a", "b")
	at(g, g.clockTime().UnixMilli()+310000)
	g.controller(ctx, h, dir)
	finish(map[string]string{"a": badAnswer})
	check("b")
	at(g, g.clockTime().UnixMilli()+1810000)
	g.controller(ctx, h, dir)
	finish(map[string]string{"a": goodAnswer})
	check("b", "a")
	if !slices.ContainsFunc(g.s.Members, func(m Member) bool { return m.Account == "a" && !m.Owned && !m.ManualHold && m.Status == "observing" }) {
		t.Fatal("no observation state")
	}
	if err := g.stopPlan(ctx); err != nil {
		t.Fatal(err)
	}
	requireFile(t, filepath.Join(dir, rulesName), orig)
	t.Log("temporary rules + mock CLI + SQLite: first miss, 5-minute retry -> [b], 30-minute recovery -> [b a]; original rules restored")
}
