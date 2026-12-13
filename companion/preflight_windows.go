package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A projection of *only* the membership and routing fields. The key strings
// are neither parsed into Go values nor passed through to the companion.
type poolScope struct {
	AccountIDs, PriorityAccountIDs []string
	PreferredAccountID             string
}
type policyEntry struct{ AccountID string }
type poolRules struct {
	Enabled                                                                                                                                                                                                     bool
	AccountIDs, PausedAccountIDs, QualityQuarantinedAccountIDs, ImageGenerationAccountIDs                                                                                                                       []string
	APIKeys, AccountPools                                                                                                                                                                                       []poolScope
	BoundOAuthAccountID                                                                                                                                                                                         string
	CustomRoutingRules, AccountModelRules                                                                                                                                                                       []policyEntry
	OfficialAccountBindings, OfficialAccountSourceIDs, ImageGenerationAccountPolicies, ImageGenerationAccountModels, AccountQuotaFloors, AccountSpeeds, AccountConcurrencyLimits, ChatgptPlanCodexImagePolicies map[string]json.RawMessage
	CapabilityFallback                                                                                                                                                                                          struct {
		AccountIDs []string
		Overrides  []policyEntry
	}
	MultiAgent struct{ CompatModels []policyEntry }
}

func (r poolRules) assess(op string, m Member, all []Member) error {
	if op != "add" && op != "remove" || m.Account == "" || m.Account != m.Source || m.Mode != "codex" || m.Pending != "" || m.Paused || !m.Eligible {
		return errors.New("无法核实原版账号状态")
	}
	if r.AccountIDs == nil {
		return errors.New("原版账号池格式不兼容")
	}
	// The UI can lag behind the desktop. Require the CLI and on-disk views to agree.
	current := make(map[string]bool)
	for _, x := range all {
		if x.Pending != "" {
			return errors.New("其他操作待核实")
		}
		if !x.Owned {
			current[x.Account] = x.Paused
		}
	}
	if len(current) != len(r.AccountIDs) {
		return errors.New("成员列表正在变化")
	}
	for _, id := range r.AccountIDs {
		p, ok := current[id]
		if !ok || (slices.Contains(r.PausedAccountIDs, id) || slices.Contains(r.QualityQuarantinedAccountIDs, id)) != p {
			return errors.New("成员列表正在变化")
		}
		delete(current, id)
	}
	if op == "add" {
		if !m.Owned || slices.Contains(r.AccountIDs, m.Account) {
			return errors.New("此成员不是由守护移出的账号")
		}
		return nil
	}
	if !r.Enabled || m.Owned || len(r.AccountIDs) < 2 || !slices.Contains(r.AccountIDs, m.Account) {
		return errors.New("API 服务未启用，或没有其他成员")
	}
	if !hasOtherMember(m, all) {
		return errors.New("没有其他可用的普通成员，保留当前账号")
	}
	id := m.Account
	for _, entries := range [][]poolScope{r.APIKeys, r.AccountPools} {
		for _, x := range entries {
			if slices.Contains(x.AccountIDs, id) || slices.Contains(x.PriorityAccountIDs, id) || x.PreferredAccountID == id {
				return errors.New("有绑定的客户端 Key、优先账号或命名池，保留成员")
			}
		}
	}
	for _, entries := range [][]policyEntry{r.CustomRoutingRules, r.AccountModelRules, r.CapabilityFallback.Overrides, r.MultiAgent.CompatModels} {
		for _, x := range entries {
			if x.AccountID == id {
				return errors.New("存在单账号路由或模型策略，保留成员")
			}
		}
	}
	for _, mapping := range []map[string]json.RawMessage{r.OfficialAccountBindings, r.OfficialAccountSourceIDs, r.ImageGenerationAccountModels, r.ImageGenerationAccountPolicies, r.AccountQuotaFloors, r.AccountConcurrencyLimits, r.AccountSpeeds, r.ChatgptPlanCodexImagePolicies} {
		if _, ok := mapping[id]; ok {
			return errors.New("存在账号级额度、授权或服务配置，保留成员")
		}
	}
	if r.BoundOAuthAccountID == id {
		return errors.New("绑定 OAuth 账号，保留成员")
	}
	if slices.Contains(r.ImageGenerationAccountIDs, id) {
		return errors.New("用于图像生成，保留成员")
	}
	if slices.Contains(r.CapabilityFallback.AccountIDs, id) {
		return errors.New("配置了能力回退，保留成员")
	}
	return nil
}

type quotaInfo struct {
	AccountID, Platform string
	Quota               struct {
		Status    string
		UpdatedAt int64
		Data      struct{ Hourly, Weekly *quotaWindow }
	}
}
type quotaWindow struct {
	RemainingPercent *int
	WindowMinutes    int
	ResetAt          int64
}

func (q quotaInfo) canServe(account string, now int64, floor json.RawMessage) bool {
	if account == "" || q.AccountID != account || q.Quota.Status != "available" {
		return false
	}
	updated := quotaSeconds(q.Quota.UpdatedAt)
	if updated <= 0 || updated > now+60 || now-updated > 24*clockHour {
		return false
	}
	limits := struct{ HourlyPercent, WeeklyPercent int }{}
	if len(floor) > 0 {
		if e := json.Unmarshal(floor, &limits); e != nil {
			var legacy int
			if json.Unmarshal(floor, &legacy) != nil {
				return false
			}
			limits.HourlyPercent = legacy
			limits.WeeklyPercent = legacy
		}
	}
	windows := q.Quota.Data
	enough := func(w *quotaWindow, minimum int) bool {
		if w == nil {
			return minimum == 0
		}
		return minimum >= 0 && minimum < 100 && w.RemainingPercent != nil && *w.RemainingPercent <= 100 && *w.RemainingPercent > minimum+5
	}
	return (windows.Hourly != nil || windows.Weekly != nil) && enough(windows.Hourly, limits.HourlyPercent) && enough(windows.Weekly, limits.WeeklyPercent)
}
func (h cockpit) preflight(ctx context.Context, op string, m Member, all []Member) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	root := userDataRoot()
	if h.root != "" && !strings.EqualFold(root, h.root) {
		return errors.New("原版数据目录已变化，暂不变更成员")
	}
	var settings poolRules
	if root == "" || readDocument(filepath.Join(root, "codex_local_access.json"), 16<<20, &settings) != nil {
		return errors.New("无法核对原版的账号池策略")
	}
	if err := settings.assess(op, m, all); err != nil {
		return err
	}
	if h.wavePlan != nil {
		if _, err := verifiedWave(root, *h.wavePlan, h.cfg); err != nil || !slices.Contains(h.wavePlan.Targets, m.Source) {
			return errors.New("并发检测任务已更改，暂不变更成员")
		}
	} else if h.proof != "" {
		current, status := matchRule(root, h.cfg, all)
		if !status.Ready || ruleProof(current) != h.proof || !slices.Contains(current.AccountIDs, m.Source) {
			return errors.New("唤醒任务已更改，请重新核实")
		}
	}
	if op == "add" {
		return nil
	}
	if h.manual {
		// Manual removal requires a confirmed membership and a non-paused
		// fallback, but no previous model call or passing probe.
		return nil
	}
	if h.proof == "" {
		return errors.New("缺少自动任务依据")
	}
	// No --refresh: consult the cached quota only. Lack of evidence must not
	// turn a previously successful but exhausted backup into a live fallback.
	now := time.Now().Unix()
	timeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, x := range all {
		if x.ID == m.ID || !x.allowed() || x.GoodAt <= 0 || x.GoodAt > now || x.GoodAt < now-24*clockHour ||
			(x.Status != "normal" && x.Status != "observing") || x.Account == "" || strings.HasPrefix(x.Account, "-") {
			continue
		}
		var q quotaInfo
		if cliJSON(timeout, &q, "account", "quota", "codex", x.Account) && q.canServe(x.Account, now, settings.AccountQuotaFloors[x.Account]) {
			return nil
		}
		if timeout.Err() != nil {
			break
		}
	}
	return errors.New("没有核实到额度充足且检测通过的备用账号，保留当前成员")
}
