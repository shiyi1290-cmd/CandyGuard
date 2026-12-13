package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
)

// Cockpit commits task_runs before dispatch; the per-account history is
// committed only after the last account. This record is for progress only.
// Never grade, isolate or restore on the basis of task status or counters.
type runStatus struct {
	LastStatus                         string
	LastRunAt                          int64 // Unix seconds, NOT history milliseconds.
	LastSuccessCount, LastFailureCount *int
}

const runDBName = "codex_wakeup_state.sqlite"

var validRunID = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)
var errRunState = errors.New("暂时无法核对原版任务执行状态")

func readRunStatus(ctx context.Context, root, taskID string) (runStatus, error) {
	return readRun(ctx, root, taskID, nil)
}

func readRun(ctx context.Context, root, taskID string, failure *string) (runStatus, error) {
	var empty runStatus
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if !filepath.IsAbs(root) || len(filepath.VolumeName(root)) != 2 || !validRunID.MatchString(taskID) {
		return empty, errRunState
	}
	path := filepath.Join(root, runDBName)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return empty, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return empty, errRunState
	}
	// Only an allow-listed literal can enter this query. Do not use SQLite's
	// optional JSON extension. The first two columns are adapter placeholders;
	// the timestamp we need comes from the JSON payload, not the history table.
	const projection = "SELECT 'run',1,CASE WHEN typeof(payload)='text' AND length(CAST(payload AS BLOB)) BETWEEN 1 AND 524288 THEN payload ELSE '!' END "
	rows, err := queryHistory(ctx, path, projection+"FROM task_runs WHERE task_id='"+taskID+"' AND payload IS NOT NULL LIMIT 2")
	if err != nil {
		if ctx.Err() != nil {
			return empty, ctx.Err()
		}
		return empty, errRunState
	}
	if len(rows) == 0 {
		return empty, nil
	}
	// Never attach lastMessage to the run status used by the scheduler.
	var s runStatus
	if len(rows) != 1 || json.Unmarshal(rows[0].Payload, &s) != nil {
		return empty, errRunState
	}
	switch s.LastStatus {
	case "":
		if s == empty {
			return empty, nil
		}
		return empty, errRunState
	case "running", "pending_confirmation", "error", "success":
	default:
		return empty, errRunState
	}
	if s.LastRunAt <= 0 || s.LastRunAt > 253402300799 {
		return empty, errRunState
	}
	for _, count := range []*int{s.LastSuccessCount, s.LastFailureCount} {
		if count != nil && (*count < 0 || *count > 1<<32-1) {
			return empty, errRunState
		}
	}
	if failure != nil && s.LastStatus == "error" {
		var message struct{ LastMessage string }
		if json.Unmarshal(rows[0].Payload, &message) == nil {
			*failure = message.LastMessage
		}
	}
	return s, nil
}
