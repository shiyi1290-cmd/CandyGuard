package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waveHistory(t *testing.T, root string, rows ...historyRow) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(tempHistory(t, rows), historyName))
	if err != nil {
		t.Fatal(err)
	}
	putFixture(t, filepath.Join(root, historyName), b)
}

func mockRunLock(t *testing.T, root, id string) func() {
	t.Helper()
	dir := filepath.Join(root, "codex_wakeup_run_locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%x.lock", sha256.Sum256([]byte(id))))
	release, err := exclusive(path, true)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// Mirrors the scheduler's one spawned worker per due physical task. It
// observes only rules that the application actually published in this test
// directory; no real Cockpit, network, account or token is involved.
func TestParallelFixtureThroughput(t *testing.T) {
	const n = 10
	const perRequest = 100 * time.Millisecond
	for _, width := range []int{1, 2} {
		t.Run(fmt.Sprintf("width=%d", width), func(t *testing.T) {
			g, h, root, original := managedSetup(t)
			prepareMembers(t, g, h, root, n)
			cfg := g.s.Settings
			cfg.Concurrency = width
			approve(t, g, h, root, cfg)
			var inFlight, peak atomic.Int32
			seen := map[string]bool{}
			taskIDs := map[string]bool{}
			started := time.Now()
			waves := 0
			for g.s.Manager.busy() {
				waves++
				if waves > n {
					t.Fatal("queue did not drain")
				}
				jobs := currentWave(t, g, root)
				if len(jobs) != width {
					t.Fatal("did not publish configured width")
				}
				// Re-read the actual document to check that no extra physical
				// tasks were published beyond those in the durable receipt.
				doc, e := readRules(root)
				if e != nil || len(doc.tasks) != width+1 {
					t.Fatal("unexpected number of tasks", e)
				}
				results := make(chan struct{}, len(jobs))
				ready := make(chan struct{}, len(jobs))
				start := make(chan struct{})
				leases := make([]func(), 0, len(jobs))
				for _, job := range jobs {
					id := job.AccountIDs[0]
					if seen[id] || taskIDs[job.ID] {
						t.Fatal("repeated account or task")
					}
					seen[id], taskIDs[job.ID] = true, true
					leases = append(leases, mockRunLock(t, root, job.ID))
				}
				for _, release := range leases {
					go func(done func()) {
						active := inFlight.Add(1)
						for old := peak.Load(); active > old && !peak.CompareAndSwap(old, active); old = peak.Load() {
						}
						ready <- struct{}{}
						<-start
						time.Sleep(perRequest)
						inFlight.Add(-1)
						done()
						results <- struct{}{}
					}(release)
				}
				for range jobs {
					<-ready
				}
				active := runningLanes(root, g.s.Manager)
				close(start)
				for range jobs {
					<-results
				}
				if active != width || inFlight.Load() != 0 || runningLanes(root, g.s.Manager) != 0 {
					t.Fatal("overlap/lease mismatch")
				}
				returnGroup(t, g, h, root, startMS+int64(waves)*20000, "")
				if g.automation.Error || g.automation.Incomplete || g.automation.Completed != len(seen) {
					t.Fatal("incorrect result count", g.automation)
				}
			}
			elapsed := time.Since(started)
			if len(seen) != n || g.s.Manager.Passed != n || g.s.Manager.Attempts != n || len(g.s.History) != n || int(peak.Load()) != width || waves != n/width || len(h.calls) != 0 {
				t.Fatalf("members=%d received=%d peak=%d waves=%d", len(seen), g.s.Manager.Passed, peak.Load(), waves)
			}
			requireFile(t, filepath.Join(root, rulesName), original)
			t.Logf("fixture: %d accounts, %s sleep per request, peak=%d, waves=%d, elapsed=%s (includes fixture I/O, no scheduler scan or network latency)", n, perRequest, peak.Load(), waves, elapsed.Round(time.Millisecond))
		})
	}
}

func TestParallelIndependentReceipts(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	runOne(t, g, h, root)
	jobs := currentWave(t, g, root)
	if len(jobs) != 2 {
		t.Fatal("missing peer")
	}
	a, b := jobs[0], jobs[1]
	ctx := context.Background()
	at(g, startMS+3000)
	second := fakeRow(t, b, "b", goodAnswer, startMS+1300)
	first := fakeRow(t, a, "a", badAnswer, startMS+2700)
	waveHistory(t, root, second)
	release := mockRunLock(t, root, a.ID)
	g.controller(ctx, h, root)
	release()
	if !g.automation.InFlight || g.automation.Stage != "running" || len(g.s.History) > 0 || len(h.calls) > 0 {
		t.Fatal("the first response should not retire a live sibling")
	}
	// One valid answer and one answer attributed to the wrong recipient,
	// wrong name, or stale task must never constitute a complete wave.
	for _, invalid := range []historyRow{fakeRow(t, a, "b", goodAnswer, startMS+2200), fakeRow(t, b, "a", goodAnswer, startMS+2100), fakeRow(t, rule{ID: a.ID, Name: b.Name, Prompt: a.Prompt, Model: a.Model, ModelReasoningEffort: a.ModelReasoningEffort}, "a", goodAnswer, startMS+2100), second} {
		waveHistory(t, root, second, invalid)
		g.controller(ctx, h, root)
		if !g.automation.InFlight || len(g.s.History) > 0 || len(h.calls) > 0 {
			t.Fatal("consumed a mismatched peer")
		}
	}
	waveHistory(t, root, second, first)
	g.controller(ctx, h, root)
	if g.automation.InFlight || len(g.s.History) != 2 || g.s.Members[0].LastResult != "答错" || g.s.Members[1].LastResult != "通过" || len(h.calls) > 0 {
		t.Fatal("reversed completions mixed results", g.automation)
	}
	g.controller(ctx, h, root)
	if len(g.s.History) != 2 {
		t.Fatal("duplicate after completion")
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
}

func TestRateLimitStopsWaveQueue(t *testing.T) {
	ctx := context.Background()
	for _, once := range []bool{true, false} {
		g, h, root, orig := managedSetup(t)
		prepareMembers(t, g, h, root, 10)
		if once {
			runOne(t, g, h, root)
		} else {
			c := g.s.Settings
			c.Mode = "auto"
			approve(t, g, h, root, c)
		}
		done := startMS + 5000
		returnGroup(t, g, h, root, done, "acct-000")
		s := g.snapshot()
		if s.CooldownUntil != done/1000+1800 || s.Manager.busy() || !s.Manager.Incomplete || s.Manager.Attempts != 2 || len(s.Manager.Received) != 2 || s.Manager.Passed != 1 || s.Manager.Other != 1 || s.Manager.Wrong != 0 || len(h.calls) != 0 {
			t.Fatal("429 should stop remaining dispatches, not trigger retries or edits", g.automation)
		}
		for _, m := range s.Members {
			if m.Owned || m.BadAt != 0 || m.Status == "suspected" {
				t.Fatal("rate-limited request counted as a wrong answer")
			}
		}
		requireFile(t, filepath.Join(root, rulesName), orig)
		g = sandbox(t, s, h)
		at(g, (s.CooldownUntil-1)*1000)
		g.controller(ctx, h, root)
		requireFile(t, filepath.Join(root, rulesName), orig)
		if _, err := g.changePlan(ctx, h, root, Command{Action: "preview", Once: true, Settings: s.Settings}); err == nil {
			t.Fatal("restart bypassed cooldown")
		}
		at(g, (s.CooldownUntil+1)*1000)
		g.controller(ctx, h, root)
		if g.s.Manager.busy() || g.s.Manager.Attempts != 2 || len(h.calls) != 0 {
			t.Fatal("skipped jobs replayed automatically after cooldown")
		}
		requireFile(t, filepath.Join(root, rulesName), orig)
	}
	t.Log("HTTP 429 in the first wave: 2/10 issued; 8 remaining cancelled, 30-minute pause survived restart, no auto-replay or membership changes")
}

func TestPeerRateLimitWithMissingPrimary(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	prepareMembers(t, g, h, root, 10)
	cfg := g.s.Settings
	cfg.Mode = "auto"
	approve(t, g, h, root, cfg)
	ctx := context.Background()
	jobs := currentWave(t, g, root)
	if len(jobs) != 2 || len(g.s.Manager.Queue) != 8 {
		t.Fatal("fixture needs two tasks and a queue")
	}
	peer := jobs[1]
	id := peer.AccountIDs[0]
	row := fakeRow(t, peer, id, goodAnswer, startMS+2000)
	var obj map[string]any
	if err := json.Unmarshal(row.Payload, &obj); err != nil {
		t.Fatal(err)
	}
	obj["accountEmail"] = sourceEmail(h.labels, id)
	obj["success"] = false
	obj["error"] = "HTTP 429: private fixture detail"
	delete(obj, "reply")
	delete(obj, "httpStatus")
	// An unrelated task with an otherwise identical failure is not ours.
	obj["taskId"] = "foreign"
	row.Payload, _ = json.Marshal(obj)
	waveHistory(t, root, row)
	at(g, startMS+3000)
	g.controller(ctx, h, root)
	if g.s.CooldownUntil != 0 || len(g.s.History) != 0 || !g.s.Manager.busy() {
		t.Fatal("foreign 429 affected this wave")
	}
	// Historical timestamp precedes discovery. Use the observation time,
	// not the batch start, as the lower bound on the cooldown.
	obj["taskId"] = peer.ID
	row.Payload, _ = json.Marshal(obj)
	waveHistory(t, root, row)
	discovery := startMS + 20000
	at(g, discovery)
	g.controller(ctx, h, root)
	if g.s.CooldownUntil < discovery/1000+1800 {
		t.Fatalf("second lane's 429 did not pause the queue for 30 minutes on discovery: until=%d", g.s.CooldownUntil)
	}
	for _, offset := range []int64{25, 135, 345, 365, 1799} {
		at(g, discovery+offset*1000)
		g.controller(ctx, h, root)
		if g.s.Manager.Attempts != 2 || len(h.calls) > 0 || g.s.Manager.Wrong != 0 {
			t.Fatal("missing primary caused a replay, new dispatch, or account edit")
		}
		for _, m := range g.s.Members {
			if m.BadAt != 0 || m.Owned || m.Status == "suspected" {
				t.Fatal("incomplete wave treated as a wrong answer")
			}
		}
	}
	if g.s.Manager.busy() || !g.s.Manager.Incomplete {
		t.Fatal("missing primary left an active task or a falsely successful round")
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
	if _, err := g.changePlan(ctx, h, root, Command{Action: "preview", Once: true, Settings: cfg}); err == nil {
		t.Fatal("immediate request bypassed the peer cooldown")
	}
	t.Log("verified second-lane HTTP 429 without primary: >=30m pause from discovery, no new dispatch or membership edits; original rules restored")
}

func TestCancelParallelAndRecoverOwnership(t *testing.T) {
	for _, action := range []string{"cancel", "restart", "stop", "exit"} {
		g, h, root, orig := managedSetup(t)
		prepareMembers(t, g, h, root, 5)
		runOne(t, g, h, root)
		jobs := currentWave(t, g, root)
		if len(jobs) != 2 || len(g.s.Manager.Queue) != 3 {
			t.Fatal("unexpected live group")
		}
		// Hold both native task leases to simulate a cancellation while the
		// two requests are still in flight. Late replies are ignored.
		f0 := mockRunLock(t, root, jobs[0].ID)
		f1 := mockRunLock(t, root, jobs[1].ID)
		ctx := context.Background()
		var err error
		switch action {
		case "restart":
			st := filepath.Join(root, "fixture-state.bin")
			if e := writeState(st, g.snapshot()); e != nil {
				t.Fatal(e)
			}
			s, e := openState(st, defaultPort)
			if e != nil {
				t.Fatal(e)
			}
			g = newGuard(s, defaultPort, func(State) error { return nil })
			g.startedMS = startMS + 2000
			at(g, g.startedMS)
			g.controller(ctx, h, root)
		case "exit":
			err = g.finishOnExit()
		default:
			_, err = g.changePlan(ctx, h, root, Command{Action: action})
		}
		f0()
		f1()
		if err != nil || g.s.Manager.busy() || g.s.Manager.OneShot || len(h.calls) > 0 {
			t.Fatal("cancel failed", action, err)
		}
		requireFile(t, filepath.Join(root, rulesName), orig)
		waveHistory(t, root, fakeRow(t, jobs[0], jobs[0].AccountIDs[0], badAnswer, startMS+9000), fakeRow(t, jobs[1], jobs[1].AccountIDs[0], badAnswer, startMS+9700))
		at(g, startMS+11000)
		g.controller(ctx, h, root)
		if len(g.s.History) > 0 || len(h.calls) > 0 {
			t.Fatal("late response after cancellation", action)
		}
		requireFile(t, filepath.Join(root, rulesName), orig)
	}
}

func TestParallelConflictLeavesEditedTask(t *testing.T) {
	g, h, root, _ := managedSetup(t)
	runOne(t, g, h, root)
	jobs := currentWave(t, g, root)
	doc, e := readRules(root)
	if e != nil {
		t.Fatal(e)
	}
	edited := bytes.Replace(doc.raw, []byte(peerName), []byte("user-renamed"), 1)
	if bytes.Equal(edited, doc.raw) {
		t.Fatal("no edit")
	}
	putFixture(t, filepath.Join(root, rulesName), edited)
	if e := g.stopPlan(context.Background()); e == nil {
		t.Fatal("edited job not reported")
	}
	after, e := readRules(root)
	if e != nil || len(after.tasks) != 2 || !bytes.Contains(after.raw, []byte(foreignTask)) || bytes.Contains(after.raw, []byte(jobs[0].ID)) || !slices.ContainsFunc(after.tasks, func(r rule) bool { return r.ID == jobs[1].ID && r.Name == "user-renamed" }) {
		t.Fatal("unowned job changed or verified sibling not retired", e)
	}
}

func TestConcurrencyControlAndMigration(t *testing.T) {
	g, h, root, orig := managedSetup(t)
	ctx := context.Background()
	for _, concurrency := range []int{-1, 0, 3, 100} {
		c := g.s.Settings
		c.Concurrency = concurrency
		if _, e := g.changePlan(ctx, h, root, Command{Action: "preview", Settings: c}); e == nil {
			t.Fatal("invalid width accepted", concurrency)
		}
	}
	c := g.s.Settings
	c.Concurrency = 1
	v, e := g.changePlan(ctx, h, root, Command{Action: "preview", Settings: c})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = g.changePlan(ctx, h, root, Command{Action: "start", Settings: g.s.Settings, Token: v.(previewView).Token}); e == nil {
		t.Fatal("changed width accepted after preview")
	}
	requireFile(t, filepath.Join(root, rulesName), orig)
	for _, enabled := range []bool{true, false} {
		old := initial()
		old.Settings.Concurrency = 0
		old.Manager.Enabled = enabled
		path := filepath.Join(root, "legacy.bin")
		raw, e := json.Marshal(old)
		if e != nil {
			t.Fatal(e)
		}
		raw = []byte(strings.Replace(string(raw), `,"Concurrency":0`, "", 1))
		if bytes.Contains(raw, []byte("Concurrency")) {
			t.Fatal("invalid legacy fixture")
		}
		sealed, e := seal(raw, true)
		if e != nil {
			t.Fatal(e)
		}
		putFixture(t, path, sealed)
		migrated, e := openState(path, defaultPort)
		width := 2
		if enabled {
			width = 1
		}
		if e != nil || migrated.Settings.Concurrency != width || migrated.Manager.Enabled != enabled {
			t.Fatal("unexpected migration", e)
		}
	}
}
