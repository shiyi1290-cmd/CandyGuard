package main

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Display only. These numbers never enter a plan receipt, grading, the
// persisted state or the independent live preflight for a pool change.
type quotaView struct {
	Hourly, Weekly *quotaWindow
	UpdatedAt      int64
	Loading, Stale bool
}

type quotaRow struct {
	account, binding string
	queued           bool
	view             quotaView
}

type quotaCache struct {
	rows    map[string]*quotaRow // keyed by the same opaque member ID as the UI
	wake    chan struct{}
	syncAll bool
}

func quotaSeconds(n int64) int64 {
	if n > 1_000_000_000_000 {
		n /= 1000
	}
	return n
}

func displayWindow(w *quotaWindow) *quotaWindow {
	if w == nil || w.RemainingPercent == nil || *w.RemainingPercent < 0 || *w.RemainingPercent > 100 {
		return nil
	}
	v := *w
	v.ResetAt = quotaSeconds(w.ResetAt)
	return &v
}

func (q quotaInfo) display(account string) quotaView {
	if account == "" || q.AccountID != account || (q.Platform != "" && q.Platform != "codex") || q.Quota.Status != "available" {
		return quotaView{}
	}
	return quotaView{
		Hourly:    displayWindow(q.Quota.Data.Hourly),
		Weekly:    displayWindow(q.Quota.Data.Weekly),
		UpdatedAt: quotaSeconds(q.Quota.UpdatedAt),
	}
}

// The bundled CLI reads Cockpit's local snapshot by default. Never refresh
// upstream, read login files, or use our read time in place of UpdatedAt.
func cachedQuota(ctx context.Context, account string) quotaView {
	var q quotaInfo
	if account == "" || strings.HasPrefix(account, "-") || strings.ContainsRune(account, 0) {
		return quotaView{}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !cliJSON(ctx, &q, "account", "quota", "codex", account) {
		return quotaView{}
	}
	return q.display(account)
}

func (q *quotaCache) enqueue(row *quotaRow) {
	row.queued, row.view.Loading = true, true
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Called with g.mu held after a successful roster sync. Repeated idle
// scans do not refetch quotas. A relink discards even an in-progress read.
func (g *Guard) syncQuotaRosterLocked() {
	q := g.quotas
	if q == nil {
		return
	}
	next := make(map[string]*quotaRow, len(g.s.Members))
	for _, m := range g.s.Members {
		if !m.Eligible || m.Mode != "codex" || m.Source == "" || m.Source != m.Account || m.Binding == "" || m.Pending != "" {
			continue
		}
		row := q.rows[m.ID]
		if row == nil || row.account != m.Account || row.binding != m.Binding {
			row = &quotaRow{account: m.Account, binding: m.Binding}
			q.enqueue(row)
		} else if q.syncAll {
			q.enqueue(row)
		}
		next[m.ID] = row
	}
	q.rows, q.syncAll = next, false
}

func (g *Guard) requestWaveQuotas(targets []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if q := g.quotas; q != nil {
		for _, row := range q.rows {
			if slices.Contains(targets, row.account) {
				q.enqueue(row)
			}
		}
	}
}

func (g *Guard) quotaViewsLocked(members []Member, now int64) map[string]quotaView {
	q := g.quotas
	if q == nil {
		return nil
	}
	result := make(map[string]quotaView, len(q.rows))
	for _, m := range members {
		row := q.rows[m.ID]
		if row == nil || row.account != m.Account || row.binding != m.Binding {
			continue
		}
		v := row.view
		if v.UpdatedAt < 0 || v.UpdatedAt > now+60 {
			v.UpdatedAt = 0
		}
		v.Stale = !g.online || v.UpdatedAt == 0 || now-v.UpdatedAt > 24*clockHour
		result[m.ID] = v
	}
	return result
}

// One sleeping reader, no timer. Reads are serialized and never hold the
// guard or controller lock while waiting for a child process.
func (g *Guard) startQuotaReader(ctx context.Context, read func(context.Context, string) quotaView) <-chan struct{} {
	q := &quotaCache{wake: make(chan struct{}, 1)}
	g.mu.Lock()
	g.quotas = q
	if g.online {
		g.syncQuotaRosterLocked()
	}
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-q.wake:
			}
			for ctx.Err() == nil {
				g.mu.Lock()
				var item *quotaRow
				for _, row := range q.rows {
					if row.queued {
						item = row
						row.queued = false
						break
					}
				}
				g.mu.Unlock()
				if item == nil {
					break
				}
				v := read(ctx, item.account)
				g.mu.Lock()
				if !item.queued {
					item.view = v
				}
				g.mu.Unlock()
			}
		}
	}()
	return done
}
