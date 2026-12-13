use super::{Config, Probe, Record, State};
use rusqlite::{params, Connection, OptionalExtension};
use std::path::Path;

const RETENTION_MS: i64 = 30 * 24 * 60 * 60 * 1000;

pub(super) struct QualityGuardStore(Connection);

fn error(e: impl std::fmt::Display) -> String {
    e.to_string()
}

pub(super) fn excerpt(text: &str) -> String {
    // Only the fixed candy response can reach here. Reject likely secrets
    // before truncating so a prefix crossing the boundary cannot leak.
    let lower = text.to_ascii_lowercase();
    if ["bearer ", "sk-", "api_key", "apikey", "api-key", "access_token",
        "refresh_token", "id_token", "authorization:", "eyj"]
        .iter().any(|needle| lower.contains(*needle))
    {
        return "[redacted]".into();
    }
    text.chars().take(600).collect()
}

impl QualityGuardStore {
    pub(super) fn open(db_path: &Path) -> Result<Self, String> {
        let db = Connection::open(db_path).map_err(error)?;
        db.execute_batch(
            "PRAGMA busy_timeout=5000;
             PRAGMA journal_mode=WAL;
             CREATE TABLE IF NOT EXISTS quality_guard_settings(
                 id INTEGER PRIMARY KEY CHECK(id=1), config TEXT NOT NULL, breaker_until INTEGER);
             CREATE TABLE IF NOT EXISTS account_quality_state(
                 account_id TEXT PRIMARY KEY, record TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS probe_history(
                 id INTEGER PRIMARY KEY AUTOINCREMENT, account_id TEXT NOT NULL,
                 created_at INTEGER NOT NULL, record TEXT NOT NULL);
             CREATE INDEX IF NOT EXISTS probe_by_account ON probe_history(account_id, id DESC);
             CREATE TABLE IF NOT EXISTS daily_budget_counter(
                 day TEXT PRIMARY KEY, used INTEGER NOT NULL);"
        ).map_err(error)?;
        Ok(Self(db))
    }

    pub(super) fn open_default() -> Result<Self, String> {
        let dir = crate::modules::account::get_data_dir()?;
        Self::open(&dir.join("codex_quality_guard.sqlite"))
    }

    pub(super) fn used(&self, day: &str) -> Result<u32, String> {
        Ok(self.0.query_row("SELECT used FROM daily_budget_counter WHERE day=?1",
            [day], |row| row.get(0)).optional().map_err(error)?.unwrap_or(0))
    }

    pub(super) fn roll_day(&self, day: &str, now: i64) -> Result<u32, String> {
        Self::prune(&self.0, now)?;
        self.used(day)
    }

    pub(super) fn load(&self, day: &str, now: i64) -> Result<State, String> {
        let mut state = State::default();
        let saved: Option<(String, Option<i64>)> = self.0.query_row(
            "SELECT config, breaker_until FROM quality_guard_settings WHERE id=1", [],
            |row| Ok((row.get(0)?, row.get(1)?)),
        ).optional().map_err(error)?;
        if let Some((json, breaker)) = saved {
            state.config = serde_json::from_str::<Config>(&json).map_err(error)?.normalized();
            state.circuit_breaker_until = breaker;
        }
        let mut stmt = self.0.prepare("SELECT record FROM account_quality_state").map_err(error)?;
        let rows = stmt.query_map([], |row| row.get::<_, String>(0)).map_err(error)?;
        for row in rows {
            let record: Record = serde_json::from_str(&row.map_err(error)?).map_err(error)?;
            state.accounts.insert(record.account_id.clone(), record);
        }
        state.daily_probes_used = self.roll_day(day, now)?;
        state.recent_history = self.history(None, 500, now)?;
        Ok(state)
    }

    pub(super) fn history(
        &self, id: Option<&str>, limit: u32, now: i64,
    ) -> Result<Vec<Probe>, String> {
        let mut stmt = self.0.prepare(
            "SELECT id, record FROM probe_history
             WHERE (?1 IS NULL OR account_id=?1) AND created_at>=?2
             ORDER BY id DESC LIMIT ?3"
        ).map_err(error)?;
        let rows = stmt.query_map(params![id, now - RETENTION_MS, limit.min(500)], |row| {
            Ok((row.get::<_, i64>(0)?, row.get::<_, String>(1)?))
        }).map_err(error)?;
        let mut history = Vec::new();
        for row in rows {
            let (id, json) = row.map_err(error)?;
            let mut record: Probe = serde_json::from_str(&json).map_err(error)?;
            record.id = id;
            history.push(record);
        }
        Ok(history)
    }

    fn prune(db: &Connection, now: i64) -> Result<(), String> {
        db.execute(
            "DELETE FROM probe_history WHERE created_at<?1 OR id IN
             (SELECT id FROM probe_history ORDER BY id DESC LIMIT -1 OFFSET 500)",
            [now - RETENTION_MS],
        ).map_err(error)?;
        Ok(())
    }

    // State, breaker and outbox commit with the verdict, before any gateway I/O.
    pub(super) fn save(
        &mut self, state: &State, day: &str, probe: Option<&Probe>, now: i64,
    ) -> Result<Option<i64>, String> {
        let tx = self.0.transaction().map_err(error)?;
        tx.execute(
            "INSERT OR REPLACE INTO quality_guard_settings VALUES(1,?1,?2)",
            params![serde_json::to_string(&state.config).map_err(error)?, state.circuit_breaker_until],
        ).map_err(error)?;
        tx.execute("DELETE FROM account_quality_state", []).map_err(error)?;
        {
            let mut insert = tx.prepare("INSERT INTO account_quality_state VALUES(?1,?2)").map_err(error)?;
            for r in state.accounts.values() {
                insert.execute(params![r.account_id, serde_json::to_string(r).map_err(error)?])
                    .map_err(error)?;
            }
        }
        tx.execute("INSERT OR REPLACE INTO daily_budget_counter VALUES(?1,?2)",
            params![day, state.daily_probes_used]).map_err(error)?;
        tx.execute("DELETE FROM daily_budget_counter WHERE day < date(?1, '-30 days')",
            [day]).map_err(error)?;
        let inserted = if let Some(probe) = probe {
            let mut record = probe.clone();
            record.reply_excerpt = excerpt(&record.reply_excerpt);
            tx.execute("INSERT INTO probe_history(account_id,created_at,record) VALUES(?1,?2,?3)",
                params![record.account_id, record.created_at, serde_json::to_string(&record).map_err(error)?],
            ).map_err(error)?;
            let id = tx.last_insert_rowid();
            Self::prune(&tx, now)?;
            Some(id)
        } else {
            None
        };
        tx.commit().map_err(error)?;
        Ok(inserted)
    }
}

#[cfg(test)]
pub(super) fn sample(id: &str, now: i64) -> Probe {
    Probe {
        id: 0, account_id: id.into(), auth_mode: "codex".into(),
        trigger_reason: "patrol".into(), model: "gpt-5.4".into(), reasoning_effort: "high".into(),
        verdict: super::Verdict::Failed, parsed_answer: None, reply_excerpt: String::new(),
        error_code: None, error_message: None, latency_ms: 42, hourly_used_percent: Some(12.0),
        weekly_used_percent: None, created_at: now,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn store_reopens_with_outbox_budget_and_unicode_history() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("test.sqlite");
        let mut store = QualityGuardStore::open(&path).unwrap();
        let journal: String = store.0.query_row("PRAGMA journal_mode", [], |r| r.get(0)).unwrap();
        let timeout: i64 = store.0.query_row("PRAGMA busy_timeout", [], |r| r.get(0)).unwrap();
        assert_eq!(journal, "wal");
        assert_eq!(timeout, 5000);
        let day = "2026-06-02";
        let mut state = State::default();
        state.config.enabled = true;
        state.daily_probes_used = 9;
        state.circuit_breaker_until = Some(123);
        state.accounts.insert("one".into(), Record {
            account_id: "one".into(), pending_gateway_sync: Some("restore".into()),
            next_probe_at: Some(100), ..Default::default()
        });
        let mut p = sample("one", 100);
        p.reply_excerpt = "糖🍬".repeat(500);
        store.save(&state, day, Some(&p), 100).unwrap();
        drop(store);
        let store = QualityGuardStore::open(&path).unwrap();
        let loaded = store.load(day, 101).unwrap();
        assert_eq!(loaded.accounts, state.accounts);
        assert_eq!(loaded.config, state.config);
        assert_eq!(loaded.circuit_breaker_until, Some(123));
        assert_eq!(loaded.daily_probes_used, 9);
        assert_eq!(store.used("2026-06-03").unwrap(), 0);
        assert_eq!(loaded.recent_history[0].reply_excerpt, "糖🍬".repeat(300));
        assert_eq!(excerpt("Bearer test_only"), "[redacted]");
        assert!(store.history(Some("two"), 50, 101).unwrap().is_empty());
        assert!(store.load(day, RETENTION_MS + 101).unwrap().recent_history.is_empty());
    }

    #[test]
    fn newest_five_hundred_only() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("retention.sqlite");
        let mut store = QualityGuardStore::open(&path).unwrap();
        let state = State::default();
        let p = sample("a", 500);
        for _ in 0..502 {
            store.save(&state, "2026-06-02", Some(&p), 500).unwrap();
        }
        let rows = store.history(Some("a"), 1000, 500).unwrap();
        assert_eq!(rows.len(), 500);
        assert_eq!((rows[0].id, rows[499].id), (502, 3));
        let count: i64 = store.0.query_row("SELECT count(*) FROM probe_history", [], |r| r.get(0)).unwrap();
        assert_eq!(count, 500);
    }
}
