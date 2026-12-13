use crate::models::codex_quality_guard::{
    CodexQualityGuardConfig, CodexQualityGuardProbeRecord, CodexQualityGuardState,
};
use crate::modules::codex_quality_guard as guard;
use tauri::AppHandle;

#[tauri::command]
pub async fn codex_quality_guard_get_state() -> Result<CodexQualityGuardState, String> {
    guard::get_state().await
}

#[tauri::command]
pub async fn codex_quality_guard_update_config(
    app: AppHandle,
    config: CodexQualityGuardConfig,
    clear_quarantined_on_disable: Option<bool>,
) -> Result<CodexQualityGuardState, String> {
    guard::update_config(app, config, clear_quarantined_on_disable).await
}

#[tauri::command]
pub async fn codex_quality_guard_probe_account(
    app: AppHandle, account_id: String,
) -> Result<CodexQualityGuardState, String> {
    guard::enqueue(app, Some(account_id), false).await
}

#[tauri::command]
pub async fn codex_quality_guard_probe_pool(
    app: AppHandle, quarantined_only: bool,
) -> Result<CodexQualityGuardState, String> {
    guard::enqueue(app, None, quarantined_only).await
}

#[tauri::command]
pub async fn codex_quality_guard_restore_account(
    app: AppHandle, account_id: String,
) -> Result<CodexQualityGuardState, String> {
    guard::restore_account(app, account_id).await
}

#[tauri::command]
pub async fn codex_quality_guard_get_account_history(
    account_id: String, limit: Option<u32>,
) -> Result<Vec<CodexQualityGuardProbeRecord>, String> {
    guard::history(account_id, limit).await
}
