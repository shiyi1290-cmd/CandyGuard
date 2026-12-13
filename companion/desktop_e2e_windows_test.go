package main

// Opt-in integration test. The release shell renders the embedded app against
// a loopback test server and a temporary fixture CLI. The test driver below
// and the synthetic observer endpoint are never included in the application.
import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHiddenDesktopOneClick(t *testing.T) {
	exe := os.Getenv("CANDYGUARD_TRAY_TEST_EXE")
	if exe == "" {
		t.Skip("opt in with the released window")
	}
	if !filepath.IsAbs(exe) || filepath.Base(exe) != "CandyGuard.exe" {
		t.Fatal("expected the unpacked release")
	}
	driver := filepath.Join(filepath.Dir(exe), "support", "CandyGuard.UI.exe")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := os.MkdirTemp(base, "CandyGuard-WindowCheck-")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanTestProfile(base, profile)
	var env []string
	for _, v := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(v), "WEBVIEW2_") {
			env = append(env, v)
		}
	}
	env = append(env, "TEMP="+profile, "TMP="+profile)
	g, dir, original := fixtureDesktop(t)
	g.controller(context.Background(), cockpit{}, dir)
	if !g.online || len(g.s.Members) != 2 || userDataRoot() != dir || filepath.Dir(findCLI()) != filepath.Join(filepath.Dir(dir), "Cockpit Tools") {
		t.Fatal("not an isolated fixture")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g.port = listener.Addr().(*net.TCPAddr).Port
	session := token(32)
	actual := g.handler(session)
	js, _ := ui.ReadFile("ui/app.js")
	const marker = "document.documentElement.dataset.ready = 'true';"
	if strings.Count(string(js), marker) != 1 {
		t.Fatal("missing desktop readiness hook")
	}
	testJS := strings.Replace(string(js), marker, "document.documentElement.dataset.initialized = 'true';", 1) + `
;(async()=>{
  let stage=1;
  try {
    const step=async (id,yes)=>{
      await fetch('/checkpoint/'+stage);
      if(!yes || $(id).disabled) throw Error();
      await $(id).onclick();
      stage++;
    };
    const confirmed=async(label,confirm)=>{
      await fetch('/checkpoint/'+stage);
      const b=Array.from($('members').querySelectorAll('button')).find(el=>el.textContent===label);
      if(!b || b.disabled) throw Error();
      const result=b.onclick();
      if(!$('ask').open || $('accept').textContent!==confirm) throw Error();
      $('accept').click();
      await fetch('/checkpoint/'+stage+'-accepted');
      await result;
      stage++;
    };
    const changeParallel=async(from,to,expected)=>{
      await step('settings',data.Settings.Concurrency===from);
      if(!$('cfg').open || $('concurrency').value!==String(from)) throw Error();
      $('concurrency').value=String(to);
      $('concurrency').onchange();
      await $('cfgForm').onsubmit({preventDefault(){}});
      if($('cfg').open || data.Settings.Concurrency!==to ||
        $('parallel').textContent!==expected || inFlight()) throw Error();
      stage++;
    };
    while(!document.documentElement.dataset.initialized) await new Promise(r=>setTimeout(r,50));
    if($('parallel').textContent!=='2 路并发' || viewDelay()!==30000) throw Error();
    await changeParallel(2,1,'1 路串行');
    await step('once',!enabled() && $('mode').textContent==='仅监测');
    await step('activate',$('preview').open && $('dailyEstimate').hidden &&
      $('previewDescription').textContent.includes('1 路串行') &&
      $('perRound').textContent==='2 次' && $('activate').textContent==='确认立即检测 · 仅监测');
    await step('cancelOnce',single() && !enabled() && !$('batch').hidden &&
      data.Automation.Current.length===1 && viewDelay()===4000 &&
      $('received').textContent==='已收 0 / 2 个结果' && $('toggle').disabled);
    await changeParallel(1,2,'2 路并发');
    await step('toggle',$('count').textContent==='2' && $('mode').textContent==='仅监测' && !enabled());
    await step('activate',$('preview').open && !$('dailyEstimate').hidden && $('targetList').children.length===2 &&
      $('previewDescription').textContent.includes('2 路并发') &&
      $('perRound').textContent==='2 次' && $('perDay').textContent==='8 次/天' &&
      $('activate').textContent==='确认开启 · 仅监测');
    await step('toggle',enabled() && data.Automation.InFlight && data.Automation.Current.length===2 &&
      $('once').disabled && $('toggleLabel').textContent==='停止自动检测');
    if(enabled() || data.Automation.InFlight || $('toggleLabel').textContent!=='开启自动检测') throw Error();
    // Exercise the cooling display without issuing a request or changing the controller.
    const original=data;
    try {
      data={...original,CooldownUntil:now()+1800,Automation:{...original.Automation}};
      render();updateActions();
      if(!$('once').disabled || !$('toggle').disabled || $('cooldown').hidden ||
        !$('cooldown').textContent.includes('429')) throw Error();
      data.Automation.Enabled=true;
      render();updateActions();
      if(!$('once').disabled || $('toggle').disabled || $('toggleLabel').textContent!=='停止自动检测') throw Error();
    } finally {
      data=original;render();updateActions();
    }
    await confirmed('移出 API','确认移出');
    if($('count').textContent!=='1' || !data.Members.some(m=>m.Owned && m.ManualHold)) throw Error();
    await confirmed('手动加回','确认加回');
    if($('count').textContent!=='2' || data.Members.some(m=>m.Owned || m.Pending || m.ManualHold) ||
      !$('toast').textContent.includes('已加回 API 服务')) throw Error();
    stage=0;
  }catch{}
  await fetch('/fixture-stage/'+stage);
  document.documentElement.dataset.ready='true';
})();
`
	stage := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/checkpoint/") {
			t.Log("fixture", r.URL.Path)
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/app.js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			io.WriteString(w, testJS)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/fixture-stage/") {
			select {
			case stage <- r.URL.Path:
			default:
			}
			w.WriteHeader(204)
			return
		}
		actual.ServeHTTP(w, r)
	}))
	srv.Listener.Close()
	srv.Listener = listener
	srv.Start()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, driver, "--selftest")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = env
	cmd.Dir = filepath.Dir(driver)
	cmd.Stdin = strings.NewReader(fmt.Sprintf("%s/#%s\n", srv.URL, session))
	if e := cmd.Run(); e != nil {
		t.Fatal("hidden window", e)
	}
	select {
	case msg := <-stage:
		if msg != "/fixture-stage/0" {
			t.Fatal("unexpected desktop stage", msg)
		}
	default:
		t.Fatal("UI did not finish the click sequence")
	}
	s := g.snapshot()
	if s.Manager.Enabled || s.Manager.busy() || s.Settings.Mode != "monitor" || s.Settings.Concurrency != 2 || len(s.Members) != 2 {
		t.Fatal("unexpected final state")
	}
	for _, m := range s.Members {
		if m.Owned || m.ManualHold || m.Pending != "" {
			t.Fatal("fixture member not restored")
		}
	}
	requireFile(t, filepath.Join(dir, rulesName), original)
	t.Log("hidden WebView2: default 2 -> serial check + cancel -> 2 parallel preview + start/stop; cooldown controls, idle/active polling, manual remove/add via fixture CLI; original rules restored")
}
