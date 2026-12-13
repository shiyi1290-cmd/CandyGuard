package main

// Optional release smoke check: a fresh Windows profile, an isolated mock CLI,
// and two previously unseen SQLite results written AFTER the released EXE has
// started. The release runs with -tray in monitor-only mode and no open page.
import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestPackagedTray(t *testing.T) {
	exe := os.Getenv("CANDYGUARD_TRAY_TEST_EXE")
	if exe == "" {
		t.Skip("opt in with a freshly built CandyGuard.exe")
	}
	if !filepath.IsAbs(exe) || filepath.Base(exe) != "CandyGuard.exe" {
		t.Fatal("expected an absolute release path")
	}
	win := user.NewProc("FindWindowW")
	name := ptr("CandyGuard.Companion.Desktop.v3.2.1")
	lookup := func() uintptr { h, _, _ := win.Call(uintptr(unsafe.Pointer(name)), 0); return h }
	if lookup() != 0 {
		t.Skip("do not disturb an existing tray app")
	}
	fake := t.TempDir()
	data := filepath.Join(fake, ".cockpit_tools")
	local := filepath.Join(fake, "CandyGuard", "DesktopV3")
	bin := filepath.Join(fake, "Cockpit Tools")
	for _, p := range []string{data, local, bin} {
		if e := os.MkdirAll(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	own, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	code, e := os.ReadFile(own)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(bin, "cockpit-cli-bundled.exe"), code, 0700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(data, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"]}"), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("USERPROFILE", fake)
	t.Setenv("LOCALAPPDATA", fake)
	t.Setenv("ProgramFiles", fake)
	t.Setenv("ProgramFiles(x86)", fake)
	t.Setenv("CANDY_TEST_FIXTURE_ONLY", "1")
	t.Setenv("CANDY_FIXTURE_COUNT", "1")
	if findCLI() != filepath.Join(bin, "cockpit-cli-bundled.exe") || userDataRoot() != data {
		t.Fatal("not isolated")
	}
	s := initial()
	if s.Settings.Mode != "monitor" || s.Manager.Enabled {
		t.Fatal("unexpected defaults")
	}
	s.Manager = dispatchPlan{Enabled: true, Root: data}
	orig := rawRules(true, foreignTask)
	putFixture(t, filepath.Join(data, rulesName), orig)
	stateFile := filepath.Join(local, "state.bin")
	if e = writeState(stateFile, s); e != nil {
		t.Fatal(e)
	}
	listener, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-tray", "-port", strconv.Itoa(port))
	cmd.Dir = fake
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() {
		if hwnd := lookup(); hwnd != 0 {
			var pid uint32
			user.NewProc("GetWindowThreadProcessId").Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			if pid == uint32(cmd.Process.Pid) {
				user.NewProc("PostMessageW").Call(hwnd, 0x10, 0, 0)
			}
		}
		if e := cmd.Wait(); e != nil {
			t.Error("tray did not exit normally", e)
		}
	}()
	read := func() State {
		v, err := openState(stateFile, port)
		if err != nil {
			return State{}
		}
		return v
	}
	deadline := time.Now().Add(12 * time.Second)
	if time.Now().Hour() == 23 && time.Now().Minute() == 59 {
		deadline = deadline.Add(time.Minute)
	}
	var jobs []rule
	for {
		state := read()
		if len(state.Members) == 2 && state.Manager.ID != "" && lookup() != 0 {
			if doc, err := readRules(data); err == nil {
				if wave, err := doc.wave(state.Manager); err == nil && len(wave) == 2 && doc.enabled && len(doc.tasks) == 3 {
					jobs = wave
					break
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("did not automatically publish a task for the mock CLI roster")
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(1200 * time.Millisecond)
	if jobs[0].ID == jobs[1].ID || len(jobs[0].AccountIDs) != 1 || len(jobs[1].AccountIDs) != 1 || jobs[0].AccountIDs[0] != "a" || jobs[1].AccountIDs[0] != "b" || jobs[0].Schedule.WeeklyTime != jobs[1].Schedule.WeeklyTime {
		t.Fatal("packaged jobs are not independent and due together")
	}
	t.Log("released tray synchronized 2 members and published two independent single-member jobs in one slot; window closed")
	now := time.Now().UnixMilli()
	sample := tempHistory(t, []historyRow{fakeRow(t, jobs[1], "b", goodAnswer, now-100), fakeRow(t, jobs[0], "a", goodAnswer, now)})
	db, e := os.ReadFile(filepath.Join(sample, historyName))
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(data, historyName), db, 0600); e != nil {
		t.Fatal(e)
	}
	until := time.Now().Add(35 * time.Second)
	for time.Now().Before(until) {
		observed := read()
		if observed.Manager.Enabled && !observed.Manager.busy() && observed.Manager.LastAt > 0 {
			if len(observed.History) != 2 || observed.History[0].Result != "通过" || observed.History[1].Result != "通过" || observed.Settings.Mode != "monitor" || len(observed.Members) != 2 || observed.Manager.Attempts != 2 || observed.Manager.Incomplete {
				t.Fatal("unexpected isolated result")
			}
			requireFile(t, filepath.Join(data, rulesName), orig)
			requireFile(t, filepath.Join(data, "codex_local_access.json"), []byte("{\"enabled\":true,\"accountIds\":[\"a\",\"b\"]}"))
			t.Log("scheduled poll read both fixture answers; 2 passed; same 2 members; original rules restored byte-for-byte")
			if os.Getenv("CANDY_MEASURE_IDLE") == "1" {
				measureIdleTray(t, cmd, filepath.Join(fake, "calls.count"))
			}
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatal("did not process the new answer without a visible dashboard")
}

// Optional release measurement of just this temporary profile's child.
// No user applications are enumerated or modified.
func measureIdleTray(t *testing.T, cmd *exec.Cmd, counter string) {
	t.Helper()
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(h)
	type memoryCounters struct {
		size, faults                                                                             uint32
		peak, working, peakPaged, paged, peakNonPaged, nonPaged, pageFile, peakPageFile, private uintptr
	}
	usage := func() (float64, float64, uint64, int64) {
		var m memoryCounters
		m.size = uint32(unsafe.Sizeof(m))
		ok, _, e := kernel.NewProc("K32GetProcessMemoryInfo").Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.size))
		if ok == 0 {
			t.Fatal(e)
		}
		var created, exited, system, cpu syscall.Filetime
		if e := syscall.GetProcessTimes(h, &created, &exited, &system, &cpu); e != nil {
			t.Fatal(e)
		}
		ticks := func(ft syscall.Filetime) uint64 { return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime) }
		st, e2 := os.Stat(counter)
		if e2 != nil || st.Size() == 0 {
			t.Fatal("fixture CLI counter missing", e2)
		}
		return float64(m.working) / (1 << 20), float64(m.private) / (1 << 20), ticks(cpu) + ticks(system), st.Size()
	}
	w, p, c, n := usage()
	start := time.Now()
	time.Sleep(21 * time.Second)
	w2, p2, c2, n2 := usage()
	t.Logf("idle tray: %.1fs, working set %.1f -> %.1f MiB, private commit %.1f -> %.1f MiB, CPU delta %.3f ms, additional fixture CLI calls %d", time.Since(start).Seconds(), w, w2, p, p2, float64(c2-c)/1e4, n2-n)
	if n2 != n {
		t.Fatal("unnecessary roster scans during short idle period")
	}
}
