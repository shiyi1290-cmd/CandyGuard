package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A separate STA process owns the UI. A hung renderer can never block the
// tray message loop or the background scheduler. The pipe both delivers the
// transient capability and signals parent exit via EOF.
type desktopSession struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	done chan struct{}
}

var desktopState struct {
	sync.Mutex
	current  *desktopSession
	stopping bool
}

// Window events wake the worker even if its timer is completely disarmed.
// Coalesce rapid transitions; callers always inspect the latest state.
var desktopChanged = make(chan struct{}, 1)

func desktopActive() bool {
	desktopState.Lock()
	defer desktopState.Unlock()
	return desktopState.current != nil && !desktopState.stopping
}

func signalDesktopChange() {
	select {
	case desktopChanged <- struct{}{}:
	default:
	}
}

func desktopCommand(ctx context.Context, mode string) (*exec.Cmd, error) {
	bin, err := os.Executable()
	if err != nil {
		return nil, errors.New("无法定位糖果守护主程序。")
	}
	dir := filepath.Join(filepath.Dir(bin), "support")
	for _, name := range []string{"CandyGuard.UI.exe", "Microsoft.Web.WebView2.Core.dll", "Microsoft.Web.WebView2.WinForms.dll", "WebView2Loader.dll"} {
		st, e := os.Stat(filepath.Join(dir, name))
		if e != nil || !st.Mode().IsRegular() {
			return nil, errors.New("缺少窗口组件，请完整解压压缩包并保留 support 文件夹。")
		}
	}
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "CandyGuard.UI.exe"), mode)
	cmd.Dir = dir
	// Never reuse a development user's browser profile or debugging flags.
	cmd.Env = []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "WEBVIEW2_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	// Windows GUI subsystem: no command window is created. The WebView2 controls
	// are inside our own Form; a visible child is requested only by a user open.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: mode == "--selftest"}
	return cmd, nil
}

func desktopFailure(err error) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case 14:
			return errors.New("未找到 Microsoft Edge WebView2 运行时。请安装运行时并再次点击托盘图标。")
		case 15:
			return errors.New("窗口组件初始化失败。请检查 WebView2 运行时和用户数据目录。")
		case 16:
			return errors.New("本机界面加载失败，请从托盘重新打开。")
		case 17:
			return errors.New("界面进程已停止，请从托盘重新打开。")
		case 18, 19:
			return fmt.Errorf("窗口加载超时或未完成初始化（%d）。", exit.ExitCode())
		}
		return fmt.Errorf("糖果守护窗口启动失败（%d）。请检查程序文件是否齐全。", exit.ExitCode())
	}
	return errors.New("无法启动独立窗口，请检查 support 文件夹及其权限。")
}

// Called only by explicit diagnostics. The helper never shows a window or
// operates a real account. Success includes rendering and reading /control.
func desktopSelfTest(address string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	defer cancel()
	cmd, err := desktopCommand(ctx, "--selftest")
	if err != nil {
		return err
	}
	tmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return errors.New("自检临时目录不可用")
	}
	tmp, err = filepath.EvalSymlinks(tmp)
	if err != nil {
		return errors.New("自检临时目录不可用")
	}
	profile, err := os.MkdirTemp(tmp, "CandyGuard-WindowCheck-")
	if err != nil {
		return errors.New("无法建立独立窗口自检目录")
	}
	// No real Edge or CandyGuard profile may be used in a self-test.
	cmd.Env = append(cmd.Env, "TMP="+profile, "TEMP="+profile)
	defer cleanTestProfile(tmp, profile)
	cmd.Stdin = strings.NewReader(address + "\n")
	return desktopFailure(cmd.Run())
}

func cleanTestProfile(tmp, profile string) {
	for i := 0; i < 24; i++ {
		resolved, e := filepath.EvalSymlinks(profile)
		if e != nil || !filepath.IsAbs(resolved) || !strings.EqualFold(resolved, profile) ||
			!strings.EqualFold(filepath.Dir(resolved), tmp) || !strings.HasPrefix(filepath.Base(resolved), "CandyGuard-WindowCheck-") {
			return
		}
		if os.RemoveAll(resolved) == nil {
			return
		}
		// WebView2 subprocesses may still be flushing an isolated cache.
		time.Sleep(150 * time.Millisecond)
	}
}

func desktopOpen(address string) {
	go func() {
		desktopState.Lock()
		if desktopState.stopping {
			desktopState.Unlock()
			return
		}
		if s := desktopState.current; s != nil {
			allowWindow(s.cmd)
			desktopState.Unlock()
			// Write outside the lock even when a renderer has stopped accepting input.
			if _, err := io.WriteString(s.in, "open\n"); err != nil {
				// A tray click raced the closing helper. Its process owns the
				// previous profile until Wait returns. Retry after that only.
				select {
				case <-s.done:
					desktopOpen(address)
				case <-time.After(3 * time.Second):
				}
			}
			return
		}
		cmd, err := desktopCommand(context.Background(), "--child")
		if err != nil {
			desktopState.Unlock()
			message(err.Error())
			return
		}
		pipe, err := cmd.StdinPipe()
		if err != nil {
			desktopState.Unlock()
			message("无法建立窗口通信，请重新启动。")
			return
		}
		if err = cmd.Start(); err != nil {
			pipe.Close()
			desktopState.Unlock()
			message(desktopFailure(err).Error())
			return
		}
		allowWindow(cmd)
		// First line is short and sent before the session becomes reachable.
		_, err = io.WriteString(pipe, address+"\n")
		if err != nil {
			pipe.Close()
		}
		s := &desktopSession{cmd: cmd, in: pipe, done: make(chan struct{})}
		desktopState.current = s
		desktopState.Unlock()
		signalDesktopChange()
		result := cmd.Wait()
		pipe.Close()
		desktopState.Lock()
		if desktopState.current == s {
			desktopState.current = nil
		}
		stopping := desktopState.stopping
		close(s.done)
		desktopState.Unlock()
		signalDesktopChange()
		if result != nil && !stopping {
			message(desktopFailure(result).Error())
		}
	}()
}

func allowWindow(cmd *exec.Cmd) {
	// Transfer foreground permission only to our own child in response to a tray click.
	if cmd.Process != nil {
		user.NewProc("AllowSetForegroundWindow").Call(uintptr(cmd.Process.Pid))
	}
}

func desktopStop() {
	desktopState.Lock()
	desktopState.stopping = true
	s := desktopState.current
	desktopState.Unlock()
	if s == nil {
		return
	}
	// EOF also occurs if the parent exits unexpectedly.
	s.in.Close()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		// Only the handle returned by Start is eligible for cleanup.
		_ = s.cmd.Process.Kill()
		select {
		case <-s.done:
		case <-time.After(time.Second):
		}
	}
}
