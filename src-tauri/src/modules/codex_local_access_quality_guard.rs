// Included in codex_local_access: do not import the enclosing module's names again.
static LAST_ACCOUNT_TRAFFIC_MS: std::sync::LazyLock<Mutex<HashMap<String, i64>>> =
    std::sync::LazyLock::new(|| Mutex::new(HashMap::new()));

fn seed_quality_guard_traffic_from_map(entries: impl IntoIterator<Item = (String, i64)>) {
    if let Ok(mut traffic) = LAST_ACCOUNT_TRAFFIC_MS.lock() {
        for (id, timestamp) in entries {
            if !id.is_empty() && timestamp > 0 {
                let last = traffic.entry(id).or_default();
                *last = (*last).max(timestamp);
            }
        }
    }
}

fn note_quality_guard_traffic(event: &CodexLocalAccessUsageEvent) {
    if event.local_rejection || event.account_id.is_empty() || event.timestamp <= 0 {
        return;
    }
    if let Ok(mut traffic) = LAST_ACCOUNT_TRAFFIC_MS.lock() {
        let last = traffic.entry(event.account_id.clone()).or_default();
        *last = (*last).max(event.timestamp);
    }
}

pub(crate) fn last_account_traffic_ms() -> HashMap<String, i64> {
    LAST_ACCOUNT_TRAFFIC_MS.lock().map(|map| map.clone()).unwrap_or_default()
}

// A deliberately narrow projection: never pass a collection, credentials or
// request payloads to the scheduler or SQLite.
#[derive(Clone, Default)]
pub(crate) struct QualityGuardMember {
    pub id: String,
    pub source: String,
    pub mode: String,
    pub fingerprint: String,
    pub credential_revision: u64,
    pub manual: bool,
    pub quarantined: bool,
    pub supported: bool,
    pub eligible: bool,
    pub probe_eligible: bool,
    pub manual_probe_eligible: bool,
    pub hourly: Option<i32>,
    pub weekly: Option<i32>,
    pub hourly_floor: i32,
    pub weekly_floor: i32,
    pub last_traffic: Option<i64>,
}

#[derive(Default)]
pub(crate) struct QualityGuardPoolContext {
    pub running: bool,
    pub members: Vec<QualityGuardMember>,
    pub exclusive_pools: Vec<Vec<String>>,
    pub revision: u64,
    scope: Value,
}

fn quality_guard_scope(c: &CodexLocalAccessCollection) -> Value {
    let pools = c.api_keys.iter().filter(|key| {
        key.enabled && !key.inherit_account_pool.unwrap_or(key.account_ids.is_empty())
    }).map(|key| &key.account_ids).collect::<Vec<_>>();
    // Provider routing can include credentials. Keep only a digest in the outbox scope.
    let routes = c.api_keys.iter().filter(|key| key.enabled).map(|key| (
        &key.id, &key.account_ids, key.inherit_account_pool, &key.excluded_models,
        &key.model_prefix, &key.model_routing, &key.provider_gateway,
        key.workbuddy_delegate.is_some(), &key.allowed_models,
    )).collect::<Vec<_>>();
    let routing_digest = format!("{:x}", Sha256::digest(json!(routes).to_string().as_bytes()));
    json!({
        "defaultModel": c.default_model, "aliases": c.model_aliases, "excluded": c.excluded_models,
        "accountRules": c.account_model_rules, "restrictFree": c.restrict_free_accounts,
        "routing": routing_digest,
        "members": c.account_ids, "manual": c.paused_account_ids,
        "quality": c.quality_quarantined_account_ids, "exclusive": pools,
        "origins": c.official_account_source_ids, "bindings": c.official_account_bindings,
        "identities": c.service_account_identity_fingerprints, "floors": c.account_quota_floors,
        "revision": c.chatgpt_plan_service_revision, "pool": c.account_pool_revision,
        "enabled": c.enabled
    })
}

fn quality_guard_route_groups(
    c: &CodexLocalAccessCollection, accounts: &[CodexAccount], pool: &mut QualityGuardPoolContext,
) {
    let keys = c.api_keys.iter().filter(|k| k.enabled && k.workbuddy_delegate.is_none());
    for key in std::iter::once(None).chain(keys.map(Some)) {
        let Ok(catalog) = native_catalog(c, key, accounts) else { continue };
        let mut models = catalog["data"].as_array().into_iter().flatten()
            .filter_map(|entry| entry["id"].as_str()).collect::<HashSet<_>>();
        if !c.default_model.trim().is_empty() {
            models.insert(c.default_model.trim());
        }
        let scope = native_scoped_account_ids(c, key);
        let mut resolved = Vec::new();
        for &exposed in &models {
            let Ok(model) = native_model_for_key(c, key, exposed) else { continue };
            let Ok(plan) = native_model_route_plan(c, key, &model) else { continue };
            let requires_mapping = native_plan_requires_account_mapping(&plan, accounts);
            let mut ids = accounts.iter().filter(|account| {
                // Visibility enforces the plan's grant, OAuth-only flag, xAI exclusions,
                // native eligibility and model rules in addition to the base key scope.
                scope.contains(&account.id)
                    && (!plan.provider || account.official_registration_id.is_none())
                    && (!requires_mapping || native_account_mapped_model(account, &plan.model).is_some())
                    && native_model_visible(c, key, &plan, account)
                    && native_plan_account_model(&plan, account)
                        .is_some_and(|upstream| native_model_quota_allows(c, account, &upstream))
            }).map(|account| account.id.clone()).collect::<Vec<_>>();
            ids.sort_unstable();
            ids.dedup();
            if pool.members.iter().any(|m| m.eligible && ids.contains(&m.id)) {
                resolved.push((model, ids));
            }
        }
        let has_non_reserve = resolved.iter().any(|(model, _)| {
            !native_is_reserve_model(model) && !model.eq_ignore_ascii_case(CODEX_GPT_RESERVE_MODEL_ID)
        });
        for (model, ids) in resolved {
            if has_non_reserve && (native_is_reserve_model(&model)
                || model.eq_ignore_ascii_case(CODEX_GPT_RESERVE_MODEL_ID))
            {
                continue;
            }
            if !pool.exclusive_pools.contains(&ids) {
                pool.exclusive_pools.push(ids);
            }
        }
    }
}

pub(crate) async fn quality_guard_service_running() -> bool {
    let runtime = gateway_runtime().lock().await;
    runtime.running && runtime.collection.as_ref().is_some_and(|c| c.enabled)
}

pub(crate) async fn quality_guard_pool_context() -> Result<QualityGuardPoolContext, String> {
    ensure_runtime_loaded_without_start_with_profile_restore(false).await?;
    let (c, running, unavailable, host) = {
        let runtime = gateway_runtime().lock().await;
        let c = runtime.collection.as_ref().ok_or("QUALITY_GUARD_NO_COLLECTION")?;
        let now = now_ms();
        let unavailable = c.account_ids.iter().filter(|id| {
            account_health_blocks_dispatch(runtime.account_health.get(*id), now)
                || account_recovery_blocked_by_quota(&runtime, id, now)
        }).cloned().collect::<HashSet<_>>();
        (c.clone(), runtime.running && c.enabled, unavailable,
            runtime.native_health_source.as_ref().and_then(std::sync::Weak::upgrade))
    };
    let members = service_member_snapshot(&c);
    let grants = if members.iter().any(|member| member.mode == "official") {
        crate::modules::chatgpt_plan::list_accounts().await.unwrap_or_default()
    } else {
        Vec::new()
    };
    let ids = members.iter().map(|m| m.source_account_id.clone()).collect();
    let accounts = native_load_accounts(ids).await.map_err(|_| "QUALITY_GUARD_ACCOUNT_READ")?
        .into_iter().map(|account| (account.id.clone(), account)).collect::<HashMap<_, _>>();
    let local_ids = accounts.values().filter(|a| native_device_restriction_applies(a))
        .map(|a| a.id.clone()).collect::<Vec<_>>();
    let blocked = crate::modules::codex_device_restrictions::blocked(
        local_ids.clone(), crate::modules::codex_device_restrictions::API,
    ).await.unwrap_or_else(|_| local_ids.into_iter().collect());
    tokio::task::spawn_blocking(move || {
        let traffic = last_account_traffic_ms();
        let mut pool = QualityGuardPoolContext {
            running,
            scope: quality_guard_scope(&c),
            revision: c.chatgpt_plan_service_revision,
            exclusive_pools: c.api_keys.iter()
                .filter(|key| key.enabled && !key.inherit_account_pool.unwrap_or(key.account_ids.is_empty()))
                .map(|key| key.account_ids.clone()).collect(),
            members: Vec::with_capacity(members.len()),
        };
        let mut routing_accounts = Vec::with_capacity(members.len());
        for member in members {
            let mut m = QualityGuardMember {
                last_traffic: traffic.get(&member.account_id).copied(),
                id: member.account_id, source: member.source_account_id,
                mode: member.mode, manual: member.manual_paused,
                quarantined: member.quality_quarantined, ..Default::default()
            };
            // A transient read error is not a deletion or a new identity.
            let Some(account) = accounts.get(&m.source) else {
                pool.members.push(m);
                continue;
            };
            let official = m.mode == "official";
            let registration = c.official_account_bindings.get(&m.id).map(String::as_str)
                .or_else(|| m.id.strip_prefix(codex_account::CHATGPT_PLAN_ACCOUNT_PREFIX));
            let grant = grants.iter().find(|g| Some(g.id.as_str()) == registration
                && g.source_account_id.as_deref() == Some(m.source.as_str()));
            let identity = json!([m.id, m.source, m.mode, registration,
                c.service_account_identity_fingerprints.get(&m.id), account.created_at,
                account.account_id, account.user_id, account.auth_mode]);
            m.fingerprint = format!("{:x}", Sha256::digest(identity.to_string().as_bytes()));
            // A refresh invalidates an in-flight probe, not a durable quarantine.
            m.credential_revision = if official {
                grant.map_or(0, |g| g.updated_at as u64)
            } else {
                account.token_generation
            };
            m.supported = account.auth_mode == CodexAuthMode::OAuth
                && !account.is_api_key_auth() && !account.is_agent_identity_auth()
                && !account.is_web_session_auth()
                && account.api_provider_mode == CodexApiProviderMode::OpenaiBuiltin
                && (official || !blocked.contains(&m.source));
            let grant_valid = grant.is_some_and(|g| g.connected && g.source_binding_valid && !g.needs_reauth);
            m.manual_probe_eligible = m.supported && !m.fingerprint.is_empty()
                && if official { grant_valid } else { !account.requires_reauth };
            let available = if official {
                if let Some(id) = registration.filter(|_| grant_valid) {
                    let mut overlay = crate::modules::chatgpt_plan::official_runtime_overlay(account.clone(), id);
                    overlay.id.clone_from(&m.id);
                    let eligible = m.supported && native_eligible(&overlay);
                    routing_accounts.push(overlay);
                    eligible
                } else {
                    false
                }
            } else {
                if !blocked.contains(&m.source) {
                    routing_accounts.push(account.clone());
                }
                let floors = configured_pool_quota_floors(&c, account).unwrap_or_default();
                m.hourly_floor = floors.hourly_percent.unwrap_or(0);
                m.weekly_floor = floors.weekly_percent.unwrap_or(0);
                if let Some(q) = account.quota.as_ref() {
                    let flagged = q.hourly_window_present.is_some() || q.weekly_window_present.is_some();
                    let present = |flag: Option<bool>, reset: Option<i64>| {
                        (!flagged || flag == Some(true))
                            && !reset.is_some_and(|at| at > 0 && at <= chrono::Utc::now().timestamp())
                    };
                    m.hourly = present(q.hourly_window_present, q.hourly_reset_time)
                        .then_some(q.hourly_percentage);
                    m.weekly = present(q.weekly_window_present, q.weekly_reset_time)
                        .then_some(q.weekly_percentage);
                }
                !blocked.contains(&m.source) && is_local_access_eligible_account(account)
                    && native_eligible(account) && native_quota_allows(&c, account)
            };
            let cooling = host.as_ref().is_some_and(|host| {
                host.cooldowns.lock().map_or(true, |states| {
                    states.iter().any(|(key, state)| key.account == m.id && state.active(Instant::now(), c.disable_cooling))
                })
            });
            let ready = available && !unavailable.contains(&m.id) && !cooling;
            m.eligible = ready && !member.paused;
            m.probe_eligible = ready && !member.manual_paused;
            pool.members.push(m);
        }
        quality_guard_route_groups(&c, &routing_accounts, &mut pool);
        pool
    }).await.map_err(|err| err.to_string())
}

// Compare only the fields from which the safety decision was made. Retain all
// newer counters, unknown JSON fields, manual pauses and non-routing settings.
fn sync_quality_guard_at_path(
    path: &Path, scope: &Value, add: &[String], remove: &[String],
) -> Result<CodexLocalAccessCollection, String> {
    let mut published = None;
    update_string_atomic(path, |current| {
        let raw = current.ok_or("QUALITY_GUARD_NO_COLLECTION")?;
        let mut c: CodexLocalAccessCollection = serde_json::from_str(raw).map_err(|e| e.to_string())?;
        if quality_guard_scope(&c) != *scope {
            return Err("QUALITY_GUARD_POOL_CHANGED".into());
        }
        let previous = c.quality_quarantined_account_ids.clone();
        c.quality_quarantined_account_ids.retain(|id| c.account_ids.contains(id) && !remove.contains(id));
        for id in add {
            if c.account_ids.contains(id) && !c.quality_quarantined_account_ids.contains(id) {
                c.quality_quarantined_account_ids.push(id.clone());
            }
        }
        if c.quality_quarantined_account_ids == previous {
            published = Some(c);
            return Ok(raw.to_owned());
        }
        c.chatgpt_plan_service_revision = c.chatgpt_plan_service_revision.checked_add(1)
            .ok_or("QUALITY_GUARD_REVISION_OVERFLOW")?;
        c.updated_at = now_ms();
        let mut doc: Value = serde_json::from_str(raw).map_err(|e| e.to_string())?;
        if c.quality_quarantined_account_ids.is_empty() {
            doc.as_object_mut().ok_or("QUALITY_GUARD_INVALID_COLLECTION")?
                .remove("qualityQuarantinedAccountIds");
        } else {
            doc["qualityQuarantinedAccountIds"] = json!(c.quality_quarantined_account_ids);
        }
        doc["chatgptPlanServiceRevision"] = json!(c.chatgpt_plan_service_revision);
        doc["updatedAt"] = json!(c.updated_at);
        published = Some(c);
        serde_json::to_string_pretty(&doc).map_err(|e| e.to_string())
    })?;
    published.ok_or_else(|| "QUALITY_GUARD_NO_COLLECTION".into())
}

impl QualityGuardPoolContext {
    pub(crate) async fn sync_quality_quarantined_accounts(
        &self, add: &[String], remove: &[String],
    ) -> Result<(), String> {
        let _guard = image_configuration_update_lock().lock().await;
        let (scope, additions, removals) = (self.scope.clone(), add.to_vec(), remove.to_vec());
        let next = tokio::task::spawn_blocking(move || {
            sync_quality_guard_at_path(&local_access_file_path()?, &scope, &additions, &removals)
        }).await.map_err(|e| e.to_string())??;
        let sidecar = {
            let mut runtime = gateway_runtime().lock().await;
            let running = runtime.running;
            let c = runtime.collection.as_mut().ok_or("QUALITY_GUARD_NO_COLLECTION")?;
            if c.chatgpt_plan_service_revision > next.chatgpt_plan_service_revision {
                return Err("QUALITY_GUARD_POOL_CHANGED".into());
            }
            c.quality_quarantined_account_ids = next.quality_quarantined_account_ids;
            c.chatgpt_plan_service_revision = next.chatgpt_plan_service_revision;
            c.updated_at = c.updated_at.max(next.updated_at);
            running && c.gateway_mode == CodexLocalAccessGatewayMode::Sidecar
        };
        drop(_guard);
        for id in add {
            evict_native_soft_bindings_for_account(id).await;
        }
        emit_local_access_state_updated();
        if sidecar {
            schedule_quality_guard_sidecar_reload();
        }
        Ok(())
    }
}

// The retired sidecar has no in-flight counter. Coalesce changes and wait for
// an idle usage window; never reload a native or stopped gateway.
fn schedule_quality_guard_sidecar_reload() {
    static SCHEDULED: AtomicBool = AtomicBool::new(false);
    if SCHEDULED.swap(true, Ordering::AcqRel) {
        return;
    }
    tauri::async_runtime::spawn(async {
        loop {
            tokio::time::sleep(Duration::from_secs(30)).await;
            let runtime = gateway_runtime().lock().await;
            if !runtime.running || !runtime.collection.as_ref().is_some_and(|c| {
                c.enabled && c.gateway_mode == CodexLocalAccessGatewayMode::Sidecar
            }) {
                break;
            }
            if last_account_traffic_ms().values().all(|at| *at <= now_ms() - 30_000) {
                drop(runtime);
                trigger_gateway_reload_in_background("Codex quality guard");
                break;
            }
        }
        SCHEDULED.store(false, Ordering::Release);
    });
}

#[cfg(test)]
mod quality_guard_gateway_tests {
    use super::*;

    fn fixture() -> CodexLocalAccessCollection {
        serde_json::from_value(json!({
            "enabled":true, "port":0, "apiKey":"fixture",
            "gatewayMode":"native", "nativeGatewayDefaultMigrated":true,
            "createdAt":1, "updatedAt":1, "accountIds":["a","b","c"],
            "pausedAccountIds":["b"],
            "apiKeys":[
                {"id":"one", "label":"fixture", "key":"fake", "accountIds":["a","b"]},
                {"id":"two", "label":"fixture", "key":"fake", "accountIds":["a"], "enabled":false},
                {"id":"three", "label":"fixture", "key":"fake", "accountIds":["a"], "inheritAccountPool":true}
            ]
        })).unwrap()
    }

    #[test]
    fn unroutable_default_does_not_hide_reserve_only_key() {
        let mut c = fixture();
        c.paused_account_ids.clear();
        c.account_ids.truncate(2);
        c.default_model = "gpt-5.4".into();
        c.api_keys.truncate(1);
        let key = &mut c.api_keys[0];
        key.enabled = true;
        key.inherit_account_pool = Some(false);
        key.account_ids = vec!["a".into()];
        key.allowed_models = vec!["gpt-reserve".into()];
        let mut a = CodexAccount::new("a".into(), "fixture@example.invalid".into(),
            crate::models::codex::CodexTokens {
                access_token: "fixture".into(), id_token: "fixture".into(), refresh_token: None,
            });
        a.quota = Some(serde_json::from_value(json!({
            "hourly_percentage": 0, "weekly_percentage": 0,
            "raw_data": {
                "rate_limit": {"allowed": false},
                "rate_limit_upsell": {"banner_type": "luna_reserve"},
                "additional_rate_limits": {"gpt-reserve": {"allowed": true}}
            }
        })).unwrap());
        let mut b = a.clone();
        b.id = "b".into();
        b.quota = None;
        let accounts = [a, b];
        let key = Some(&c.api_keys[0]);
        assert!(native_model_for_key(&c, key, &c.default_model).is_err());
        let catalog = native_catalog(&c, key, &accounts).unwrap();
        assert!(catalog["data"].as_array().unwrap().iter().any(|entry| entry["id"] == "gpt-reserve"));
        let mut pool = QualityGuardPoolContext::default();
        pool.members = c.account_ids.iter().map(|id| QualityGuardMember {
            id: id.clone(), eligible: true, ..Default::default()
        }).collect();
        quality_guard_route_groups(&c, &accounts, &mut pool);
        assert!(pool.exclusive_pools.contains(&vec![String::from("a")]));
        assert!(!crate::modules::codex_quality_guard::has_backup(&pool, "a", &HashSet::new()));
    }

    #[test]
    fn oauth_route_cannot_use_provider_key_as_backup() {
        let mut c = fixture();
        c.paused_account_ids.clear();
        c.account_ids.truncate(2);
        c.api_keys.truncate(1);
        c.api_keys[0].inherit_account_pool = Some(false);
        c.api_keys[0].model_routing = Some(serde_json::from_value(json!({
            "defaultRoute": "oauth", "failurePolicy": "strict", "routes": []
        })).unwrap());
        let oauth = CodexAccount::new("a".into(), "fixture@example.invalid".into(),
            crate::models::codex::CodexTokens {
                access_token: "fixture".into(), id_token: "fixture".into(), refresh_token: None,
            });
        let mut provider = oauth.clone();
        provider.id = "b".into();
        provider.auth_mode = CodexAuthMode::Apikey;
        provider.openai_api_key = Some("fixture".into());
        provider.api_wire_api = Some("responses".into());
        let mut pool = QualityGuardPoolContext::default();
        pool.members = c.account_ids.iter().map(|id| QualityGuardMember {
            id: id.clone(), eligible: true, ..Default::default()
        }).collect();
        pool.exclusive_pools.push(c.account_ids.clone());
        let pending = HashSet::new();
        use crate::modules::codex_quality_guard::has_backup;
        assert!(has_backup(&pool, "a", &pending));
        quality_guard_route_groups(&c, &[oauth, provider], &mut pool);
        assert!(!has_backup(&pool, "a", &pending));
    }

    #[test]
    fn cas_preserves_unrelated_fields_rejects_stale_scope_and_restores_only_quality() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("gateway.json");
        let c = fixture();
        let scope = quality_guard_scope(&c);
        let mut changed = c.clone();
        changed.default_model = "gpt-5.4".into();
        assert_ne!(scope, quality_guard_scope(&changed));
        assert_eq!(scope["exclusive"], json!([["a","b"]]));
        let mut doc = serde_json::to_value(&c).unwrap();
        assert!(doc.get("qualityQuarantinedAccountIds").is_none());
        doc["unknown"] = json!(42);
        fs::write(&path, doc.to_string()).unwrap();
        let q = sync_quality_guard_at_path(&path, &scope, &["a".into(), "b".into()], &[]).unwrap();
        assert_eq!(effective_paused_account_ids(&q), ["a", "b"]);
        assert_eq!(native_scoped_account_ids(&q, None), ["c"]);
        assert!(native_scoped_account_ids(&q, Some(&q.api_keys[0])).is_empty());
        let view = service_member_snapshot(&q);
        assert!(view[0].paused && !view[0].manual_paused && view[0].quality_quarantined);
        assert!(view[1].manual_paused && view[1].quality_quarantined);
        let before = fs::read(&path).unwrap();
        assert!(sync_quality_guard_at_path(&path, &scope, &[], &["b".into()]).is_err());
        assert_eq!(fs::read(&path).unwrap(), before);
        let restored = sync_quality_guard_at_path(
            &path, &quality_guard_scope(&q), &[], &["a".into(), "b".into()],
        ).unwrap();
        assert_eq!(restored.paused_account_ids, ["b"]);
        assert_eq!(native_scoped_account_ids(&restored, Some(&restored.api_keys[0])), ["a"]);
        let doc: Value = serde_json::from_slice(&fs::read(&path).unwrap()).unwrap();
        assert_eq!(doc["unknown"], 42);
        assert!(doc.get("qualityQuarantinedAccountIds").is_none());
    }

    #[test]
    fn full_save_cannot_erase_or_resurrect_quality_pause() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("gateway.json");
        let mut c = fixture();
        c.quality_quarantined_account_ids = vec!["a".into(), "c".into()];
        fs::write(&path, serde_json::to_vec(&c).unwrap()).unwrap();
        let mut ordinary = fixture();
        ordinary.account_ids.retain(|id| id != "c");
        save_collection_to_path(&path, &ordinary).unwrap();
        let read = || serde_json::from_slice::<CodexLocalAccessCollection>(&fs::read(&path).unwrap()).unwrap();
        let saved = read();
        assert_eq!(saved.quality_quarantined_account_ids, ["a"]);
        let restored = sync_quality_guard_at_path(&path, &quality_guard_scope(&saved), &[], &["a".into()]).unwrap();
        let mut stale = saved;
        stale.chatgpt_plan_service_revision = restored.chatgpt_plan_service_revision;
        save_collection_to_path(&path, &stale).unwrap();
        assert!(read().quality_quarantined_account_ids.is_empty());
    }

    #[test]
    fn membership_edits_migrate_or_prune_independent_pause_sets() {
        let mut c = fixture();
        c.quality_quarantined_account_ids = vec!["b".into()];
        assert!(replace_collection_account_references(&mut c, "b", "renamed"));
        assert!(service_account_quality_quarantined(&c, "renamed"));
        assert!(service_account_manual_paused(&c, "renamed"));
        assert!(remove_account_refs_from_collection(&mut c, &HashSet::from(["renamed".into()])));
        assert!(c.paused_account_ids.is_empty());
        assert!(c.quality_quarantined_account_ids.is_empty());
    }

    #[test]
    fn changing_mode_clears_only_the_switched_binding() {
        let mut c = fixture();
        c.official_account_bindings.insert("a".into(), "old".into());
        c.quality_quarantined_account_ids = vec!["a".into(), "c".into()];
        let source = CodexAccount::new("a".into(), "fixture@example.invalid".into(),
            crate::models::codex::CodexTokens {
                access_token: "fixture".into(), id_token: "fixture".into(), refresh_token: None,
            });
        let next = switched_chatgpt_plan_collection_intent(
            &c, &source, None, None, false, true, true,
        ).unwrap();
        assert_eq!(next.quality_quarantined_account_ids, ["c"]);
        assert!(service_account_manual_paused(&next, "a"));
    }
}
