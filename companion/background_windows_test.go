package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func fixtureRules(t *testing.T, dir string, config Settings, alter func(*rule)) rule {
	t.Helper()
	r := rule{ID: "fixture-1", Name: taskName, Enabled: true, AccountIDs: []string{"a", "b"}, Prompt: dedicatedPrompt(), Model: config.Model,
		ModelReasoningEffort: config.Effort, ExecutionMode: "auto", CreatedAt: startMS/1000 - 300, UpdatedAt: startMS/1000 - 120}
	r.Schedule.Kind = "interval"
	r.Schedule.IntervalHours = 1
	if alter != nil {
		alter(&r)
	}
	doc := map[string]any{"enabled": true, "tasks": []any{map[string]any{
		"id": r.ID, "name": r.Name, "enabled": r.Enabled, "accountIds": r.AccountIDs, "prompt": r.Prompt,
		"useApiServicePool": r.UseAPIServicePool, "executionMode": r.ExecutionMode, "createdAt": r.CreatedAt, "updatedAt": r.UpdatedAt,
		"model": r.Model, "modelReasoningEffort": r.ModelReasoningEffort,
		"schedule": map[string]any{"kind": r.Schedule.Kind, "intervalHours": r.Schedule.IntervalHours},
	}}}
	b, e := json.Marshal(doc)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, rulesName), b, 0600); e != nil {
		t.Fatal(e)
	}
	return r
}
func fakeRow(t *testing.T, r rule, id, reply string, finished int64) historyRow {
	t.Helper()
	key := fmt.Sprintf("result-%s-%d", id, finished)
	email := "alpha@example.test"
	if id == "b" {
		email = "bravo@example.test"
	}
	m := map[string]any{
		"id": key, "runId": fmt.Sprintf("batch-%s-%d", r.ID, finished/10000), "timestamp": finished, "triggerType": "scheduled",
		"taskId": r.ID, "taskName": r.Name, "accountId": id, "accountEmail": email, "success": true,
		"prompt": strings.ReplaceAll(r.Prompt, "\n", "\r\n"), "model": r.Model, "modelReasoningEffort": r.ModelReasoningEffort,
		"durationMs": 320, "httpStatus": 200, "reply": reply,
	}
	b, e := json.Marshal(m)
	if e != nil {
		t.Fatal(e)
	}
	return historyRow{key, finished, b}
}

// This writer exists in test builds only. It can create a *new* DB only in
// a Go test temporary directory. Production never opens a writable SQLite DB.
func tempHistory(t *testing.T, rows []historyRow) string {
	t.Helper()
	folder := t.TempDir()
	path := filepath.Join(folder, historyName)
	file, e := syscall.BytePtrFromString(path)
	if e != nil {
		t.Fatal(e)
	}
	var db uintptr
	rc, _, _ := sqlite.NewProc("sqlite3_open_v2").Call(uintptr(unsafe.Pointer(file)), uintptr(unsafe.Pointer(&db)), 6, 0)
	if db != 0 {
		defer sqlite.NewProc("sqlite3_close").Call(db)
	}
	if rc != 0 {
		t.Fatal("open", rc)
	}
	exec := func(s string) {
		sql, e := syscall.BytePtrFromString(s)
		if e != nil {
			t.Fatal(e)
		}
		code, _, _ := sqlite.NewProc("sqlite3_exec").Call(db, uintptr(unsafe.Pointer(sql)), 0, 0, 0)
		if code != 0 {
			t.Fatal("fixture SQLite", code)
		}
	}
	exec("CREATE TABLE history(sequence INTEGER PRIMARY KEY,scope TEXT,id TEXT,timestamp INTEGER,payload TEXT)")
	exec("INSERT INTO history(scope,id,timestamp,payload) VALUES('codex','foreign',9999999999999,'{}')")
	quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
	for _, v := range rows {
		exec("INSERT INTO history(scope,id,timestamp,payload) VALUES('codex'," + quote(v.ID) + "," + strconv.FormatInt(v.Timestamp, 10) + "," + quote(string(v.Payload)) + ")")
	}
	return folder
}
func TestRealSQLiteTrayRouting(t *testing.T) {
	h := makeMock()
	s := initial()
	s.Settings.Mode = "auto"
	g := sandbox(t, s, h)
	r := fixtureRules(t, t.TempDir(), s.Settings, nil)
	first, second, third := startMS+5000, startMS+3605000, startMS+7205000
	root := tempHistory(t, []historyRow{
		fakeRow(t, r, "b", goodAnswer, first-500),
		fakeRow(t, r, "a", badAnswer, first),
		fakeRow(t, r, "a", badAnswer, second),
		fakeRow(t, r, "b", goodAnswer, second+500),
		fakeRow(t, r, "a", goodAnswer, third),
	})
	fixtureRules(t, root, s.Settings, nil)
	ctx := context.Background()
	id := g.s.Members[0].ID
	original, _ := os.ReadFile(filepath.Join(root, historyName))
	run := func(atMS int64) {
		at(g, atMS)
		g.pollAt(ctx, h, root, readHistory)
		if !g.background.Ready {
			t.Fatal(g.background.Message)
		}
	}
	run(first + 1000)
	if len(h.calls) != 0 || g.s.member(id).Status != "suspected" || g.background.Recent != 2 {
		t.Fatalf("first %+v (%d events)", g.background, len(g.s.History))
	}
	run(first + 1100)
	if len(g.s.History) != 2 || g.background.Recent != 0 {
		t.Fatal("duplicate")
	}
	run(second + 1000)
	if strings.Join(h.calls, ",") != "remove:a" || !g.s.member(id).Owned {
		t.Fatalf("second %+v, %+v", h.calls, g.s.History)
	}
	// Startup skips completed records but retains ownership from the previous run.
	g = newGuard(g.s, defaultPort, func(State) error { return nil })
	g.startedMS = second + 2000
	at(g, second+2000)
	g.syncRoster(ctx, h)
	run(third + 1000)
	if strings.Join(h.calls, ",") != "remove:a,add:a" || g.s.member(id).Status != "observing" || g.s.member(id).Owned {
		t.Fatalf("third %+v, %+v", h.calls, g.s.History)
	}
	unchanged, _ := os.ReadFile(filepath.Join(root, historyName))
	if string(original) != string(unchanged) {
		t.Fatal("modified Cockpit database")
	}
	t.Log("SQLite fixture -> suspected -> remove:a -> restart -> add:a -> observing; database unchanged")
}
func TestRuleChecks(t *testing.T) {
	h := makeMock()
	g := sandbox(t, initial(), h)
	g.s.Settings.Mode = "manual"
	root := t.TempDir()
	for _, bad := range []func(*rule){
		func(r *rule) { r.ID = "" }, func(r *rule) { r.Enabled = false }, func(r *rule) { r.UseAPIServicePool = true },
		func(r *rule) { r.Schedule.IntervalHours = 0 }, func(r *rule) { r.ExecutionMode = "confirm" },
		func(r *rule) { r.Prompt = "other" }, func(r *rule) { r.Model = "else" }, func(r *rule) { r.AccountIDs = []string{"a", "a"} },
		func(r *rule) { r.AccountIDs = []string{"not-a-member"} },
	} {
		fixtureRules(t, root, g.s.Settings, bad)
		if _, b := matchRule(root, g.s.Settings, g.s.Members); b.Ready {
			t.Fatal("accepted wrong task")
		}
	}
	fixtureRules(t, root, g.s.Settings, nil)
	g.pollAt(context.Background(), h, root, func(context.Context, string, int64) ([]historyRow, error) {
		t.Fatal("manual mode read content")
		return nil, nil
	})
	if !g.background.Ready || g.background.Matched != 2 {
		t.Fatal(g.background)
	}
}
func TestFilterForeignOrIncomplete(t *testing.T) {
	h := makeMock()
	g := sandbox(t, initial(), h)
	r := fixtureRules(t, t.TempDir(), g.s.Settings, nil)
	v := fakeRow(t, r, "a", badAnswer, startMS+5200)
	modify := func(field string, value any) historyRow {
		x := v
		var data map[string]any
		if json.Unmarshal(x.Payload, &data) != nil {
			t.Fatal("decode")
		}
		data[field] = value
		x.Payload, _ = json.Marshal(data)
		return x
	}
	for _, item := range []historyRow{
		modify("taskId", "old"), modify("triggerType", "test"), modify("prompt", "fake"), modify("accountEmail", "wrong@example.test"),
		modify("id", "other"), modify("runId", ""), modify("modelReasoningEffort", "other"), modify("model", "other"),
		modify("accountId", "b"), modify("durationMs", -2), modify("durationMs", 7300), modify("timestamp", startMS+7000),
	} {
		if len(typedBatches([]historyRow{item}, r, g.s.Members, startMS, startMS+5500)) != 0 {
			t.Fatal("foreign result accepted")
		}
	}
	for _, item := range []historyRow{modify("success", false), modify("httpStatus", 429), modify("error", "upstream"), modify("reply", "")} {
		batches := typedBatches([]historyRow{item}, r, g.s.Members, startMS, startMS+5500)
		if len(batches) > 0 && batches[0].probes[0].Result.Kind == "答错" {
			t.Fatal("invalid result counted")
		}
	}
	dupe := typedBatches([]historyRow{v, v}, r, g.s.Members, startMS, startMS+5500)
	if len(dupe) != 1 || !dupe[0].duplicate {
		t.Fatal("duplicate run not detected")
	}
}
func TestAccountPoliciesProtected(t *testing.T) {
	h := makeMock()
	g := sandbox(t, initial(), h)
	m := g.s.Members[0]
	ms := g.s.Members
	for _, tc := range []struct {
		extra  string
		accept bool
	}{
		{`"apiKeys":[{"inheritAccountPool":true}]`, true},
		{`"apiKeys":[{"accountIds":["a"]}]`, false},
		{`"customRoutingRules":[{"accountId":"a"}]`, false},
		{`"accountPools":[{"accountIds":["a","b"]}]`, false},
		{`"accountQuotaFloors":{"a":{"hourlyPercent":5}}`, false},
		{`"accountConcurrencyLimits":{"a":2}`, false},
		{`"pausedAccountIds":["b"]`, false},
		{`"capabilityFallback":{"accountIds":["a"]}`, false},
		{`"accountModelRules":[{"accountId":"a"}]`, false},
	} {
		var r poolRules
		if e := json.Unmarshal([]byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"],"+tc.extra+"}"), &r); e != nil {
			t.Fatal(e)
		}
		if (r.assess("remove", m, ms) == nil) != tc.accept {
			t.Fatal(tc.extra)
		}
	}
}
func TestControlDesktop(t *testing.T) {
	h := makeMock()
	g := sandbox(t, initial(), h)
	w := httptest.NewRecorder()
	g.s.Manager.Root = "private-directory"
	g.s.Manager.ID = "private-task-id"
	g.s.Manager.PeerID = "private-peer-id"
	g.s.Manager.PeerProof = "private-peer-proof"
	r := httptest.NewRequest("POST", "http://127.0.0.1:17658/control", strings.NewReader("{\"Action\":\"view\"}"))
	r.Header.Set("X-Guard-Session", "test")
	g.handler("test").ServeHTTP(w, r)
	body, _ := io.ReadAll(w.Result().Body)
	var obj struct {
		Automation *AutomationView
		Settings   Settings
	}
	if json.Unmarshal(body, &obj) != nil || obj.Automation == nil || obj.Automation.Enabled || obj.Settings.Mode != "monitor" || strings.Contains(string(body), "private-") {
		t.Fatal("unexpected desktop view")
	}
}
func TestReadOnlyIntegration(t *testing.T) {
	if os.Getenv("CANDYGUARD_READ_ROSTER") != "1" {
		t.Skip("opt-in production metadata only")
	}
	g := newGuard(initial(), defaultPort, func(State) error { return nil })
	if g.syncRoster(context.Background(), cockpit{}) == nil {
		t.Fatal("member sync")
	}
	root := userDataRoot()
	if root == "" {
		t.Fatal("no data root")
	}
	eligible := 0
	for _, m := range g.s.Members {
		if m.canCheck() {
			eligible++
		}
	}
	_, bg := matchRule(root, g.s.Settings, g.s.Members)
	t.Logf("members=%d eligible=%d dedicatedTaskPresent=%t", len(g.s.Members), eligible, bg.Source != "")
	before, err := readRules(root)
	if err != nil {
		t.Fatal(err)
	}
	v, _, err := profilePreview(g.snapshot(), initial().Settings, root)
	if errors.Is(err, errConflict) && bg.Source == taskName {
		t.Log("existing task detected; did not adopt, reschedule or alter it")
	} else if err != nil {
		t.Fatal(err)
	} else if v.Count != eligible || v.Daily != eligible*4 || v.Settings.Mode != "monitor" || v.Token != "" {
		t.Fatal("read-only preview mismatch")
	} else {
		t.Logf("read-only preview: %d accounts; %d routine/day; mode=%s; pre-existing tasks=%d", v.Count, v.Daily, v.Settings.Mode, len(before.tasks))
	}
	if !before.newFile {
		requireFile(t, filepath.Join(root, rulesName), before.raw)
	}
	var projection poolRules
	if e := readDocument(filepath.Join(root, "codex_local_access.json"), 16<<20, &projection); e != nil {
		t.Fatal("policy schema check failed")
	}
	scoped, verified := 0, 0
	reasons := map[string]int{}
	for _, m := range g.s.Members {
		if e := projection.assess("remove", m, g.s.Members); e != nil {
			scoped++
			reasons[e.Error()]++
		}
		var q quotaInfo
		if m.Eligible && m.Account != "" && !strings.HasPrefix(m.Account, "-") && cliJSON(context.Background(), &q, "account", "quota", "codex", m.Account) && q.canServe(m.Account, time.Now().Unix(), projection.AccountQuotaFloors[m.Account]) {
			verified++
		}
	}
	t.Logf("policy protected=%d; cached quota clears headroom=%d; read-only checks only", scoped, verified)
	t.Logf("policy groups (no IDs): %v", reasons)
	if _, e := os.Stat(filepath.Join(root, historyName)); e == nil {
		rows, e := readHistory(context.Background(), filepath.Join(root, historyName), time.Now().Add(24*time.Hour).UnixMilli())
		if e != nil || len(rows) != 0 {
			t.Fatal("schema check failed", e)
		}
		t.Log("read-only SQLite schema OK, no reply fetched")
	}
}
