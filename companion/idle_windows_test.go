package main

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestIdleDelaysRespectDue(t *testing.T) {
	g, h, root, _ := managedSetup(t)
	ctx := context.Background()
	g.controller(ctx, h, root)
	if g.idleDelay(false) != 0 || g.idleDelay(true) != time.Minute {
		t.Fatal("disabled tray must sleep, window must still refresh")
	}
	due := startMS/1000 + 6*clockHour
	g.s.Manager = dispatchPlan{Enabled: true, Root: root}
	for i := range g.s.Members {
		g.s.Members[i].ScheduledAt = due
	}
	g.controller(ctx, h, root)
	if g.idleDelay(false) != 2*time.Minute || g.idleDelay(true) != time.Minute {
		t.Fatal("wrong wait period")
	}
	at(g, due*1000-11777)
	if g.idleDelay(false) != 11777*time.Millisecond {
		t.Fatal("would sleep past next detection")
	}
	g.online = false
	if g.idleDelay(false) != 30*time.Second {
		t.Fatal("offline retry")
	}
}

func TestIdleActivePulseAvoidsCLISpam(t *testing.T) {
	g, h, root, original := managedSetup(t)
	ctx := context.Background()
	approve(t, g, h, root, g.s.Settings)
	if g.idleDelay(false) != 5*time.Second {
		t.Fatal("progress delay")
	}
	stamp := poolStamp(root)
	baseline := h.reads
	for i := int64(1); i <= 12; i++ {
		at(g, startMS+i*5000)
		stamp = g.workerPulse(ctx, h, root, stamp, false)
		if !g.s.Manager.busy() || g.automation.Error {
			t.Fatal("lost in-flight task", g.automation.Message)
		}
		if i < 12 && h.reads != baseline {
			t.Fatal("unexpected roster scan", i)
		}
	}
	if h.reads != baseline+1 {
		t.Fatal("must refresh at 60 seconds")
	}
	// Change the file size as well as mtime so the check also works on FAT.
	putFixture(t, filepath.Join(root, "codex_local_access.json"), []byte(`{"enabled":true, "accountIds":["a","b"],"pausedAccountIds":["a"]}`))
	h.pool[0].Paused = true
	at(g, startMS+65000)
	g.workerPulse(ctx, h, root, stamp, false)
	if h.reads != baseline+2 || !g.s.Members[0].Paused || len(h.calls) > 0 || g.s.Manager.busy() {
		t.Fatal("did not detect manual change on next pulse")
	}
	requireFile(t, filepath.Join(root, rulesName), original)
	t.Log("60 simulated seconds: 12 progress pulses, one full roster scan (formerly 12); changed pool forced immediate resync")
}

func TestIdleWorkerWakesForWindowAndManualRefresh(t *testing.T) {
	g, h, root, _ := managedSetup(t)
	ctx, stop := context.WithCancel(context.Background())
	window := make(chan struct{}, 1)
	var visible atomic.Bool
	// Every call to visibility follows a completed pulse on the worker.
	steps := make(chan int, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.runWorker(ctx, h, func() string { return root }, func() bool {
			v := visible.Load()
			steps <- h.reads
			return v
		}, window)
	}()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("worker stuck")
		}
	}()
	read := func() int {
		t.Helper()
		select {
		case v := <-steps:
			return v
		case <-time.After(3 * time.Second):
			t.Fatal("worker asleep")
			return 0
		}
	}
	n := read()
	g.refresh <- struct{}{}
	if read() != n+1 {
		t.Fatal("manual sync did not wake tray")
	}
	g.mu.Lock()
	g.lastSync -= 300
	g.mu.Unlock()
	visible.Store(true)
	window <- struct{}{}
	if read() != n+1 || read() != n+2 {
		t.Fatal("opening a stale window did not refresh")
	}
	visible.Store(false)
	window <- struct{}{}
	if read() != n+2 || read() != n+2 || g.idleDelay(false) != 0 {
		t.Fatal("close must disarm worker timer")
	}
}
