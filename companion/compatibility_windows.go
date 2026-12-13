//go:build candyguard_check

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// This file is excluded from normal builds. The optional checker uses the
// same readers as the published app, without starting its tray or workers.
func init() {
	if testing.Testing() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	r := checkCockpit(ctx, userDataRoot())
	if cli := findCLI(); cli != "" {
		// Inspect command names without ever invoking add or remove.
		child, stop := context.WithTimeout(ctx, 4*time.Second)
		cmd := exec.CommandContext(child, cli, "api-service", "--help")
		cmd.Dir = filepath.Dir(cli)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		stop()
		if err == nil && memberCommands(string(out)) {
			r.add(true, "成员命令", "帮助中列有 members、add 和 remove")
		} else {
			r.add(false, "成员命令", "无法从原版帮助中识别所需命令")
		}
	}
	cancel()
	if len(os.Args) == 2 && os.Args[1] == "--report" {
		fmt.Println(r.text())
	} else {
		icon := uintptr(0x40)
		if r.pending {
			icon = 0x30
		}
		user.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(ptr(r.text()))),
			uintptr(unsafe.Pointer(ptr("糖果守护 · Cockpit 兼容检查"))), icon)
	}
	if r.pending {
		os.Exit(1)
	}
	os.Exit(0)
}

func memberCommands(help string) bool {
	need := map[string]bool{"members": true, "add": true, "remove": true}
	for _, line := range strings.Split(help, "\n") {
		if parts := strings.Fields(line); len(parts) > 0 {
			delete(need, parts[0])
		}
	}
	return len(need) == 0
}

type checkReport struct {
	lines   []string
	pending bool
}

func (r *checkReport) add(ok bool, label, detail string) {
	state := "通过"
	if !ok {
		r.pending = true
		state = "待核对"
	}
	r.lines = append(r.lines, fmt.Sprintf("【%s】%s：%s", state, label, detail))
}

func (r checkReport) text() string {
	footer := "只读检查通过。请先用「仅监测」确认结果，再开启自动处理。"
	if r.pending {
		footer = "有项目待核对。请先暂停自动处理，确认 Cockpit 和 API 服务已开启后再检查。"
	}
	return strings.Join(r.lines, "\r\n") + "\r\n\r\n" + footer +
		"\r\n本次未发题，也未测试实际移出、加回或写入任务。"
}

func checkCockpit(ctx context.Context, root string) checkReport {
	var result checkReport
	if findCLI() == "" {
		result.add(false, "原版命令行", "未在支持的安装目录找到 Cockpit CLI")
		return result
	}
	pool, accounts, err := roster(ctx)
	if err != nil {
		result.add(false, "API 成员", "原版未响应或列表格式已变化")
	} else {
		s := initial()
		mergePool(&s, pool, accounts, time.Now().Unix())
		active := activeMembers(s.Members)
		result.add(len(active) > 0, "API 成员", fmt.Sprintf("共 %d 个，能匹配 %d 个普通成员", len(pool), len(active)))
		if len(active) > 0 {
			found := 0
			for _, m := range active {
				if ctx.Err() != nil {
					break
				}
				q := cachedQuota(ctx, m.Account)
				if q.Hourly != nil || q.Weekly != nil {
					found++
				}
			}
			result.add(found == len(active), "额度缓存", fmt.Sprintf("可读取 %d/%d，未刷新额度", found, len(active)))
		}
	}
	if root == "" {
		result.add(false, "本机数据", "未识别原版数据目录")
		return result
	}
	var cfg poolRules
	switch {
	case readDocument(filepath.Join(root, "codex_local_access.json"), 16<<20, &cfg) != nil || cfg.AccountIDs == nil:
		result.add(false, "账号池", "未找到配置或结构不匹配")
	case !cfg.Enabled:
		result.add(false, "账号池", "API 服务未开启")
	case err != nil || !samePool(cfg, pool):
		result.add(false, "账号池", "配置和命令行返回的成员不一致，请稍后重试")
	default:
		result.add(true, "账号池", "配置与原版成员一致")
	}
	if _, e := readRules(root); e != nil {
		result.add(false, "唤醒任务", "规则未初始化、读取失败或格式已变化")
	} else {
		result.add(true, "唤醒任务", "可以解析原版规则")
	}
	// Compile the exact column projections without selecting any stored reply.
	for _, db := range []struct{ label, name, sql string }{
		{"调度库", runDBName, "SELECT task_id,1,payload FROM task_runs WHERE 0"},
		{"检测记录", historyName, "SELECT id,timestamp,payload FROM history WHERE scope='codex' AND 0 ORDER BY timestamp,sequence"},
	} {
		path := filepath.Join(root, db.name)
		if fi, e := os.Lstat(path); e != nil || !fi.Mode().IsRegular() {
			result.add(false, db.label, "未找到可读的原版数据库，可能尚未初始化")
		} else if _, e := queryHistory(ctx, path, db.sql); e != nil {
			result.add(false, db.label, "暂时无法读取或表结构已变化")
		} else {
			result.add(true, db.label, "所需字段可读取")
		}
	}
	return result
}

func samePool(cfg poolRules, rows []discovery) bool {
	if len(cfg.AccountIDs) != len(rows) {
		return false
	}
	ids := make(map[string]bool, len(rows))
	for _, m := range rows {
		if m.Account == "" || m.Mode == "" || ids[m.Account] {
			return false
		}
		ids[m.Account] = true
	}
	for _, id := range cfg.AccountIDs {
		if !ids[id] {
			return false
		}
		delete(ids, id)
	}
	return true
}
