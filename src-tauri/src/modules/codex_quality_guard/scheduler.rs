use super::{
    candy_grader, emit, now_ms, policy::{self, MINUTE}, quality_guard_pool_context, state,
    Config, Member, Pool, Probe, Record, Runtime, Status, Verdict, GUARD, WAKE,
};
use crate::modules::{
    codex_local_access::{quality_guard_service_running, run_quality_guard_member_probe},
    logger,
};
use rand::Rng;
use std::collections::HashSet;
use std::sync::OnceLock;
use std::time::{Duration, Instant};
use tauri::AppHandle;
use tokio::sync::{watch, Semaphore};
use tokio::time::MissedTickBehavior;

static SLOT: Semaphore = Semaphore::const_new(1);
static STOP: OnceLock<watch::Sender<bool>> = OnceLock::new();

pub(crate) fn start(app: AppHandle) {
    let (sender, receiver) = watch::channel(false);
    if STOP.set(sender).is_ok() {
        tauri::async_runtime::spawn(run(app, receiver));
    }
}

pub(crate) fn stop() {
    if let Some(tx) = STOP.get() {
        let _ = tx.send(true);
    }
}

fn jitter() -> i64 {
    rand::thread_rng().gen_range(30..=90) * 1000
}

fn due(
    cfg: &Config, running: bool, used: u32, m: &Member, r: &Record, now: i64,
) -> Option<(&'static str, i64)> {
    if !cfg.enabled || !running || !m.supported || m.manual || m.fingerprint.is_empty()
        || r.pending_gateway_sync.is_some()
        || m.hourly.is_some_and(|n| n <= m.hourly_floor.saturating_add(cfg.quota_floor_margin_percent))
        || m.weekly.is_some_and(|n| n <= m.weekly_floor.saturating_add(cfg.quota_floor_margin_percent))
    {
        return None;
    }
    // Manual jobs and quarantine recovery are exempt from the daily allocation.
    if r.status == Status::Quarantined {
        let at = r.next_probe_at.unwrap_or(0);
        return (m.quarantined && m.probe_eligible && at <= now).then_some(("quarantine_retest", at));
    }
    if !m.eligible || m.quarantined || (cfg.daily_probe_budget != 0 && used >= cfg.daily_probe_budget) {
        return None;
    }
    match r.status {
        Status::Suspected | Status::Observing => {
            let reason = if r.status == Status::Suspected { "confirm_suspected" } else { "observation" };
            let at = r.next_probe_at?;
            (at <= now).then_some((reason, at))
        }
        Status::Healthy | Status::Untested => {
            let last = m.last_traffic?;
            let at = r.last_probe_at.map_or(0, |t| t + i64::from(cfg.patrol_interval_minutes) * MINUTE);
            (at <= now && last <= now && last >= now - i64::from(cfg.active_window_minutes) * MINUTE)
                .then_some(("patrol", at))
        }
        Status::Quarantined => None,
    }
}

struct Job {
    member: Member,
    revision: u64,
    generation: u64,
    config_generation: u64,
    config: Config,
    reason: &'static str,
}

fn select_job(rt: &mut Runtime, pool: &Pool, automatic: bool) -> Option<Job> {
    let state = &mut rt.state;
    let now = now_ms();
    let mut manual = None;
    while !state.queued_probe_account_ids.is_empty() {
        let id = state.queued_probe_account_ids.remove(0);
        let individual = rt.individual_jobs.remove(&id);
        if let Some(m) = pool.members.iter().find(|m| m.id == id && m.manual_probe_eligible
            && (individual || (!m.manual && m.hourly != Some(0) && m.weekly != Some(0)))
            && state.accounts[&id].pending_gateway_sync.is_none())
        {
            manual = Some((m, "manual"));
            break;
        }
    }
    let (m, reason) = if let Some(job) = manual {
        job
    } else if automatic {
        pool.members.iter().filter_map(|m| {
            let r = state.accounts.get(&m.id)?;
            let (reason, at) = due(&state.config, pool.running, state.daily_probes_used, m, r, now)?;
            Some((m, reason, at))
        }).min_by_key(|(_, reason, at)| (*reason == "patrol", *at))
            .map(|(m, reason, _)| (m, reason))?
    } else {
        return None;
    };
    Some(Job {
        member: m.clone(), revision: pool.revision,
        config_generation: rt.config_generation,
        generation: state.accounts[&m.id].quarantine_generation,
        config: state.config.clone(), reason,
    })
}

async fn record_sync_failure(rt: &mut Runtime, error: &str) {
    logger::log_warn(&format!("[QualityGuard] Gateway sync failed: {error}"));
    let mut next = rt.state.clone();
    for r in next.accounts.values_mut().filter(|r| r.pending_gateway_sync.is_some()) {
        r.last_error_code = Some("gateway_sync_failed".into());
        r.last_guard_warning = Some("gateway_sync_failed".into());
    }
    if rt.commit(next, None).await.is_err() {
        logger::log_warn("[QualityGuard] Could not persist gateway sync warning");
    }
}

async fn prepare(app: &AppHandle, startup: bool, automatic: bool) -> Result<Option<Job>, String> {
    let mut slot = GUARD.lock().await;
    let rt = Runtime::get(&mut slot).await?;
    if !startup && !rt.pending() && rt.state.queued_probe_account_ids.is_empty()
        && (!automatic || !rt.state.config.enabled || !quality_guard_service_running().await)
    {
        return Ok(None);
    }
    let pool = quality_guard_pool_context().await?;
    let changed = rt.reconcile(&pool).await?;
    if rt.pending() {
        match rt.flush(&pool, false).await {
            Ok(true) => {
                emit(app);
                if !rt.state.queued_probe_account_ids.is_empty() {
                    WAKE.notify_one();
                }
                return Ok(None);
            }
            Ok(false) => {}
            Err(err) => {
                record_sync_failure(rt, &err).await;
                emit(app);
            }
        }
    }
    let queued = !rt.state.queued_probe_account_ids.is_empty();
    let Some(job) = select_job(rt, &pool, automatic) else {
        if changed || queued {
            emit(app);
        }
        return Ok(None);
    };
    let mut next = rt.state.clone();
    next.running_probe_account_id = Some(job.member.id.clone());
    if !matches!(job.reason, "manual" | "quarantine_retest") {
        // Reserve before dispatch: a crash or stale response still spent quota.
        next.daily_probes_used = next.daily_probes_used.saturating_add(1);
    }
    rt.commit(next, None).await?;
    emit(app);
    Ok(Some(job))
}

async fn probe(job: &Job) -> (Probe, Option<u64>) {
    let m = &job.member;
    let start = Instant::now();
    let result = run_quality_guard_member_probe(
        &m.id, &m.source, &m.mode, &job.config.probe_model, &job.config.reasoning_effort,
        &candy_grader::prompt(),
    ).await;
    let revision = result.as_ref().ok().and_then(|output| output.credential_revision);
    let mut hourly = m.hourly.map(|n| f64::from(100 - n.clamp(0, 100)));
    let (verdict, parsed_answer, reply_excerpt, error_code) = match result {
        Ok(output) => {
            let output = output.chat;
            let (verdict, answer) = candy_grader::grade_candy_reply(&output.reply);
            if let Some(quota) = output.quota {
                hourly = Some(quota.used_percent);
            }
            (verdict, answer, state::excerpt(&output.reply), None)
        }
        Err(err) => {
            let (verdict, code) = candy_grader::classify_transport_error(&err);
            (verdict, None, String::new(), Some(code.to_owned()))
        }
    };
    (Probe {
        id: 0, account_id: m.id.clone(), auth_mode: m.mode.clone(),
        trigger_reason: job.reason.into(), model: job.config.probe_model.clone(),
        reasoning_effort: job.config.reasoning_effort.clone(), verdict, parsed_answer,
        reply_excerpt, error_message: error_code.clone(), error_code,
        latency_ms: start.elapsed().as_millis() as u64, hourly_used_percent: hourly,
        weekly_used_percent: m.weekly.map(|n| f64::from(100 - n.clamp(0, 100))),
        created_at: now_ms(),
    }, revision)
}

async fn finish(job: Job, p: Probe, used_credential_revision: Option<u64>) -> Result<(), String> {
    let mut slot = GUARD.lock().await;
    let rt = slot.as_mut().ok_or("QUALITY_GUARD_UNAVAILABLE")?;
    rt.state.running_probe_account_id = None;
    if !rt.state.queued_probe_account_ids.is_empty() {
        WAKE.notify_one();
    }
    if rt.config_generation != job.config_generation {
        return Ok(());
    }
    let pool = quality_guard_pool_context().await?;
    rt.reconcile(&pool).await?;
    let Some(m) = pool.members.iter().find(|m| m.id == job.member.id) else { return Ok(()) };
    if pool.revision != job.revision || m.credential_revision != used_credential_revision.unwrap_or(job.member.credential_revision)
        || m.fingerprint != job.member.fingerprint || !m.supported
        || !policy::matches_binding(&rt.state.accounts[&m.id], m, job.generation)
        || (job.config.enabled && !rt.state.config.enabled)
    {
        return Ok(());
    }
    let now = p.created_at;
    let mut next = rt.state.clone();
    if p.verdict == Verdict::Failed
        && policy::batch_failure(next.recent_history.iter().chain(std::iter::once(&p)), now)
    {
        next.circuit_breaker_until = Some(now + 30 * MINUTE);
    }
    let pending: HashSet<_> = next.accounts.values()
        .filter(|r| r.pending_gateway_sync.as_deref() == Some("quarantine"))
        .map(|r| r.account_id.clone()).collect();
    let backup = policy::has_backup(&pool, &m.id, &pending);
    let breaker = next.circuit_breaker_until.is_some_and(|until| until > now);
    let r = next.accounts.get_mut(&m.id).ok_or("QUALITY_GUARD_NOT_A_MEMBER")?;
    r.last_parsed_answer = p.parsed_answer;
    r.last_error_code.clone_from(&p.error_code);
    r.last_error_message.clone_from(&p.error_message);
    r.last_latency_ms = Some(p.latency_ms);
    policy::apply(r, &next.config, p.verdict, now, backup, breaker);
    let newly_queued_sync = next.accounts.get(&m.id).is_some_and(|r| r.pending_gateway_sync.is_some())
        && rt.state.accounts.get(&m.id).is_none_or(|r| r.pending_gateway_sync.is_none());
    rt.commit(next, Some(p)).await?;
    if rt.pending() {
        if let Err(err) = rt.flush(&pool, newly_queued_sync).await {
            record_sync_failure(rt, &err).await;
        }
    }
    Ok(())
}

async fn run(app: AppHandle, mut stop: watch::Receiver<bool>) {
    let mut ticker = tokio::time::interval(Duration::from_secs(20));
    ticker.set_missed_tick_behavior(MissedTickBehavior::Skip);
    let mut startup = true;
    let mut last_tick = now_ms();
    let mut not_before = last_tick + jitter();
    loop {
        tokio::select! {
            biased;
            _ = stop.changed() => break,
            _ = WAKE.notified() => {},
            _ = ticker.tick() => {},
        }
        let now = now_ms();
        if now - last_tick > 45_000 || now < last_tick {
            not_before = now + jitter();
        }
        last_tick = now;
        let job = match prepare(&app, startup, now >= not_before).await {
            Ok(job) => { startup = false; job }
            Err(_) => {
                logger::log_warn("[QualityGuard] State or gateway synchronization pending; retrying");
                continue;
            }
        };
        let Some(job) = job else { continue };
        let Ok(_permit) = SLOT.acquire().await else { break };
        let result = tokio::select! {
            biased;
            _ = stop.changed() => break,
            result = Box::pin(probe(&job)) => result,
        };
        if finish(job, result.0, result.1).await.is_err() {
            logger::log_warn("[QualityGuard] Could not commit result or sync gateway");
        }
        emit(&app);
        not_before = now_ms() + jitter();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn patrol_filters_and_recovery_exemption() {
        let now = 1000 * MINUTE;
        let mut m = Member {
            supported: true, eligible: true, fingerprint: "binding".into(),
            hourly: Some(21), hourly_floor: 15, weekly: Some(6), last_traffic: Some(now),
            ..Default::default()
        };
        let mut cfg = Config::default();
        let mut r = Record::default();
        assert!(due(&cfg, true, 0, &m, &r, now).is_none());
        cfg.enabled = true;
        assert!(due(&cfg, false, 0, &m, &r, now).is_none());
        assert!(due(&cfg, true, 48, &m, &r, now).is_none());
        cfg.daily_probe_budget = 0;
        assert_eq!(due(&cfg, true, 48, &m, &r, now), Some(("patrol", 0)));
        m.weekly = Some(5);
        assert!(due(&cfg, true, 0, &m, &r, now).is_none());
        m.weekly = None;
        m.hourly = Some(20);
        assert!(due(&cfg, true, 0, &m, &r, now).is_none());
        m.hourly = None;
        m.last_traffic = Some(now - 361 * MINUTE);
        assert!(due(&cfg, true, 0, &m, &r, now).is_none());
        cfg.daily_probe_budget = 1;
        r.status = Status::Quarantined;
        m.quarantined = true;
        m.eligible = false;
        r.next_probe_at = Some(now);
        assert!(due(&cfg, true, 1, &m, &r, now).is_none());
        m.probe_eligible = true;
        assert_eq!(due(&cfg, true, 1, &m, &r, now), Some(("quarantine_retest", now)));
        m.manual = true;
        assert!(due(&cfg, true, 1, &m, &r, now).is_none());
        m.manual = false;
        m.supported = false;
        assert!(due(&cfg, true, 1, &m, &r, now).is_none());
        m.supported = true;
        r.pending_gateway_sync = Some("quarantine".into());
        assert!(due(&cfg, true, 1, &m, &r, now).is_none());
        assert!((30_000..=90_000).contains(&jitter()));
    }

    #[test]
    fn recovery_readiness_does_not_grant_dispatch() {
        let cfg = Config { enabled: true, ..Default::default() };
        let mut m = Member {
            supported: true, probe_eligible: true, fingerprint: "valid".into(),
            last_traffic: Some(1), ..Default::default()
        };
        let mut r = Record::default();
        assert!(due(&cfg, true, 0, &m, &r, 1).is_none());
        r.status = Status::Quarantined;
        m.quarantined = true;
        assert_eq!(due(&cfg, true, 0, &m, &r, 1), Some(("quarantine_retest", 0)));
        m.probe_eligible = false;
        m.eligible = true;
        assert!(due(&cfg, true, 0, &m, &r, 1).is_none());
    }

    #[test]
    fn breaker_counts_distinct_accounts_within_window() {
        let now = 100 * MINUTE;
        let mut probes = vec![state::sample("a", now), state::sample("b", now), state::sample("a", now)];
        assert!(!policy::batch_failure(probes.iter(), now));
        probes.push(state::sample("c", now - 15 * MINUTE));
        assert!(policy::batch_failure(probes.iter(), now));
        assert!(!policy::batch_failure(probes.iter(), now + 1));
        for id in ["d", "e", "f", "g"] {
            let mut p = state::sample(id, now);
            p.verdict = Verdict::Passed;
            probes.push(p);
        }
        assert!(!policy::batch_failure(probes.iter(), now));
        probes.pop();
        assert!(policy::batch_failure(probes.iter(), now));
    }
}
