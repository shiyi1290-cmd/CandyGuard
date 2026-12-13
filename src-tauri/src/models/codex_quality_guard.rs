use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CodexQualityGuardMode {
    MonitorOnly,
    #[default]
    AutoQuarantine,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CodexQualityGuardAccountStatus {
    #[default]
    Untested,
    Healthy,
    Suspected,
    Quarantined,
    Observing,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CodexCandyGradeVerdict {
    Passed,
    Failed,
    FormatWarn,
    Inconclusive,
    TransportError,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CodexCandyParsedAnswer {
    pub min_total: i32,
    pub stars: i32,
    pub rounds: i32,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct CodexQualityGuardConfig {
    pub enabled: bool,
    pub mode: CodexQualityGuardMode,
    pub probe_model: String,
    pub reasoning_effort: String,
    pub patrol_interval_minutes: u32,
    pub active_window_minutes: u32,
    pub suspected_retest_minutes: u32,
    pub observation_minutes: u32,
    pub daily_probe_budget: u32,
    pub quota_floor_margin_percent: i32,
}

impl Default for CodexQualityGuardConfig {
    fn default() -> Self {
        Self {
            enabled: false,
            mode: CodexQualityGuardMode::AutoQuarantine,
            probe_model: "gpt-5.4".into(),
            reasoning_effort: "high".into(),
            patrol_interval_minutes: 360,
            active_window_minutes: 360,
            suspected_retest_minutes: 5,
            observation_minutes: 120,
            daily_probe_budget: 48,
            quota_floor_margin_percent: 5,
        }
    }
}

impl CodexQualityGuardConfig {
    pub(crate) fn normalized(mut self) -> Self {
        self.probe_model = self.probe_model.trim().to_owned();
        if self.probe_model.is_empty() {
            self.probe_model = Self::default().probe_model;
        }
        if !matches!(self.reasoning_effort.as_str(), "low" | "medium" | "high" | "xhigh") {
            self.reasoning_effort = "high".into();
        }
        self.patrol_interval_minutes = self.patrol_interval_minutes.clamp(30, 1440);
        self.active_window_minutes = self.active_window_minutes.clamp(15, 1440);
        self.suspected_retest_minutes = self.suspected_retest_minutes.clamp(1, 60);
        self.observation_minutes = self.observation_minutes.clamp(15, 720);
        self.quota_floor_margin_percent = self.quota_floor_margin_percent.clamp(0, 30);
        self
    }
}

// Persisted times, like gateway usage events, are Unix milliseconds.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CodexQualityGuardAccountRecord {
    pub account_id: String,
    pub source_account_id: String,
    pub auth_mode: String,
    pub binding_fingerprint: String,
    pub status: CodexQualityGuardAccountStatus,
    pub quarantine_generation: u64,
    pub consecutive_failures: u32,
    pub backoff_step: u32,
    pub quarantined_at: Option<i64>,
    pub next_probe_at: Option<i64>,
    pub observation_until: Option<i64>,
    pub last_probe_at: Option<i64>,
    pub last_verdict: Option<CodexCandyGradeVerdict>,
    pub last_parsed_answer: Option<CodexCandyParsedAnswer>,
    pub last_error_code: Option<String>,
    pub last_error_message: Option<String>,
    pub last_latency_ms: Option<u64>,
    pub pending_gateway_sync: Option<String>,
    pub last_guard_warning: Option<String>,
    pub updated_at: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CodexQualityGuardProbeRecord {
    pub id: i64,
    pub account_id: String,
    pub auth_mode: String,
    pub trigger_reason: String,
    pub model: String,
    pub reasoning_effort: String,
    pub verdict: CodexCandyGradeVerdict,
    pub parsed_answer: Option<CodexCandyParsedAnswer>,
    pub reply_excerpt: String,
    pub error_code: Option<String>,
    pub error_message: Option<String>,
    pub latency_ms: u64,
    pub hourly_used_percent: Option<f64>,
    pub weekly_used_percent: Option<f64>,
    pub created_at: i64,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CodexQualityGuardState {
    pub config: CodexQualityGuardConfig,
    pub running_probe_account_id: Option<String>,
    pub queued_probe_account_ids: Vec<String>,
    pub daily_probes_used: u32,
    pub circuit_breaker_until: Option<i64>,
    pub accounts: BTreeMap<String, CodexQualityGuardAccountRecord>,
    pub recent_history: Vec<CodexQualityGuardProbeRecord>,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn config_and_ipc_contract() {
        let cfg: CodexQualityGuardConfig = serde_json::from_str("{}").unwrap();
        assert_eq!(cfg, CodexQualityGuardConfig::default());
        let json = serde_json::to_value(cfg).unwrap();
        assert_eq!(json["mode"], "auto_quarantine");
        assert_eq!(json["probeModel"], "gpt-5.4");
        assert_eq!(json["enabled"], false);
        let cfg = CodexQualityGuardConfig {
            reasoning_effort: "unknown".into(), patrol_interval_minutes: 10,
            active_window_minutes: 9999, suspected_retest_minutes: 0,
            observation_minutes: 1200, daily_probe_budget: 0,
            quota_floor_margin_percent: -1, ..Default::default()
        }.normalized();
        assert_eq!(cfg.reasoning_effort, "high");
        assert_eq!((cfg.patrol_interval_minutes, cfg.active_window_minutes), (30, 1440));
        assert_eq!((cfg.suspected_retest_minutes, cfg.observation_minutes), (1, 720));
        assert_eq!((cfg.daily_probe_budget, cfg.quota_floor_margin_percent), (0, 0));
        let answer = CodexCandyParsedAnswer { min_total: 21, stars: 12, rounds: 9 };
        assert_eq!(serde_json::to_value(answer).unwrap()["minTotal"], 21);
    }
}
