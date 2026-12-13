package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type serviceMember struct {
	AccountID, SourceAccountID, Mode string
	Paused                           bool
}
type accountLabel struct{ ID, Name, Email string }
type discovery struct {
	ID, Label, Mode        string
	Account, Source, Email string
	Paused                 bool
}

// Identity is based on Cockpit member+source IDs, never names, row order or an email.
func discover(pool []serviceMember, labels []accountLabel) ([]discovery, error) {
	names := map[string]string{}
	emails := map[string]string{}
	hits := map[string]int{}
	for _, a := range labels {
		v := strings.TrimSpace(a.Email)
		emails[a.ID] = v
		hits[strings.ToLower(v)]++
		if v == "" {
			v = strings.TrimSpace(a.Name)
		}
		if k := strings.LastIndex(v, "@"); k >= 0 {
			local := []rune(v[:k])
			if len(local) > 2 {
				local = local[:2]
			}
			v = string(local) + "•••" + v[k:]
		}
		names[a.ID] = v
	}
	seen := map[string]bool{}
	out := make([]discovery, 0, len(pool))
	for _, m := range pool {
		if m.AccountID == "" || seen[m.AccountID] {
			return nil, errors.New("成员标识无效或重复")
		}
		seen[m.AccountID] = true
		src := m.SourceAccountID
		if src == "" {
			src = m.AccountID
		}
		dig := sha256.Sum256([]byte(m.AccountID + "\x00" + src + "\x00" + m.Mode))
		id := hex.EncodeToString(dig[:12])
		label := names[src]
		if label == "" {
			label = "Codex"
		}
		email := emails[src]
		if hits[strings.ToLower(email)] != 1 || !strings.Contains(email, "@") {
			email = ""
		}
		out = append(out, discovery{id, label + " · " + id[:5], m.Mode, m.AccountID, src, email, m.Paused})
	}
	return out, nil
}

func findCLI() string {
	for _, root := range []string{os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if !filepath.IsAbs(root) {
			continue
		}
		p := filepath.Join(root, "Cockpit Tools", "cockpit-cli-bundled.exe")
		if st, e := os.Stat(p); e == nil && st.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

func cliJSON(ctx context.Context, out any, args ...string) bool {
	cli := findCLI()
	if cli == "" {
		return false
	}
	timeout := 6 * time.Second
	if len(args) == 3 && args[0] == "api-service" && (args[1] == "add" || args[1] == "remove") {
		timeout = 22 * time.Second // the gateway reload is part of the acknowledgement
	}
	child, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(child, cli, append([]string{"--json"}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Dir = filepath.Dir(cli)
	cmd.Env = []string{}
	for _, v := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(v), "COCKPIT_TOOLS_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "COCKPIT_TOOLS_PROFILE=prod")
	cmd.WaitDelay = time.Second
	b, e := cmd.Output()
	return e == nil && len(b) < 8<<20 && json.Unmarshal(b, out) == nil
}

func roster(ctx context.Context) ([]discovery, []accountLabel, error) {
	var pool []serviceMember
	var labels []accountLabel
	if !cliJSON(ctx, &pool, "api-service", "members") || pool == nil {
		return nil, nil, fmt.Errorf("无法同步 API 成员，请确认原版 Cockpit 已启动")
	}
	if !cliJSON(ctx, &labels, "account", "list", "codex") || labels == nil {
		return nil, nil, errors.New("无法读取 Codex 账号列表")
	}
	rows, e := discover(pool, labels)
	return rows, labels, e
}
func membersCLI(ctx context.Context) ([]discovery, error) { rows, _, e := roster(ctx); return rows, e }
