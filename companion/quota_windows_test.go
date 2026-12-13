package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func startQuotaTest(t *testing.T, g *Guard, read func(context.Context, string) quotaView) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := g.startQuotaReader(ctx, read)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("quota worker did not exit")
		}
	})
}

func quotaSnapshot(t *testing.T, g *Guard, n int) map[string]quotaView {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for time.Now().Before(until) {
		b, err := json.Marshal(g.stateView(g.clockTime().Unix()))
		var v struct{ Quota map[string]quotaView }
		if err != nil || json.Unmarshal(b, &v) != nil || strings.Contains(string(b), "acct-00") || strings.Contains(string(b), "alpha@example.test") {
			t.Fatal("quota projection or privacy failure")
		}
		ready := len(v.Quota) == n
		for _, q := range v.Quota {
			ready = ready && !q.Loading
		}
		if ready {
			return v.Quota
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("quota reader did not settle")
	return nil
}

func sampleQuota(left int) quotaView {
	return quotaView{UpdatedAt: startMS/1000 - 30, Hourly: &quotaWindow{RemainingPercent: &left, WindowMinutes: 300}}
}

func TestQuotaCachedCLIAndUnknown(t *testing.T) {
	g, _, _ := fixtureDesktop(t)
	t.Setenv("CANDY_FIXTURE_EMPTY_QUOTA", "1")
	ctx := context.Background()
	if g.syncRoster(ctx, cockpit{}) == nil {
		t.Fatal("roster")
	}
	// The fixture accepts only 'account quota codex b' (no refresh switch).
	startQuotaTest(t, g, cachedQuota)
	v := quotaSnapshot(t, g, 2)
	a, b := v[g.s.Members[0].ID], v[g.s.Members[1].ID]
	if a.Hourly != nil || a.Weekly != nil || a.UpdatedAt != 0 {
		t.Fatal("read failure must not be 0%")
	}
	if b.Hourly == nil || *b.Hourly.RemainingPercent != 0 || b.Weekly == nil || *b.Weekly.RemainingPercent != 62 || b.Hourly.WindowMinutes != 300 || b.UpdatedAt <= 0 || b.UpdatedAt > time.Now().Unix()+60 {
		t.Fatal("zero, weekly percentage or original timestamp missing")
	}
	if cachedQuota(ctx, "--refresh").Hourly != nil {
		t.Fatal("invalid account accepted")
	}
	t.Log("fixture CLI: missing vs 0%, weekly 62%, source timestamp, no refresh option")
}

func TestQuotaProjectionGuards(t *testing.T) {
	base := startMS / 1000
	n, high, neg := 0, 101, -1
	var q quotaInfo
	q.AccountID, q.Platform, q.Quota.Status = "x", "codex", "available"
	q.Quota.UpdatedAt = (base - 99) * 1000
	q.Quota.Data.Weekly = &quotaWindow{RemainingPercent: &n, ResetAt: (base + 99) * 1000, WindowMinutes: 10080}
	v := q.display("x")
	if v.UpdatedAt != base-99 || v.Hourly != nil || v.Weekly == nil || v.Weekly.ResetAt != base+99 || *v.Weekly.RemainingPercent != 0 {
		t.Fatal("weekly-only projection")
	}
	if q.display("y").Weekly != nil {
		t.Fatal("wrong account")
	}
	q.Platform = "other"
	if q.display("x").Weekly != nil {
		t.Fatal("wrong provider")
	}
	q.Platform = "codex"
	q.Quota.Status = "failed"
	if q.display("x").Weekly != nil {
		t.Fatal("failed status")
	}
	for _, invalid := range []*int{nil, &high, &neg} {
		if displayWindow(&quotaWindow{RemainingPercent: invalid}) != nil {
			t.Fatal("invalid percentage")
		}
	}
	g, h, _, _ := managedSetup(t)
	startQuotaTest(t, g, func(context.Context, string) quotaView { return v })
	got := quotaSnapshot(t, g, 2)
	if got[g.s.Members[0].ID].Stale {
		t.Fatal("unexpected stale")
	}
	at(g, startMS+25*clockHour*1000)
	for _, old := range quotaSnapshot(t, g, 2) {
		if !old.Stale || old.UpdatedAt != v.UpdatedAt {
			t.Fatal("old snapshot relabelled")
		}
	}
	if len(h.calls) > 0 || g.s.Used != 0 {
		t.Fatal("quota check triggered an edit or probe")
	}
}

func TestQuotaFollowsOnlyDispatchedWaves(t *testing.T) {
	g, h, root, original := managedSetup(t)
	prepareMembers(t, g, h, root, 4)
	// Each account has a different read counter. Wait for settled projections
	// rather than assuming any order for the serial cache reader.
	calls := map[string]int{}
	startQuotaTest(t, g, func(_ context.Context, id string) quotaView {
		calls[id]++
		return sampleQuota(90 - calls[id])
	})
	check := func(want ...int) {
		t.Helper()
		v := quotaSnapshot(t, g, len(want))
		for i, m := range g.snapshot().Members {
			row := v[m.ID]
			if row.Hourly == nil || *row.Hourly.RemainingPercent != want[i] || row.UpdatedAt != startMS/1000-30 {
				t.Fatalf("wrong quota on row %d, expected %d", i, want[i])
			}
		}
	}
	check(89, 89, 89, 89)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		g.controller(ctx, h, root)
	}
	if _, e := g.changePlan(ctx, h, root, Command{Action: "preview", Settings: g.s.Settings}); e != nil {
		t.Fatal(e)
	}
	check(89, 89, 89, 89)
	approve(t, g, h, root, g.s.Settings)
	check(88, 88, 89, 89)
	returnGroup(t, g, h, root, startMS+85000, "")
	check(88, 88, 88, 88)
	returnGroup(t, g, h, root, startMS+170000, "")
	next := g.s.Members[0].RegularAt
	runOne(t, g, h, root)
	check(87, 87, 88, 88)
	returnGroup(t, g, h, root, startMS+255000, "acct-000")
	check(87, 87, 88, 88)
	if g.s.Members[0].RegularAt != next || g.automation.Wrong != 0 || g.s.CooldownUntil == 0 || g.s.Manager.Attempts != 6 || len(h.calls) != 0 {
		t.Fatal("changed grading, billing, cooldown or cadence")
	}
	if err := g.change(Command{Action: "sync"}, g.clockTime().Unix()); err != nil {
		t.Fatal(err)
	}
	g.controller(ctx, h, root)
	check(86, 86, 87, 87)
	at(g, (next-1)*1000)
	g.controller(ctx, h, root)
	check(86, 86, 87, 87)
	at(g, next*1000)
	g.controller(ctx, h, root)
	if !g.s.Manager.Enabled || g.s.Manager.OneShot || len(g.s.Manager.Targets) != 2 {
		t.Fatal("timer did not fire for just the two due members")
	}
	check(85, 85, 87, 87)
	if err := g.stopPlan(ctx); err != nil {
		t.Fatal(err)
	}
	requireFile(t, filepath.Join(root, rulesName), original)
	t.Log("4 members: roster once; idle/preview 0 reads; auto 2+2; manual 2 then 429; no reads of canceled lanes; explicit sync 4; 6h timer 2 due members only")
}

func TestQuotaLateReadDoesNotCrossBinding(t *testing.T) {
	g, h, _, _ := managedSetup(t)
	started := make(chan struct{})
	release := make(chan struct{})
	first := true
	startQuotaTest(t, g, func(ctx context.Context, id string) quotaView {
		if id == "a" && first {
			first = false
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return sampleQuota(0)
		}
		return sampleQuota(71)
	})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("read not started")
	}
	h.labels[0].Email = "other@example.test"
	if g.syncRoster(context.Background(), h) == nil {
		t.Fatal("rebind")
	}
	id := g.snapshot().Members[0].ID
	close(release)
	v := quotaSnapshot(t, g, 2)
	if v[id].Hourly == nil || *v[id].Hourly.RemainingPercent != 71 {
		t.Fatal("old binding visible")
	}
	before := g.snapshot()
	if err := g.change(Command{Action: "sync"}, g.clockTime().Unix()); err != nil {
		t.Fatal(err)
	}
	g.syncRoster(context.Background(), h)
	quotaSnapshot(t, g, 2)
	if !reflect.DeepEqual(before, g.snapshot()) {
		t.Fatal("cached quota altered persisted state")
	}
}

func TestQuotaRealCachedMetadata(t *testing.T) {
	if os.Getenv("CANDYGUARD_READ_ROSTER") != "1" {
		t.Skip("opt-in: cached CLI reads only")
	}
	g := newGuard(initial(), defaultPort, func(State) error { return nil })
	if g.syncRoster(context.Background(), cockpit{}) == nil {
		t.Fatal("sync")
	}
	before := g.snapshot()
	n := 0
	for _, m := range before.Members {
		if m.Eligible {
			n++
		}
	}
	startQuotaTest(t, g, cachedQuota)
	v := quotaSnapshot(t, g, n)
	hourly, weekly, stamp := 0, 0, 0
	for _, q := range v {
		if q.Hourly != nil {
			hourly++
		}
		if q.Weekly != nil {
			weekly++
		}
		if q.UpdatedAt > 0 {
			stamp++
		}
	}
	if !reflect.DeepEqual(before, g.snapshot()) {
		t.Fatal("display changed saved state")
	}
	t.Logf("read only: matched=%d short=%d weekly=%d original timestamps=%d", n, hourly, weekly, stamp)
}
