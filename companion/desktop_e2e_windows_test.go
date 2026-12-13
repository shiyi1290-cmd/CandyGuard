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
	startQuotaTest(t, g, cachedQuota)
	quotaSnapshot(t, g, 2)
	// Exercise a real /control diagnose request over the loopback test server.
	// This fixture does not emit any real requests to Cockpit or upstream.
	raw := `{"error":{"message":"Test service unavailable","code":"service_busy"},"token":"private-value"}`
	r := taskResult(wakeRow{HTTPStatus: 503, Error: &raw})
	g.mu.Lock()
	m := &g.s.Members[0]
	m.LastCheck, m.LastResult = startMS/1000+1, r.Kind
	g.s.record(Event{At: m.LastCheck, ID: m.ID, Name: m.Name, Source: "立即检测", Result: r.Kind, Report: r.report})
	g.mu.Unlock()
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
    // Verify the compact account list, keeping full evidence in the log.
    const head=Array.from($('members').querySelectorAll('th'),el=>el.textContent);
    const cells=label=>Array.from($('members').querySelectorAll('td[data-heading="'+label+'"]'));
    const quota=()=>cells('剩余额度')[1];
    const result=()=>cells('上次结果')[1];
    if(head.length!==6 || head[2]!=='剩余额度' || head[3]!=='上次结果' ||
       cells('剩余额度')[0].textContent!=='—' || !quota().textContent.includes('5小时 79%') ||
       !quota().textContent.includes('周 62%') || result().textContent!=='—') throw Error();
    const liveResult=cells('上次结果')[0].querySelector('button');
    if(!liveResult || liveResult.textContent!=='未判定' || JSON.stringify(data).includes('Test service unavailable')) throw Error();
    await liveResult.onclick();
    if(!$('evidence').open || !$('diagnosisTitle').textContent.includes('HTTP 503') ||
       !$('diagnosisMessage').textContent.includes('Test service unavailable') ||
       !$('diagnosisMessage').textContent.includes('service_busy') ||
       $('evidence').textContent.includes('private-value')) throw Error();
    $('evidence').querySelector('[data-close]').click();
    const prior=data;
    const sample={UpdatedAt:now()-600,Hourly:{RemainingPercent:0,WindowMinutes:300,ResetAt:now()+100},
      Weekly:{RemainingPercent:84,WindowMinutes:10080}};
    const answer='21（12★ + 9●）';
    const who={...prior.Members[1],LastCheck:now()-90,Answer:answer,LastResult:'通过',Status:'normal'};
    data={...prior,Members:[prior.Members[0],who],Quota:{...prior.Quota,[who.ID]:sample},
      History:[{ID:who.ID,Name:who.Name,At:who.LastCheck,Result:'通过',Answer:answer,Source:'立即检测'}]};
    renderMembers();
    const parts=quota().querySelectorAll('.quotaCell>span');
    if(parts.length!==2 || parts[0].textContent!=='5小时 0%' || parts[1].textContent!=='周 84%' ||
       !parts[0].querySelector('.quotaEmpty') || parts[0].offsetTop!==parts[1].offsetTop ||
       quota().querySelector('small,[title]') || /缓存|用尽|更新|:/.test(quota().textContent) ||
       document.documentElement.scrollWidth>window.innerWidth+1) throw Error();
    for(const [raw,want] of [['通过','正确'],['答错','错误'],['唤醒异常','未判定'],['HTTP 429','未判定'],['请求超时','未判定']]) {
      who.LastResult=raw;
      renderMembers();
      if(result().textContent!==want || result().querySelector('small,[title]') ||
         result().closest('tr').textContent.includes(answer)) throw Error();
    }
    who.LastResult='通过';
    who.EpochMS=(who.LastCheck-100)*1000;
    renderMembers();
    if(result().textContent!=='正确') throw Error();
    data.History.unshift({ID:who.ID,At:who.LastCheck+10,Result:'未判定'});
    renderMembers();
    if(result().textContent!=='未判定') throw Error();
    data.History.shift();
    sample.Hourly.ResetAt=now()-2;
    renderMembers();
    if(quota().textContent.includes('0%') || !quota().textContent.includes('5小时 —')) throw Error();
    sample.Hourly=null;
    sample.Stale=true;
    renderMembers();
    if(!quota().textContent.includes('周 84%') || !quota().querySelector('.quotaMuted') || quota().querySelector('small')) throw Error();
    showLog(who.ID);
    if(!$('logs').textContent.includes(answer) || !$('logs').textContent.includes(stamp(who.LastCheck))) throw Error();
    tab(false);

    // Only the read-only diagnosis is synthetic. Never use an account ID or
    // the previous result's ID to fetch details for a missing history entry.
    const originalAPI=api, requests=[];
    const message='<b>请求过多</b>\n'+'x'.repeat(240);
    const event={ID:who.ID,Name:who.Name,At:who.LastCheck,Source:'立即检测'};
    const issue={...event,Result:'HTTP 429',Decision:'暂停发题。',DetailID:'current'};
    const missed={...event,At:who.LastCheck+10,Result:'未判定',DetailID:'missed'};
    const manual={...event,At:who.LastCheck+20,Result:'手动'};
    let finish;
    api=(action,args)=>{
      if(action!=='diagnose') return originalAPI(action,args);
      requests.push(args.ID);
      if(args.ID==='current') return {Status:429,Origin:'Cockpit',Message:message,Note:issue.Decision};
      if(args.ID==='missed') return {Status:0,Origin:'任务调度',Message:'',Note:'本轮没有收到回包。'};
      if(args.ID==='delayed') return new Promise(resolve=>{finish=resolve;});
      throw Error();
    };
    const dialog=$('evidence');
    const openEvidence=b=>{
      if(!b || b.disabled || dialog.open) throw Error();
      const pending=b.onclick();
      if(!dialog.open) throw Error();
      return pending;
    };
    const openResult=()=>openEvidence(result().querySelector('button'));
    const closeEvidence=()=>dialog.querySelector('[data-close]').click();
    const checkIssue=()=>{
      if($('diagnosis').hidden || !$('diagnosisTitle').textContent.includes('Cockpit') ||
         !$('diagnosisTitle').textContent.includes('HTTP 429') || $('diagnosisMessage').textContent!==message ||
         $('diagnosisMessage').querySelector('b') || !$('details').textContent.includes('未判定') ||
         dialog.textContent.split(issue.Decision).length!==2 || dialog.scrollWidth>dialog.clientWidth+1) throw Error();
      closeEvidence();
    };
    try {
      who.LastResult=issue.Result;
      data.History=[manual,{...issue,ID:prior.Members[0].ID,DetailID:'other'},
        {...issue,Result:'唤醒异常',DetailID:'different'},issue,{...issue,DetailID:'old'}];
      renderMembers();
      if(result().textContent!=='未判定' || requests.length) throw Error();
      await openResult();
      checkIssue();

      // A close and reopen must invalidate late replies, even before a
      // deferred WebView2 close event arrives.
      data.History=[{...issue,DetailID:'delayed'}];
      renderMembers();
      const delayed=openResult();
      if(!$('diagnosisNote').textContent.includes('正在读取')) throw Error();
      closeEvidence();
      data.History.unshift(manual,missed);
      renderMembers();
      await openResult();
      finish({Message:'旧报错'});
      await delayed;
      if(!$('diagnosisTitle').textContent.includes('任务调度') || $('diagnosisTitle').textContent.includes('HTTP') ||
         $('diagnosisNote').textContent!=='本轮没有收到回包。' || !$('diagnosisMessage').hidden ||
         dialog.textContent.includes('旧报错')) throw Error();
      closeEvidence();

      data.History=[manual,missed,issue];
      showLog(who.ID);
      const row=$('logs').querySelector('tbody tr:last-child');
      for(const i of [2,5]) {
        await openEvidence(row.cells[i].querySelector('button'));
        checkIssue();
      }
      tab(false);
      data.History=[{...issue,At:who.LastCheck-1}];
      renderMembers();
      await openResult();
      if(!$('diagnosisNote').textContent.includes('未找到')) throw Error();
      closeEvidence();
      data.History=[{...issue,DetailID:''}];
      renderMembers();
      await openResult();
      if(!$('diagnosisNote').textContent.includes('没有保存')) throw Error();
      closeEvidence();
      who.LastResult='答错';
      data.History=[manual,{...event,Result:'答错',Answer:'20'}];
      renderMembers();
      await openResult();
      if(!$('diagnosis').hidden || !$('details').textContent.includes('解析答案20') ||
         !$('details').textContent.includes(answer) || requests.join(',')!=='current,delayed,missed,current,current') throw Error();
      closeEvidence();
    } finally { api=originalAPI; }
    data=prior;
    showLog();
    tab(false);
    renderMembers();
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
	t.Log("hidden WebView2: one-line quotas (0% / 84%), no timing text, correct/wrong/undetermined, HTTP 503 through real /control diagnose, account and log diagnosis clicks, literal error text, late and missing responses, answer detail, layout; default 2 -> serial check + cancel -> 2 parallel preview + start/stop; cooldown controls, idle/active polling, manual remove/add via fixture CLI; original rules restored")
}
