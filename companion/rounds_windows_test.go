package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func runOne(t *testing.T, g *Guard, h appHost, root string) {
	t.Helper()
	ctx := context.Background()
	c := g.s.Settings
	if !g.s.Manager.Enabled {
		c.Mode = "monitor"
	}
	cmd := Command{Action: "preview", Settings: c, Once: true}
	v, err := g.changePlan(ctx, h, root, cmd)
	if err != nil {
		t.Fatal("once preview", err)
	}
	preview := v.(previewView)
	if !preview.Once || preview.Count != len(activeMembers(g.s.Members)) || preview.Token == "" {
		t.Fatal("once preview")
	}
	cmd.Action = "start"
	cmd.Token = preview.Token
	if _, err = g.changePlan(ctx, h, root, cmd); err != nil {
		t.Fatal("once start", err)
	}
	if !g.automation.InFlight || !g.automation.OneShot || g.automation.Total != preview.Count || g.automation.Stage != "queued" {
		t.Fatal("unconfirmed start")
	}
}

// Each physical task has its own run ID and independent history transaction.
func returnGroup(t *testing.T, g *Guard, h *mockHost, root string, atMS int64, failed string) {
	t.Helper()
	jobs := currentWave(t, g, root)
	var rows []historyRow
	for i, r := range jobs {
		id := r.AccountIDs[0]
		row := fakeRow(t, r, id, goodAnswer, atMS-int64(len(jobs)-i)*600)
		var obj map[string]any
		if json.Unmarshal(row.Payload, &obj) != nil {
			t.Fatal("fixture row")
		}
		obj["runId"] = "mock-" + r.ID
		obj["accountEmail"] = sourceEmail(h.labels, id)
		if id == failed {
			delete(obj, "httpStatus")
			delete(obj, "reply")
			obj["success"] = false
			obj["error"] = "request failed (429): private fixture detail"
		}
		row.Payload, _ = json.Marshal(obj)
		rows = append(rows, row)
	}
	b, err := os.ReadFile(filepath.Join(tempHistory(t, rows), historyName))
	if err != nil {
		t.Fatal(err)
	}
	putFixture(t, filepath.Join(root, historyName), b)
	at(g, atMS)
	g.controller(context.Background(), h, root)
}

func prepareMembers(t *testing.T, g *Guard, h *mockHost, root string, n int) {
	t.Helper()
	var ids []string
	h.pool = nil
	h.labels = nil
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("acct-%03d", i)
		ids = append(ids, id)
		h.pool = append(h.pool, serviceMember{id, id, "codex", false})
		h.labels = append(h.labels, accountLabel{id, "", id + "@example.test"})
	}
	b, _ := json.Marshal(map[string]any{"enabled": true, "accountIds": ids})
	putFixture(t, filepath.Join(root, "codex_local_access.json"), b)
	if g.syncRoster(context.Background(), h) == nil {
		t.Fatal("mock roster failed")
	}
}

func TestTenMemberRoundVisibleBeforeLast(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	prepareMembers(t, g, h, root, 10)
	g.s.Manager.Day = day(startMS / 1000)
	g.s.Manager.Attempts = 300
	runOne(t, g, h, root)
	if g.s.Manager.Enabled || len(g.s.Manager.Targets) != 2 {
		t.Fatal("expected parallel first wave")
	}
	seen := map[string]bool{}
	for step := 1; step <= 10 && g.s.Manager.busy(); step++ {
		p := g.snapshot().Manager
		if p.ID == "" || p.PeerID == "" || len(p.Targets) != 2 {
			t.Fatal("unbounded group")
		}
		for _, id := range p.Targets {
			if seen[id] {
				t.Fatal("duplicate account")
			}
			seen[id] = true
		}
		if len(g.automation.Current) != len(p.Targets) || len(g.automation.Targets) != 10 {
			t.Fatal("bad queue")
		}
		view, _ := json.Marshal(g.stateView(g.clockTime().Unix()))
		if strings.Contains(string(view), p.ID) || strings.Contains(string(view), p.PeerID) || strings.Contains(string(view), "acct-00") || strings.Contains(string(view), "private fixture detail") {
			t.Fatal("raw IDs or error leaked")
		}
		returnGroup(t, g, h, root, startMS+int64(step)*85000, "acct-009")
		if g.automation.Completed != len(seen) || len(g.s.History) != len(seen) || len(g.automation.Received) != len(seen) {
			t.Fatal("partial progress not visible", step, g.automation)
		}
		if step == 1 && !g.automation.InFlight {
			t.Fatal("stopped early")
		}
	}
	pass, limited := 0, 0
	for _, e := range g.s.History {
		switch e.Result {
		case "通过":
			pass++
		case "HTTP 429":
			limited++
		default:
			t.Fatal(e.Result)
		}
		if e.Source != "立即检测" {
			t.Fatal("wrong source")
		}
	}
	if pass != 9 || limited != 1 || g.automation.Passed != 9 || g.automation.Other != 1 || !g.automation.LastOnce || len(seen) != 10 || len(h.calls) > 0 || g.automation.Enabled || g.automation.InFlight || g.automation.Stage != "complete" || g.s.Manager.Attempts != 310 {
		t.Fatal(pass, limited, g.automation)
	}
	g.controller(context.Background(), h, root)
	requireFile(t, filepath.Join(root, rulesName), orig)
	t.Log("10 members after 300 prior attempts: 2 -> 4 -> 6 -> 8 -> 10 visible, 9 passes + 1 HTTP 429, no member edits or automatic restart")
}

func TestUnlimitedRosterAndCancelPendingGroups(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	prepareMembers(t, g, h, root, 207)
	approve(t, g, h, root, g.s.Settings)
	if g.automation.Total != 207 || len(g.s.Manager.Queue) != 205 {
		t.Fatal("roster cap")
	}
	if _, e := g.changePlan(context.Background(), h, root, Command{Action: "stop"}); e != nil {
		t.Fatal(e)
	}
	g.controller(context.Background(), h, root)
	requireFile(t, filepath.Join(root, rulesName), orig)
	if g.automation.InFlight || g.automation.Enabled || g.s.Manager.busy() {
		t.Fatal("orphaned queue")
	}
}

func TestImmediatePreservesCadenceAndOptIn(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"monitor", "auto"} {
		g, h, root, orig := managedSetup(t)
		c := g.s.Settings
		c.Mode = mode
		approve(t, g, h, root, c)
		returnGroup(t, g, h, root, startMS+10000, "")
		planned := g.automation.NextAt
		if planned != (startMS/1000)+10+6*clockHour {
			t.Fatal("first schedule")
		}
		at(g, startMS+3600000)
		runOne(t, g, h, root)
		if _, err := g.changePlan(ctx, h, root, Command{Action: "preview", Once: true, Settings: c}); err == nil {
			t.Fatal("overlapping round allowed")
		}
		if _, err := g.changePlan(ctx, h, root, Command{Action: "cancel"}); err != nil {
			t.Fatal(err)
		}
		if !g.automation.Enabled || g.automation.NextAt != planned || g.automation.InFlight {
			t.Fatal("cancel affected periodic plan")
		}
		requireFile(t, filepath.Join(root, rulesName), orig)
		at(g, startMS+3700000)
		runOne(t, g, h, root)
		returnGroup(t, g, h, root, startMS+3710000, "")
		if !g.automation.Enabled || g.automation.NextAt != planned || g.s.Manager.OneShot {
			t.Fatal(mode, "once overwrote regular due time")
		}
		for _, m := range g.s.Members {
			if m.ScheduledAt != planned || m.RegularAt != planned {
				t.Fatal("cadence drift")
			}
		}
		at(g, planned*1000-1)
		g.controller(ctx, h, root)
		requireFile(t, filepath.Join(root, rulesName), orig)
		at(g, planned*1000)
		g.controller(ctx, h, root)
		if !slices.Equal(g.s.Manager.Targets, []string{"a", "b"}) || g.automation.OneShot {
			t.Fatal("periodic detection did not run on time")
		}
		if e := g.finishOnExit(); e != nil {
			t.Fatal(e)
		}
		requireFile(t, filepath.Join(root, rulesName), orig)
	}
	t.Log("automatic monitor + auto: cancel and complete extra checks; regular schedule fired at the original six-hour timestamp")
}

func TestRuntimeProgressAndNoHistoryFailure(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	runOne(t, g, h, root)
	jobs := currentWave(t, g, root)
	ctx := context.Background()
	for i, status := range []string{"running", "success", "error"} {
		f, exec := contractDB(t, runDBName)
		exec(`CREATE TABLE task_runs(task_id TEXT PRIMARY KEY, payload TEXT);`)
		for _, job := range jobs {
			exec(fmt.Sprintf(`INSERT INTO task_runs VALUES('%s','{"lastRunAt":1800000002,"lastStatus":"%s"}');`, job.ID, status))
		}
		b, e := os.ReadFile(filepath.Join(f, runDBName))
		if e != nil {
			t.Fatal(e)
		}
		putFixture(t, filepath.Join(root, runDBName), b)
		at(g, startMS+int64(i+1)*5000)
		g.controller(ctx, h, root)
		if g.automation.Stage != []string{"running", "collecting", "incomplete"}[i] {
			t.Fatal(status, g.automation.Stage)
		}
	}
	if len(g.s.History) != 2 || g.s.History[0].Result != "未判定" || len(h.calls) != 0 || g.automation.InFlight {
		t.Fatal("failure without history counted or hidden")
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
}

func TestOnceConfirmationCannotBecomeRecurring(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	ctx := context.Background()
	g.s.Settings.Mode = "auto"
	c := g.s.Settings
	c.Mode = "monitor"
	raw, e := g.changePlan(ctx, h, root, Command{Action: "preview", Once: true, Settings: c})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = g.changePlan(ctx, h, root, Command{Action: "start", Token: raw.(previewView).Token, Settings: c}); e == nil {
		t.Fatal("one click enabled recurring mode")
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
	runOne(t, g, h, root)
	at(g, startMS+int64(3*time.Minute/time.Millisecond))
	g.controller(ctx, h, root)
	if g.automation.Enabled || g.automation.InFlight || !g.automation.Incomplete || g.s.Settings.Mode != "auto" {
		t.Fatal("not retired on scheduler timeout")
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
}
