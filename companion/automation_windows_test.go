package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func rawRules(on bool, foreign string) []byte {
	b := "false"
	if on {
		b = "true"
	}
	return []byte("{\n  \"enabled\" : " + b + ",\n  \"tasks\": [  " + foreign + "  ],\n  \"modelPresets\":[{\"model\":\"gpt-5.6-luna\",\"allowedReasoningEfforts\":[\"medium\",\"high\"]}],\n  \"vendorState\" : {\"future\" : [true, 12345678901234567890]}\n}\n")
}

const foreignTask = "{\"name\": \"我的定时任务\",\"id\":\"other\",\"enabled\":true,\"unknown\":{ \"future\": {\"flag\":true}}}"

func putFixture(t *testing.T, p string, b []byte) {
	t.Helper()
	if e := os.WriteFile(p, b, 0600); e != nil {
		t.Fatal(e)
	}
}
func requireFile(t *testing.T, p string, want []byte) {
	t.Helper()
	b, e := os.ReadFile(p)
	if e != nil || !bytes.Equal(b, want) {
		t.Fatal("different task rules", e)
	}
}

func managedSetup(t *testing.T) (*Guard, *mockHost, string, []byte) {
	t.Helper()
	root := t.TempDir()
	orig := rawRules(true, foreignTask)
	putFixture(t, filepath.Join(root, rulesName), orig)
	putFixture(t, filepath.Join(root, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"]}"))
	h := makeMock()
	g := sandbox(t, initial(), h)
	return g, h, root, orig
}
func approve(t *testing.T, g *Guard, h appHost, root string, c Settings) previewView {
	t.Helper()
	ctx := context.Background()
	x, e := g.changePlan(ctx, h, root, Command{Action: "preview", Settings: c})
	if e != nil {
		t.Fatal(e)
	}
	v, ok := x.(previewView)
	if !ok || v.Count < 1 || v.Token == "" {
		t.Fatal("invalid preview")
	}
	_, e = g.changePlan(ctx, h, root, Command{Action: "start", Settings: v.Settings, Token: v.Token})
	if e != nil {
		t.Fatal("start:", e)
	}
	return v
}
func currentRule(t *testing.T, g *Guard, root string) rule {
	t.Helper()
	return currentWave(t, g, root)[0]
}
func currentWave(t *testing.T, g *Guard, root string) []rule {
	t.Helper()
	d, e := readRules(root)
	if e != nil {
		t.Fatal(e)
	}
	s := g.snapshot()
	p := s.Manager
	jobs, e := d.wave(p)
	if e != nil || !d.enabled || len(jobs) == 0 || len(jobs) > s.Settings.Concurrency || len(jobs) != len(p.Targets) {
		t.Fatal("ownership/enable/width", e)
	}
	for i, r := range jobs {
		if !r.Enabled || len(r.AccountIDs) != 1 || r.AccountIDs[0] != p.Targets[i] || r.UseAPIServicePool || r.ExecutionMode != "auto" || r.Prompt != dedicatedPrompt() || r.Schedule.Kind != "weekly" || r.Schedule.WeeklyTime != jobs[0].Schedule.WeeklyTime || !slices.Equal(r.Schedule.WeeklyDays, jobs[0].Schedule.WeeklyDays) {
			t.Fatal("bad single-member job or mismatched time slot")
		}
	}
	if jobs[0].ID != p.ID || jobs[0].Name != taskName || signature(jobs[0]) != p.Proof {
		t.Fatal("primary receipt")
	}
	if len(jobs) == 2 {
		if jobs[1].ID != p.PeerID || jobs[1].Name != peerName || signature(jobs[1]) != p.PeerProof || jobs[1].ID == jobs[0].ID || jobs[0].AccountIDs[0] == jobs[1].AccountIDs[0] {
			t.Fatal("peer receipt")
		}
	} else if p.PeerID != "" || p.PeerProof != "" {
		t.Fatal("stale peer receipt")
	}
	return jobs
}
func fixtureOutcome(t *testing.T, root string, g *Guard, h appHost, r rule, atMS int64, answer map[string]string) {
	t.Helper()
	rows := []historyRow{}
	jobs := currentWave(t, g, root)
	if jobs[0].ID != r.ID || len(jobs) != len(answer) {
		t.Fatal("unexpected dispatch")
	}
	for i, job := range jobs {
		id := job.AccountIDs[0]
		v, ok := answer[id]
		if !ok {
			t.Fatal("unexpected member")
		}
		row := fakeRow(t, job, id, v, atMS-600+int64(i)*50)
		rows = append(rows, row)
	}
	db, e := os.ReadFile(filepath.Join(tempHistory(t, rows), historyName))
	if e != nil {
		t.Fatal(e)
	}
	putFixture(t, filepath.Join(root, historyName), db)
	at(g, atMS)
	g.controller(context.Background(), h, root)
	if g.s.Manager.busy() || !g.s.Manager.Enabled || g.automation.Error || g.automation.Incomplete || g.automation.Completed != len(jobs) {
		t.Fatalf("not retired: %+v; decisions=%v", g.automation, g.s.History)
	}
}

func TestOneClickPreviewAndStop(t *testing.T) {
	g, h, root, original := managedSetup(t)
	ctx := context.Background()
	path := filepath.Join(root, rulesName)
	g.controller(ctx, h, root)
	requireFile(t, path, original)
	settings := g.s.Settings
	if settings.Mode != "monitor" || settings.Concurrency != 2 || g.automation.Enabled {
		t.Fatal("not opt in")
	}
	if _, e := g.changePlan(ctx, h, root, Command{Action: "start", Settings: settings}); e == nil {
		t.Fatal("silent start")
	}
	a, e := g.changePlan(ctx, h, root, Command{Action: "preview", Settings: settings})
	if e != nil {
		t.Fatal(e)
	}
	v := a.(previewView)
	if v.Count != 2 || v.Daily != 8 || v.Interval != 6 || strings.Contains(v.Members[0].Name, "alpha@") {
		t.Fatal(v.Count)
	}
	requireFile(t, path, original)
	other := v.Settings
	other.Mode = "auto"
	if _, e := g.changePlan(ctx, h, root, Command{Action: "start", Token: v.Token, Settings: other}); e == nil {
		t.Fatal("mode escalation")
	}
	requireFile(t, path, original)
	a, e = g.changePlan(ctx, h, root, Command{Action: "preview", Settings: settings})
	if e != nil {
		t.Fatal(e)
	}
	h.pool[0].Paused = true
	if _, e := g.changePlan(ctx, h, root, Command{Action: "start", Token: a.(previewView).Token, Settings: settings}); e == nil {
		t.Fatal("roster changed")
	}
	h.pool[0].Paused = false
	requireFile(t, path, original)
	v = approve(t, g, h, root, settings)
	jobs := currentWave(t, g, root)
	if len(jobs) != 2 || jobs[0].AccountIDs[0] != "a" || jobs[1].AccountIDs[0] != "b" || !g.automation.Enabled {
		t.Fatal("task")
	}
	if _, e = g.changePlan(ctx, h, root, Command{Action: "start", Settings: v.Settings, Token: v.Token}); e == nil {
		t.Fatal("replay")
	}
	if _, e = g.changePlan(ctx, h, root, Command{Action: "stop"}); e != nil {
		t.Fatal(e)
	}
	requireFile(t, path, original)
	if len(h.calls) > 0 || g.automation.Enabled {
		t.Fatal("user account changed")
	}
	t.Log("preview -> two verified independent jobs -> stop: original 3rd-party rule bytes unchanged")
}

func TestManagedCycleRetestAndRecovery(t *testing.T) {
	g, h, root, original := managedSetup(t)
	ctx := context.Background()
	c := g.s.Settings
	c.Mode = "auto"
	approve(t, g, h, root, c)
	r := currentRule(t, g, root)
	first := startMS + 3000
	fixtureOutcome(t, root, g, h, r, first, map[string]string{"a": badAnswer, "b": goodAnswer})
	requireFile(t, filepath.Join(root, rulesName), original)
	if len(h.calls) != 0 || g.s.Members[0].Status != "suspected" {
		t.Fatal("first miss")
	}
	at(g, first+290000)
	g.controller(ctx, h, root)
	requireFile(t, filepath.Join(root, rulesName), original)
	at(g, first+302000)
	g.controller(ctx, h, root)
	retry := currentRule(t, g, root)
	if len(retry.AccountIDs) != 1 || retry.AccountIDs[0] != "a" || retry.ID == r.ID {
		t.Fatal("non-targeted retest")
	}
	second := first + 310000
	fixtureOutcome(t, root, g, h, retry, second, map[string]string{"a": badAnswer})
	if strings.Join(h.calls, "|") != "remove:a" {
		t.Fatal("expected a removed", h.calls)
	}
	putFixture(t, filepath.Join(root, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"b\"]}"))
	at(g, second+1803000)
	g.controller(ctx, h, root)
	ret := currentRule(t, g, root)
	if len(ret.AccountIDs) != 1 || ret.AccountIDs[0] != "a" {
		t.Fatal("did not target isolated")
	}
	third := second + 1806000
	fixtureOutcome(t, root, g, h, ret, third, map[string]string{"a": goodAnswer})
	if strings.Join(h.calls, "|") != "remove:a|add:a" {
		t.Fatal("restore failed", h.calls)
	}
	putFixture(t, filepath.Join(root, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"]}"))
	at(g, third+3605000)
	g.controller(ctx, h, root)
	if g.s.Manager.ID == "" || !slices.Equal(g.s.Manager.Targets, []string{"a"}) {
		t.Fatal("missed observation round")
	}
	if e := g.finishOnExit(); e != nil {
		t.Fatal(e)
	}
	requireFile(t, filepath.Join(root, rulesName), original)
	t.Log("two-member initial round; 5min A only; remove A; 30min A only; restore A; observation scheduled")
}
func TestNoAdoptionOrClobber(t *testing.T) {
	g, h, root, _ := managedSetup(t)
	path := filepath.Join(root, rulesName)
	for _, doc := range [][]byte{rawRules(false, foreignTask), rawRules(true, strings.Replace(foreignTask, "我的定时任务", taskName, 1)), rawRules(true, strings.Replace(foreignTask, "我的定时任务", peerName, 1)), []byte("{"), []byte("{\"enabled\":true,\"tasks\":{},\"enabled\":false}")} {
		putFixture(t, path, doc)
		if _, _, err := profilePreview(g.s, g.s.Settings, root); err == nil {
			t.Fatal("unsafe profile preview")
		}
		requireFile(t, path, doc)
	}
	orig := rawRules(false, "")
	putFixture(t, path, orig)
	approve(t, g, h, root, g.s.Settings)
	if err := g.stopPlan(context.Background()); err != nil {
		t.Fatal(err)
	}
	requireFile(t, path, orig)
	serial := g.s.Settings
	serial.Concurrency = 1
	approve(t, g, h, root, serial)
	d, _ := readRules(root)
	external := bytes.Replace(d.raw, []byte("CandyGuard"), []byte("edited-by-owner"), 1)
	putFixture(t, path, external)
	if err := g.stopPlan(context.Background()); err == nil {
		t.Fatal("edited task removed")
	}
	requireFile(t, path, external)
}
func TestConcurrentChangesAndExit(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	path := filepath.Join(root, rulesName)
	approve(t, g, h, root, g.s.Settings)
	d, _ := readRules(root)
	add := func(b []byte) []byte {
		return bytes.Replace(b, []byte("我的定时任务"), []byte("用户已经改名"), 1)
	}
	putFixture(t, path, add(d.raw))
	if err := g.finishOnExit(); err != nil {
		t.Fatal(err)
	}
	requireFile(t, path, add(orig))
	if g.s.Manager.Enabled {
		t.Fatal("exit left schedule armed")
	}
}
func TestTaskLockAndStopOffline(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	ctx := context.Background()
	lock, err := exclusive(filepath.Join(root, "codex_wakeup_tasks.json.lock"), true)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 90*time.Millisecond)
	defer cancel()
	if err = editRules(short, root, func(d taskDoc) ([]byte, error) { t.Fatal("entered busy lock"); return nil, nil }); err == nil {
		t.Fatal("lock unavailable")
	}
	lock()
	requireFile(t, filepath.Join(root, rulesName), orig)
	approve(t, g, h, root, g.s.Settings)
	g.online = false
	if _, e := g.changePlan(ctx, h, root, Command{Action: "stop"}); e != nil {
		t.Fatal(e)
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
}
func TestClockEdge(t *testing.T) {
	for _, v := range []string{"2026-01-03T23:59:50+08:00", "2026-01-04T00:00:00+08:00", "2026-01-04T14:02:07+08:00"} {
		now, _ := time.Parse(time.RFC3339, v)
		r, due := dispatchRule(initial().Settings, []string{"a"}, now)
		check := time.Unix(due, 0).In(now.Location())
		if due < now.Unix() || due > now.Unix()+60 || check.Format("15:04") != r.Schedule.WeeklyTime || int(check.Weekday()) != r.Schedule.WeeklyDays[0] {
			t.Fatal("wrong scheduled slot")
		}
	}
}

func TestManagedReceiptAndTargetChange(t *testing.T) {
	ctx := context.Background()
	g, h, root, orig := managedSetup(t)
	approve(t, g, h, root, g.s.Settings)
	jobs := currentWave(t, g, root)
	if len(jobs) != 2 {
		t.Fatal("expected both jobs")
	}
	r := jobs[0]
	path := filepath.Join(root, rulesName)
	doc, _ := readRules(root)
	at(g, startMS+2000)
	// A second task can have the same name, prompt and settings. Match
	// the ID and signature on the poll itself, not just the scheduler pass.
	foreign := bytes.Replace(doc.raw, []byte(r.ID), []byte("substituted"), 1)
	putFixture(t, path, foreign)
	g.pollAt(ctx, h, root, func(context.Context, string, int64) ([]historyRow, error) {
		t.Fatal("read replies for a replacement task")
		return nil, nil
	})
	requireFile(t, path, foreign)
	putFixture(t, path, doc.raw)
	g.pollAt(ctx, h, root, func(context.Context, string, int64) ([]historyRow, error) {
		putFixture(t, path, foreign)
		return []historyRow{fakeRow(t, r, "a", badAnswer, startMS+1800), fakeRow(t, jobs[1], "b", goodAnswer, startMS+1800)}, nil
	})
	if len(g.s.History) != 0 || len(h.calls) != 0 {
		t.Fatal("accepted changed task")
	}
	putFixture(t, path, doc.raw)
	g.pollAt(ctx, h, root, func(context.Context, string, int64) ([]historyRow, error) {
		return []historyRow{fakeRow(t, r, "a", badAnswer, startMS+1800)}, nil
	})
	if len(g.s.History) != 0 {
		t.Fatal("accepted partial run")
	}
	h.pool = h.pool[:1]
	g.controller(ctx, h, root)
	requireFile(t, path, orig)
	if g.s.Manager.ID != "" || len(h.calls) != 0 || len(g.s.History) != 0 || !g.s.Manager.Incomplete {
		t.Fatal("member disappearance ignored")
	}
}

func TestInterruptedPlanAndLockedStop(t *testing.T) {
	ctx := context.Background()
	g, h, root, orig := managedSetup(t)
	approve(t, g, h, root, g.s.Settings)
	restarted := newGuard(g.snapshot(), defaultPort, func(State) error { return nil })
	restarted.startedMS = startMS + 1000
	at(restarted, startMS+1000)
	if !restarted.automation.Enabled || !restarted.automation.InFlight {
		t.Fatal("missing persisted ownership")
	}
	restarted.controller(ctx, h, root)
	requireFile(t, filepath.Join(root, rulesName), orig)
	if restarted.automation.Enabled || restarted.s.Manager.ID != "" || restarted.s.Manager.Attempts != 2 {
		t.Fatal("replayed prior job or lost budget")
	}
	approve(t, restarted, h, root, restarted.s.Settings)
	release, err := exclusive(filepath.Join(root, "codex_wakeup_tasks.json.lock"), true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = restarted.changePlan(ctx, h, root, Command{Action: "stop"})
	release()
	if err == nil || !restarted.s.Manager.Stopping {
		t.Fatal("deferred cleanup not recorded")
	}
	restarted.controller(ctx, h, root)
	requireFile(t, filepath.Join(root, rulesName), orig)
	if restarted.automation.Enabled || len(h.calls) > 0 || restarted.s.Manager.Attempts != 4 {
		t.Fatal("failed stop or lost budget")
	}
}

func TestNoTaskYetNeedsNoManualCreation(t *testing.T) {
	g, h, _, _ := managedSetup(t)
	root := t.TempDir()
	rules := filepath.Join(root, rulesName)
	if _, err := readRules(root); err == nil {
		t.Fatal("uninitialized scheduler accepted")
	}
	putFixture(t, filepath.Join(root, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"]}"))
	putFixture(t, filepath.Join(root, "codex_wakeup_state.sqlite"), []byte("SQLite format 3\x00"))
	_, _, err := profilePreview(g.s, g.s.Settings, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(rules); !os.IsNotExist(err) {
		t.Fatal("preview wrote a rule")
	}
	approve(t, g, h, root, g.s.Settings)
	currentRule(t, g, root)
	if err = g.stopPlan(context.Background()); err != nil {
		t.Fatal(err)
	}
	d, err := readRules(root)
	if err != nil || d.enabled || len(d.tasks) != 0 {
		t.Fatal("did not clear first task")
	}
}

func TestMonitorAndPlanUpdate(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	c := g.s.Settings
	ctx := context.Background()
	approve(t, g, h, root, c)
	r := currentRule(t, g, root)
	fixtureOutcome(t, root, g, h, r, startMS+5000, map[string]string{"a": badAnswer, "b": goodAnswer})
	at(g, startMS+307000)
	g.controller(ctx, h, root)
	retry := currentRule(t, g, root)
	if !slices.Equal(retry.AccountIDs, []string{"a"}) {
		t.Fatal("wrong recheck")
	}
	fixtureOutcome(t, root, g, h, retry, startMS+311000, map[string]string{"a": badAnswer})
	if len(h.calls) > 0 || g.s.Manager.Attempts != 3 || g.s.Members[0].Owned {
		t.Fatal("monitor affected roster")
	}
	at(g, startMS+650000)
	g.controller(ctx, h, root)
	requireFile(t, filepath.Join(root, rulesName), orig)
	c.Mode = "auto"
	c.Interval = 3
	approve(t, g, h, root, c)
	if g.s.Manager.ID != "" || g.s.Members[0].Status == "suspected" || g.s.Settings != c {
		t.Fatal("carried prior monitor evidence or unexpected dispatch")
	}
	h.pool = append(h.pool, serviceMember{"c", "c", "codex", false})
	putFixture(t, filepath.Join(root, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\",\"c\"]}"))
	g.controller(ctx, h, root)
	if r := currentRule(t, g, root); !slices.Equal(r.AccountIDs, []string{"c"}) {
		t.Fatal("new member not detected")
	}
	if e := g.stopPlan(ctx); e != nil {
		t.Fatal(e)
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
}

func fixtureDesktop(t *testing.T) (*Guard, string, []byte) {
	t.Helper()
	fake := t.TempDir()
	bin := filepath.Join(fake, "Cockpit Tools")
	dir := filepath.Join(fake, ".cockpit_tools")
	for _, p := range []string{dir, bin} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	code, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(bin, "cockpit-cli-bundled.exe")
	putFixture(t, cli, code)
	t.Setenv("USERPROFILE", fake)
	t.Setenv("LOCALAPPDATA", fake)
	t.Setenv("ProgramFiles", fake)
	t.Setenv("ProgramFiles(x86)", fake)
	t.Setenv("CANDY_TEST_FIXTURE_ONLY", "1")
	if findCLI() != cli || userDataRoot() != dir {
		t.Fatal("not isolated")
	}
	path := filepath.Join(dir, rulesName)
	orig := rawRules(true, foreignTask)
	putFixture(t, path, orig)
	putFixture(t, filepath.Join(dir, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"]}"))
	g := newGuard(initial(), defaultPort, func(State) error { return nil })
	g.startedMS = startMS
	at(g, startMS)
	return g, dir, orig
}

func TestDesktopActionsFixture(t *testing.T) {
	g, dir, orig := fixtureDesktop(t)
	path := filepath.Join(dir, rulesName)
	handler := g.handler("fixture-only")
	request := func(c Command, code int) []byte {
		raw, _ := json.Marshal(c)
		req := httptest.NewRequest("POST", "http://127.0.0.1:17658/control", bytes.NewReader(raw))
		req.Header.Set("X-Guard-Session", "fixture-only")
		req.Header.Set("Origin", "http://127.0.0.1:17658")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != code {
			t.Fatalf("action %s status %d, expected %d", c.Action, rec.Code, code)
		}
		return rec.Body.Bytes()
	}
	c := g.s.Settings
	request(Command{Action: "start", Settings: c}, 409)
	var v previewView
	if json.Unmarshal(request(Command{Action: "preview", Settings: c}, 200), &v) != nil || v.Count != 2 || v.Settings.Mode != "monitor" || v.Token == "" {
		t.Fatal("preview")
	}
	requireFile(t, path, orig)
	expired := Command{Action: "start", Settings: c, Token: v.Token}
	at(g, startMS+121000)
	request(expired, 409)
	requireFile(t, path, orig)
	if json.Unmarshal(request(Command{Action: "preview", Settings: c}, 200), &v) != nil {
		t.Fatal("new preview")
	}
	request(Command{Action: "start", Settings: c, Token: v.Token}, 200)
	currentRule(t, g, dir)
	request(Command{Action: "stop"}, 200)
	requireFile(t, path, orig)
	if g.automation.Enabled || g.s.Manager.ID != "" {
		t.Fatal("still running")
	}
	t.Log("desktop /control -> mock CLI -> preview + expiry + confirmation -> task -> stop; foreign rules unchanged")
}
