package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var user = syscall.NewLazyDLL("user32.dll")
var shell = syscall.NewLazyDLL("shell32.dll")
var kernel = syscall.NewLazyDLL("kernel32.dll")
var procDefault = user.NewProc("DefWindowProcW")
var procNotify = shell.NewProc("Shell_NotifyIconW")

func ptr(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }
func message(s string) {
	user.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(ptr(s))), uintptr(unsafe.Pointer(ptr("糖果守护 · CandyGuard"))), 0x30)
}

type winClass struct {
	Size, Style                   uint32
	Proc                          uintptr
	ClassExtra, WinExtra          int32
	Instance, Icon, Cursor, Brush uintptr
	Menu, Name                    *uint16
	Small                         uintptr
}
type notifyData struct {
	Size                uint32
	Wnd                 uintptr
	Id, Flags, Callback uint32
	Icon                uintptr
	Tip                 [128]uint16
	State, Mask         uint32
	Info                [256]uint16
	Timeout             uint32
	Title               [64]uint16
	InfoFlags           uint32
	Guid                [16]byte
	Balloon             uintptr
}
type msg struct {
	Wnd     uintptr
	Message uint32
	W, L    uintptr
	Time    uint32
	X, Y    int32
	Private uint32
}

//go:embed candy.ico
var iconBytes []byte

const trayMsg = 0x8005
const openMsg = 0x8006
const statusMsg = 0x8007

// The worker drives tooltip updates. An inactive tray needs no recurring
// WM_TIMER, and all shell calls still run on its own UI thread.
var trayWindow atomic.Uintptr

func postTrayStatus() {
	if w := trayWindow.Load(); w != 0 {
		user.NewProc("PostMessageW").Call(w, statusMsg, 0, 0)
	}
}

func summary(g *Guard, after int64) (string, string, int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	total, excluded, review := 0, 0, 0
	for _, m := range g.s.Members {
		if m.Pending != "" {
			review++
		} else if m.Owned {
			excluded++
		} else {
			total++
		}
	}
	status := "等待原版"
	if g.online {
		switch {
		case g.automation.OneShot:
			status = "立即检测"
		case !g.automation.Enabled:
			status = "未开启"
		case g.automation.Conflict:
			status = "待处理"
		case g.s.Settings.Mode == "monitor":
			status = "仅监测"
		default:
			status = "自动模式"
		}
	}
	tip := fmt.Sprintf("糖果守护 · %s · 在池 %d · 已移出 %d", status, total, excluded)
	if review > 0 {
		tip += fmt.Sprintf(" · 待核实 %d", review)
	}
	var missed, changed, issues int
	latest := after
	for _, e := range g.s.History {
		if e.At <= after {
			continue
		}
		latest = max(e.At, latest)
		if e.Result == "答错" {
			missed++
		}
		if strings.HasPrefix(e.Decision, "已从 API 服务移出") || strings.HasPrefix(e.Decision, "已加回") {
			changed++
		}
		if strings.Contains(e.Decision, "未核实") || strings.Contains(e.Decision, "未变更成员") {
			issues++
		}
	}
	note := ""
	if after > 0 && missed+changed+issues > 0 {
		note = fmt.Sprintf("答错 %d 人次，成员变更 %d 次，需核对 %d 项。点击托盘查看记录。", missed, changed, issues)
	}
	return tip, note, latest
}

func tray(class, address string, smoke, quiet bool, g *Guard) bool {
	inst, _, _ := kernel.NewProc("GetModuleHandleW").Call(0)
	icon, _, _ := user.NewProc("CreateIconFromResourceEx").Call(uintptr(unsafe.Pointer(&iconBytes[22])), uintptr(len(iconBytes)-22), 1, 0x30000, 32, 32, 0)
	if icon == 0 {
		icon, _, _ = user.NewProc("LoadIconW").Call(0, 32512)
	} else {
		defer user.NewProc("DestroyIcon").Call(icon)
	}
	var n notifyData
	var lastTip string
	_, _, lastEvent := summary(g, 0)
	if lastEvent == 0 {
		lastEvent = time.Now().Unix() - 1
	}
	notify := true
	taskMsg, _, _ := user.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(ptr("TaskbarCreated"))))
	open := func() {
		if smoke {
			return
		}
		desktopOpen(address)
	}
	closeWindow := user.NewProc("DestroyWindow")
	proc := syscall.NewCallback(func(w, m, a, b uintptr) uintptr {
		switch m {
		case trayMsg:
			switch b {
			case 0x202, 0x405:
				open()
			case 0x205:
				menu, _, _ := user.NewProc("CreatePopupMenu").Call()
				if menu == 0 {
					return 0
				}
				defer user.NewProc("DestroyMenu").Call(menu)
				appendItem := user.NewProc("AppendMenuW")
				appendItem.Call(menu, 0, 1, uintptr(unsafe.Pointer(ptr("打开糖果守护"))))
				appendItem.Call(menu, 0, 3, uintptr(unsafe.Pointer(ptr("同步 API 成员"))))
				checked := uintptr(0)
				if notify {
					checked = 8
				}
				appendItem.Call(menu, checked, 4, uintptr(unsafe.Pointer(ptr("本次运行显示异常通知"))))
				appendItem.Call(menu, 0x800, 0, 0)
				appendItem.Call(menu, 0, 2, uintptr(unsafe.Pointer(ptr("退出糖果守护"))))
				var pt struct{ X, Y int32 }
				user.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&pt)))
				user.NewProc("SetForegroundWindow").Call(w)
				cmd, _, _ := user.NewProc("TrackPopupMenu").Call(menu, 0x102, uintptr(pt.X), uintptr(pt.Y), 0, w, 0)
				if cmd == 1 {
					open()
				} else if cmd == 2 {
					closeWindow.Call(w)
				} else if cmd == 3 {
					select {
					case g.refresh <- struct{}{}:
					default:
					}
				} else if cmd == 4 {
					notify = !notify
				}
			}
			return 0
		case openMsg:
			open()
			return 0
		case statusMsg:
			tip, note, latest := summary(g, lastEvent)
			lastEvent = latest
			if lastTip != tip || notify && note != "" {
				lastTip = tip
				n.Tip = [128]uint16{}
				words, _ := syscall.UTF16FromString(tip)
				copy(n.Tip[:], words)
				update := n
				if notify && note != "" {
					update.Flags |= 16
					update.InfoFlags = 1
					title, _ := syscall.UTF16FromString("糖果守护 · 账号状态更新")
					body, _ := syscall.UTF16FromString(note)
					copy(update.Title[:], title)
					copy(update.Info[:], body)
				}
				procNotify.Call(1, uintptr(unsafe.Pointer(&update)))
			}
			return 0
		case 0x10:
			closeWindow.Call(w)
			return 0
		case 0x02:
			trayWindow.CompareAndSwap(w, 0)
			procNotify.Call(2, uintptr(unsafe.Pointer(&n)))
			user.NewProc("PostQuitMessage").Call(0)
			return 0
		}
		if taskMsg != 0 && m == taskMsg {
			procNotify.Call(0, uintptr(unsafe.Pointer(&n)))
			return 0
		}
		v, _, _ := procDefault.Call(w, m, a, b)
		return v
	})
	wc := winClass{Instance: inst, Name: ptr(class), Proc: proc, Icon: icon}
	wc.Size = uint32(unsafe.Sizeof(wc))
	atom, _, _ := user.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&wc)))
	if atom == 0 {
		return false
	}
	defer user.NewProc("UnregisterClassW").Call(uintptr(unsafe.Pointer(wc.Name)), inst)
	w, _, _ := user.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(wc.Name)), uintptr(unsafe.Pointer(wc.Name)), 0, 0, 0, 0, 0, 0, 0, inst, 0)
	if w == 0 {
		return false
	}
	n = notifyData{Wnd: w, Id: 1, Flags: 7, Callback: trayMsg, Icon: icon}
	n.Size = uint32(unsafe.Sizeof(n))
	tip, _ := syscall.UTF16FromString("糖果守护 · 左键打开，右键退出")
	copy(n.Tip[:], tip)
	ok, _, _ := procNotify.Call(0, uintptr(unsafe.Pointer(&n)))
	if ok == 0 {
		closeWindow.Call(w)
		return false
	}
	if smoke {
		time.AfterFunc(250*time.Millisecond, func() { user.NewProc("PostMessageW").Call(w, 0x10, 0, 0) })
	} else {
		trayWindow.Store(w)
		defer trayWindow.CompareAndSwap(w, 0)
		postTrayStatus()
		if !quiet {
			open()
		}
	}
	get := user.NewProc("GetMessageW")
	dispatch := user.NewProc("DispatchMessageW")
	translate := user.NewProc("TranslateMessage")
	var ev msg
	for {
		code, _, _ := get.Call(uintptr(unsafe.Pointer(&ev)), 0, 0, 0)
		if int32(code) <= 0 {
			return code == 0
		}
		translate.Call(uintptr(unsafe.Pointer(&ev)))
		dispatch.Call(uintptr(unsafe.Pointer(&ev)))
	}
}
func run(port int, smoke, quiet bool) string {
	class := "CandyGuard.Companion.Desktop.v3.2.4"
	var dir string
	if smoke {
		class += "." + token(6)
		temp, err := os.MkdirTemp("", "candyguard-check-")
		if err != nil {
			return "自检目录创建失败"
		}
		dir = temp
		defer os.Remove(temp)
		defer os.Remove(filepath.Join(temp, "running.lock"))
		defer os.Remove(filepath.Join(temp, "state.bin"))
	} else {
		existing, _, _ := user.NewProc("FindWindowW").Call(uintptr(unsafe.Pointer(ptr(class))), 0)
		if existing != 0 {
			if !quiet {
				user.NewProc("PostMessageW").Call(existing, openMsg, 0, 0)
			}
			return ""
		}
		if old, _, _ := user.NewProc("FindWindowW").Call(uintptr(unsafe.Pointer(ptr("CandyGuard.Companion.Main.v1"))), 0); old != 0 {
			return "旧版糖果守护正在运行，请先从旧版托盘退出。无需退出 Cockpit。"
		}
		base := os.Getenv("LOCALAPPDATA")
		if !filepath.IsAbs(base) {
			return "找不到本地应用数据目录"
		}
		dir = filepath.Join(base, "CandyGuard", "DesktopV3")
		if os.MkdirAll(dir, 0700) != nil {
			return "无法创建本地配置目录"
		}
	}
	h, e := syscall.CreateFile(ptr(filepath.Join(dir, "running.lock")), syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if e != nil {
		return "糖果守护正在运行或配置目录被占用。如已打开旧版，请等本轮结束后从托盘退出旧版，再启动 3.2.4。无需退出 Cockpit。"
	}
	defer syscall.CloseHandle(h)
	if smoke {
		port = 0
	} else if port < 0 || port > 65535 {
		return "控制台端口无效"
	}
	ln, e := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
	if e != nil {
		return fmt.Sprintf("端口 %d 被占用。可用 CandyGuard.exe -port 17659 指定其他端口。", port)
	}
	defer ln.Close()
	port = ln.Addr().(*net.TCPAddr).Port
	statePath := filepath.Join(dir, "state.bin")
	s, e := openState(statePath, port)
	if e != nil {
		return "无法读取本地配置，请检查 Windows 用户与端口。原配置未被覆盖。"
	}
	g := newGuard(s, port, func(st State) error { return writeState(statePath, st) })
	ticket := token(32)
	srv := &http.Server{Handler: g.handler(ticket), MaxHeaderBytes: 64 << 10, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = srv.Serve(ln) }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if !smoke {
			g.work(ctx)
		}
	}()
	defer func() {
		cancel()
		_ = srv.Close()
		<-done
		if !smoke {
			if e := g.finishOnExit(); e != nil {
				message("检测未能完全停止，请在原版核对 CandyGuard 唤醒任务：" + e.Error())
			}
		}
		g.flush()
		direct.CloseIdleConnections()
	}()
	defer desktopStop()
	home := "http://" + ln.Addr().String() + "/"
	if smoke {
		client := &http.Client{Transport: direct, Timeout: 3 * time.Second}
		for _, asset := range []string{"", "style.css", "app.js"} {
			r, err := client.Get(home + asset)
			if err != nil {
				return "本地服务无法访问"
			}
			n, err := io.Copy(io.Discard, r.Body)
			r.Body.Close()
			if err != nil || n == 0 || r.StatusCode != 200 {
				return "控制台文件自检失败"
			}
		}
		for op, expected := range map[string]string{"view": "Automation", "demo": "可用"} {
			req, _ := http.NewRequest("POST", home+"control", strings.NewReader(fmt.Sprintf("{\"Action\":%q}", op)))
			req.Header.Set("X-Guard-Session", ticket)
			r, err := client.Do(req)
			if err != nil {
				return "本地自检失败"
			}
			body, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil || r.StatusCode != 200 || !strings.Contains(string(body), expected) {
				return "控制台接口自检失败"
			}
		}
	}
	if smoke {
		if err := desktopSelfTest(home + "#" + ticket); err != nil {
			return err.Error()
		}
	}
	if !tray(class, home+"#"+ticket, smoke, quiet, g) {
		return "无法创建系统托盘图标"
	}
	return ""
}
func main() {
	runtime.LockOSThread()
	port := flag.Int("port", 0, "独立窗口本机通信端口，默认自动选择")
	smoke := flag.Bool("selftest", false, "在临时目录验证托盘和控制台，不读取真实配置")
	quiet := flag.Bool("tray", false, "直接进入系统托盘，不打开控制台")
	flag.Parse()
	if s := run(*port, *smoke, *quiet); s != "" {
		if !*smoke {
			message(s)
		}
		os.Exit(1)
	}
}
