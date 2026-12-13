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

type mockHost struct {
	pool                                                        []serviceMember
	labels                                                      []accountLabel
	calls                                                       []string
	reads                                                       int
	reject, preflightBlocked, ackLost, ackOnly, failAfterAction bool
	duringPreflight                                             func()
}

func makeMock() *mockHost {
	return &mockHost{
		pool:   []serviceMember{{"a", "a", "codex", false}, {"b", "b", "codex", false}},
		labels: []accountLabel{{"a", "", "alpha@example.test"}, {"b", "", "bravo@example.test"}, {"c", "", "charlie@example.test"}},
	}
}
func (h *mockHost) read(ctx context.Context) ([]discovery, []accountLabel, error) {
	h.reads++
	if h.failAfterAction && len(h.calls) > 0 {
		return nil, nil, errors.New("offline")
	}
	d, e := discover(h.pool, h.labels)
	return d, h.labels, e
}
func (h *mockHost) check(context.Context, discovery, Settings) Result {
	panic("background consumer must not submit a new probe")
}
func (h *mockHost) preflight(ctx context.Context, op string, target Member, pool []Member) error {
	if h.preflightBlocked {
		return errors.New("模拟预检拦截")
	}
	if h.duringPreflight != nil {
		h.duringPreflight()
	}
	return nil
}
func (h *mockHost) edit(ctx context.Context, op, id string) bool {
	h.calls = append(h.calls, op+":"+id)
	if h.reject {
		return false
	}
	if h.ackOnly {
		return true
	}
	if op == "remove" {
		h.pool = slices.DeleteFunc(h.pool, func(a serviceMember) bool { return a.AccountID == id })
	} else {
		h.pool = append(h.pool, serviceMember{id, id, "codex", false})
	}
	return !h.ackLost
}

const startMS int64 = 1800000000123

func sandbox(t *testing.T, s State, h *mockHost) *Guard {
	g := newGuard(s, defaultPort, func(State) error { return nil })
	g.startedMS = startMS
	at(g, startMS)
	if g.syncRoster(context.Background(), h) == nil {
		t.Fatal("mock pool read")
	}
	return g
}
func at(g *Guard, ms int64) { g.clock = func() time.Time { return time.UnixMilli(ms) } }
func sample(g *Guard, id string, when int64, answer string) BackgroundProbe {
	return BackgroundProbe{
		ID:        time.UnixMilli(when).Format(time.RFC3339Nano),
		AccountID: id, Model: g.s.Settings.Model, Effort: g.s.Settings.Effort, Result: grade(answer),
		StartedMS: when, FinishedMS: when + 100,
	}
}
func emitProbe(t *testing.T, g *Guard, h *mockHost, p BackgroundProbe, want bool) {
	t.Helper()
	at(g, p.FinishedMS+1)
	if got := g.acceptBackground(context.Background(), h, p); got != want {
		t.Fatalf("accepted %t; want %t for %s at %d (state=%+v)", got, want, p.AccountID, p.StartedMS, g.s.Members)
	}
}
func beforeRemove(t *testing.T) (*Guard, *mockHost, string, BackgroundProbe) {
	h := makeMock()
	s := initial()
	s.Settings.Mode = "auto"
	g := sandbox(t, s, h)
	id := g.s.Members[0].ID
	emitProbe(t, g, h, sample(g, "b", startMS+300, goodAnswer), true)
	p := sample(g, "a", startMS+600, badAnswer)
	emitProbe(t, g, h, p, true)
	if g.s.member(id).Status != "suspected" || len(h.calls) != 0 {
		t.Fatal("removed after first failure")
	}
	return g, h, id, sample(g, "a", p.FinishedMS+300000, badAnswer)
}
func TestSharedKeyCycleAndRestart(t *testing.T) {
	g, h, id, confirm := beforeRemove(t)
	early := sample(g, "a", confirm.StartedMS-1, badAnswer)
	emitProbe(t, g, h, early, false)
	emitProbe(t, g, h, confirm, true)
	a := g.s.member(id)
	if len(h.pool) != 1 || !a.Owned || a.Status != "isolated" || a.Step != 0 {
		t.Fatal("remove failed", h.calls)
	}
	g = sandbox(t, g.s, h)
	g.startedMS = confirm.FinishedMS + 500
	if g.s.member(id) == nil || !g.s.member(id).Owned {
		t.Fatal("lost owned exclusion on restart")
	}
	emitProbe(t, g, h, confirm, false)
	emitProbe(t, g, h, sample(g, "a", confirm.FinishedMS+1000, goodAnswer), false)
	accepted := sample(g, "a", confirm.FinishedMS+1801000, goodAnswer)
	emitProbe(t, g, h, accepted, true)
	if len(h.pool) != 2 || g.s.member(id).Owned || g.s.member(id).Status != "observing" {
		t.Fatal("failed to restore")
	}
	emitProbe(t, g, h, sample(g, "a", accepted.FinishedMS+1000, badAnswer), true)
	if strings.Join(h.calls, ",") != "remove:a,add:a,remove:a" {
		t.Fatal(h.calls)
	}
}

func TestBatchRejectsFailedOrUncertainBackup(t *testing.T) {
	for _, result := range []Result{grade(badAnswer), other("格式告警"), other("传输异常")} {
		g, h, id, confirm := beforeRemove(t)
		backup := sample(g, "b", confirm.StartedMS+5, goodAnswer)
		backup.Result = result
		at(g, backup.FinishedMS+1)
		n := g.acceptBackgroundBatch(context.Background(), h, []BackgroundProbe{confirm, backup, confirm})
		if n != 2 || len(h.calls) != 0 || g.s.member(id).Owned {
			t.Fatal("same batch loss of backup was ignored", n, h.calls)
		}
	}
}

func TestBatchBreakerBeforeAnyRemoval(t *testing.T) {
	g, h, _, confirm := beforeRemove(t)
	h.pool = append(h.pool, serviceMember{"c", "c", "codex", false}, serviceMember{"d", "d", "codex", false})
	h.labels = append(h.labels, accountLabel{"d", "", "delta@example.test"})
	g.syncRoster(context.Background(), h)
	g.s.Members[3].Status = "normal"
	g.s.Members[3].GoodAt = startMS / 1000
	b := sample(g, "b", confirm.StartedMS+1, badAnswer)
	c := sample(g, "c", confirm.StartedMS+2, badAnswer)
	at(g, c.FinishedMS+1)
	if n := g.acceptBackgroundBatch(context.Background(), h, []BackgroundProbe{c, confirm, b}); n != 3 ||
		len(h.calls) != 0 || g.s.BreakerUntil <= c.FinishedMS/1000 {
		t.Fatal("breaker did not apply to complete batch", n, h.calls)
	}
}

func TestOverlapUsesCompletionWatermark(t *testing.T) {
	h := makeMock()
	s := initial()
	s.Settings.Mode = "monitor"
	g := sandbox(t, s, h)
	one := sample(g, "a", startMS+6000, goodAnswer)
	two := sample(g, "a", startMS+5900, goodAnswer)
	two.FinishedMS = one.FinishedMS + 40
	at(g, two.FinishedMS+1)
	if g.acceptBackgroundBatch(context.Background(), h, []BackgroundProbe{one, two}) != 2 {
		t.Fatal("later completion ignored")
	}
	if g.acceptBackgroundBatch(context.Background(), h, []BackgroundProbe{two, one}) != 0 {
		t.Fatal("replayed result")
	}
}
func TestManualDoesNotSubmitOrModify(t *testing.T) {
	h := makeMock()
	g := sandbox(t, initial(), h)
	g.s.Settings.Mode = "manual"
	now := time.Now().Unix()
	for _, op := range []string{"check", "all", "isolated"} {
		if g.change(Command{Action: op, ID: g.s.Members[0].ID}, now) == nil {
			t.Fatal("command submitted probe", op)
		}
	}
	emitProbe(t, g, h, sample(g, "a", startMS+1000, badAnswer), false)
	if g.step(context.Background(), h) || len(h.calls) > 0 || len(g.s.History) > 0 {
		t.Fatal("manual mode touched pool")
	}
}
func TestDoNotAdoptUserRemoval(t *testing.T) {
	g, h, id, confirm := beforeRemove(t)
	h.pool = h.pool[1:]
	emitProbe(t, g, h, confirm, false)
	if g.s.member(id) != nil || g.change(Command{Action: "release", ID: id}, 0) == nil || len(h.calls) > 0 {
		t.Fatal("manual removal adopted")
	}
}
func TestDoNotRestoreAfterUserReaddedThenRemoved(t *testing.T) {
	g, h, id, confirm := beforeRemove(t)
	emitProbe(t, g, h, confirm, true)
	h.pool = append(h.pool, serviceMember{"a", "a", "codex", false})
	g.syncRoster(context.Background(), h)
	if m := g.s.member(id); m == nil || m.Owned || m.Status != "untested" {
		t.Fatal("manual rejoin should cancel ownership")
	}
	h.pool = h.pool[:1]
	g.syncRoster(context.Background(), h)
	emitProbe(t, g, h, sample(g, "a", startMS+3600000, goodAnswer), false)
	if len(h.calls) != 1 {
		t.Fatal("adopted manual removal")
	}
}
func TestPauseIdentityAndDeletedSourceRejectStaleResults(t *testing.T) {
	for _, which := range []string{"paused", "new binding", "duplicate email", "replacement"} {
		g, h, id, confirm := beforeRemove(t)
		switch which {
		case "paused":
			h.pool[0].Paused = true
		case "new binding":
			h.labels[0].Email = "different@example.test"
		case "duplicate email":
			h.labels[2].Email = h.labels[0].Email
		case "replacement":
			h.pool[0].Mode = "official"
		}
		emitProbe(t, g, h, confirm, false)
		if len(h.calls) > 0 {
			t.Fatal(which)
		}
		if m := g.s.member(id); m != nil && m.Status == "suspected" {
			t.Fatal("stale suspicion retained", which)
		}
	}
	g, h, id, confirm := beforeRemove(t)
	emitProbe(t, g, h, confirm, true)
	h.labels = h.labels[1:]
	g.syncRoster(context.Background(), h)
	if m := g.s.member(id); m == nil || m.Pending == "" || m.canCheck() {
		t.Fatal("deleted login remains authorized")
	}
}
func TestManualReleaseOnlyOwned(t *testing.T) {
	g, h, id, confirm := beforeRemove(t)
	if g.change(Command{Action: "release", ID: id}, 0) == nil {
		t.Fatal("not removed")
	}
	emitProbe(t, g, h, confirm, true)
	c := g.s.Settings
	c.Mode = "manual"
	if err := g.change(Command{Action: "save", Settings: c}, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.change(Command{Action: "release", ID: id}, 0); err != nil {
		t.Fatal(err)
	}
	g.step(context.Background(), h)
	if len(h.pool) != 2 || g.s.member(id).Owned || g.s.member(id).Status != "observing" {
		t.Fatal("manual release failed")
	}
}
func TestPreflightRefusalAndLostBackup(t *testing.T) {
	for _, reason := range []string{"preflight", "lost backup", "manual pause", "disk"} {
		g, h, id, confirm := beforeRemove(t)
		want := true
		switch reason {
		case "preflight":
			h.preflightBlocked = true
		case "lost backup":
			h.duringPreflight = func() { h.pool = h.pool[:1] }
		case "manual pause":
			h.duringPreflight = func() { h.pool[0].Paused = true }
		case "disk":
			g.save = func(State) error { return errors.New("disk") }
			want = false
		}
		emitProbe(t, g, h, confirm, want)
		if len(h.calls) != 0 || g.s.member(id).Owned || g.s.member(id).Status != "suspected" {
			t.Fatal(reason)
		}
	}
}
func TestUnverifiedEditsNeverConferOwnership(t *testing.T) {
	for _, reason := range []string{"rejected", "lost ACK", "ACK without effect", "verification failed", "lost final save"} {
		g, h, id, confirm := beforeRemove(t)
		want := true
		switch reason {
		case "rejected":
			h.reject = true
		case "lost ACK":
			h.ackLost = true
		case "ACK without effect":
			h.ackOnly = true
		case "verification failed":
			h.failAfterAction = true
		case "lost final save":
			n := 0
			g.save = func(s State) error {
				n++
				if n > 1 {
					return errors.New("disk")
				}
				return nil
			}
			want = false
		}
		emitProbe(t, g, h, confirm, want)
		if m := g.s.member(id); m.Owned || m.Pending != "remove" {
			t.Fatal("false success", reason)
		}
		h.failAfterAction = false
		g = sandbox(t, g.s, h)
		emitProbe(t, g, h, sample(g, "a", startMS+3600000, goodAnswer), false)
		if len(h.calls) != 1 || g.change(Command{Action: "release", ID: id}, 0) == nil {
			t.Fatal("unverified command replayed", reason)
		}
	}
}
func TestFailedAddNeedsHumanReview(t *testing.T) {
	g, h, id, confirm := beforeRemove(t)
	emitProbe(t, g, h, confirm, true)
	h.reject = true
	emitProbe(t, g, h, sample(g, "a", confirm.FinishedMS+1801000, goodAnswer), true)
	if m := g.s.member(id); !m.Owned || m.Status != "isolated" || m.Pending != "add" {
		t.Fatal("unverified release reported success")
	}
	h.reject = false
	g = sandbox(t, g.s, h)
	emitProbe(t, g, h, sample(g, "a", confirm.FinishedMS+4500000, goodAnswer), false)
	if len(h.calls) != 2 {
		t.Fatal("unverified release replayed")
	}
}
func TestDuplicateStaleAndModeBoundary(t *testing.T) {
	s := initial()
	s.Settings.Mode = "monitor"
	h := makeMock()
	g := sandbox(t, s, h)
	first := sample(g, "a", startMS+1000, goodAnswer)
	emitProbe(t, g, h, first, true)
	duplicate := sample(g, "a", startMS+2000, badAnswer)
	duplicate.ID = first.ID
	emitProbe(t, g, h, duplicate, false)
	newer := sample(g, "a", startMS+5010, badAnswer)
	emitProbe(t, g, h, newer, true)
	emitProbe(t, g, h, sample(g, "a", first.StartedMS+2000, badAnswer), false)
	for _, p := range []BackgroundProbe{
		sample(g, "b", startMS-100, goodAnswer),
		{ID: "", AccountID: "b", Model: s.Settings.Model, Effort: "high", StartedMS: startMS + 1, FinishedMS: startMS + 20, Result: grade(goodAnswer)},
		sample(g, "x", startMS+2000, goodAnswer),
	} {
		emitProbe(t, g, h, p, false)
	}
	old := sample(g, "b", startMS+1000, goodAnswer)
	at(g, old.FinishedMS+historyWindowMS+1)
	if g.acceptBackground(context.Background(), h, old) {
		t.Fatal("old event accepted")
	}
	at(g, startMS+500000)
	c := s.Settings
	c.Mode = "auto"
	if err := g.change(Command{Action: "save", Settings: c}, 0); err != nil {
		t.Fatal(err)
	}
	emitProbe(t, g, h, sample(g, "a", startMS+400000, badAnswer), false)
	emitProbe(t, g, h, sample(g, "a", startMS+501000, badAnswer), true)
	if len(g.s.History) != 3 || len(h.calls) != 0 || g.s.Members[0].Status != "suspected" {
		t.Fatal("replayed old probe")
	}
}
func TestTrayStateProtectionAndUI(t *testing.T) {
	h := makeMock()
	g := sandbox(t, initial(), h)
	p := filepath.Join(t.TempDir(), "state.bin")
	if e := writeState(p, g.s); e != nil {
		t.Fatal(e)
	}
	data, _ := os.ReadFile(p)
	if bytes.Contains(data, []byte("example.test")) {
		t.Fatal("plaintext")
	}
	restored, e := openState(p, defaultPort)
	if e != nil || len(restored.Members) != 2 {
		t.Fatal("read back", e)
	}
	api := g.handler("test-ticket")
	for _, c := range []struct {
		uri, auth, origin string
		want              int
	}{
		{"/control", "test-ticket", "", 200}, {"/control", "bad", "", 403}, {"/control", "test-ticket", "http://other.test", 403}, {"/v1/responses", "test-ticket", "", 404},
	} {
		req := httptest.NewRequest("POST", "http://127.0.0.1:17658"+c.uri, strings.NewReader("{\"Action\":\"view\"}"))
		req.Header.Set("X-Guard-Session", c.auth)
		req.Header.Set("Origin", c.origin)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Fatal(w.Code, c.want)
		}
		if c.want == 200 {
			var v State
			if json.Unmarshal(w.Body.Bytes(), &v) != nil || len(v.Members) != 2 || v.Members[0].Source != "" || strings.Contains(w.Body.String(), "alpha@") {
				t.Fatal("UI data")
			}
		}
	}
}
