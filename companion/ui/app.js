'use strict';

const $ = id => document.getElementById(id);
// Keep the private fragment out of page history, diagnostic text and requests for assets.
let session = location.hash.slice(1);
try {
  if (session) sessionStorage.setItem('cg', session);
  else session = sessionStorage.getItem('cg');
} catch { /* Ephemeral WebView storage is optional. */ }
if (location.hash) history.replaceState(null, '', '/');

const modes = {monitor:'仅监测', auto:'自动移出和加回'};
const efforts = {low:'低', medium:'中', high:'高', xhigh:'超高'};
const periods = [1,3,6,12];
const states = {untested:'未检测', checked:'已检测', normal:'正常', suspected:'待确认', isolated:'已移出', observing:'观察中'};
const criteria = {day:'', member:'', result:''};
const statusText = {
  monitor:'仅监测：自动判分、记录并提醒，不会自动移出或加回任何账号。',
  auto:'自动移出和加回：满足条件时会修改原版 API 服务成员，不删除账号。加回后成员顺序或部分策略可能变化。'
};
let data, timer, requestNumber = 0, pendingAction = '', connected = false, refreshing = false;
let snapshotTime = 0, memberKey = '', logKey = '', submitted = false;
let settingsAtOpen = '', preview = null, previewNumber = 0, evidenceNumber = 0;
let pollTimer, syncWatch = null;
const put = (id, value) => { $(id).textContent = value; };
const element = (tag, value, cls) => {
  const e = document.createElement(tag);
  if (value != null) e.textContent = value;
  if (cls) e.className = cls;
  return e;
};
const stamp = n => n ? new Date(n * 1000).toLocaleString('zh-CN', {
  month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit', second:'2-digit', hour12:false
}) : '—';
const localDay = n => {
  const d = new Date(n * 1000);
  return [d.getFullYear(), String(d.getMonth()+1).padStart(2,'0'), String(d.getDate()).padStart(2,'0')].join('-');
};
const now = () => (data?.Now || Math.floor(snapshotTime / 1000)) + Math.max(0, Math.floor((Date.now() - snapshotTime) / 1000));
const profile = (model, effort) => [model, efforts[effort] || effort].filter(Boolean).join(' / ') || '—';
const warn = (id, message) => {
  const text = message || '';
  if ($(id).textContent !== text) put(id, text);
  $(id).hidden = !text;
};
const modeOf = s => s.Mode === 'auto' ? 'auto' : 'monitor';
const intervalOf = s => periods.includes(s.Interval) ? s.Interval : 6;
const validConcurrency = n => n === 1 || n === 2;
const concurrencyText = n => n===2 ? '2 路并发' : '1 路串行';
const planFields = s => ({
  Mode:modeOf(s), Model:s.Model, Effort:s.Effort, Interval:intervalOf(s), Concurrency:s.Concurrency
});
const eligible = m => m.Eligible && !m.Pending && !m.Paused && !m.ManualHold;
const enabled = () => !!data?.Automation?.Enabled;
const inFlight = () => !!data?.Automation?.InFlight;
const single = () => inFlight() && !!data.Automation.OneShot;
const busy = () => !!(pendingAction || data?.Automation?.Busy);
const cooling = () => data?.CooldownUntil > now();
const mayStart = () => connected && data?.Online && !busy() && !cooling() && !data.Automation.Conflict && !inFlight() && !data.Running && !data.Queue?.length;
const settingsRevision = () => JSON.stringify([data.Settings, enabled()]);
const poolRevision = () => JSON.stringify([
  settingsRevision(), data.Online, data.Automation.Conflict, data.Automation.InFlight, data.CooldownUntil,
  data.Members.map(m=>[m.ID,m.Name,m.Generation,m.Paused,m.Owned,m.ManualHold,m.Pending,m.Eligible,data.Background.Protection?.[m.ID]])
]);
function toast(text) {
  warn('toast', text);
  clearTimeout(timer);
  timer = setTimeout(() => { $('toast').hidden = true; }, 4500);
}
function ask(title, message, confirmText, danger = false) {
  const dialog = $('ask');
  put('askTitle', title); put('askText', message); put('accept', confirmText);
  $('accept').className = danger ? 'primary danger' : 'primary';
  dialog.returnValue = '';
  // WebView2 can defer HTMLDialogElement's close event until the next
  // visible frame. Resolve the explicit choice immediately, including if
  // the user closes the window to the tray at the same time.
  return new Promise(resolve => {
    let decided=false;
    const settle = ok => {
      if (decided) return;
      decided=true;
      dialog.oncancel=null;
      $('cancel').onclick=$('accept').onclick=null;
      if(dialog.open) dialog.close(ok ? 'yes' : 'no');
      resolve(ok);
    };
    $('cancel').onclick=()=>settle(false);
    $('accept').onclick=()=>settle(true);
    dialog.oncancel=e=>{e.preventDefault();settle(false);};
    dialog.showModal();
  });
}
document.querySelectorAll('[data-close]').forEach(b => {
  b.onclick = () => { if (!submitted) b.closest('dialog').close(); };
});
for (const id of ['cfg', 'preview']) {
  $(id).addEventListener('cancel', event => { if (submitted) event.preventDefault(); });
}

async function api(Action, extra = {}) {
  if (!session) throw Error('请从系统托盘重新打开糖果守护。');
  const ctrl = new AbortController();
  const changingPool = Action==='remove' || Action==='release';
  const timeout = setTimeout(() => ctrl.abort(), changingPool ? 60000 : 30000);
  try {
    const r = await fetch('/control', {
      method:'POST', cache:'no-store', signal:ctrl.signal,
      headers:{'Content-Type':'application/json', 'X-Guard-Session':session},
      body:JSON.stringify({Action, ...extra})
    });
    const x = await r.json();
    if (!r.ok) throw Error(x.error?.message || '操作失败，请稍后重试。');
    return x;
  } catch (e) {
    if (changingPool && (e.name === 'AbortError' || e instanceof TypeError || e instanceof SyntaxError)) {
      throw Error('没有收到成员变更确认。请先在原版 API 服务核实，避免重复操作。');
    }
    if (e.name === 'AbortError') throw Error('请求超时。请先核实后台状态，避免重复操作。');
    if (e instanceof TypeError || e instanceof SyntaxError) throw Error('未连接到糖果守护，请从系统托盘重新打开。');
    throw e;
  } finally {
    clearTimeout(timeout);
  }
}

// A write supersedes an older poll. Never replay a write on timeout.
async function refresh(action = 'view', extra = {}, errorBox = 'actionError') {
  if (pendingAction || (action === 'view' && refreshing)) return false;
  const writing = action !== 'view';
  clearTimeout(pollTimer);
  const seq = ++requestNumber;
  if (writing) {
    pendingAction = action;
    updateActions();
  } else refreshing = true;
  try {
    const v = await api(action, extra);
    if (seq !== requestNumber) return false;
    if (!v?.Settings || !v.Automation || !validConcurrency(v.Settings.Concurrency)) throw Error('未识别并发设置，请确认已运行 3.2.4 版守护。');
    if ((action==='save' || action==='start') && v.Settings.Concurrency!==extra.Settings.Concurrency) {
      throw Error('并发设置未核实，请先查看当前状态，不要重复提交。');
    }
    v.Members ??= [];
    v.History ??= [];
    v.Background ??= {};
    data = v;
    connected = true;
    snapshotTime = Date.now();
    warn('connectionError', '');
    if (writing) warn('actionError', '');
    render();
    if (syncWatch && (v.Synced>syncWatch.previous || v.SyncError || Date.now()>=syncWatch.until)) {
      toast(v.SyncError || (v.Synced>syncWatch.previous ? '成员已同步。' : '已请求同步，请查看最新成员状态。'));
      syncWatch=null;
    }
    document.documentElement.dataset.ready = 'true';
    return true;
  } catch (e) {
    if (seq !== requestNumber) return false;
    if (!writing) {
      connected = false;
      syncWatch=null;
      put('conn','守护已断开');
      $('conn').className = '';
      put('headline','等待重新连接');
      put('timing','上次同步快照');
      warn('connectionError', e.message + (data ? ' 下方保留上次同步的数据。' : ''));
    } else {
      if (action==='sync') syncWatch=null;
      warn(errorBox, e.message);
    }
    return false;
  } finally {
    if (writing) pendingAction = '';
    else refreshing = false;
    updateActions();
    scheduleView();
  }
}

// Only poll a visible window. Use one timer: while active its local ticks
// update elapsed time, not the backend. Idle views never wake every second.
function viewDelay() {
  if (syncWatch) return 1000;
  if (!connected || !data?.Online || busy() || inFlight() || data.Running) return 4000;
  if (Object.values(data.Quota || {}).some(q => q.Loading)) return 1000;
  const next = cooling() ? data.CooldownUntil : enabled() ? data.Automation.NextAt : 0;
  const seconds=next-now();
  return seconds>0 ? Math.min(30000,(seconds+1)*1000) : 30000;
}
function scheduleView() {
  clearTimeout(pollTimer);
  if (document.hidden || pendingAction || refreshing) return;
  const until=Date.now()+viewDelay();
  function tick() {
    if (document.hidden || pendingAction || refreshing) return;
    const left=until-Date.now();
    if (left<=0) { refresh(); return; }
    if (connected && inFlight()) {
      updateElapsed();
      pollTimer=setTimeout(tick,Math.min(left,1000));
    } else pollTimer=setTimeout(tick,left);
  }
  tick();
}

function updateActions() {
  const blocked = !connected || busy();
  for (const id of ['settings','modeButton','policyEdit']) {
    $(id).disabled = blocked || inFlight();
    $(id).title = inFlight() ? '本批检测结束后可修改设置' : '切换仅监测或自动移出和加回';
  }
  $('sync').disabled = blocked || !!syncWatch;
  $('inspect').disabled = !connected || !!pendingAction;
  $('demo').disabled = !connected;
  $('save').disabled = blocked || inFlight() || submitted || (enabled() && !mayStart());
  $('back').disabled = submitted;
  const waitReason = !connected || !data?.Online ? '请先启动原版 Cockpit 并同步成员' :
    cooling() ? 'HTTP 429，暂停发题至 '+stamp(data.CooldownUntil) :
    data.Automation.Conflict ? '请先解决任务冲突' : inFlight() ? '已有一轮在检测，请等本轮结束' : '正在处理其他请求，请稍候';
  $('once').hidden = single();
  $('once').disabled = !mayStart();
  $('once').title = mayStart() ? '只测一次，不改变自动检测时间' : waitReason;
  $('cancelOnce').hidden = !single();
  $('cancelOnce').disabled = blocked || !single();
  put('cancelOnce', pendingAction==='cancel' ? '正在取消…' : '取消本次检测');
  if (pendingAction==='remove' || pendingAction==='release') {
    warn('activityLine',pendingAction==='remove' ? '正在从 API 服务移出并核实结果…' : '正在加回 API 服务并核实结果…');
  } else if (!data?.Running) warn('activityLine','');
  $('toggle').disabled = enabled() ? blocked : !mayStart();
  $('toggle').title = $('toggle').disabled && !enabled() ? waitReason :
    (enabled() && single() ? '停止定时计划和本次检测' : '');
  $('toggle').className = enabled() ? 'launch stop' : 'launch';
  $('toggleIcon').setAttribute('d',enabled() ? 'M5 5H15V15H5Z' : 'M6 4 16 10 6 16Z');
  put('toggleLabel', pendingAction==='stop' ? '正在停止…' : pendingAction==='start' ? '正在应用…' :
    data?.Automation?.Busy ? '正在同步…' : enabled() ? '停止自动检测' : '开启自动检测');
  if (data) renderMembers();
  if (preview && $('preview').open && !submitted) {
    if (preview.revision !== poolRevision()) {
      preview.invalid = true;
      warn('previewError',cooling() ? waitReason : '设置或名单已变化，请取消后重新核对。');
    }
    $('activate').disabled = !mayStart() || preview.invalid;
  } else $('activate').disabled = true;
}

const phases = {
  queued:'等待 Cockpit 接单', running:'Cockpit 正在执行', collecting:'正在核对结果',
  complete:'本轮已结束', incomplete:'本轮未收齐', waiting:'等待调度', error:'检测异常', idle:'空闲'
};
function received(a) {
  return Math.max(0, Number(a.Completed) || 0, a.Received?.length || 0);
}
function phaseOf(a) {
  if (a.Conflict || a.Error || a.Stage==='error') return phases.error;
  if (!data.Online) return '等待 Cockpit 重新连接';
  if (a.InFlight && (!a.Stage || a.Stage==='idle')) return '等待 Cockpit 回传';
  return phases[a.Stage] || '等待检测结果';
}
function updateElapsed() {
  if (!connected || !inFlight()) return;
  const a = data.Automation;
  const elapsed = a.StartedAt ? Math.max(0, now() - a.StartedAt) : 0;
  const minutes = Math.floor(elapsed/60);
  put('elapsed',a.StartedAt ? '已等 '+(minutes ? minutes+' 分 ' : '')+(elapsed%60)+' 秒' : '');
  const slow = elapsed >= 90 && !received(a) && !a.Error && a.Stage==='queued';
  warn('batchNote',slow ? '还没有接单记录。请确认原版 Cockpit 正在运行、Codex 平台已启用，或点「检查后台」查看详情。' : '');
}
function renderBatch(a) {
  const done = received(a);
  const total = a.Total || a.Targets?.length || 0;
  const finished = !a.InFlight && !!a.LastAt && total>0;
  $('batch').hidden = !a.InFlight && !finished;
  $('runProgress').hidden=finished;
  if (finished) {
    $('batch').className = a.Incomplete || a.Wrong || a.Other ? 'issue' : '';
    put('phase',(a.LastOnce?'立即检测':'自动检测')+' · '+(a.Incomplete?'本轮未收齐':'本轮已结束'));
    put('received','已收 '+done+' / '+total+' 个结果');
    put('elapsed',stamp(a.LastAt));
    put('batchMessage','通过 '+(a.Passed||0)+' 个，答错 '+(a.Wrong||0)+' 个，未判定 '+((a.Other||0)+total-done)+' 个。详情见「检测记录」。');
    warn('batchNote','');
    return;
  }
  if (!a.InFlight) return;
  $('batch').className = a.Error || a.Conflict || a.Stage==='error' ? 'issue' : '';
  put('phase',(a.OneShot ? '立即检测' : '自动检测')+' · '+phaseOf(a));
  put('received','已收 '+done+(total ? ' / '+total : '')+' 个结果');
  const progress = $('runProgress');
  progress.max = Math.max(1,total,done);
  if (total) progress.value = done;
  else progress.removeAttribute('value');
  const info = a.Stage==='queued' ? '已提交任务，等待原版扫描，通常约 30 秒。' :
    a.Stage==='running' ? '原版正在执行检测，守护按组核对结果。' :
    a.Stage==='collecting' ? '收到结果后还需核对成员、模型和任务，判分后显示在「检测记录」。' :
    '判分后可在「检测记录」查看。';
  put('batchMessage',a.Message || info);
  updateElapsed();
}

function render() {
  const {Settings:s, Members:members, Background:bg, Automation:a} = data;
  const inPool = members.filter(m => !m.Owned && !m.Pending);
  const unverified = members.filter(m=>m.Pending).length;
  const active = members.find(m => m.ID === data.Running);
  const paused = inPool.filter(m=>m.Paused).length;
  const protectedCount = inPool.filter(m=>bg.Protection?.[m.ID]).length;
  const candidates = members.filter(eligible).length;
  const ready = data.Online && !data.SyncError;
  const issue = a.Conflict || a.Error || a.Stage==='error' || ((a.Enabled || a.InFlight) && !ready);
  const mode = single() && !a.Enabled ? 'monitor' : modeOf(s);
  put('conn', ready ? 'Cockpit 已连接' : 'Cockpit 未同步');
  $('conn').className = ready ? 'ok' : '';
  put('count', data.Synced || data.Online ? String(inPool.length) : '—');
  put('today',String(data.Used || 0));
  for (const k of ['suspected','isolated','observing']) {
    const value = k==='isolated' ? members.filter(m=>m.Owned&&!m.Pending).length : inPool.filter(m=>m.Status===k).length;
    put(k, String(value));
    $(k).className = value ? 'alert' : '';
  }
  const title = a.Busy ? '正在同步检测计划' : a.Conflict ? '检测任务有冲突' :
    a.InFlight ? (issue ? '检测待核实' : single() ? '本次检测进行中' : '本轮自动检测中') :
    cooling() ? 'HTTP 429 · 暂停发题' :
    issue && a.Enabled ? '自动检测待核实' : a.Enabled ? '自动检测已开启' : '自动检测未开启';
  put('headline', title);
  put('mode', modes[mode]);
  $('modeButton').className = mode==='auto' ? 'auto' : '';
  put('policyHint',!a.Enabled && mode==='auto' ? '自动移出和加回尚未生效，需先开启自动检测。立即检测只监测。' :
    mode==='auto' ? '自动移出和加回已启用。受保护账号只提醒，手动移出的账号需手动加回。' :
    '目前只判分和提醒，不会自动移出或加回账号。');
  put('policyEdit',a.InFlight ? '本轮结束后可切换' : '切换处理方式');
  put('interval',single() && !a.Enabled ? '仅此一次' : (a.Enabled ? '每 ' : '周期 ')+intervalOf(s)+' 小时');
  put('probeModel',profile(s.Model,s.Effort));
  put('parallel',concurrencyText(s.Concurrency));
  put('timing', cooling() ? '暂停至 '+stamp(data.CooldownUntil) : single() ? (a.Enabled ? '不改变自动检测时间' : '自动检测未开启') :
    a.Enabled ? (issue ? '请检查后台' : a.InFlight ? phaseOf(a) : a.NextAt>now() ? '预计下次 '+stamp(a.NextAt) : '等待调度') :
    a.Conflict ? '请核对原版任务' : !ready ? '等待成员同步' : candidates+' 个可检测账号');
  renderBatch(a);
  put('synced',a.LastAt ? '上轮结束 '+stamp(a.LastAt) : data.Synced ? '同步于 '+stamp(data.Synced) : '');
  put('scheduledToday','今日已安排 '+(a.Reserved??0)+' 次');
  put('background',!ready ? '请先启动原版 Cockpit 并同步成员。' :
    a.Enabled ? '覆盖 '+(a.Count ?? bg.Matched ?? 0)+' 人 · 常规约 '+(a.Daily ?? '—')+' 次/天，复测和立即检测另计。' :
    a.InFlight ? '本次检测结束后不会自动继续。' :
    candidates+' 个可检测账号 · 完整一轮预计 '+candidates+' 次。');
  warn('cooldown',cooling() ? '收到 HTTP 429，可能与额度或请求频率有关，请核对剩余额度。本轮剩余检测已取消，不自动重试，也不算答错。暂停新检测至 '+
    stamp(data.CooldownUntil)+'。'+(a.Enabled ? '之后按原计划执行。可随时停止自动检测。' : '自动检测未开启。') : '');
  const reasons = new Set([data.Warning, data.SyncError].filter(Boolean));
  if (a.Message && !a.InFlight && (issue || a.Incomplete || a.Stage==='incomplete') && !(cooling() && a.Message.includes('429'))) reasons.add(a.Message);
  if (a.Conflict && !a.Message) reasons.add('原版已有同名任务。请核对原任务，避免重复发题。');
  warn('notice',[...reasons].join('\n'));
  const notes = [];
  if (a.Incomplete && !a.InFlight && !a.Message) notes.push('上一轮未收齐结果，请检查后台。');
  if (unverified) notes.push(unverified + ' 个成员的变更尚未核实，请先检查原版账号池。');
  if (data.BreakerUntil > now()) notes.push('多个账号短时间内异常，暂停移出至 ' + stamp(data.BreakerUntil) + '。');
  if (members.some(m => m.Owned && !m.ManualHold) && (!a.Enabled || s.Mode !== 'auto')) notes.push('当前不会自动加回已移出的账号。可在下方按需手动加回。');
  warn('attention',notes.join('\n'));
  warn('activityLine',active ? '正在处理：'+active.Name : '');
  const brief=[];
  if (protectedCount) brief.push(protectedCount+' 个仅提醒');
  if (paused) brief.push(paused+' 个已暂停');
  put('poolOverview',brief.join(' · '));
  renderMembers();
  renderHistory();
  updateCountdowns();
}
function badge(label, cls = '') { return element('span', label, 'pill ' + cls); }
function action(label, fn, cls = '') {
  const b = element('button', label, cls);
  b.onclick = fn;
  return b;
}
function table(headers, rows) {
  const t = element('table');
  const head = t.createTHead().insertRow(), body = t.createTBody();
  headers.forEach(label => {
    const th = element('th', label);
    th.scope = 'col';
    head.append(th);
  });
  rows.forEach(cells => {
    const tr = body.insertRow();
    cells.forEach((content, i) => {
      const td = tr.insertCell();
      td.dataset.heading = headers[i];
      if (Array.isArray(content)) td.append(...content);
      else td.append(content);
    });
  });
  return t;
}
function timerNode(until, label, finished) {
  const n = element('span');
  n.dataset.until = String(until);
  n.dataset.label = label;
  n.dataset.finished = finished;
  n.title = label + stamp(until);
  return n;
}
function updateCountdowns() {
  if (!data || !connected) return;
  const current = now();
  for (const el of document.querySelectorAll('[data-until]')) {
    const left = Number(el.dataset.until) - current;
    let text = el.dataset.finished;
    if (left > 0) {
      const minutes = Math.ceil(left / 60);
      const hours = Math.floor(minutes / 60);
      text = el.dataset.label + (hours ? hours + ' 小时 ' : '') + (minutes % 60 ? minutes % 60 + ' 分钟' : '');
    }
    if (el.textContent !== text) el.textContent = text;
  }
}
function status(m) {
  if (m.Pending) return 'pending';
  if (m.Paused) return 'paused';
  if (m.Owned) return 'isolated';
  if (!m.Eligible) return 'unavailable';
  if (m.LastCheck > 0 && (!m.Status || m.Status==='untested')) return 'checked';
  return m.Status || 'untested';
}
function memberBadge(m) {
  switch (status(m)) {
    case 'pending': return badge(m.Pending === 'add' ? '加回待核实' : '移出待核实', 'suspected');
    case 'paused': return badge('原版已暂停');
    case 'unavailable': return badge('无法匹配');
    case 'isolated': return badge(m.ManualHold ? '手动移出' : '已移出','isolated');
    default: return badge(states[status(m)] || '未检测', status(m));
  }
}
function timing(m) {
  if (m.Pending) return '等待核实';
  if (m.ManualHold) return '仅手动加回';
  if (m.Paused || !m.Eligible) return '—';
  if (!connected || !data.Online) return '等待重连';
  const a = data.Automation;
  if (a.InFlight && a.Targets?.includes(m.ID)) {
    if (a.Received?.includes(m.ID)) return badge('结果已收到','observing');
    if (a.Error || a.Conflict || a.Stage==='error') return badge('检测待核实','suspected');
    if (a.Current?.length && !a.Current.includes(m.ID)) return badge('本轮排队中');
    const phase = {queued:'等待接单',running:'等待回传',collecting:'等待收齐'};
    return badge(phase[a.Stage]||'本轮待回传','observing');
  }
  if (!enabled()) return a.InFlight ? '不在本轮' : '未开启';
  if (cooling()) return '暂停发题';
  if (a.Conflict || a.Error) return '等待核实';
  const times = [];
  if (m.ScheduledAt || m.Next) {
    const again = m.Owned || m.Status==='suspected' || m.Status==='observing';
    times.push(timerNode(m.ScheduledAt || m.Next, again ? '距复测约 ' : '距下次约 ', '等待新结果'));
  }
  if (m.ObserveUntil && m.Status === 'observing') {
    const line = element('small');
    line.append(timerNode(m.ObserveUntil, '观察剩余 ', '观察结束'));
    times.push(line);
  }
  return times.length ? times : '按计划检测';
}

function mayRemove(m) {
  return !m.Owned && eligible(m) && m.Mode==='codex' && !!data.Background.Protection && !data.Background.Protection[m.ID];
}
async function memberAction(type, m) {
  const restore = type === 'release';
  const remove = type === 'remove';
  if (inFlight() || busy() || !connected || !data.Online || (remove && !mayRemove(m))) return;
  const title = remove ? '从 API 服务移出此账号？' : restore ? '将账号加回 API 服务？' : '停止跟踪这个账号？';
  const body = remove ? '只移出 API 服务，不删除原版账号，也不改变共用 Key。手动移出后不会自动复测或加回，需要你点「手动加回」。加回后顺序或单号策略可能变化。' :
    restore ? '将通过原版命令加回此成员。不会更改共用 Key，但顺序或单号策略可能变化。'
    : '删除本工具的跟踪记录后，不再安排此账号复测，也不会将其加回 API 服务。请先在原版核实成员状态。';
  if (!await ask(title, m.Name + '\n' + body, remove ? '确认移出' : restore ? '确认加回' : '停止跟踪', !restore)) return;
  const current = data.Members.find(item => item.ID === m.ID);
  if (!connected || !data.Online || busy() || inFlight() || data.Running || data.Queue?.length ||
      !current || current.Generation !== m.Generation || current.Pending !== m.Pending || current.Owned !== m.Owned ||
      current.ManualHold !== m.ManualHold || current.Paused !== m.Paused || current.Eligible !== m.Eligible || (remove && !mayRemove(current))) {
    return warn('actionError', '账号信息已变动，请重新核对后再操作。');
  }
  if (!await refresh(type, {ID:m.ID, Generation:m.Generation})) return;
  if (type==='forget') return toast('已停止跟踪。');
  const member = data.Members.find(item => item.ID===m.ID);
  if (!member || member.Pending || member.Owned!==remove) {
    return warn('actionError','未确认成员已'+(remove ? '移出' : '加回')+'，请在检测记录或原版 API 服务中核对。');
  }
  toast(member.Name+(remove ? ' 已从 API 服务移出。' : ' 已加回 API 服务。'));
}
// The account list shows the two balances only. Use reset times to avoid
// presenting an expired value as a current zero.
function quotaPeriod(w, fallback) {
  const mins = w?.WindowMinutes;
  if (!Number.isInteger(mins) || mins <= 0) return fallback;
  if (mins === 10080) return '周';
  if (mins % 1440 === 0) return (mins / 1440) + '天';
  if (mins % 60 === 0) return (mins / 60) + '小时';
  return mins + '分钟';
}

function quotaCell(m) {
  const q = data.Quota?.[m.ID];
  if (!q?.Hourly && !q?.Weekly) return element('span', '—', 'quotaMuted');
  const box = element('span', null, 'quotaCell');
  const stale = q.Stale || !q.UpdatedAt || !data.Online;
  for (const [w, fallback] of [[q.Hourly,'短期'], [q.Weekly,'周']]) {
    const pct = w?.RemainingPercent;
    const valid = Number.isInteger(pct) && pct >= 0 && pct <= 100 &&
      !(w.ResetAt > 0 && w.ResetAt <= now());
    const part = element('span', quotaPeriod(w, fallback)+' ');
    const tone = !valid || stale ? 'quotaMuted' : pct === 0 ? 'quotaEmpty' : '';
    part.append(element('b', valid ? pct+'%' : '—', tone));
    box.append(part);
  }
  return box;
}

function memberRecords(list) {
  const members = new Map(list.map(m => [m.ID, m]));
  const records = new Map();
  // History is newest first. Missing replies have a log entry but no LastCheck.
  for (const h of data.History) {
    const m = members.get(h.ID);
    if (!m || records.has(h.ID) || h.Result === '手动') continue;
    const missed = h.Result === '未判定' && h.At > (m.LastCheck || 0) && h.At * 1000 >= (m.EpochMS || 0);
    if (missed || (m.LastCheck && h.At === m.LastCheck && h.Result === m.LastResult)) records.set(h.ID, h);
  }
  return records;
}
function resultLink(label, cls, h, missing = false) {
  const b = action(label, () => evidence(h, missing), 'resultLink ' + cls);
  b.setAttribute('aria-haspopup', 'dialog');
  b.setAttribute('aria-label', label + '，查看' + h.Name + '的检测详情');
  return b;
}
function lastVerdict(m, h) {
  if (!h && !m.LastCheck) return element('span', '—', 'verdict');
  const record = h || {Name:m.Name, At:m.LastCheck, Result:m.LastResult};
  if (record.Result === '通过') return element('span', '正确', 'verdict correct');
  const wrong = record.Result === '答错';
  return resultLink(wrong ? '错误' : '未判定', wrong ? 'verdict wrong' : 'verdict', record, !h);
}

function renderMembers() {
  const q = $('search').value.trim().toLowerCase(), filter = $('memberStatus').value;
  const list = data.Members;
  const a = data.Automation;
  const quotas = data.Quota || {};
  const expired = Object.values(quotas).map(v => [v.Hourly,v.Weekly].map(w => w?.ResetAt > 0 && w.ResetAt <= now()));
  const records = memberRecords(list);
  const key = JSON.stringify([q, filter, list, quotas, expired, [...records], data.Running, data.Queue, data.Online, connected, busy(), enabled(),
    a.Conflict, a.Error, a.InFlight, a.Stage, a.Targets, a.Current, a.Received, cooling(), data.Background.Protection]);
  if (memberKey === key) return;
  memberKey = key;
  const filtered = list.filter(m => (!q || m.Name.toLowerCase().includes(q)) && (!filter || (filter==='protected' ? !!data.Background.Protection?.[m.ID] : status(m) === filter)));
  $('poolTools').hidden = !list.length;
  put('memberCount', q || filter ? filtered.length+' / '+list.length+' 个账号' : '');
  $('empty').hidden = filtered.length > 0;
  if (!filtered.length) {
    $('members').replaceChildren();
    put('empty', list.length ? '没有符合条件的成员，请调整筛选。' : data.Online
      ? '账号池为空。请先在原版 API 服务中添加成员，再点「同步成员」。'
      : '正在等待原版 Cockpit。请确认原版在运行，稍后重新同步。');
    return;
  }
  const rows = filtered.map(m => {
    const controls = element('div', null, 'actions');
    const unavailable = !connected || !data.Online || busy() || inFlight() || !!data.Running || !!data.Queue?.length;
    const control = (label, type, cls = '') => {
      const b = action(label, () => memberAction(type,m),cls);
      b.disabled = unavailable;
      b.title = inFlight() ? '请等本轮检测结束后再变更 API 成员' : label+' · '+m.Name;
      controls.append(b);
    };
    if (mayRemove(m)) control('移出 API','remove','remove');
    if (m.Owned && !m.Pending && m.Eligible && !m.Paused) {
      control('手动加回','release');
    }
    controls.append(action('记录', () => showLog(m.ID), 'bare'));
    if (m.Owned || m.Pending) {
      control('停止跟踪','forget','bare danger');
    }
    const label=element('div');
    label.append(element('strong', m.Name));
    const why=data.Background.Protection?.[m.ID];
    if (why && !m.Owned) label.append(element('small','受保护 · '+why,'protectReason'));
    return [label, memberBadge(m), quotaCell(m), lastVerdict(m, records.get(m.ID)), timing(m), controls];
  });
  $('members').replaceChildren(table(['账号', '状态', '剩余额度', '上次结果', '检测安排', '操作'], rows));
  updateCountdowns();
}

function details(id, fields) {
  const box = $(id);
  box.replaceChildren();
  fields.forEach(([term, value]) => box.append(element('dt', term), element('dd', value ?? '—')));
}
async function evidence(h, missing = false) {
  const seq = ++evidenceNumber;
  const dialog = $('evidence');
  const manual = h.Result === '手动';
  const issue = !manual && h.Result !== '通过' && h.Result !== '答错';
  put('evidenceTitle', issue ? '检测异常详情' : '检测详情');
  $('diagnosis').hidden = !issue;
  warn('evidenceNote', manual || issue ? '' : missing ? '未找到这次检测的记录，暂无答案详情。' : '单次答错不代表模型整体能力下降。');
  function display({Origin, Status, Message, Note} = {}) {
    const http = Number.isInteger(Status) && Status >= 100 && Status <= 599 ? 'HTTP ' + Status : '';
    put('diagnosisTitle', issue ? [Message ? '返回报错' : '异常原因', Origin, http].filter(Boolean).join(' · ') : '');
    warn('diagnosisMessage', Message);
    warn('diagnosisNote', Note && Note !== Message ? Note : '');
    const fields = [['账号', h.Name], ['记录时间', stamp(h.At)]];
    if (!missing) fields.push([manual ? '操作' : '来源', h.Source]);
    if (!manual) {
      if (!missing) fields.push(['模型 / 强度', h.Model || '—']);
      fields.push(['判定', issue ? '未判定' : h.Result]);
      if (issue && h.Result && h.Result !== '未判定' && h.Result !== http) fields.push(['异常类型', h.Result]);
      if (!missing && (!issue || h.Answer)) fields.push(['解析答案', h.Answer || '—'], ['参考答案', '21（12★ + 9●）']);
    }
    if (!missing && (!h.Decision || (h.Decision !== Note && h.Decision !== Message))) fields.push(['处理结果', h.Decision || '—']);
    if (!manual && !missing) fields.push(['耗时', h.MS > 0 ? (h.MS / 1000).toFixed(1) + ' 秒' : '—']);
    details('details', fields);
  }
  const lookup = issue && h.DetailID;
  display(issue ? {Note:lookup ? '正在读取报错…' : missing ? '未找到这次检测的记录，暂无报错详情。' : '这条记录没有保存返回的报错。'} : {});
  dialog.showModal();
  dialog.scrollTop = 0;
  if (!lookup) return;
  let result;
  try {
    result = await api('diagnose', {ID:h.DetailID});
  } catch {
    result = {Note:'读取报错失败，请稍后重新打开详情。'};
  }
  if (seq !== evidenceNumber || !dialog.open) return;
  display(result?.Message || result?.Note || result?.Status ? result : {Note:'这条记录没有可显示的报错。'});
}
function renderHistory() {
  const accountNames = new Map(data.Members.map(m => [m.ID, m.Name]));
  data.History.forEach(h => { if (h.ID && !accountNames.has(h.ID)) accountNames.set(h.ID, h.Name); });
  if (!accountNames.has(criteria.member)) criteria.member = '';
  const key = JSON.stringify([criteria, data.History, [...accountNames], enabled(), inFlight(), data.Automation.Stage]);
  if (logKey === key) return;
  logKey = key;
  const select = $('logMember');
  select.replaceChildren(new Option('全部账号',''));
  accountNames.forEach((name, id) => select.append(new Option(name, id)));
  select.value = criteria.member;
  $('logResult').value = criteria.result;
  $('logDay').value = criteria.day;
  const rows = data.History.filter(h =>
    (!criteria.member || h.ID === criteria.member) &&
    (!criteria.day || localDay(h.At) === criteria.day) &&
    (!criteria.result || (criteria.result === 'other' ? !['通过','答错'].includes(h.Result) : h.Result === criteria.result))
  );
  put('logCount', rows.length + ' / ' + data.History.length + ' 条');
  if (!rows.length) {
    $('logs').replaceChildren(element('div', data.History.length
      ? '没有匹配的记录。可重置筛选或等待新结果。'
      : inFlight() ? '本轮尚未判分。请看上方进度，Cockpit 按小批次回传结果。'
      : enabled() ? '暂无记录。收到并核对结果后，会在这里显示。' : '暂无记录。可点「立即检测」先测一轮。', 'empty'));
    return;
  }
  const result = h => {
    if (h.Result === '通过') return badge('通过','normal');
    if (h.Result === '手动') return h.Result;
    if (h.Result === '答错') return resultLink('答错', 'pill isolated', h);
    return resultLink(h.Result || '未判定', 'logIssue', h);
  };
  $('logs').replaceChildren(table(['账号 / 来源','时间','判定','糖果答案','处理结果','操作'], rows.map(h => [
    [element('strong', h.Name), element('small', h.Source)],
    stamp(h.At), result(h), h.Answer || '—', h.Decision || '—', action('详情', () => evidence(h), 'bare')
  ])));
}
function showLog(member = '') {
  if (!data) return;
  Object.assign(criteria, {member, result:'', day:''});
  renderHistory();
  tab(true);
}
function tab(logs) {
  $('poolView').hidden = logs;
  $('logView').hidden = !logs;
  $('poolTab').setAttribute('aria-pressed', String(!logs));
  $('logTab').setAttribute('aria-pressed', String(logs));
}
$('poolTab').onclick = () => tab(false);
$('logTab').onclick = () => tab(true);
$('search').oninput = $('memberStatus').onchange = () => { if (data) { renderMembers(); updateCountdowns(); } };
$('logMember').onchange = $('logResult').onchange = $('logDay').onchange = () => {
  Object.assign(criteria, {member:$('logMember').value, result:$('logResult').value, day:$('logDay').value});
  if (data) renderHistory();
};
$('clearFilters').onclick = () => showLog();


function describeMode() {
  const mode = $('modePick').value;
  put('modeInfo',statusText[mode] || '');
  $('modeInfo').className = mode==='auto' ? 'note caution' : 'note';
  const interval = Number($('period').value);
  const parallel = Number($('concurrency').value)===2;
  put('concurrencyHelp',parallel ? '每组同时提交至多 2 个账号。请求更集中，可能触发限流，实际速度取决于服务端。' :
    '每次提交 1 个账号，等收到结果再提交下一个。');
  $('concurrencyHelp').className=parallel ? 'caution' : '';
  const n = data.Members.filter(eligible).length;
  const estimate = n ? '按目前 '+n+' 个可检测账号估算，常规约 '+(n*24/interval)+' 次/天。' : '每个可检测账号每轮发题一次。';
  put('settingsEstimate',estimate+'复测、新成员和立即检测另计。');
}
$('help').onclick = () => $('info').showModal();
$('settings').onclick = () => {
  if (!data || inFlight() || busy() || !connected) return;
  const s = data.Settings;
  settingsAtOpen = settingsRevision();
  $('modePick').value = modeOf(s);
  $('model').value = s.Model;
  $('effort').value = s.Effort;
  $('period').value = String(intervalOf(s));
  $('concurrency').value = String(s.Concurrency);
  put('cfgIntro',enabled() && cooling() ? '暂停发题至 '+stamp(data.CooldownUntil)+'。之后可应用新计划，也可先停止自动检测。' :
    enabled() ? '检测已开启。更改后请核对名单与预计请求次数，再应用新计划。' :
    '保存设置不会发题。自动处理只在开启自动检测后生效。');
  put('save',enabled() ? '预览新计划' : '保存设置');
  describeMode();
  warn('saveError','');
  $('cfg').showModal();
};
$('modeButton').onclick = $('policyEdit').onclick = () => {
  $('settings').onclick();
  if ($('cfg').open) $('modePick').focus();
};
$('modePick').onchange = $('period').onchange = $('concurrency').onchange = describeMode;
$('cfgForm').onsubmit = async event => {
  event.preventDefault();
  if (!data || busy() || inFlight() || submitted || !connected) return;
  if (settingsAtOpen !== settingsRevision()) return warn('saveError','检测状态已变化，请重新打开设置。');
  const Settings = planFields({Mode:$('modePick').value, Model:$('model').value.trim(),
    Effort:$('effort').value, Interval:Number($('period').value), Concurrency:Number($('concurrency').value)});
  if (!validConcurrency(Settings.Concurrency)) return warn('saveError','请选择 1 路串行或 2 路并发。');
  if (!Settings.Model) return warn('saveError','请输入模型 ID。');
  if (enabled()) {
    if (!mayStart()) return warn('saveError','请先处理同步异常，再修改运行中的计划。');
    if (JSON.stringify(Settings) === JSON.stringify(planFields(data.Settings))) {
      $('cfg').close();
      return;
    }
    await showPreview(Settings);
    return;
  }
  submitted = true;
  try {
    if (await refresh('save', {Settings}, 'saveError')) {
      $('cfg').close();
      toast('设置已保存。点击「开启自动检测」即可预览本轮名单。');
    }
  } finally { submitted = false; updateActions(); }
};

$('preview').addEventListener('close', () => {
  if ($('preview').open) return;
  preview = null;
  ++previewNumber;
  $('targetList').replaceChildren();
});
async function showPreview(Settings, Once = false) {
  if (!mayStart() || $('preview').open || submitted) return;
  if (!validConcurrency(Settings.Concurrency)) return warn('actionError','请重新核对并发设置。');
  const revision = poolRevision();
  const seq = ++previewNumber;
  const updating = !Once && enabled();
  const confirmText = Once ? '确认立即检测' : updating ? '确认应用' : '确认开启';
  preview = null;
  warn('previewError','');
  warn('previewMessage','');
  put('previewTitle',Once ? '立即检测 · 仅本轮' : updating ? '确认调整检测计划' : '开启自动检测');
  put('previewDescription','正在核对可检测的账号…');
  put('perRound','—'); put('perDay','—');
  $('dailyEstimate').hidden = Once;
  $('estimate').className = Once ? 'estimate single' : 'estimate';
  put('usage',(Once ? (enabled() ? '只额外检测一轮，不改变原定检测时间。' : '只检测一次，不开启自动检测，也不自动复测。') :
    '复测、新成员与立即检测另计。')+'每个账号每轮发题一次，会消耗该账号的额度。'+
    (Settings.Concurrency===2 ? '并发可能触发限流。' : '')+'收到 HTTP 429 将暂停新检测 30 分钟。');
  put('recipients','本轮账号');
  $('targetList').replaceChildren();
  $('previewMode').hidden = true;
  $('activate').disabled = true;
  put('activate',confirmText);
  $('preview').showModal();
  try {
    const x = await api('preview',{Settings,Once});
    if (seq!==previewNumber || !$('preview').open) return;
    if (x.Once!==Once || !x.Settings || x.Settings.Model!==Settings.Model || x.Settings.Mode!==Settings.Mode ||
        x.Settings.Interval!==Settings.Interval || x.Settings.Effort!==Settings.Effort ||
        x.Settings.Concurrency!==Settings.Concurrency ||
        (!Once && x.Interval!==Settings.Interval)) throw Error('检测设置已更改，请重新预览。');
    const params=planFields(x.Settings);
    const targets=x.Members ?? [];
    if (!Array.isArray(targets) || !Number.isInteger(x.Count) || x.Count!==targets.length ||
        (!Once && (!Number.isInteger(x.Daily) || x.Daily<0)) || targets.some(m=>!m.ID || !m.Name) ||
        new Set(targets.map(m=>m.ID)).size!==targets.length) {
      throw Error('未能核对本轮名单与用量，请重新同步。');
    }
    put('previewDescription',profile(params.Model,params.Effort)+' · '+concurrencyText(params.Concurrency)+
      (Once ? ' · ' : ' · 每 '+x.Interval+' 小时 · ')+modes[params.Mode]);
    put('perRound',x.Count+' 次'); put('perDay',Once ? '' : x.Daily+' 次/天');
    put('recipients','本轮账号（'+x.Count+'）');
    const auto=params.Mode==='auto';
    $('targetList').replaceChildren(...targets.map(m=>{
      const item=element('li');
      item.append(element('strong',m.Name));
      if(m.Reason) item.append(element('span',m.Reason,'protectReason'));
      return item;
    }));
    warn('previewMessage',x.Message);
    $('previewMode').hidden=false;
    $('previewMode').className=auto?'note caution':'note';
    put('previewMode',statusText[params.Mode] + (auto ? '\n受保护账号只提醒。只有自动移出的成员才会在有效复测通过后自动加回。' : ''));
    $('activate').className=auto ? 'primary danger' : 'primary';
    put('activate',confirmText + (auto ? ' · 自动移出' : ' · 仅监测'));
    if (!x.Count) throw Error('暂时没有可检测的成员，请先确认原版 API 账号池。');
    if (!x.Token || typeof x.Token!=='string') throw Error('本次预览没有确认凭据，请重新预览。');
    preview={Token:x.Token,Settings:params,Once,revision,invalid:false};
    updateActions();
  } catch(e) {
    if (seq===previewNumber && $('preview').open) {
      put('previewDescription','计划尚未提交。');
      warn('previewError',e.message);
    }
  }
}
$('activate').onclick=async()=>{
  if (!preview || submitted || !mayStart() || preview.invalid) return;
  if (!validConcurrency(preview.Settings.Concurrency)) return warn('previewError','并发设置无效，请重新预览。');
  if (preview.revision!==poolRevision()) return updateActions();
  submitted=true;
  const {Settings,Token,Once}=preview;
  preview.invalid=true; // A ticket is never automatically replayed.
  const updating=enabled();
  try {
    put('activate','正在应用…');
    if (await refresh('start',{Settings,Token,Once},'previewError')) {
      $('preview').close();
      if ($('cfg').open) $('cfg').close();
      toast(Once ? (single() ? '已提交本轮任务，等待 Cockpit 检测。' : '请核对本次检测状态。') :
        !enabled() ? '请核对当前自动检测状态。' : updating ? '检测计划已更新。' : '自动检测已开启，等待 Cockpit 处理首轮。');
    } else {
      put('activate','请重新预览');
    }
  } finally { submitted=false;updateActions(); }
};
$('once').onclick=async()=>{
  if (!mayStart() || submitted) return;
  const settings=planFields(data.Settings);
  if (!enabled()) settings.Mode='monitor';
  await showPreview(settings,true);
};
$('cancelOnce').onclick=async()=>{
  if (!single() || busy() || submitted || !connected) return;
  const periodic = enabled();
  if(await refresh('cancel')) toast(single() ? '取消尚未确认，请核对后台状态。' :
    '已取消本次检测。'+(periodic && enabled() ? '自动检测继续。' : '')+'已发出的请求可能仍会完成。');
};
$('toggle').onclick=async()=>{
  if (!data || busy() || submitted || !connected) return;
  if (!enabled()) {
    await showPreview(planFields(data.Settings));
    return;
  }
  const excluded=data.Members.filter(m=>m.Owned && !m.ManualHold).length;
  const alsoSingle=single();
  if ((excluded || alsoSingle) && !await ask('停止自动检测？',
      (alsoSingle ? '这也会取消正在进行的立即检测。若要保留定时计划，请改点「取消本次检测」。\n' : '')+
      (excluded ? '已移出的 '+excluded+' 个账号不会自动加回。停止后可在账号池中手动加回。\n' : '')+
      '已发出的请求可能仍会完成。','停止自动检测',true)) return;
  if (!enabled() || busy() || !connected) return;
  if(await refresh('stop')) toast(enabled() ? '停止尚未确认，请核对后台状态。' : '已停止，发出的请求可能仍会完成。');
};

$('sync').onclick=async()=>{
  if (!connected || busy() || syncWatch) return;
  syncWatch={previous:data.Synced||0,until:Date.now()+12000};
  toast('正在同步成员…');
  await refresh('sync');
};
$('inspect').onclick=async()=>{
  $('diagnostics').showModal();
  put('checkResult','正在核对后台状态…');
  $('diagnosticDetails').replaceChildren();
  try {
    const check=await api('inspect');
    await refresh();
    const a=data.Automation, bg=data.Background;
    put('checkResult',check.Status || a.Message || (a.Enabled ? '自动检测已开启。' : '自动检测未开启。'));
    details('diagnosticDetails',[
      ['成员同步',data.Online?'已连接':'未连接'],['检测开关',a.Enabled?'已开启':'未开启'],
      ['当前批次',a.InFlight?(a.OneShot?'立即检测':'自动检测')+' · '+phaseOf(a):'无进行中任务'],
      ['本轮开始',a.InFlight?stamp(a.StartedAt):'—'],
      ['本轮收取',a.InFlight?received(a)+' / '+(a.Total||a.Targets?.length||'—'):'—'],
      ['运行模式',modes[single() && !enabled() ? 'monitor' : modeOf(data.Settings)]],['检测模型',profile(data.Settings.Model,data.Settings.Effort)],
      ['并发设置',concurrencyText(data.Settings.Concurrency)],['今日安排',(a.Reserved??0)+' 次'],
      ['暂停发题',cooling() ? '至 '+stamp(data.CooldownUntil) : '否'],
      ['覆盖账号',(a.Count??bg.Matched??0)+' 人'],['常规检测',a.Enabled ? '约 '+(a.Daily??'—')+' 次 / 日':'—'],
      ['上轮结束',stamp(a.LastAt)],['下次调度',a.Enabled?(a.InFlight?'正在检测':stamp(a.NextAt)):'—'],
      ['最近读取',stamp(bg.LastRead)],['最近采信',(bg.Recent??0)+' 条']
    ]);
  }catch(e){put('checkResult',e.message);}
};
$('demo').onclick=async()=>{
  try{
    const steps=await api('demo');
    const labels=['首次','确认复测','移出后复测'];
    $('demoList').replaceChildren(...steps.map((v,i)=>element('li',(labels[i]||'复测')+' · '+v)));
    $('lab').showModal();
  }catch(e){warn('actionError',e.message);}
};

refresh();
document.addEventListener('visibilitychange',()=>{
  clearTimeout(pollTimer);
  if (!document.hidden) refresh();
});
window.addEventListener('pagehide',()=>clearTimeout(pollTimer));
