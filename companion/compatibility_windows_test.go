//go:build candyguard_check

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompatibilityReadOnly(t *testing.T) {
	_, root, original := fixtureDesktop(t)
	for _, src := range []struct{ name, query string }{
		{historyName, "CREATE TABLE history(id TEXT, timestamp INTEGER, payload TEXT, scope TEXT, sequence INTEGER);"},
		{runDBName, "CREATE TABLE task_runs(task_id TEXT PRIMARY KEY, payload TEXT);"},
	} {
		dir, exec := contractDB(t, src.name)
		exec(src.query)
		b, err := os.ReadFile(filepath.Join(dir, src.name))
		if err != nil {
			t.Fatal(err)
		}
		putFixture(t, filepath.Join(root, src.name), b)
	}
	path := filepath.Join(root, "codex_local_access.json")
	one := []byte(`{"enabled":true,"accountIds":["b"]}`)
	putFixture(t, path, one)
	ctx := context.Background()
	check := checkCockpit(ctx, root)
	if check.pending || strings.Contains(check.text(), "@") || strings.Contains(check.text(), root) || !strings.Contains(check.text(), "1/1") {
		t.Fatal("read-only fixture", check.text())
	}
	requireFile(t, path, one)
	requireFile(t, filepath.Join(root, rulesName), original)
	damaged := []byte(`{"enabled":true,"jobsV2":[]}`)
	putFixture(t, filepath.Join(root, rulesName), damaged)
	putFixture(t, filepath.Join(root, historyName), []byte("different format"))
	check = checkCockpit(ctx, root)
	if !check.pending || !strings.Contains(check.text(), "【待核对】唤醒任务") || !strings.Contains(check.text(), "【待核对】检测记录") {
		t.Fatal("failed to detect format change")
	}
	requireFile(t, path, one)
	requireFile(t, filepath.Join(root, rulesName), damaged)
	if samePool(poolRules{AccountIDs: []string{"b", "b"}}, []discovery{{Account: "a", Mode: "codex"}, {Account: "b", Mode: "codex"}}) {
		t.Fatal("duplicate replacing another member")
	}
}

func TestCompatibilityNoCLI(t *testing.T) {
	empty := t.TempDir()
	for _, key := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
		t.Setenv(key, empty)
	}
	r := checkCockpit(context.Background(), empty)
	if !r.pending || !strings.Contains(r.text(), "未在支持的安装目录找到") {
		t.Fatal("missing CLI")
	}
}

func TestCompatibilityCommandNames(t *testing.T) {
	if !memberCommands("Commands:\r\n  members  \r\n  add    添加成员\r\n  remove  \r\n") ||
		memberCommands("  members\n  add\n  delete   replaces remove\n") ||
		memberCommands("  members\n  add\n  remove-all\n") {
		t.Fatal("unexpected CLI compatibility result")
	}
}
