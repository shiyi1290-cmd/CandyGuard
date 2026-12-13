package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	activePoll   = 5 * time.Second
	visibleIdle  = time.Minute
	trayIdle     = 2 * time.Minute
	rosterMaxAge = time.Minute
)

// Only the worker owns these stamps. A changed or unreadable account pool
// invalidates the cached roster; a matching stamp is not an authorization
// check. Incoming answers and all edits still verify fresh CLI identities.
type rosterStamp struct {
	root           string
	size, modified int64
}

func poolStamp(root string) rosterStamp {
	if root != "" && filepath.IsAbs(root) && len(filepath.VolumeName(root)) == 2 {
		if f, err := os.Lstat(filepath.Join(root, "codex_local_access.json")); err == nil && f.Mode().IsRegular() {
			return rosterStamp{root, f.Size(), f.ModTime().UnixNano()}
		}
	}
	return rosterStamp{}
}

// Zero means a genuinely dormant worker: no recurring timer, CLI or DB read.
func (g *Guard) idleDelay(visible bool) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.s.Manager
	if p.busy() || p.OneShot || len(g.release) > 0 {
		return activePoll
	}
	if !p.Enabled && !visible {
		return 0
	}
	wait := trayIdle
	if visible {
		wait = visibleIdle
	}
	if !g.online || g.automation.Error {
		return min(wait, 30*time.Second)
	}
	if p.Enabled && g.automation.NextAt > 0 {
		until := time.Unix(g.automation.NextAt, 0).Sub(g.clockTime())
		if until <= 0 {
			return time.Second
		}
		wait = min(wait, until)
	}
	return wait
}

func (g *Guard) rosterFresh(maxAge time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	elapsed := g.clockTime().Unix() - g.lastSync
	return g.online && g.lastSync > 0 && elapsed >= 0 && elapsed < int64(maxAge/time.Second) && len(g.release) == 0
}

// An outstanding task can be inspected without launching two CLI processes
// on every pulse. Acquire controlMu first, then recheck what is active: the
// window may have stopped or changed the plan while the worker was asleep.
func (g *Guard) progressPulse(ctx context.Context, h appHost, root string) bool {
	g.controlMu.Lock()
	defer g.controlMu.Unlock()
	if g.closing || ctx.Err() != nil || g.stopRequested.Load() {
		return true
	}
	g.mu.Lock()
	p := g.s.Manager
	g.mu.Unlock()
	if p.ID == "" || p.needsCleanup(g.startedMS) || !strings.EqualFold(p.Root, root) || !g.rosterFresh(rosterMaxAge) {
		return false
	}
	if err := g.monitorPlan(ctx, h, root); err != nil {
		g.showPlanError(err)
	}
	return true
}

func (g *Guard) workerPulse(ctx context.Context, h appHost, root string, old rosterStamp, force bool) rosterStamp {
	stamp := poolStamp(root)
	if force || stamp.root == "" || old != stamp || !g.progressPulse(ctx, h, root) {
		g.controller(ctx, h, root)
	}
	postTrayStatus()
	return stamp
}

// A single Go 1.23+ timer covers progress, membership freshness and due
// dates. Explicit UI commands wake a sleeping worker immediately.
func (g *Guard) runWorker(ctx context.Context, h appHost, root func() string, visible func() bool, window <-chan struct{}) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	if ctx.Err() != nil {
		return
	}
	stamp := g.workerPulse(ctx, h, root(), rosterStamp{}, true)
	for ctx.Err() == nil {
		timer.Stop()
		var tick <-chan time.Time
		if delay := g.idleDelay(visible()); delay > 0 {
			timer.Reset(delay)
			tick = timer.C
		}
		force := true
		select {
		case <-ctx.Done():
			return
		case <-window:
			// An open immediately following startup need not repeat the
			// initial roster scan. A close only changes the wake policy.
			if !visible() || g.rosterFresh(activePoll) {
				continue
			}
		case <-tick:
			force = false
		case <-g.refresh:
		case <-g.wake:
		}
		if ctx.Err() != nil {
			return
		}
		stamp = g.workerPulse(ctx, h, root(), stamp, force)
	}
}
