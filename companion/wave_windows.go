package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const peerName = "CandyGuard · 2"
const ratePause = 30 * time.Minute

var (
	errInactiveJob = errors.New("本组任务被暂停或删除，已停止检测，不会自动重建")
	errCooling     = errors.New("收到 HTTP 429，已暂停新检测，不自动重试。请核实额度与限流状态")
)

type jobReceipt struct{ id, proof, name string }

func (p dispatchPlan) receipts() []jobReceipt {
	var jobs []jobReceipt
	if p.ID != "" {
		jobs = append(jobs, jobReceipt{p.ID, p.Proof, taskName})
	}
	if p.PeerID != "" {
		jobs = append(jobs, jobReceipt{p.PeerID, p.PeerProof, peerName})
	}
	return jobs
}
func (d taskDoc) containsReceipt(p dispatchPlan) bool {
	for _, r := range d.tasks {
		if r.ID == p.ID || r.ID == p.PeerID {
			return true
		}
	}
	return false
}

// Check each physical task independently. A matching display name or a
// successful result for the wrong account does not confer ownership.
func (d taskDoc) wave(p dispatchPlan) ([]rule, error) {
	if !d.enabled || p.ID == "" {
		return nil, errInactiveJob
	}
	receipts := p.receipts()
	if len(receipts) != len(p.Targets) || p.ID == p.PeerID {
		return nil, errOwner
	}
	jobs := make([]rule, 0, len(receipts))
	for n, receipt := range receipts {
		i, err := d.ownedReceipt(receipt)
		if err != nil {
			return nil, err
		}
		if i < 0 || !d.tasks[i].Enabled {
			return nil, errInactiveJob
		}
		r := d.tasks[i]
		if len(r.AccountIDs) != 1 || r.AccountIDs[0] != p.Targets[n] || r.UseAPIServicePool ||
			r.ExecutionMode != "auto" || r.Schedule.Kind != "weekly" || canonical(r.Prompt) != dedicatedPrompt() ||
			slices.Contains(p.Targets[:n], r.AccountIDs[0]) {
			return nil, errOwner
		}
		jobs = append(jobs, r)
	}
	for _, r := range d.tasks {
		if r.ID == p.ID || r.ID == p.PeerID {
			continue
		}
		name := strings.TrimSpace(r.Name)
		if strings.EqualFold(name, taskName) || strings.EqualFold(name, peerName) || r.Enabled && strings.Contains(r.Prompt, promptMarker) {
			return nil, errConflict
		}
	}
	return jobs, nil
}

func verifiedWave(root string, p dispatchPlan, c Settings) ([]rule, error) {
	if !strings.EqualFold(root, p.Root) || p.Stopping || !p.Enabled && !p.OneShot {
		return nil, errOwner
	}
	d, err := readRules(root)
	if err != nil {
		return nil, err
	}
	jobs, err := d.wave(p)
	if err != nil {
		return nil, err
	}
	for _, r := range jobs {
		if r.Model != c.Model || r.ModelReasoningEffort != c.Effort {
			return nil, errOwner
		}
	}
	return jobs, nil
}

// The history DB is read once per wave. Each task can have a different
// native runId. Cross-check those receipts before screening both results
// together for backup eligibility, then serialize all membership edits.
func collectWave(jobs []rule, rows []historyRow, members []Member, since, now int64) ([]BackgroundProbe, error) {
	var probes []BackgroundProbe
	for _, job := range jobs {
		batches := typedBatches(rows, job, members, since, now)
		if len(batches) == 0 {
			continue
		}
		if len(batches) != 1 || batches[0].duplicate || len(batches[0].probes) != 1 {
			return nil, errors.New("存在重复回传，暂不采信本组结果")
		}
		probes = append(probes, batches[0].probes[0])
	}
	return probes, nil
}

func (g *Guard) processWave(ctx context.Context, h appHost, s State, root string, rows []historyRow, since, now int64, bg *BackgroundStatus) {
	p := s.Manager
	jobs, err := verifiedWave(root, p, s.Settings)
	if err != nil {
		bg.Ready = false
		bg.Message = err.Error()
		return
	}
	probes, err := collectWave(jobs, rows, s.Members, since, now)
	if err != nil {
		bg.Ready = false
		bg.Message = err.Error()
		return
	}
	limited := slices.ContainsFunc(probes, func(probe BackgroundProbe) bool { return probe.Result.Kind == "HTTP 429" })
	// A trusted throttle response is enough to cancel pending work, even
	// when another lane failed before it produced a history record. No
	// partial wave or throttled sibling is evidence for a membership edit.
	if limited && !p.RateLimited {
		s.Manager.RateLimited = true
		s.CooldownUntil = max(s.CooldownUntil, now/1000+int64(ratePause/time.Second))
		if e := g.persistManager(s); e != nil {
			bg.Ready = false
			bg.Message = e.Error()
			return
		}
	}
	if len(probes) == 0 || len(probes) != len(jobs) && !limited || g.stopRequested.Load() {
		return
	}
	if c, ok := h.(cockpit); ok {
		c.root = root
		c.proof = p.Proof
		c.cfg = s.Settings
		c.wavePlan = &p
		h = c
	}
	bg.Recent = g.acceptBackgroundBatch(ctx, h, probes)
	if bg.Recent > 0 {
		bg.Message = fmt.Sprintf("本组已采信 %d 条结果。", bg.Recent)
	}
}

// Keep the pause outside Manager. Stop/start and a process restart must
// not accidentally generate immediate retries on the same exhausted quota.
func applyCooldown(s *State, p *dispatchPlan, now int64) {
	s.CooldownUntil = max(s.CooldownUntil, now+int64(ratePause/time.Second))
	if len(p.Queue) > 0 {
		p.Incomplete = true
		p.LastNote = fmt.Sprintf("收到 HTTP 429，停止本轮后续 %d 个账号的检测，未将限流计为答错。", len(p.Queue))
	}
	for i := range s.Members {
		m := &s.Members[i]
		if !p.Enabled {
			continue
		}
		// No replay of a skipped request. Keep future regular due times
		// for an extra check; otherwise defer to the next normal interval.
		limited := slices.Contains(p.Targets, m.Source) && (m.LastResult == "HTTP 429" || m.LastFinishMS < p.ArmedAt)
		if !limited {
			continue
		}
		if m.RegularAt <= now {
			m.RegularAt = now + int64(s.Settings.Interval)*clockHour
		}
		m.ScheduledAt = max(m.RegularAt, s.CooldownUntil)
	}
	dropRemainder(s, p, now)
}

// Read leases before polling history. While a lane is still running there
// is no need to open the two SQLite databases or run any CLI commands.
func runningLanes(root string, p dispatchPlan) int {
	n := 0
	for _, j := range p.receipts() {
		if !runIdle(root, j.id) {
			n++
		}
	}
	return n
}

func waveStatus(ctx context.Context, root string, p dispatchPlan) (runStatus, error) {
	var merged runStatus
	var readErr error
	completed := 0
	failed := false
	for _, j := range p.receipts() {
		s, e := readRunStatus(ctx, root, j.id)
		if e != nil {
			readErr = e
			continue
		}
		switch s.LastStatus {
		case "running", "pending_confirmation":
			merged = s
		case "success", "error":
			completed++
			if s.LastStatus == "error" && s.LastSuccessCount == nil && s.LastFailureCount == nil {
				failed = true
			}
		}
	}
	if completed == len(p.receipts()) {
		merged.LastStatus = "success"
		if failed {
			merged.LastStatus = "error"
		}
	}
	return merged, readErr
}

func (g *Guard) checkedHistory(ctx context.Context, h appHost, s State, root string, read historyReader, since, now int64, bg *BackgroundStatus) {
	if !validDispatchTargets(s) {
		bg.Ready = false
		bg.Message = errOwner.Error()
		return
	}
	if _, err := verifiedWave(root, s.Manager, s.Settings); err != nil {
		bg.Ready = false
		bg.Message = err.Error()
		return
	}
	bg.Ready = true
	bg.Source = taskName
	bg.Model = s.Settings.Model
	bg.Effort = s.Settings.Effort
	bg.Interval = s.Settings.Interval
	bg.Matched = len(s.Manager.Targets)
	since = max(since, s.Manager.ArmedAt)
	rows, err := read(ctx, filepath.Join(root, historyName), since)
	if err != nil {
		if errors.Is(err, errSchema) {
			bg.Ready = false
			bg.Message = errSchema.Error()
		} else {
			bg.Message = "等待原版写入记录。"
		}
		return
	}
	bg.LastRead = now / 1000
	g.processWave(ctx, h, s, root, rows, since, now, bg)
}
