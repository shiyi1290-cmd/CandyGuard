package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// Test-only SQL writer. The directory is always newly allocated by the test;
// no caller can provide a path to a live application database.
func contractDB(t *testing.T, name string) (string, func(string)) {
	t.Helper()
	if name != runDBName && name != historyName {
		t.Fatal("invalid fixture")
	}
	root := t.TempDir()
	file, err := syscall.BytePtrFromString(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	var db uintptr
	rc, _, _ := sqlite.NewProc("sqlite3_open_v2").Call(uintptr(unsafe.Pointer(file)), uintptr(unsafe.Pointer(&db)), 6, 0)
	if db != 0 {
		t.Cleanup(func() { sqlite.NewProc("sqlite3_close").Call(db) })
	}
	if rc != 0 || db == 0 {
		t.Fatal("cannot create fixture", rc)
	}
	return root, func(sql string) {
		t.Helper()
		s, err := syscall.BytePtrFromString(sql)
		if err != nil {
			t.Fatal(err)
		}
		code, _, _ := sqlite.NewProc("sqlite3_exec").Call(db, uintptr(unsafe.Pointer(s)), 0, 0, 0)
		if code != 0 {
			t.Fatal("fixture SQL failed", code)
		}
	}
}

func TestCockpitRunStateContract(t *testing.T) {
	ctx := context.Background()
	empty := t.TempDir()
	if s, err := readRunStatus(ctx, empty, "task-a"); err != nil || s != (runStatus{}) {
		t.Fatal("missing database should not block history")
	}
	if _, err := os.Stat(filepath.Join(empty, runDBName)); !os.IsNotExist(err) {
		t.Fatal("unexpected database creation")
	}
	root, exec := contractDB(t, runDBName)
	exec(`CREATE TABLE task_runs(task_id TEXT PRIMARY KEY, payload TEXT);
		PRAGMA user_version=1;
		INSERT INTO task_runs VALUES
		  ('unclaimed', NULL),
		  ('running','{"lastStatus":"running","lastRunAt":1800000001,"lastMessage":null,"lastSuccessCount":null,"lastFailureCount":null,"updatedAt":1800000001}'),
		  ('dispatch-error','{"lastRunAt":1800000002,"lastStatus":"error","lastMessage":"fixture diagnostic","lastSuccessCount":null,"lastFailureCount":null,"lastDurationMs":null}'),
		  ('partial','{"lastRunAt":1800000003,"lastStatus":"error","lastMessage":"fixture diagnostic","lastSuccessCount":5,"lastFailureCount":1,"lastDurationMs":60000}'),
		  ('complete','{"lastRunAt":1800000004,"lastStatus":"success","lastSuccessCount":6,"lastFailureCount":0,"updatedAt":1800000004}'),
		  ('bad-count','{"lastRunAt":1800000004,"lastStatus":"error","lastFailureCount":-1}'),
		  ('bad-clock','{"lastRunAt":1800000004123,"lastStatus":"running"}'),
		  ('bad-status','{"lastRunAt":1800000004,"lastStatus":"fixture diagnostic"}'),
		  ('malformed','not JSON');`)
	path := filepath.Join(root, runDBName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, status         string
		seconds            int64
		okCount, failCount int
	}{
		{"missing", "", 0, -1, -1},
		{"unclaimed", "", 0, -1, -1},
		{"running", "running", 1800000001, -1, -1},
		{"dispatch-error", "error", 1800000002, -1, -1},
		{"partial", "error", 1800000003, 5, 1},
		{"complete", "success", 1800000004, 6, 0},
	} {
		s, err := readRunStatus(ctx, root, tc.id)
		match := func(n *int, want int) bool { return n == nil && want < 0 || n != nil && *n == want }
		if err != nil || s.LastStatus != tc.status || s.LastRunAt != tc.seconds || !match(s.LastSuccessCount, tc.okCount) || !match(s.LastFailureCount, tc.failCount) {
			t.Fatal("wrong run state", tc.id, err)
		}
		out, _ := json.Marshal(s)
		if bytes.Contains(out, []byte("fixture diagnostic")) {
			t.Fatal("leaked upstream diagnostics")
		}
	}
	for _, id := range []string{"", "x' OR 1=1 --", "bad-count", "bad-clock", "bad-status", "malformed"} {
		if s, err := readRunStatus(ctx, root, id); !errors.Is(err, errRunState) || s != (runStatus{}) {
			t.Fatal("unsafe task state accepted")
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := readRunStatus(cancelled, root, "running"); !errors.Is(err, context.Canceled) {
		t.Fatal("context ignored")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("mutated run database")
	}
	t.Log("scheduler fixture: queued, running, failed-before-history, mixed, complete; task_runs unchanged")
}

func TestCockpitAtomicHistoryContract(t *testing.T) {
	// The native scheduler's one transaction commits AFTER the last answer.
	// Test a successful request and a native failure with no httpStatus/reply,
	// not two artificially successful replies from separate automatic runs.
	root, exec := contractDB(t, historyName)
	exec(`CREATE TABLE history(sequence INTEGER PRIMARY KEY, scope TEXT NOT NULL, id TEXT NOT NULL,
		timestamp INTEGER NOT NULL, legacy_offset INTEGER, payload TEXT NOT NULL, UNIQUE(scope,id));
		CREATE INDEX history_order ON history(scope,timestamp DESC,legacy_offset,sequence DESC);
		PRAGMA user_version=2;`)
	ctx := context.Background()
	// Build an independent two-account native fixture even if the current
	// CandyGuard dispatcher sends only one account per temporary task.
	g := sandbox(t, initial(), makeMock())
	r := rule{ID: "aaa69850-13bd-478e-bb58-b9fb762540c6", Name: taskName,
		Enabled: true, AccountIDs: []string{"a", "b"}, Prompt: dedicatedPrompt(),
		Model: g.s.Settings.Model, ModelReasoningEffort: g.s.Settings.Effort, ExecutionMode: "auto"}
	r.Schedule.Kind = "weekly"
	const run = "08db97d1-3ff9-47fe-9f8e-03c63952f343"
	start := startMS
	path := filepath.Join(root, historyName)
	write := func(id, addr string, finished int64, ok bool) {
		row := map[string]any{"id": "row-" + id, "runId": run, "timestamp": finished, "triggerType": "scheduled",
			"taskId": r.ID, "taskName": r.Name, "accountId": id, "accountEmail": addr, "success": ok,
			"prompt": r.Prompt, "model": r.Model, "modelDisplayName": r.Model, "modelReasoningEffort": r.ModelReasoningEffort}
		if ok {
			row["reply"] = "答案是 21 颗。\n" + goodAnswer
			row["httpStatus"] = 200
			row["durationMs"] = 2000
		} else {
			row["durationMs"] = 180000
			row["error"] = "Codex 唤醒请求超时"
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(row); err != nil {
			t.Fatal(err)
		}
		payload := strings.ReplaceAll(strings.TrimSpace(buf.String()), "'", "''")
		exec(fmt.Sprintf("INSERT INTO history(scope,id,timestamp,legacy_offset,payload) VALUES('codex','row-%s',%d,NULL,'%s')", id, finished, payload))
	}
	exec("BEGIN IMMEDIATE")
	write("b", "bravo@example.test", start+192000, false)
	write("a", "alpha@example.test", start+9000, true)
	if rows, err := readHistory(ctx, path, start); err != nil || len(rows) != 0 {
		t.Fatal("uncommitted replies visible", err)
	}
	exec("COMMIT")
	rows, err := readHistory(ctx, path, start)
	if err != nil || len(rows) != 2 {
		t.Fatal("missing committed rows", err)
	}
	batches := typedBatches(rows, r, g.s.Members, start, start+193000)
	if len(batches) != 1 || len(batches[0].probes) != 2 || batches[0].duplicate {
		t.Fatal("wrong number of accepted results")
	}
	probes := batches[0].probes
	if probes[0].Result.Kind != "通过" || probes[1].Result.Kind == "答错" || probes[1].Result.Kind == "通过" {
		t.Fatal("success and timeout must remain distinct")
	}
	t.Log("native history fixture: no rows before commit; one pass + one inconclusive timeout after commit")
}
