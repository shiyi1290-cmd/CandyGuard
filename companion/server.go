package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

//go:embed ui/*
var ui embed.FS

var direct = &http.Transport{
	Proxy:        nil,
	DialContext:  (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConns: 80, MaxIdleConnsPerHost: 20, IdleConnTimeout: 60 * time.Second,
	ResponseHeaderTimeout: 180 * time.Second, DisableCompression: true,
}

func matches(a, b string) bool {
	return b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
func reply(w http.ResponseWriter, n int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(n)
	_ = json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, n int, m string) {
	reply(w, n, map[string]any{"error": map[string]string{"message": m, "type": "candy_guard"}})
}
func (g *Guard) stateView(now int64) any {
	g.mu.Lock()
	defer g.mu.Unlock()
	view := g.s.clone()
	view.Manager = dispatchPlan{}
	// Ordinary UI polling never includes diagnostics, even after a restart.
	for i := range view.History {
		view.History[i].Report = nil
	}
	view.rollover(now)

	quota := g.quotaViewsLocked(view.Members, now)
	var queued []string
	for i := range view.Members {
		m := &view.Members[i]
		m.Account = ""
		m.Source = ""
		m.Binding = ""
		if m.Status == "observing" && m.ObserveUntil <= now {
			m.Status = "normal"
			m.ObserveUntil = 0
		}
		if g.pending[m.ID] || g.release[m.ID] {
			queued = append(queued, m.ID)
		}
	}
	return struct {
		State
		Running    string
		Queue      []string
		Warning    string
		Synced     int64
		SyncError  string
		Online     bool
		Background BackgroundStatus
		Automation AutomationView
		Quota      map[string]quotaView
		Now        int64
	}{view, g.running, queued, g.warning, g.lastSync, g.syncErr, g.online, g.background, g.automation, quota, now}
}
func (g *Guard) handler(session string) http.Handler {
	host := "127.0.0.1:" + strconv.Itoa(g.port)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Host != host && r.Host != "localhost:"+strconv.Itoa(g.port) {
			fail(w, 403, "仅支持本机地址")
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; object-src 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		switch r.URL.Path {
		case "/", "/app.js", "/style.css":
			if r.Method != "GET" {
				w.WriteHeader(405)
				return
			}
			file, mime := "ui/index.html", "text/html"
			switch r.URL.Path {
			case "/app.js":
				file, mime = "ui/app.js", "text/javascript"
			case "/style.css":
				file, mime = "ui/style.css", "text/css"
			}
			body, _ := ui.ReadFile(file)
			w.Header().Set("Content-Type", mime+"; charset=utf-8")
			_, _ = w.Write(body)
		case "/control":
			if r.Method != "POST" || !matches(r.Header.Get("X-Guard-Session"), session) || r.Header.Get("Origin") != "" && r.Header.Get("Origin") != "http://"+host {
				fail(w, 403, "请从托盘重新打开控制台")
				return
			}
			var cmd Command
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
			d.DisallowUnknownFields()
			if d.Decode(&cmd) != nil || d.Decode(&struct{}{}) != io.EOF {
				fail(w, 400, "请求格式错误")
				return
			}
			switch cmd.Action {
			case "view":
			case "diagnose":
				d, found := g.diagnose(r.Context(), cmd.ID)
				if !found {
					fail(w, 404, "这条记录已不在本机检测历史中，请刷新列表。")
					return
				}
				reply(w, 200, d)
				return
			case "preview", "save", "start", "stop", "cancel":
				data, e := g.changePlan(r.Context(), cockpit{}, userDataRoot(), cmd)
				if e != nil {
					fail(w, 409, e.Error())
					return
				}
				if cmd.Action == "preview" {
					reply(w, 200, data)
					return
				}
				select {
				case g.refresh <- struct{}{}:
				default:
				}
			case "inspect":
				g.mu.Lock()
				note := g.automation.Message
				if !g.online {
					note = "正在等待原版 Cockpit 连接。"
				} else if note == "" {
					note = "已连接原版，点击开启自动检测即可。"
				}
				g.mu.Unlock()
				select {
				case g.refresh <- struct{}{}:
				default:
				}
				reply(w, 200, map[string]string{"Status": note})
				return
			case "demo":
				reply(w, 200, demo())
				return
			default:
				if !g.controlMu.TryLock() {
					fail(w, 409, "正在同步，请稍后重试")
					return
				}
				var e error
				if g.closing || g.stopRequested.Load() || (cmd.Action != "sync" && g.snapshot().Manager.busy()) {
					e = errRunning
				} else if cmd.Action == "remove" || cmd.Action == "release" {
					g.approval = signedPreview{}
					e = g.manualPool(r.Context(), cockpit{}, cmd)
					g.idleInfo(userDataRoot(), g.snapshot())
					select {
					case g.refresh <- struct{}{}:
					default:
					}
				} else {
					e = g.change(cmd, time.Now().Unix())
				}
				g.controlMu.Unlock()
				if e != nil {
					fail(w, 400, e.Error())
					return
				}
			}
			reply(w, 200, g.stateView(time.Now().Unix()))
		default:
			http.NotFound(w, r)
		}
	})
}
