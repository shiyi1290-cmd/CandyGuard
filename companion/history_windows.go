package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"
)

// No SQLite driver, C compiler or helper is required on the target machine.
// Only the signed Windows SQLite implementation is used. DB files belong to
// Cockpit: never create a database, upgrade its schema, or copy a live WAL.
var sqlite = syscall.NewLazyDLL(filepath.Join(os.Getenv("SystemRoot"), "System32", "winsqlite3.dll"))

type historyRow struct {
	ID        string
	Timestamp int64
	Payload   []byte
}

var errHistory = errors.New("暂时无法只读访问唤醒记录，稍后会自动重试")
var errSchema = errors.New("唤醒记录结构不匹配，请核对 Cockpit 版本")

func readHistory(ctx context.Context, path string, since int64) ([]historyRow, error) {
	return historyRange(ctx, path, since, 0)
}

func historyRange(ctx context.Context, path string, since, until int64) ([]historyRow, error) {
	if !filepath.IsAbs(path) || filepath.Base(path) != "wakeup_history.sqlite" || since <= 0 {
		return nil, errHistory
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errHistory
	}
	// The payload is only materialized for rows carrying our non-secret marker.
	window := "timestamp >= " + strconv.FormatInt(since, 10)
	if until > 0 {
		window += " AND timestamp < " + strconv.FormatInt(until, 10)
	}
	query := "SELECT id,timestamp,payload FROM history WHERE scope='codex' AND " + window +
		" AND length(CAST(payload AS BLOB)) BETWEEN 1 AND 524288 AND instr(payload,'" + promptMarker + "')>0 ORDER BY timestamp,sequence LIMIT 301"
	return queryHistory(ctx, path, query)
}
func queryHistory(ctx context.Context, path, query string) ([]historyRow, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	procs := map[string]*syscall.LazyProc{}
	for _, fn := range []string{"open_v2", "close", "db_readonly", "busy_timeout", "prepare_v2", "stmt_readonly", "step", "column_text", "column_bytes", "finalize"} {
		p := sqlite.NewProc("sqlite3_" + fn)
		if p.Find() != nil {
			return nil, errors.New("此 Windows 系统缺少所需的 SQLite 组件")
		}
		procs[fn] = p
	}
	call := func(name string, args ...uintptr) uintptr { v, _, _ := procs[name].Call(args...); return v }
	filename, e := syscall.BytePtrFromString(path)
	if e != nil {
		return nil, errHistory
	}
	var db, stmt uintptr
	// SQLITE_OPEN_READONLY only. sqlite3_open_v2 can return a nonzero DB handle on error.
	rc, _, _ := procs["open_v2"].Call(uintptr(unsafe.Pointer(filename)), uintptr(unsafe.Pointer(&db)), 1, 0)
	if db != 0 {
		defer call("close", db)
	}
	if int32(rc) != 0 || db == 0 {
		return nil, errHistory
	}
	mainName, _ := syscall.BytePtrFromString("main")
	readOnly, _, _ := procs["db_readonly"].Call(db, uintptr(unsafe.Pointer(mainName)))
	if int32(readOnly) != 1 {
		return nil, errHistory
	}
	call("busy_timeout", db, 150)
	sql, e := syscall.BytePtrFromString(query)
	if e != nil {
		return nil, errSchema
	}
	rc, _, _ = procs["prepare_v2"].Call(db, uintptr(unsafe.Pointer(sql)), uintptr(len(query)), uintptr(unsafe.Pointer(&stmt)), 0)
	if stmt != 0 {
		defer call("finalize", stmt)
	}
	if int32(rc) == 5 || int32(rc) == 6 {
		return nil, errHistory
	}
	if int32(rc) != 0 || stmt == 0 || int32(call("stmt_readonly", stmt)) != 1 {
		return nil, errSchema
	}
	// Copy before sqlite3_step can invalidate SQLite's own column memory.
	col := func(i, limit uintptr) []byte {
		addr := call("column_text", stmt, i)
		n := call("column_bytes", stmt, i)
		if n == 0 || addr == 0 || n > limit {
			return nil
		}
		ptr := *(*unsafe.Pointer)(unsafe.Pointer(&addr))
		return append([]byte(nil), unsafe.Slice((*byte)(ptr), int(n))...)
	}
	var rows []historyRow
	var total int
	for {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		switch int32(call("step", stmt)) {
		case 101:
			return rows, nil
		case 100:
			id := string(col(0, 200))
			ts, e := strconv.ParseInt(string(col(1, 22)), 10, 64)
			payload := col(2, 524288)
			total += len(payload)
			if total > 16<<20 || len(rows) >= 300 {
				return nil, errors.New("待处理唤醒记录过多，请检查任务是否重复")
			}
			if id != "" && ts > 0 && e == nil && len(payload) > 0 {
				rows = append(rows, historyRow{id, ts, payload})
			}
		default:
			return nil, errHistory
		}
	}
}
