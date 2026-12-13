mod candy_grader;
mod policy;
#[cfg(test)]
pub(crate) use policy::has_backup;
mod scheduler;
mod state;

use crate::models::codex_quality_guard::{
    CodexCandyGradeVerdict as Verdict, CodexCandyParsedAnswer as Answer,
    CodexQualityGuardAccountRecord as Record, CodexQualityGuardAccountStatus as Status,
    CodexQualityGuardConfig as Config, CodexQualityGuardMode as Mode,
    CodexQualityGuardProbeRecord as Probe, CodexQualityGuardState as State,
};
use crate::modules::codex_local_access::{
    quality_guard_pool_context, QualityGuardMember as Member, QualityGuardPoolContext as Pool,
};
use state::QualityGuardStore;
use std::collections::HashSet;
use std::sync::{Arc, Mutex as StdMutex};
use tauri::{AppHandle, Emitter};
use tokio::sync::{Mutex, Notify};

pub(crate) use scheduler::{start, stop};

static GUARD: Mutex<Option<Runtime>> = Mutex::const_new(None);
static WAKE: Notify = Notify::const_new();

fn now_ms() -> i64 {
    chrono::Utc::now().timestamp_millis()
}

fn today() -> String {
    chrono::Local::now().format("%Y-%m-%d").to_string()
}

fn emit(app: &AppHandle) {
    let _ = app.emit("codex-quality-guard-updated", ());
}

// Serialize short state/commit operations, not model inference. The connection
// is Send but not Sync; it is only locked on the blocking pool.
struct Runtime {
    db: Arc<StdMutex<QualityGuardStore>>,
    day: String,
    state: State,
    config_generation: u64,
    last_flush_error_at: Option<i64>,
    individual_jobs: HashSet<String>,
}

impl Runtime {
    async fn get(slot: &mut Option<Self>) -> Result<&mut Self, String> {
        let day = today();
        if slot.is_none() {
            let date = day.clone();
            *slot = Some(tokio::task::spawn_blocking(move || {
                let store = QualityGuardStore::open_default()?;
                let state = store.load(&date, now_ms())?;
                Ok::<_, String>(Self { db: Arc::new(StdMutex::new(store)), day: date, state,
                    config_generation: 0, last_flush_error_at: None, individual_jobs: HashSet::new() })
            }).await.map_err(|e| e.to_string())??);
        }
        let rt = slot.as_mut().ok_or("QUALITY_GUARD_UNAVAILABLE")?;
        if rt.day != day {
            let date = day.clone();
            rt.state.daily_probes_used = rt.database(move |db| db.roll_day(&date, now_ms())).await?;
            rt.day = day;
        }
        Ok(rt)
    }

    async fn database<T: Send + 'static>(
        &self, operation: impl FnOnce(&mut QualityGuardStore) -> Result<T, String> + Send + 'static,
    ) -> Result<T, String> {
        let db = self.db.clone();
        tokio::task::spawn_blocking(move || {
            let mut store = db.lock().map_err(|_| "QUALITY_GUARD_DB_LOCK")?;
            operation(&mut store)
        }).await.map_err(|e| e.to_string())?
    }

    fn snapshot(&self) -> State {
        let mut state = self.state.clone();
        let since = now_ms() - 30 * 86_400_000;
        state.recent_history.retain(|p| p.created_at >= since);
        state.recent_history.truncate(50);
        state
    }

    async fn commit(&mut self, mut next: State, probe: Option<Probe>) -> Result<bool, String> {
        if probe.is_none() && next.config == self.state.config && next.accounts == self.state.accounts
            && next.circuit_breaker_until == self.state.circuit_breaker_until
            && next.daily_probes_used == self.state.daily_probes_used
        {
            self.state = next;
            return Ok(false);
        }
        let day = self.day.clone();
        self.state = self.database(move |db| {
            let id = db.save(&next, &day, probe.as_ref(), now_ms())?;
            if let (Some(mut p), Some(id)) = (probe, id) {
                p.id = id;
                next.recent_history.insert(0, p);
                next.recent_history.truncate(500);
            }
            Ok(next)
        }).await?;
        Ok(true)
    }

    fn pending(&self) -> bool {
        self.state.accounts.values().any(|r| r.pending_gateway_sync.is_some())
    }

    // A failed CAS never resubmits the probe. A crash between the CAS and the
    // second commit is resolved by observing the already-applied gateway state.
    async fn flush(&mut self, pool: &Pool, force: bool) -> Result<bool, String> {
        if !force && self.last_flush_error_at.is_some_and(|t| now_ms() - t < 15_000) {
            return Ok(false);
        }
        let result = self.publish(pool).await;
        self.last_flush_error_at = result.is_err().then(now_ms);
        result
    }

    async fn publish(&mut self, pool: &Pool) -> Result<bool, String> {
        if !self.pending() {
            return Ok(false);
        }
        let mut next = self.state.clone();
        let mut pending = HashSet::new();
        let mut add = Vec::new();
        let mut remove = Vec::new();
        let now = now_ms();
        for r in next.accounts.values_mut() {
            match r.pending_gateway_sync.as_deref() {
                Some("restore") => remove.push(r.account_id.clone()),
                Some("quarantine") => {
                    let Some(m) = pool.members.iter().find(|m| m.id == r.account_id) else { continue };
                    if !policy::matches_binding(r, m, r.quarantine_generation) {
                        continue;
                    }
                    // A pool may have shrunk while a write was pending.
                    let blocked = if !next.config.enabled || next.config.mode == Mode::MonitorOnly {
                        Some(policy::MONITOR)
                    } else if next.circuit_breaker_until.is_some_and(|until| until > now) {
                        Some(policy::BREAKER)
                    } else if !policy::has_backup(pool, &m.id, &pending) {
                        Some(policy::NO_BACKUP)
                    } else {
                        None
                    };
                    if let Some(warning) = blocked {
                        policy::clear_sync_error(r);
                        r.status = Status::Suspected;
                        r.quarantined_at = None;
                        r.pending_gateway_sync = None;
                        r.last_guard_warning = Some(warning.into());
                        r.next_probe_at = next.config.enabled.then_some(now + 30 * policy::MINUTE);
                        r.updated_at = now;
                        continue;
                    }
                    pending.insert(m.id.clone());
                    add.push(m.id.clone());
                }
                _ => {}
            }
        }
        if !add.is_empty() || !remove.is_empty() {
            pool.sync_quality_quarantined_accounts(&add, &remove).await?;
            let now = now_ms();
            for id in add.iter().chain(&remove) {
                if let Some(r) = next.accounts.get_mut(id) {
                    policy::clear_sync_error(r);
                    r.pending_gateway_sync = None;
                    if remove.contains(id) {
                        policy::start_observation_window(r, &next.config, now);
                    }
                }
            }
        }
        self.commit(next, None).await
    }

    async fn reconcile(&mut self, pool: &Pool) -> Result<bool, String> {
        let mut next = self.state.clone();
        policy::reconcile(&mut next, pool, now_ms());
        self.individual_jobs.retain(|id| next.queued_probe_account_ids.contains(id));
        self.commit(next, None).await
    }
}

pub(crate) async fn get_state() -> Result<State, String> {
    let mut slot = GUARD.lock().await;
    let rt = Runtime::get(&mut slot).await?;
    let pool = quality_guard_pool_context().await?;
    rt.reconcile(&pool).await?;
    Ok(rt.snapshot())
}

fn prepare_config_update(
    next: &mut State, pool: &Pool, config: Config, clear_quarantined_on_disable: Option<bool>, now: i64,
) -> Result<(bool, bool), String> {
    policy::reconcile(next, pool, now);
    let normalized = config.normalized();
    let old = &next.config;
    let changed = old.enabled != normalized.enabled || old.mode != normalized.mode
        || old.probe_model != normalized.probe_model || old.reasoning_effort != normalized.reasoning_effort;
    let disabling = old.enabled && !normalized.enabled;
    if !normalized.enabled {
        for r in next.accounts.values_mut() {
            if r.pending_gateway_sync.as_deref() == Some("quarantine")
                && pool.members.iter().find(|m| m.id == r.account_id).is_none_or(|m| !m.quarantined)
            {
                policy::clear_sync_error(r);
                r.status = Status::Suspected;
                r.quarantined_at = None;
                r.pending_gateway_sync = None;
                r.next_probe_at = None;
                r.last_guard_warning = Some(policy::MONITOR.into());
                r.updated_at = now;
            }
        }
        let applied = pool.members.iter().any(|m| m.quarantined)
            || next.accounts.values().any(|r| r.status == Status::Quarantined
                && r.pending_gateway_sync.as_deref() != Some("restore"));
        if disabling && applied && clear_quarantined_on_disable.is_none() {
            return Err("QUALITY_GUARD_DISABLE_CONFIRMATION_REQUIRED".into());
        }
        if disabling {
            next.queued_probe_account_ids.clear();
        }
        if disabling || clear_quarantined_on_disable.is_some() {
            let clear = clear_quarantined_on_disable == Some(true);
            for r in next.accounts.values_mut() {
                match r.status {
                    Status::Suspected => {
                        r.next_probe_at = None;
                        r.updated_at = now;
                        if clear {
                            policy::healthy(r, now);
                            if r.last_verdict.is_none() {
                                r.status = Status::Untested;
                            }
                        }
                    }
                    Status::Observing if clear || r.pending_gateway_sync.is_none() => policy::healthy(r, now),
                    Status::Quarantined if clear => policy::manual_restore(r, now),
                    _ => {}
                }
            }
        }
    } else {
        for r in next.accounts.values_mut() {
            if r.status == Status::Suspected && r.next_probe_at.is_none() {
                r.next_probe_at = Some(now + i64::from(normalized.suspected_retest_minutes) * policy::MINUTE);
                r.updated_at = now;
            }
        }
    }
    next.config = normalized;
    Ok((changed, disabling))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn disabled_edits_preserve_kept_quarantine_and_suspected_record() {
        let mut pool = Pool::default();
        pool.members.push(Member { id: "q".into(), quarantined: true, ..Default::default() });
        pool.members.push(Member { id: "s".into(), ..Default::default() });
        let mut state = State::default();
        state.config.enabled = true;
        policy::reconcile(&mut state, &pool, 100);
        let suspected = state.accounts.get_mut("s").unwrap();
        suspected.status = Status::Suspected;
        suspected.next_probe_at = Some(1_000);

        let disabled = Config { enabled: false, ..state.config.clone() };
        assert_eq!(
            prepare_config_update(&mut state.clone(), &pool, disabled.clone(), None, 200),
            Err("QUALITY_GUARD_DISABLE_CONFIRMATION_REQUIRED".into())
        );
        assert_eq!(
            prepare_config_update(&mut state, &pool, disabled, Some(false), 300),
            Ok((true, true))
        );
        assert_eq!(state.accounts["q"].status, Status::Quarantined);
        assert_eq!(state.accounts["s"].status, Status::Suspected);
        assert_eq!(state.accounts["s"].next_probe_at, None);

        let kept = state.accounts.clone();
        let edited = Config {
            mode: Mode::MonitorOnly, probe_model: "test-model".into(), ..state.config.clone()
        };
        assert_eq!(
            prepare_config_update(&mut state, &pool, edited.clone(), None, 400),
            Ok((true, false))
        );
        assert_eq!(state.config, edited);
        assert_eq!(state.accounts, kept);

        let enabled = Config { enabled: true, ..edited };
        prepare_config_update(&mut state, &pool, enabled, None, 500).unwrap();
        assert_eq!(
            state.accounts["s"].next_probe_at,
            Some(500 + i64::from(state.config.suspected_retest_minutes) * policy::MINUTE)
        );
    }
}

pub(crate) async fn update_config(
    app: AppHandle, config: Config, clear_quarantined_on_disable: Option<bool>,
) -> Result<State, String> {
    let mut slot = GUARD.lock().await;
    let rt = Runtime::get(&mut slot).await?;
    let pool = quality_guard_pool_context().await?;
    let mut next = rt.state.clone();
    let (changed, disabling) = prepare_config_update(
        &mut next, &pool, config, clear_quarantined_on_disable, now_ms(),
    )?;
    rt.commit(next, None).await?;
    if disabling {
        rt.individual_jobs.clear();
    }
    if changed {
        rt.config_generation = rt.config_generation.saturating_add(1);
    }
    let result = rt.flush(&pool, true).await;
    emit(&app);
    result?;
    Ok(rt.snapshot())
}

pub(crate) async fn enqueue(
    app: AppHandle, account_id: Option<String>, quarantined_only: bool,
) -> Result<State, String> {
    let mut slot = GUARD.lock().await;
    let rt = Runtime::get(&mut slot).await?;
    let pool = quality_guard_pool_context().await?;
    rt.reconcile(&pool).await?;
    let mut found = false;
    for m in &pool.members {
        if account_id.as_ref().is_some_and(|id| id != &m.id)
            || !m.manual_probe_eligible
            || (quarantined_only && !m.quarantined)
            || (account_id.is_none() && (m.manual || m.hourly == Some(0) || m.weekly == Some(0)))
            || rt.state.accounts[&m.id].pending_gateway_sync.is_some()
        {
            continue;
        }
        found = true;
        if account_id.is_some() && rt.state.running_probe_account_id.as_ref() != Some(&m.id) {
            rt.individual_jobs.insert(m.id.clone());
        }
        if rt.state.running_probe_account_id.as_ref() != Some(&m.id)
            && !rt.state.queued_probe_account_ids.contains(&m.id)
        {
            rt.state.queued_probe_account_ids.push(m.id.clone());
        }
    }
    if !found && account_id.is_some() {
        return Err("QUALITY_GUARD_MEMBER_UNAVAILABLE".into());
    }
    WAKE.notify_one();
    emit(&app);
    Ok(rt.snapshot())
}

pub(crate) async fn restore_account(app: AppHandle, account_id: String) -> Result<State, String> {
    let mut slot = GUARD.lock().await;
    let rt = Runtime::get(&mut slot).await?;
    let pool = quality_guard_pool_context().await?;
    let mut next = rt.state.clone();
    let now = now_ms();
    policy::reconcile(&mut next, &pool, now);
    let r = next.accounts.get_mut(&account_id).ok_or("QUALITY_GUARD_NOT_A_MEMBER")?;
    policy::manual_restore(r, now);
    next.queued_probe_account_ids.retain(|id| id != &account_id);
    rt.individual_jobs.remove(&account_id);
    rt.commit(next, None).await?;
    let result = rt.flush(&pool, true).await;
    emit(&app);
    result?;
    Ok(rt.snapshot())
}

pub(crate) async fn history(account_id: String, limit: Option<u32>) -> Result<Vec<Probe>, String> {
    let mut slot = GUARD.lock().await;
    let rt = Runtime::get(&mut slot).await?;
    rt.database(move |db| db.history(Some(&account_id), limit.unwrap_or(50), now_ms())).await
}
