package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	clockHour      int64 = 3600
	confirmDelay   int64 = 300
	breakerWindow  int64 = 600
	isolationDelay int64 = 1800
	defaultPort          = 17658
)

type Settings struct {
	Model, Effort, Mode string
	Interval            int
	Concurrency         int
}
type Member struct {
	ID, Name, Status, LastResult, Answer         string
	Account, Source, Mode                        string
	Paused, Owned, Eligible                      bool
	ManualHold                                   bool
	Pending                                      string
	LastCheck, Next, ObserveUntil, GoodAt, BadAt int64
	Step                                         int
	Generation                                   uint64
	Binding                                      string
	EpochMS, LastFinishMS                        int64
	LastJudgedMS                                 int64
	ScheduledAt                                  int64
	RegularAt                                    int64
}
type Event struct {
	At                                                int64
	ID, Name, Source, Result, Answer, Decision, Model string
	MS                                                int64
	DetailID                                          string      `json:",omitempty"`
	Report                                            *diagnostic `json:",omitempty"`
}
type State struct {
	Version        int
	Settings       Settings
	NextGeneration uint64
	AutoSinceMS    int64
	BreakerUntil   int64
	CooldownUntil  int64
	Members        []Member
	History        []Event
	Day            string
	Used           int
	Manager        dispatchPlan
}
type Guard struct {
	controlMu        sync.Mutex
	stopRequested    atomic.Bool
	automation       AutomationView
	approval         signedPreview
	closing          bool
	workerMu         sync.Mutex
	mu               sync.Mutex
	s                State
	save             func(State) error
	pending          map[string]bool
	wake             chan struct{}
	running, warning string
	background       BackgroundStatus
	clock            func() time.Time
	startedMS        int64
	seen             map[[32]byte]int64
	quotas           *quotaCache
	lastSync         int64
	syncErr          string
	refresh          chan struct{}
	release          map[string]bool
	online           bool
	dirty            bool
	port             int
}

func token(n int) string {
	b := make([]byte, n)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func initial() State {
	return State{Version: 1, Settings: Settings{Model: "gpt-5.6-luna", Effort: "high", Mode: "monitor", Interval: 6, Concurrency: 2}, Members: []Member{}, History: []Event{}}
}
func newGuard(s State, port int, save func(State) error) *Guard {
	// Earlier releases recorded the verdict, not a link to its diagnostic.
	s.History = append([]Event{}, s.History...)
	for i := range s.History {
		s.History[i].prepareDetail()
	}
	for _, m := range s.Members {
		if m.Generation > s.NextGeneration {
			s.NextGeneration = m.Generation
		}
	}
	g := &Guard{s: s, port: port, save: save, startedMS: time.Now().UnixMilli(), seen: make(map[[32]byte]int64), pending: make(map[string]bool), refresh: make(chan struct{}, 1), release: make(map[string]bool), wake: make(chan struct{}, 1)}
	g.displayPlan("", 0)
	return g
}
func (g *Guard) clockTime() time.Time {
	if g.clock != nil {
		return g.clock()
	}
	return time.Now()
}
func (s *State) invalidate(m *Member, atMS int64) {
	s.NextGeneration++
	m.Generation = s.NextGeneration
	m.EpochMS = atMS
}
func (m *Member) resetChecks() {
	m.LastResult = ""
	m.Answer = ""
	m.LastCheck = 0
	m.GoodAt = 0
	m.BadAt = 0
	m.ObserveUntil = 0
	m.Step = 0
	if !m.Owned {
		m.Status = "untested"
		m.Next = 0
	}
}
func (s State) clone() State {
	s.Members = append([]Member{}, s.Members...)
	s.History = append([]Event{}, s.History...)
	s.Manager.Targets = append([]string(nil), s.Manager.Targets...)
	s.Manager.Round = append([]string(nil), s.Manager.Round...)
	s.Manager.Queue = append([]string(nil), s.Manager.Queue...)
	s.Manager.Received = append([]string(nil), s.Manager.Received...)
	return s
}
func (s *State) member(id string) *Member {
	for i := range s.Members {
		if s.Members[i].ID == id {
			return &s.Members[i]
		}
	}
	return nil
}
func (g *Guard) commit(s State) error {
	if err := g.save(s); err != nil {
		g.warning = "本地状态保存失败，请检查磁盘空间和权限。"
		return errors.New(g.warning)
	}
	g.s = s
	g.warning = ""
	g.dirty = false
	return nil
}
func (g *Guard) flush() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dirty {
		_ = g.commit(g.s)
	}
}
func day(now int64) string { return time.Unix(now, 0).Local().Format("2006-01-02") }
func (s *State) rollover(now int64) {
	if d := day(now); s.Day != d {
		s.Day = d
		s.Used = 0
	}
}
func (m Member) allowed() bool {
	return !m.Paused && m.Eligible && m.Pending == "" && !m.Owned && m.Status != "isolated"
}
func (m Member) canCheck() bool { return !m.Paused && m.Eligible && m.Pending == "" }
func (m *Member) restore(now int64) {
	m.Status = "observing"
	m.ObserveUntil = now + 2*clockHour
	// Observation starts immediately. We don't schedule a new task here, and
	// any new, verified observation within the two-hour window is meaningful.
	m.Next = 0
	m.Step = 0
	m.BadAt = 0
}
func (s *State) canIsolate(id string, now int64) string {
	backup := false
	failures := 0
	for _, other := range s.Members {
		if other.BadAt > 0 && other.BadAt <= now && other.BadAt >= now-breakerWindow {
			failures++
		}
		if other.ID != id && other.allowed() && (other.Status == "normal" || other.Status == "observing") && other.GoodAt > 0 && other.GoodAt <= now && other.GoodAt >= now-24*clockHour {
			backup = true
		}
	}
	if failures >= 3 && s.BreakerUntil <= now {
		s.BreakerUntil = now + breakerWindow
	}
	if now < s.BreakerUntil {
		return "多账号短时异常，暂缓隔离"
	}
	if !backup {
		return "保留最后可用线路：请先验证备用账号"
	}
	return ""
}
func (s *State) grade(m *Member, result Result, now int64) string {
	if m.Status == "observing" && now >= m.ObserveUntil {
		m.Status = "normal"
		m.ObserveUntil = 0
	}
	m.LastCheck = now
	m.LastResult = result.Kind
	m.Answer = result.Answer
	if result.Kind == "通过" {
		m.GoodAt = now
		m.BadAt = 0
		if m.Status == "isolated" {
			m.restore(now)
			return "恢复分流，观察 2 小时"
		}
		if m.Status != "observing" {
			m.Status = "normal"
		}
		m.Next = 0
		m.Step = 0
		return "通过"
	}
	if result.Kind != "答错" {
		// An inconclusive result is neither a failure nor evidence of a live fallback.
		m.GoodAt = 0
		m.Next = 0
		switch m.Status {
		case "isolated":
			m.Next = now + isolationDelay
		case "suspected":
			// A protocol or network failure on the confirmation must not
			// keep spending another request every five minutes.
			return "复测未判定，保留成员，按常规周期再测"
		}
		return "未计入答错"
	}
	m.BadAt = now
	m.GoodAt = 0
	// Count first misses too; the protection must survive restart and manual member edits.
	reason := s.canIsolate(m.ID, now)
	if m.Status == "isolated" {
		if m.Step < 3 {
			m.Step++
		}
		m.Next = now + (isolationDelay << m.Step)
		return "保持隔离"
	}
	confirm := m.Status == "suspected" || m.Status == "observing"
	m.Status = "suspected"
	m.ObserveUntil = 0
	m.Next = now + confirmDelay
	if !confirm {
		if s.BreakerUntil > now {
			return reason
		}
		return "待确认"
	}
	if s.Settings.Mode != "auto" {
		// Report the second miss without retrying forever every five minutes.
		m.Next = 0
		return "复测仍答错，仅提醒，下次按常规周期检测"
	}
	if reason != "" {
		m.Next = now + isolationDelay
		return reason
	}
	m.Status = "isolated"
	m.Step = 0
	m.Next = now + isolationDelay
	return "已移出，最早 30 分钟后采信复测"
}
func (s *State) record(e Event) {
	e.prepareDetail()
	s.History = append([]Event{e}, s.History...)
	if len(s.History) > 100 {
		s.History = s.History[:100]
	}
}

var modelName = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._:/-]{0,99}$")

func validate(c *Settings, port int) error {
	c.Model = strings.TrimSpace(c.Model)
	if !modelName.MatchString(c.Model) {
		return errors.New("探测模型名称不正确")
	}
	switch c.Mode {
	case "manual", "monitor", "auto":
	default:
		return errors.New("请选择运行模式")
	}
	switch c.Effort {
	case "low", "medium", "high", "xhigh":
	default:
		return errors.New("请选择推理档位")
	}
	// Defaults for missing fields from older saved settings.
	if c.Interval == 0 {
		c.Interval = 6
	}
	if c.Concurrency == 0 {
		c.Concurrency = 2
	}
	if c.Concurrency != 1 && c.Concurrency != 2 {
		return errors.New("请选择 1 路串行或 2 路并发")
	}
	switch c.Interval {
	case 1, 3, 6, 12:
	default:
		return errors.New("请选择巡检间隔")
	}
	return nil
}

type Command struct {
	Action, ID string
	Settings   Settings
	Token      string
	Once       bool
	Generation uint64
}

func (g *Guard) change(cmd Command, now int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.s.clone()
	m := s.member(cmd.ID)
	switch cmd.Action {
	case "save":
		if g.running != "" {
			return errors.New("请等当前操作完成再修改")
		}
		c := cmd.Settings
		if err := validate(&c, g.port); err != nil {
			return err
		}
		if c.Model != s.Settings.Model || c.Effort != s.Settings.Effort || c.Mode != s.Settings.Mode {
			s.AutoSinceMS = g.clockTime().UnixMilli()
			for i := range s.Members {
				x := &s.Members[i]
				s.invalidate(x, s.AutoSinceMS)
				// Never count a monitor-only failure as authorization for a later removal.
				if c.Model != s.Settings.Model || c.Effort != s.Settings.Effort || x.Status == "suspected" {
					x.resetChecks()
				}
			}
		}
		s.Settings = c
	case "sync":
		if g.quotas != nil {
			g.quotas.syncAll = true
		}
		select {
		case g.refresh <- struct{}{}:
		default:
		}
		return nil
	case "release":
		if m == nil || !m.Owned || !m.canCheck() || !g.online || g.running == cmd.ID || g.release[cmd.ID] {
			return errors.New("只能加回本工具已确认移出的账号")
		}
		g.release[m.ID] = true
		select {
		case g.wake <- struct{}{}:
		default:
		}
		return nil
	case "forget":
		if g.running != "" {
			return errors.New("请等当前操作完成")
		}
		if m == nil || (!m.Owned && m.Pending == "") || g.running == cmd.ID {
			return errors.New("无法停止跟踪")
		}
		for i, x := range s.Members {
			if x.ID == m.ID {
				s.Members = append(s.Members[:i], s.Members[i+1:]...)
				break
			}
		}
	case "check", "all", "isolated":
		return errors.New("请点击「开启自动检测」，核对本轮名单后确认")
	default:
		return errors.New("未知操作")
	}
	if e := g.commit(s); e != nil {
		return e
	}
	if cmd.ID != "" {
		delete(g.pending, cmd.ID)
		delete(g.release, cmd.ID)
	}
	return nil
}

func demo() []string {
	s := initial()
	s.Settings.Mode = "auto"
	t := int64(1750000000)
	s.Members = []Member{{ID: "a", Name: "账号 A", Eligible: true, Status: "normal", GoodAt: t}, {ID: "b", Name: "账号 B", Eligible: true, Status: "normal", GoodAt: t}}
	m := &s.Members[0]
	var lines []string
	for i, text := range []string{badAnswer, badAnswer, goodAnswer} {
		r := grade(text)
		action := s.grade(m, r, t+[]int64{0, 300, 2100}[i])
		pool := "A + B"
		if m.Status == "isolated" {
			pool = "B"
		}
		lines = append(lines, r.Kind+" · "+action+" → 可用："+pool)
	}
	return lines
}
