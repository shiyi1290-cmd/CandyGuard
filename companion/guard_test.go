package main

import (
	"strings"
	"testing"
	"time"
)

func TestStructuredAnswers(t *testing.T) {
	for _, c := range []struct{ v, want string }{
		{goodAnswer, "通过"}, {badAnswer, "答错"}, {"21", "格式告警"}, {goodAnswer + badAnswer, "结论冲突"},
		{"因此最少 23 颗。" + goodAnswer, "结论冲突"},
		{"所以答案是 21 颗，12颗五角星，9颗圆形。" + goodAnswer, "通过"},
		{strings.Replace(goodAnswer, "21", "null", 1), "格式告警"},
		{strings.Replace(goodAnswer, "21", "21,\"min_total\":23", 1), "格式告警"},
	} {
		if got := grade(c.v); got.Kind != c.want {
			t.Errorf("expected %s got %v", c.want, got)
		}
	}
}
func fixture(now int64) State {
	s := initial()
	s.Settings.Mode = "auto"
	s.Members = []Member{{ID: "a", Name: "A", Eligible: true, GoodAt: now, Status: "normal"}, {ID: "b", Name: "B", Eligible: true, GoodAt: now, Status: "normal"}}
	return s
}
func TestTwoErrorsAndRecovery(t *testing.T) {
	now := time.Now().Unix()
	s := fixture(now)
	a := &s.Members[0]
	s.grade(a, grade(badAnswer), now)
	if a.Status != "suspected" || a.Next != now+300 {
		t.Fatal("first invalid answer")
	}
	s.grade(a, other("HTTP 429"), now+300)
	if a.Status != "suspected" || !a.allowed() {
		t.Fatal("rate limit counted as failure")
	}
	s.grade(a, grade(badAnswer), now+600)
	if a.allowed() || a.Next != now+2400 {
		t.Fatal("quarantine")
	}
	for i, d := range []int64{3600, 7200, 14400, 14400} {
		at := a.Next
		s.grade(a, grade(badAnswer), at)
		if a.Next-at != d {
			t.Errorf("backoff step %d", i)
		}
	}
	at := a.Next
	s.grade(a, grade(goodAnswer), at)
	if !a.allowed() || a.Status != "observing" || a.ObserveUntil != at+7200 {
		t.Fatal("recovery")
	}
	s.grade(a, grade(badAnswer), at+100)
	if a.Status != "isolated" {
		t.Fatal("relapse")
	}
}
func TestProtectLastAndMonitor(t *testing.T) {
	now := time.Now().Unix()
	for _, mode := range []string{"manual", "monitor", "auto"} {
		s := fixture(now)
		s.Settings.Mode = mode
		if mode == "auto" {
			s.Members[1].Paused = true
		}
		for i := 0; i < 2; i++ {
			s.grade(&s.Members[0], grade(badAnswer), now+int64(i)*300)
		}
		if !s.Members[0].allowed() {
			t.Fatal(mode)
		}
	}
}
func TestThreeFailuresOpenBreakerAcrossRestart(t *testing.T) {
	now := time.Now().Unix()
	s := fixture(now)
	s.Members = append(s.Members, Member{ID: "c", Eligible: true, Status: "normal", GoodAt: now}, Member{ID: "d", Eligible: true, Status: "normal", GoodAt: now})
	for i := 0; i < 3; i++ {
		s.grade(&s.Members[i], grade(badAnswer), now+int64(i))
	}
	if s.BreakerUntil != now+breakerWindow+2 {
		t.Fatal("no breaker")
	}
	g := newGuard(s, defaultPort, func(State) error { return nil })
	g.s.grade(&g.s.Members[0], grade(badAnswer), now+confirmDelay)
	if g.s.Members[0].Status == "isolated" {
		t.Fatal("ignored breaker")
	}
}
func TestSimulation(t *testing.T) {
	lines := demo()
	if len(lines) != 3 || !strings.HasSuffix(lines[0], "A + B") || !strings.HasSuffix(lines[1], "B") || !strings.HasSuffix(lines[2], "A + B") {
		t.Fatal(lines)
	}
}
