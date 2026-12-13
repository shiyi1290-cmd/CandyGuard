package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func diagnosticRow(t *testing.T, job rule, account string, finish int64, status int, msg string) historyRow {
	t.Helper()
	row := fakeRow(t, job, account, "", finish)
	var h wakeRow
	if err := json.Unmarshal(row.Payload, &h); err != nil {
		t.Fatal(err)
	}
	h.Success, h.HTTPStatus, h.Error = false, status, &msg
	row.Payload, _ = json.Marshal(h)
	return row
}

func TestDiagnosticControlsAndPersistence(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	runOne(t, g, h, root)
	jobs := currentWave(t, g, root)
	failA := diagnosticRow(t, jobs[0], "a", startMS+2400, 503, `{"error":{"message":"Service unavailable","code":"upstream_timeout"},"cookie":"secret-value"}`)
	failB := diagnosticRow(t, jobs[1], "b", startMS+2190, 0, "request failed (429): Too many requests for bravo@example.test Bearer private-value")
	waveHistory(t, root, failB, failA)
	at(g, startMS+3100)
	g.controller(context.Background(), h, root)
	s := g.snapshot()
	if s.Manager.busy() || s.CooldownUntil == 0 || s.Manager.Wrong != 0 || len(s.History) != 2 || len(h.calls) > 0 {
		t.Fatal("diagnostics affected grading, cooldown or service membership")
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
	a, b := s.History[0], s.History[1]
	if a.DetailID == b.DetailID || a.Result != "HTTP 5xx" || b.Result != "HTTP 429" || a.Source != "立即检测" {
		t.Fatal("wrong receipt")
	}
	serialized, _ := json.Marshal(s)
	for _, private := range []string{"private-value", "secret-value", "bravo@example.test"} {
		if bytes.Contains(serialized, []byte(private)) {
			t.Fatal("unredacted private data persisted")
		}
	}
	path := filepath.Join(t.TempDir(), "state.bin")
	if e := writeState(path, s); e != nil {
		t.Fatal(e)
	}
	reopened, e := openState(path, defaultPort)
	if e != nil {
		t.Fatal(e)
	}
	g = newGuard(reopened, defaultPort, func(State) error { t.Fatal("diagnosis wrote state"); return nil })
	client := g.handler("local-test")
	query := func(token, action, id string, status int) []byte {
		raw, _ := json.Marshal(Command{Action: action, ID: id})
		r := httptest.NewRequest("POST", "http://127.0.0.1:17658/control", bytes.NewReader(raw))
		r.Header.Set("X-Guard-Session", token)
		w := httptest.NewRecorder()
		client.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("unexpected reply", w.Code)
		}
		return w.Body.Bytes()
	}
	list := string(query("local-test", "view", "", 200))
	if !strings.Contains(list, a.DetailID) || strings.Contains(list, "Service unavailable") || strings.Contains(list, "Too many requests") || strings.Contains(list, "Report") {
		t.Fatal("details exposed in poll")
	}
	query("invalid", "diagnose", a.DetailID, 403)
	query("local-test", "diagnose", a.ID, 404)
	query("local-test", "diagnose", strings.Repeat("a", 32), 404)
	for _, want := range []struct {
		id     string
		status int
		part   string
	}{{a.DetailID, 503, "Service unavailable"}, {b.DetailID, 429, "Too many requests"}} {
		raw := query("local-test", "diagnose", want.id, 200)
		var d diagnostic
		if json.Unmarshal(raw, &d) != nil || d.Status != want.status || d.Origin != "Cockpit" || !strings.Contains(d.Message, want.part) ||
			bytes.Contains(raw, []byte("private-value")) || bytes.Contains(raw, []byte("secret-value")) {
			t.Fatal("wrong details")
		}
	}
	if !reflect.DeepEqual(reopened, g.snapshot()) {
		t.Fatal("clicked diagnosis changed state")
	}
	t.Log("two independent 503/429 failures; sanitized, encrypted and reopened; isolated by event; no details in polling or unauthorized access")
}

func TestDiagnosticAutoAndLegacyLookup(t *testing.T) {
	g, h, root, _ := managedSetup(t)
	approve(t, g, h, root, g.s.Settings)
	jobs := currentWave(t, g, root)
	row := diagnosticRow(t, jobs[0], "a", startMS+2100, 0, "HTTP 403: Access denied")
	waveHistory(t, root, row, fakeRow(t, jobs[1], "b", goodAnswer, startMS+2300))
	at(g, startMS+3000)
	g.controller(context.Background(), h, root)
	s := g.snapshot()
	a := s.History[1]
	if a.Result != "HTTP 403" || a.Report == nil || a.Report.Message != "HTTP 403: Access denied" || a.Source != "后台唤醒" || s.History[0].DetailID != "" {
		t.Fatal("auto receipt")
	}
	// Emulate a 3.2.3 history item with no saved report, no ID and no network.
	a.Report = nil
	a.DetailID = ""
	s.History = []Event{a}
	old := newGuard(s, defaultPort, func(State) error { t.Fatal("legacy lookup must not write"); return nil })
	token := old.snapshot().History[0].DetailID
	m := *s.member(a.ID)
	_, temp, _ := fixtureDesktop(t)
	waveHistory(t, temp, row)
	path := filepath.Join(temp, historyName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := old.diagnose(context.Background(), token)
	if !ok || d.Status != 403 || !strings.Contains(d.Message, "Access denied") {
		t.Fatal("legacy exact match missed", d)
	}
	requireFile(t, path, before)
	changed := m
	changed.Binding = binding("changed@example.test")
	if legacyDiagnostic(context.Background(), temp, a, changed) != nil {
		t.Fatal("accepted relink")
	}
	m.LastCheck, m.LastFinishMS = 0, 0
	waveHistory(t, temp, row, diagnosticRow(t, jobs[0], "a", startMS+2200, 403, "other"))
	if legacyDiagnostic(context.Background(), temp, a, m) != nil {
		t.Fatal("ambiguous legacy record")
	}
	waveHistory(t, temp, diagnosticRow(t, jobs[1], "b", startMS+2100, 403, "wrong account"))
	d, ok = old.diagnose(context.Background(), token)
	if !ok || d.Message != "" || d.Note == "" {
		t.Fatal("wrong-account diagnostic")
	}
	t.Log("automatic failure and 3.2.3 old log: unique bound match only, no cross-account or ambiguous matches, no writes")
}

func TestDiagnosticTaskFailureAndNoResponse(t *testing.T) {
	root, exec := contractDB(t, runDBName)
	exec(`CREATE TABLE task_runs(task_id TEXT PRIMARY KEY, payload TEXT);
	INSERT INTO task_runs VALUES
	('one','{"lastStatus":"success","lastRunAt":1800000002,"lastMessage":"other lane"}'),
	('two','{"lastStatus":"error","lastRunAt":1800000002,"lastMessage":"Cannot start scheduler. token=private"}');`)
	p := dispatchPlan{Root: root, ID: "one", PeerID: "two", ArmedAt: startMS, Targets: []string{"a", "b"}}
	m := Member{Eligible: true, Account: "b", Source: "b"}
	ctx := context.Background()
	d := dispatchDiagnostic(ctx, p, m, startMS/1000+4)
	if d == nil || d.Origin != "任务调度" || !strings.Contains(d.Message, "Cannot start scheduler") || strings.Contains(d.Message, "private") {
		t.Fatal("missing or unsafe scheduler diagnostic")
	}
	m.Account, m.Source = "a", "a"
	if dispatchDiagnostic(ctx, p, m, startMS/1000+4) != nil {
		t.Fatal("borrowed peer failure")
	}
	m.Account, m.Source = "b", "b"
	p.ArmedAt += 10000
	if dispatchDiagnostic(ctx, p, m, startMS/1000+20) != nil {
		t.Fatal("accepted stale scheduler error")
	}
	g, host, dir, _ := managedSetup(t)
	runOne(t, g, host, dir)
	at(g, startMS+400000)
	g.controller(ctx, host, dir)
	s := g.snapshot()
	if len(s.History) != 2 || s.History[0].Result != "未判定" {
		t.Fatal("timeout history")
	}
	for _, item := range s.History {
		diag, found := g.diagnose(ctx, item.DetailID)
		if !found || diag.Status != 0 || diag.Message != "" || diag.Note == "" || item.Decision == "" {
			t.Fatal("fabricated status or error for missing response")
		}
	}
}

func TestDiagnosticNonErrorReplies(t *testing.T) {
	for _, answer := range []string{goodAnswer, badAnswer} {
		if taskResult(wakeRow{Success: true, HTTPStatus: 200, Reply: answer}).report != nil {
			t.Fatal("diagnostic on graded answer")
		}
	}
	r := taskResult(wakeRow{Success: true, HTTPStatus: 200, Reply: "raw model answer, not an error"})
	if r.Kind != "格式告警" || r.report == nil || r.report.Message != "" || r.report.Note == "" {
		t.Fatal("unexpected model output leak")
	}
	r = taskResult(wakeRow{Success: false, HTTPStatus: 401, Reply: `{"error":{"message":"Session expired","code":"unauthorized"}}`})
	if r.report == nil || !strings.Contains(r.report.Message, "Session expired") || r.report.Status != 401 {
		t.Fatal("error envelope missed")
	}
}
