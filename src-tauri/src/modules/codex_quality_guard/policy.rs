use super::{Config, Member, Mode, Pool, Probe, Record, State, Status, Verdict};
use std::collections::HashSet;

pub(super) const MINUTE: i64 = 60_000;
const BACKOFF: [i64; 4] = [30, 60, 120, 240];
pub(super) const NO_BACKUP: &str = "last_available_account_protected";
pub(super) const BREAKER: &str = "batch_failure_circuit_breaker";
pub(super) const MONITOR: &str = "monitor_only_degraded";

pub(super) fn matches_binding(r: &Record, member: &Member, generation: u64) -> bool {
    !member.fingerprint.is_empty() && r.account_id == member.id
        && r.binding_fingerprint == member.fingerprint && r.quarantine_generation == generation
}

pub(crate) fn has_backup(pool: &Pool, id: &str, pending: &HashSet<String>) -> bool {
    let available = |m: &Member| m.id != id && m.eligible && !m.manual && !m.quarantined
        && !pending.contains(&m.id);
    pool.members.iter().any(available) && pool.exclusive_pools.iter()
        .filter(|ids| ids.iter().any(|entry| entry == id))
        .all(|ids| pool.members.iter().any(|m| available(m) && ids.contains(&m.id)))
}

pub(super) fn batch_failure<'a>(probes: impl Iterator<Item = &'a Probe>, now: i64) -> bool {
    let mut probed = HashSet::new();
    let mut failed = HashSet::new();
    for p in probes.filter(|p| (now - 15 * MINUTE..=now).contains(&p.created_at)) {
        probed.insert(&p.account_id);
        if p.verdict == Verdict::Failed {
            failed.insert(&p.account_id);
        }
    }
    failed.len() >= 3 && 2 * failed.len() >= probed.len()
}

pub(super) fn healthy(r: &mut Record, now: i64) {
    r.status = Status::Healthy;
    r.consecutive_failures = 0;
    r.quarantined_at = None;
    r.backoff_step = 0;
    r.observation_until = None;
    r.next_probe_at = None;
    r.last_guard_warning = None;
    r.updated_at = now;
}

pub(super) fn restore(r: &mut Record, _cfg: &Config, now: i64) {
    healthy(r, now);
    r.status = Status::Observing;
    r.pending_gateway_sync = Some("restore".into());
}

pub(super) fn start_observation_window(r: &mut Record, cfg: &Config, now: i64) {
    if r.status == Status::Observing && r.observation_until.is_none() {
        let window = i64::from(cfg.observation_minutes) * MINUTE;
        r.observation_until = Some(now + window);
        r.next_probe_at = Some(now + window / 2);
        r.updated_at = now;
    }
}

pub(super) fn clear_sync_error(r: &mut Record) {
    if r.last_error_code.as_deref() == Some("gateway_sync_failed") {
        r.last_error_code = None;
    }
    if r.last_guard_warning.as_deref() == Some("gateway_sync_failed") {
        r.last_guard_warning = None;
    }
}

pub(super) fn manual_restore(r: &mut Record, now: i64) {
    healthy(r, now);
    // Invalidate results already in flight, even when the binding is unchanged.
    r.quarantine_generation = r.quarantine_generation.saturating_add(1);
    r.pending_gateway_sync = Some("restore".into());
}

fn quarantine(r: &mut Record, now: i64) {
    r.status = Status::Quarantined;
    r.quarantine_generation = r.quarantine_generation.saturating_add(1);
    r.quarantined_at = Some(now);
    r.observation_until = None;
    r.backoff_step = 0;
    r.next_probe_at = Some(now + BACKOFF[0] * MINUTE);
    r.pending_gateway_sync = Some("quarantine".into());
}

pub(super) fn apply(
    r: &mut Record, cfg: &Config, verdict: Verdict, now: i64, backup: bool, breaker: bool,
) {
    if r.status == Status::Observing && r.observation_until.is_some_and(|until| now >= until) {
        healthy(r, now);
    }
    r.updated_at = now;
    r.last_probe_at = Some(now);
    r.last_verdict = Some(verdict);
    let confirm = now + i64::from(cfg.suspected_retest_minutes) * MINUTE;
    match verdict {
        Verdict::Passed => {
            if r.status == Status::Quarantined {
                restore(r, cfg, now);
            } else if r.status == Status::Observing {
                r.consecutive_failures = 0;
                r.last_guard_warning = None;
                r.next_probe_at = None;
            } else {
                healthy(r, now);
            }
        }
        Verdict::Failed => {
            r.last_guard_warning = None;
            r.consecutive_failures = r.consecutive_failures.saturating_add(1);
            match r.status {
                Status::Quarantined => {
                    r.backoff_step = r.backoff_step.saturating_add(1).min(3);
                    r.next_probe_at = Some(now + BACKOFF[r.backoff_step as usize] * MINUTE);
                }
                Status::Untested | Status::Healthy => {
                    r.status = Status::Suspected;
                    r.next_probe_at = Some(confirm);
                }
                Status::Suspected | Status::Observing => {
                    let warning = if !cfg.enabled || cfg.mode == Mode::MonitorOnly {
                        MONITOR
                    } else if breaker {
                        BREAKER
                    } else if !backup {
                        NO_BACKUP
                    } else {
                        quarantine(r, now);
                        return;
                    };
                    r.status = Status::Suspected;
                    r.observation_until = None;
                    r.last_guard_warning = Some(warning.into());
                    // Don't burn the budget every five minutes in monitor mode.
                    r.next_probe_at = Some(now + if warning == MONITOR {
                        i64::from(cfg.patrol_interval_minutes) * MINUTE
                    } else {
                        30 * MINUTE
                    });
                }
            }
        }
        Verdict::Inconclusive | Verdict::TransportError | Verdict::FormatWarn => {
            r.next_probe_at = match r.status {
                Status::Suspected | Status::Observing => Some(confirm),
                Status::Quarantined => Some(now + 30 * MINUTE),
                _ => None,
            };
        }
    }
}

// SQLite is the durable outbox. A JSON-only quarantine (e.g. DB recovery) is
// adopted, never silently released. Missing credentials are not a new binding.
pub(super) fn reconcile(state: &mut State, pool: &Pool, now: i64) {
    if state.circuit_breaker_until.is_some_and(|until| until <= now) {
        state.circuit_breaker_until = None;
    }
    let ids: HashSet<_> = pool.members.iter().map(|m| m.id.as_str()).collect();
    state.accounts.retain(|id, _| ids.contains(id.as_str()));
    state.queued_probe_account_ids.retain(|id| ids.contains(id.as_str()));
    for m in &pool.members {
        let r = state.accounts.entry(m.id.clone()).or_default();
        let changed = !r.binding_fingerprint.is_empty() && !m.fingerprint.is_empty()
            && r.binding_fingerprint != m.fingerprint;
        if r.account_id.is_empty() || changed {
            *r = Record {
                account_id: m.id.clone(), source_account_id: m.source.clone(),
                auth_mode: m.mode.clone(), binding_fingerprint: m.fingerprint.clone(),
                quarantine_generation: r.quarantine_generation.saturating_add(u64::from(changed)),
                updated_at: now, ..Record::default()
            };
            if m.quarantined && changed {
                r.pending_gateway_sync = Some("restore".into());
            } else if m.quarantined {
                quarantine(r, now);
                r.pending_gateway_sync = None;
            }
        }
        if r.binding_fingerprint.is_empty() && !m.fingerprint.is_empty() {
            r.binding_fingerprint.clone_from(&m.fingerprint);
        }
        if r.status == Status::Observing && r.observation_until.is_some_and(|until| until <= now) {
            healthy(r, now);
        }
        if !m.quarantined {
            start_observation_window(r, &state.config, now);
        }
        if state.config.enabled && r.status == Status::Suspected && r.next_probe_at.is_none() {
            r.next_probe_at = Some(now + i64::from(state.config.suspected_retest_minutes) * MINUTE);
            r.updated_at = now;
        }
        let desired = r.status == Status::Quarantined;
        if desired == m.quarantined {
            clear_sync_error(r);
            r.pending_gateway_sync = None;
        } else if desired {
            r.pending_gateway_sync = Some("quarantine".into());
        } else if r.pending_gateway_sync.is_none() {
            quarantine(r, now);
            r.pending_gateway_sync = None;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn config() -> Config {
        Config { enabled: true, ..Default::default() }
    }

    #[test]
    fn two_strikes_backoff_rejoin_and_relapse() {
        let mut r = Record::default();
        let cfg = config();
        apply(&mut r, &cfg, Verdict::Failed, 0, true, false);
        assert_eq!(r.status, Status::Suspected);
        assert_eq!(r.next_probe_at, Some(5 * MINUTE));
        for v in [Verdict::Inconclusive, Verdict::TransportError, Verdict::FormatWarn] {
            apply(&mut r, &cfg, v, 1, true, false);
            assert_eq!(r.consecutive_failures, 1);
            assert_eq!(r.status, Status::Suspected);
        }
        for minutes in [30, 60, 120, 240, 240] {
            apply(&mut r, &cfg, Verdict::Failed, 10, true, false);
            assert_eq!(r.status, Status::Quarantined);
            assert_eq!(r.next_probe_at, Some(10 + minutes * MINUTE));
        }
        apply(&mut r, &cfg, Verdict::TransportError, 11, true, false);
        assert_eq!(r.backoff_step, 3);
        apply(&mut r, &cfg, Verdict::Passed, 12, false, true);
        assert_eq!(r.status, Status::Observing);
        assert_eq!(r.pending_gateway_sync.as_deref(), Some("restore"));
        assert_eq!((r.backoff_step, r.consecutive_failures), (0, 0));
        r.pending_gateway_sync = None;
        start_observation_window(&mut r, &cfg, 12);
        let mut expired = r.clone();
        apply(&mut expired, &cfg, Verdict::Failed, 12 + 120 * MINUTE, true, false);
        assert_eq!(expired.status, Status::Suspected);
        apply(&mut r, &cfg, Verdict::Passed, 12 + 60 * MINUTE, true, false);
        assert_eq!(r.status, Status::Observing);
        assert_eq!(r.observation_until, Some(12 + 120 * MINUTE));
        assert_eq!(r.next_probe_at, None);
        apply(&mut r, &cfg, Verdict::Failed, 12 + 90 * MINUTE, true, false);
        assert_eq!(r.status, Status::Quarantined);
        assert_eq!(r.quarantine_generation, 2);
        assert_eq!(r.pending_gateway_sync.as_deref(), Some("quarantine"));
    }

    #[test]
    fn restore_outbox_survives_restart_and_observation_expires_without_traffic() {
        let mut pool = Pool::default();
        pool.members.push(Member { id: "a".into(), fingerprint: "same".into(),
            quarantined: true, ..Default::default() });
        let mut state = State::default();
        reconcile(&mut state, &pool, 0);
        let r = state.accounts.get_mut("a").unwrap();
        apply(r, &config(), Verdict::Passed, 20, false, true);
        assert_eq!(r.observation_until, None);
        let published = 180 * MINUTE;
        reconcile(&mut state, &pool, published - 1);
        assert_eq!(state.accounts["a"].status, Status::Observing);
        assert_eq!(state.accounts["a"].pending_gateway_sync.as_deref(), Some("restore"));
        pool.members[0].quarantined = false;
        reconcile(&mut state, &pool, published);
        let end = published + 120 * MINUTE;
        assert_eq!(state.accounts["a"].observation_until, Some(end));
        assert_eq!(state.accounts["a"].next_probe_at, Some(published + 60 * MINUTE));
        assert!(state.accounts["a"].pending_gateway_sync.is_none());
        reconcile(&mut state, &pool, end);
        assert_eq!(state.accounts["a"].status, Status::Healthy);
        assert_eq!(state.accounts["a"].last_probe_at, Some(20));
    }

    #[test]
    fn blocked_quarantine_and_successful_confirmation() {
        for (mode, backup, breaker, warning) in [
            (Mode::MonitorOnly, true, false, MONITOR),
            (Mode::AutoQuarantine, false, false, NO_BACKUP),
            (Mode::AutoQuarantine, true, true, BREAKER),
        ] {
            let mut r = Record::default();
            let cfg = Config { mode, ..config() };
            for _ in 0..2 {
                apply(&mut r, &cfg, Verdict::Failed, 10, backup, breaker);
            }
            assert_eq!(r.status, Status::Suspected);
            assert_eq!(r.last_guard_warning.as_deref(), Some(warning));
            assert!(r.pending_gateway_sync.is_none());
            apply(&mut r, &cfg, Verdict::Passed, 11, backup, breaker);
            assert_eq!(r.status, Status::Healthy);
            assert_eq!(r.consecutive_failures, 0);
        }
    }

    #[test]
    fn exclusive_pools_and_pending_removals_are_protected() {
        let mut pool = Pool::default();
        for id in ["a", "b", "c"] {
            pool.members.push(Member { id: id.into(), eligible: true, ..Default::default() });
        }
        let mut pending = HashSet::new();
        assert!(has_backup(&pool, "a", &pending));
        pool.exclusive_pools = vec![vec!["a".into(), "b".into()], vec!["a".into(), "c".into()]];
        pending.insert("b".into());
        assert!(!has_backup(&pool, "a", &pending));
        pending.clear();
        pool.members[2].manual = true;
        assert!(!has_backup(&pool, "a", &pending));
        pool.exclusive_pools.clear();
        pool.members[1].eligible = false;
        assert!(!has_backup(&pool, "a", &pending));
    }

    #[test]
    fn suspected_timer_rearms_once_after_disable_keep() {
        let mut pool = Pool::default();
        pool.members.push(Member { id: "a".into(), ..Default::default() });
        let mut state = State::default();
        state.config.enabled = false;
        state.config.suspected_retest_minutes = 7;
        reconcile(&mut state, &pool, 0);
        let r = state.accounts.get_mut("a").unwrap();
        r.status = Status::Suspected;
        r.next_probe_at = None;
        reconcile(&mut state, &pool, 1);
        assert_eq!(state.accounts["a"].next_probe_at, None);
        state.config.enabled = true;
        reconcile(&mut state, &pool, 2);
        reconcile(&mut state, &pool, 3);
        assert_eq!(state.accounts["a"].next_probe_at, Some(2 + 7 * MINUTE));
        assert_eq!(state.accounts["a"].updated_at, 2);
    }

    #[test]
    fn restart_reconciles_without_retesting_and_rejects_stale_binding() {
        let mut pool = Pool::default();
        pool.members.push(Member { id: "a".into(), fingerprint: "old".into(),
            quarantined: true, ..Default::default() });
        let mut state = State::default();
        reconcile(&mut state, &pool, 1);
        assert_eq!(state.accounts["a"].status, Status::Quarantined);
        let generation = state.accounts["a"].quarantine_generation;
        let r = state.accounts.get_mut("a").unwrap();
        assert!(matches_binding(r, &pool.members[0], generation));
        manual_restore(r, 2);
        assert!(!matches_binding(r, &pool.members[0], generation));
        reconcile(&mut state, &pool, 3);
        assert_eq!(state.accounts["a"].pending_gateway_sync.as_deref(), Some("restore"));
        pool.members[0].fingerprint = "new".into();
        reconcile(&mut state, &pool, 4);
        assert_eq!(state.accounts["a"].status, Status::Untested);
        pool.members.clear();
        reconcile(&mut state, &pool, 5);
        assert!(state.accounts.is_empty());
    }
}
