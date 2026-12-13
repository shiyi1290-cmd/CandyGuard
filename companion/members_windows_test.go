package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestMemberFilter(t *testing.T) {
	pool := []serviceMember{{"m1", "s", "codex", true}, {"m2", "q", "codex", false}}
	list := []accountLabel{{"s", "Example", "first@example.test"}, {"not-in-pool", "Other", "other@example.test"}}
	rows, e := discover(pool, list)
	if e != nil || len(rows) != 2 || !rows[0].Paused || rows[1].Paused || strings.Contains(rows[0].Label, "first@") || strings.Contains(rows[1].Label, "other") {
		t.Fatal("pool filter")
	}
	pool[0], pool[1] = pool[1], pool[0]
	reordered, _ := discover(pool, nil)
	if rows[0].ID != reordered[1].ID {
		t.Fatal("identity changed with ordering")
	}
	if _, e := discover([]serviceMember{pool[0], pool[0]}, nil); e == nil {
		t.Fatal("duplicate accepted")
	}
}
func TestLocalRoster(t *testing.T) {
	if os.Getenv("CANDYGUARD_READ_ROSTER") != "1" {
		t.Skip("explicit read-only check only")
	}
	entries, e := membersCLI(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	p := 0
	for _, a := range entries {
		if a.Paused {
			p++
		}
	}
	t.Logf("official API members=%d paused=%d", len(entries), p)
}
