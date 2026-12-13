package main

// An isolated copy of the test executable plays the bundled Cockpit CLI.
// No command in this test is allowed to resolve to the installed application.
import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("CANDY_TEST_FIXTURE_ONLY") == "1" && len(os.Args) > 1 && os.Args[1] == "--json" {
		os.Exit(runFixtureCLI())
	}
	os.Exit(m.Run())
}

func runFixtureCLI() int {
	base := os.Getenv("USERPROFILE")
	bin, e := os.Executable()
	if e != nil || base == "" || os.Getenv("LOCALAPPDATA") != base || filepath.Dir(bin) != filepath.Join(base, "Cockpit Tools") || os.Getenv("COCKPIT_TOOLS_PROFILE") != "prod" {
		return 9
	}
	if os.Getenv("CANDY_FIXTURE_COUNT") == "1" {
		f, err := os.OpenFile(filepath.Join(base, "calls.count"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return 7
		}
		_, err = f.Write([]byte{1})
		if f.Close() != nil || err != nil {
			return 7
		}
	}
	path := filepath.Join(base, ".cockpit_tools", "codex_local_access.json")
	type filePool struct {
		Enabled                                                    bool
		AccountIDs, PausedAccountIDs, QualityQuarantinedAccountIDs []string
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return 8
	}
	var p filePool
	if json.Unmarshal(data, &p) != nil {
		return 8
	}
	emit := func(x any) int {
		if json.NewEncoder(os.Stdout).Encode(x) != nil {
			return 6
		}
		return 0
	}
	members := func() []map[string]any {
		a := []map[string]any{}
		for _, id := range p.AccountIDs {
			manual := slices.Contains(p.PausedAccountIDs, id)
			quarantine := slices.Contains(p.QualityQuarantinedAccountIDs, id)
			a = append(a, map[string]any{"accountId": id, "sourceAccountId": id, "mode": "codex", "paused": manual || quarantine, "manualPaused": manual, "qualityQuarantined": quarantine})
		}
		return a
	}
	switch strings.Join(os.Args[2:], " ") {
	case "api-service members":
		return emit(members())
	case "account list codex":
		return emit([]map[string]string{{"id": "a", "email": "alpha@example.test"}, {"id": "b", "email": "bravo@example.test"}})
	case "account quota codex b":
		left := 79
		if os.Getenv("CANDY_FIXTURE_EMPTY_QUOTA") == "1" {
			left = 0
		}
		return emit(map[string]any{"platform": "codex", "accountId": "b", "quota": map[string]any{"status": "available", "updatedAt": time.Now().UnixMilli(), "data": map[string]any{"hourly": map[string]int{"remainingPercent": left, "windowMinutes": 300}, "weekly": map[string]int{"remainingPercent": 62, "windowMinutes": 10080}}}})
	case "api-service remove a", "api-service add a":
		op := os.Args[3]
		response := map[string]any{}
		if op == "remove" {
			response["removedAccountIds"] = []string{}
			if i := slices.Index(p.AccountIDs, "a"); i >= 0 {
				p.AccountIDs = slices.Delete(p.AccountIDs, i, i+1)
				response["removedAccountIds"] = []string{"a"}
			}
		} else {
			response["addedAccountIds"] = []string{}
			response["skippedAccounts"] = []any{}
			if os.Getenv("CANDY_FIXTURE_SKIPPED") == "1" {
				response["skippedAccounts"] = []any{map[string]string{"accountId": "a", "reason": "not_found"}}
			} else if !slices.Contains(p.AccountIDs, "a") {
				p.AccountIDs = append(p.AccountIDs, "a")
				response["addedAccountIds"] = []string{"a"}
			}
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal(data, &doc) != nil {
			return 8
		}
		doc["accountIds"], _ = json.Marshal(p.AccountIDs)
		b, e := json.Marshal(doc)
		if e != nil || os.WriteFile(path, b, 0600) != nil {
			return 5
		}
		response["members"] = members()
		return emit(response)
	default:
		return 4
	}
}

func TestIsolatedCLIAndSQLite(t *testing.T) {
	profile := t.TempDir()
	dir := filepath.Join(profile, ".cockpit_tools")
	binDir := filepath.Join(profile, "Cockpit Tools")
	for _, d := range []string{binDir, dir} {
		if e := os.Mkdir(d, 0700); e != nil {
			t.Fatal(e)
		}
	}
	fixture := filepath.Join(binDir, "cockpit-cli-bundled.exe")
	testexe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(testexe)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(fixture, b, 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("CANDY_TEST_FIXTURE_ONLY", "1")
	t.Setenv("USERPROFILE", profile)
	t.Setenv("LOCALAPPDATA", profile)
	if findCLI() != fixture || userDataRoot() != dir {
		t.Fatal("expected fixture root")
	}
	path := filepath.Join(dir, "codex_local_access.json")
	if e = os.WriteFile(path, []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"]}"), 0600); e != nil {
		t.Fatal(e)
	}
	now := time.Now().UnixMilli()
	s := initial()
	s.Settings.Mode = "auto"
	rule := fixtureRules(t, dir, s.Settings, func(r *rule) { r.CreatedAt = now/1000 - 12000; r.UpdatedAt = r.CreatedAt })
	f := now - 7200000
	rows := []historyRow{
		fakeRow(t, rule, "b", goodAnswer, f+700),
		fakeRow(t, rule, "a", badAnswer, f+1200),
		fakeRow(t, rule, "a", badAnswer, f+3601200),
		fakeRow(t, rule, "b", goodAnswer, f+3601700),
		fakeRow(t, rule, "a", goodAnswer, f+7200000),
	}
	db := tempHistory(t, rows)
	contents, e := os.ReadFile(filepath.Join(db, historyName))
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, historyName), contents, 0600); e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	file := filepath.Join(profile, "test.bin")
	makeGuard := func(s State, ts int64) *Guard {
		g := newGuard(s, defaultPort, func(s State) error { return writeState(file, s) })
		g.startedMS = ts
		at(g, ts)
		if g.syncRoster(ctx, cockpit{}) == nil {
			t.Fatal("fake CLI failed")
		}
		return g
	}
	g := makeGuard(s, f)
	assertPool := func(expected ...string) {
		var x poolRules
		if readDocument(path, 4096, &x) != nil || !reflect.DeepEqual(x.AccountIDs, expected) {
			t.Fatalf("wrong mock pool: %v expected %v decisions=%v", x.AccountIDs, expected, g.s.History)
		}
	}
	run := func(ms int64) {
		if findCLI() != fixture || userDataRoot() != dir {
			t.Fatal("not isolated")
		}
		at(g, ms)
		g.pollBackground(ctx, cockpit{})
		if !g.background.Ready {
			t.Fatal(g.background.Message)
		}
	}
	run(f + 2000)
	assertPool("a", "b")
	run(f + 3602200)
	assertPool("b")
	stored, e := openState(file, defaultPort)
	if e != nil {
		t.Fatal(e)
	}
	g = makeGuard(stored, f+3603000)
	run(now + 1000)
	assertPool("b", "a")
	if !slices.ContainsFunc(g.s.Members, func(m Member) bool { return m.Account == "a" && m.Status == "observing" && !m.Owned }) {
		t.Fatal("not observing")
	}
	t.Log("mock CLI + Windows SQLite + encrypted restart: [a b] -> [b] -> [b a]; no UI or real account writes")
}
func TestQuotaThresholds(t *testing.T) {
	now := time.Now().Unix()
	remaining := 42
	var q quotaInfo
	q.AccountID = "a"
	q.Quota.UpdatedAt = now
	q.Quota.Status = "available"
	q.Quota.Data.Hourly = &quotaWindow{RemainingPercent: &remaining}
	if !q.canServe("a", now, nil) || q.canServe("other", now, nil) {
		t.Fatal("identity/availability")
	}
	for _, n := range []int{0, 1, 5, 101} {
		remaining = n
		if q.canServe("a", now, nil) {
			t.Fatal(fmt.Sprintf("accepted bad headroom %d", remaining))
		}
	}
	remaining = 12
	if q.canServe("a", now, json.RawMessage("{\"hourlyPercent\":8}")) {
		t.Fatal("quota floor")
	}
	if q.canServe("a", now+25*3600, nil) {
		t.Fatal("stale")
	}
	q.Quota.Status = "failed"
	if q.canServe("a", now, nil) {
		t.Fatal("failed")
	}
}
func TestTrayShowsNoNames(t *testing.T) {
	g := sandbox(t, initial(), makeMock())
	g.s.History = []Event{{Name: "should-not-appear", At: 1730000000, Result: "答错", Decision: "已从 API 服务移出"}}
	tip, note, ts := summary(g, 1729999999)
	if ts != 1730000000 || note == "" || strings.Contains(tip+note, "should-not-appear") {
		t.Fatal("tray message")
	}
	if _, again, _ := summary(g, ts); again != "" {
		t.Fatal("repeated notification")
	}
}
