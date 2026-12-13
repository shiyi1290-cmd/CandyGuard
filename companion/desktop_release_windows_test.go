package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// Request the same close transition as the X button, but only on a window
// owned by the exact child just started by this test. Never target the tray.
func closeTestWindow(pid uint32) bool {
	var posted bool
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		var owner uint32
		user.NewProc("GetWindowThreadProcessId").Call(hwnd, uintptr(unsafe.Pointer(&owner)))
		if owner != pid {
			return 1
		}
		var name [80]uint16
		user.NewProc("GetWindowTextW").Call(hwnd, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)))
		if !strings.HasPrefix(syscall.UTF16ToString(name[:]), "糖果守护 · CandyGuard") {
			return 1
		}
		ok, _, _ := user.NewProc("PostMessageW").Call(hwnd, 0x10, 0, 0)
		posted = ok != 0
		return 0
	})
	user.NewProc("EnumWindows").Call(cb, 0)
	return posted
}

// Wait-only handles to this fixture's direct WebView children. The profile
// is unique, so no existing browser processes are asked to exit.
func testWebViewHandles(pid uint32) []syscall.Handle {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer syscall.CloseHandle(snap)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var handles []syscall.Handle
	for err = syscall.Process32First(snap, &e); err == nil; err = syscall.Process32Next(snap, &e) {
		if e.ParentProcessID == pid && strings.EqualFold(syscall.UTF16ToString(e.ExeFile[:]), "msedgewebview2.exe") {
			if h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, e.ProcessID); err == nil {
				handles = append(handles, h)
			}
		}
	}
	return handles
}

func TestHiddenUIClosesAndReopens(t *testing.T) {
	exe := os.Getenv("CANDYGUARD_TRAY_TEST_EXE")
	if exe == "" {
		t.Skip("opt in with the released window")
	}
	if !filepath.IsAbs(exe) || filepath.Base(exe) != "CandyGuard.exe" {
		t.Fatal("expected the unpacked release")
	}
	driver := filepath.Join(filepath.Dir(exe), "support", "CandyGuard.UI.exe")
	ready := make(chan struct{}, 2)
	// The test page deliberately never sets dataset.ready. Only a genuine
	// user-close request can terminate this smoke session successfully.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, `<!doctype html><body>isolated window lifetime check<script>fetch('/ready')</script>`)
		case "/ready":
			ready <- struct{}{}
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	for n := 1; n <= 2; n++ {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		profile, err := os.MkdirTemp(base, "CandyGuard-WindowCheck-")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, driver, "--selftest")
		cmd.Dir = filepath.Dir(driver)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(strings.ToUpper(entry), "WEBVIEW2_") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		cmd.Env = append(cmd.Env, "TMP="+profile, "TEMP="+profile)
		cmd.Stdin = strings.NewReader(server.URL + "/#" + token(32) + "\n")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exit := make(chan error, 1)
		go func() { exit <- cmd.Wait() }()
		select {
		case <-ready:
		case err := <-exit:
			t.Fatal("window exited before rendering", err)
		case <-ctx.Done():
			t.Fatal("window did not render")
		}
		pid := uint32(cmd.Process.Pid)
		children := testWebViewHandles(pid)
		for _, h := range children {
			defer syscall.CloseHandle(h)
		}
		before := time.Now()
		if !closeTestWindow(pid) {
			t.Fatal("could not find child-owned window")
		}
		select {
		case err := <-exit:
			if err != nil {
				t.Fatal("window close failed", err)
			}
		case <-time.After(7 * time.Second):
			t.Fatal("helper stayed alive after window close")
		}
		for _, h := range children {
			if rc, err := syscall.WaitForSingleObject(h, 6000); err != nil || rc != 0 {
				t.Fatal("WebView still running", rc, err)
			}
		}
		cleanTestProfile(base, profile)
		if _, err := os.Stat(profile); !os.IsNotExist(err) {
			t.Fatal("profile still locked")
		}
		t.Logf("open %d: hidden WebView rendered; WM_CLOSE -> helper + %d direct WebView process(es) exited; profile released in %v", n, len(children), time.Since(before).Round(time.Millisecond))
	}
}
