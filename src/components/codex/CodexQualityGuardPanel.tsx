import { useEffect, useId, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  AlertTriangle,
  ChevronDown,
  ChevronUp,
  Play,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  X,
} from "lucide-react";
import { useTranslation } from "react-i18next";
import { useEscCloseTopmost } from "../../hooks/useEscClose";
import { useModalFocusTrap } from "../../hooks/useModalFocusTrap";
import { useModalScrollLock } from "../../hooks/useModalScrollLock";
import type { CodexLocalAccessCollection } from "../../types/codexLocalAccess";
import type {
  CodexCandyGradeVerdict,
  CodexQualityGuardConfig,
  CodexQualityGuardMode,
  CodexQualityGuardProbeRecord,
  CodexQualityGuardState,
} from "../../types/codexQualityGuard";
import {
  buildQualityGuardProbeModelOptions,
  consumeForceDisableConfirmNonce,
  countQuarantinedAccounts,
  DEFAULT_QUALITY_GUARD_CONFIG,
  formatCandyTuple,
  formatQualityCountdown,
  normalizeQualityGuardTimestampMs,
  QUALITY_GUARD_PATROL_INTERVAL_MINUTES,
  QUALITY_GUARD_REASONING_EFFORTS,
  resolvePendingDisableConfigAfterSubmit,
  resolvePendingDisableConfigForSubmit,
  shouldPromptDisableConfirmation,
  summarizeQualityGuardAccounts,
  type QualityGuardConfigUpdateOutcome,
} from "../../services/codexQualityGuardService";
import { SingleSelectDropdown, type SingleSelectOption } from "../SingleSelectDropdown";
import "./CodexQualityGuardPanel.css";

const CUSTOM_MODEL_OPTION = "__custom__";

function verdictKey(verdict: CodexCandyGradeVerdict):
  | "codex.qualityGuard.verdict.passed"
  | "codex.qualityGuard.verdict.failed"
  | "codex.qualityGuard.verdict.format_warn"
  | "codex.qualityGuard.verdict.inconclusive"
  | "codex.qualityGuard.verdict.transport_error" {
  switch (verdict) {
    case "passed":
      return "codex.qualityGuard.verdict.passed";
    case "failed":
      return "codex.qualityGuard.verdict.failed";
    case "format_warn":
      return "codex.qualityGuard.verdict.format_warn";
    case "inconclusive":
      return "codex.qualityGuard.verdict.inconclusive";
    default:
      return "codex.qualityGuard.verdict.transport_error";
  }
}

function verdictPillClass(verdict: CodexCandyGradeVerdict): string {
  switch (verdict) {
    case "passed":
      return "codex-api-service-pill success";
    case "failed":
      return "codex-api-service-pill error";
    case "format_warn":
    case "inconclusive":
      return "codex-api-service-pill codex-quality-guard-pill-warning";
    default:
      return "codex-api-service-pill muted";
  }
}

function triggerReasonKey(reason: string):
  | "codex.qualityGuard.triggers.patrol"
  | "codex.qualityGuard.triggers.confirm_suspected"
  | "codex.qualityGuard.triggers.quarantine_retest"
  | "codex.qualityGuard.triggers.observation"
  | "codex.qualityGuard.triggers.manual"
  | null {
  switch (reason) {
    case "patrol":
      return "codex.qualityGuard.triggers.patrol";
    case "confirm_suspected":
      return "codex.qualityGuard.triggers.confirm_suspected";
    case "quarantine_retest":
      return "codex.qualityGuard.triggers.quarantine_retest";
    case "observation":
      return "codex.qualityGuard.triggers.observation";
    case "manual":
      return "codex.qualityGuard.triggers.manual";
    default:
      return null;
  }
}

function reasoningEffortKey(effort: string):
  | "codex.wakeup.reasoningEfforts.low"
  | "codex.wakeup.reasoningEfforts.medium"
  | "codex.wakeup.reasoningEfforts.high"
  | "codex.wakeup.reasoningEfforts.xhigh" {
  switch (effort) {
    case "low":
      return "codex.wakeup.reasoningEfforts.low";
    case "medium":
      return "codex.wakeup.reasoningEfforts.medium";
    case "xhigh":
      return "codex.wakeup.reasoningEfforts.xhigh";
    default:
      return "codex.wakeup.reasoningEfforts.high";
  }
}

function patrolIntervalKey(minutes: number):
  | "codex.qualityGuard.patrolIntervals.60"
  | "codex.qualityGuard.patrolIntervals.180"
  | "codex.qualityGuard.patrolIntervals.360"
  | "codex.qualityGuard.patrolIntervals.720" {
  switch (minutes) {
    case 60:
      return "codex.qualityGuard.patrolIntervals.60";
    case 180:
      return "codex.qualityGuard.patrolIntervals.180";
    case 720:
      return "codex.qualityGuard.patrolIntervals.720";
    default:
      return "codex.qualityGuard.patrolIntervals.360";
  }
}

export interface CodexQualityGuardEvidenceModalProps {
  open: boolean;
  records: CodexQualityGuardProbeRecord[];
  loading?: boolean;
  error?: string;
  resolveAccountLabel: (accountId: string) => string;
  formatDateTime: (value: number | null | undefined) => string;
  formatLatencyMs: (value: number) => string;
  onClose: () => void;
}

export function CodexQualityGuardEvidenceModal({
  open,
  records,
  loading = false,
  error = "",
  resolveAccountLabel,
  formatDateTime,
  formatLatencyMs,
  onClose,
}: CodexQualityGuardEvidenceModalProps) {
  const { t } = useTranslation();
  const titleId = useId();
  const dialogRef = useRef<HTMLDivElement>(null);
  const [selectedRecordId, setSelectedRecordId] = useState<number | null>(null);

  useEffect(() => {
    if (!open) {
      setSelectedRecordId(null);
      return;
    }
    setSelectedRecordId((current) =>
      current != null && records.some((item) => item.id === current)
        ? current
        : records[0]?.id ?? null,
    );
  }, [open, records]);

  useEscCloseTopmost(open, onClose, dialogRef);
  useModalFocusTrap(dialogRef, open);
  useModalScrollLock(open);

  if (!open) return null;

  const activeRecord =
    records.find((item) => item.id === selectedRecordId) ?? records[0] ?? null;
  const triggerKey = activeRecord
    ? triggerReasonKey(activeRecord.triggerReason)
    : null;
  const parsedTuple = activeRecord
    ? formatCandyTuple(activeRecord.parsedAnswer)
    : "";
  const hourlyQuota =
    activeRecord?.hourlyUsedPercent != null
      ? `${Math.round(activeRecord.hourlyUsedPercent)}%`
      : "--";
  const weeklyQuota =
    activeRecord?.weeklyUsedPercent != null
      ? `${Math.round(activeRecord.weeklyUsedPercent)}%`
      : "--";

  return createPortal(
    <div
      className="modal-overlay codex-quality-guard-modal-overlay"
      onClick={onClose}
    >
      <div
        ref={dialogRef}
        className="modal codex-quality-guard-evidence-modal"
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
        onClick={(event) => event.stopPropagation()}
      >
        <div className="modal-header">
          <h2 id={titleId}>{t("codex.qualityGuard.evidenceTitle")}</h2>
          <button
            type="button"
            className="modal-close"
            onClick={onClose}
            aria-label={t("common.close")}
          >
            <X size={18} />
          </button>
        </div>

        <div className="modal-body codex-quality-guard-evidence-body">
          {loading ? (
            <div className="codex-quality-guard-history-empty">
              {t("common.loading")}
            </div>
          ) : error ? (
            <div className="codex-api-service-message error" role="alert">
              <AlertTriangle size={15} />
              <span>{error}</span>
            </div>
          ) : !activeRecord ? (
            <div className="codex-quality-guard-history-empty">
              {t("codex.qualityGuard.historyEmpty")}
            </div>
          ) : (
            <>
              {records.length > 1 && (
                <div className="codex-quality-guard-evidence-tabs">
                  {records.map((item) => {
                    const active = item.id === activeRecord.id;
                    return (
                      <button
                        key={item.id}
                        type="button"
                        className={`codex-quality-guard-evidence-tab${active ? " is-active" : ""}`}
                        onClick={() => setSelectedRecordId(item.id)}
                      >
                        <span>
                          {formatDateTime(
                            normalizeQualityGuardTimestampMs(item.createdAt),
                          )}
                        </span>
                        <span className={verdictPillClass(item.verdict)}>
                          {t(verdictKey(item.verdict))}
                        </span>
                      </button>
                    );
                  })}
                </div>
              )}

              <div className="codex-quality-guard-evidence-grid">
                <div className="codex-quality-guard-evidence-item">
                  <span>{t("codex.qualityGuard.evidenceFields.account")}</span>
                  <strong>{resolveAccountLabel(activeRecord.accountId)}</strong>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>{t("codex.qualityGuard.evidenceFields.verdict")}</span>
                  <div>
                    <span className={verdictPillClass(activeRecord.verdict)}>
                      {t(verdictKey(activeRecord.verdict))}
                    </span>
                  </div>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>
                    {t("codex.qualityGuard.evidenceFields.parsedAnswer")}
                  </span>
                  <strong>{parsedTuple || "--"}</strong>
                  <small>
                    {t("codex.qualityGuard.evidenceFields.expectedAnswer")}
                  </small>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>
                    {t("codex.qualityGuard.evidenceFields.modelEffort")}
                  </span>
                  <strong>
                    {activeRecord.model} · {activeRecord.reasoningEffort}
                  </strong>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>{t("codex.qualityGuard.evidenceFields.trigger")}</span>
                  <strong>
                    {triggerKey ? t(triggerKey) : activeRecord.triggerReason}
                  </strong>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>{t("codex.qualityGuard.evidenceFields.authMode")}</span>
                  <strong>{activeRecord.authMode}</strong>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>{t("codex.qualityGuard.evidenceFields.latency")}</span>
                  <strong>{formatLatencyMs(activeRecord.latencyMs)}</strong>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>
                    {t("codex.qualityGuard.evidenceFields.quotaSnapshot")}
                  </span>
                  <strong>
                    5h {hourlyQuota} · {t("codex.localAccess.quotaPool.weeklyShort")} {weeklyQuota}
                  </strong>
                </div>
                <div className="codex-quality-guard-evidence-item">
                  <span>{t("codex.qualityGuard.evidenceFields.time")}</span>
                  <strong>
                    {formatDateTime(
                      normalizeQualityGuardTimestampMs(activeRecord.createdAt),
                    )}
                  </strong>
                </div>
              </div>

              {(activeRecord.errorCode || activeRecord.errorMessage) && (
                <div className="codex-api-service-message error">
                  <AlertTriangle size={15} />
                  <span>
                    {[activeRecord.errorCode, activeRecord.errorMessage]
                      .filter(Boolean)
                      .join(": ")}
                  </span>
                </div>
              )}

              <div className="codex-quality-guard-evidence-excerpt">
                <span>
                  {t("codex.qualityGuard.evidenceFields.replyExcerpt")}
                </span>
                <pre>{activeRecord.replyExcerpt || "--"}</pre>
              </div>
            </>
          )}
        </div>

        <div className="modal-footer">
          <button type="button" className="btn btn-secondary" onClick={onClose}>
            {t("common.close")}
          </button>
        </div>
      </div>
    </div>,
    document.body,
  );
}

export interface CodexQualityGuardPanelProps {
  qualityState: CodexQualityGuardState | null;
  collection: CodexLocalAccessCollection | null;
  modelIds: string[];
  hasEligibleMembers: boolean;
  busy: boolean;
  loadError?: string;
  forceDisableConfirmNonce?: number;
  resolveAccountLabel: (accountId: string) => string;
  formatDateTime: (value: number | null | undefined) => string;
  formatLatencyMs: (value: number) => string;
  onRetryLoad?: () => void;
  onConsumeForceDisableConfirm?: () => void;
  onUpdateConfig: (
    config: CodexQualityGuardConfig,
    clearQuarantinedOnDisable?: boolean | null,
  ) => Promise<QualityGuardConfigUpdateOutcome | void>;
  onProbePool: (quarantinedOnly: boolean) => Promise<void>;
}

export function CodexQualityGuardPanel({
  qualityState,
  collection,
  modelIds,
  hasEligibleMembers,
  busy,
  loadError = "",
  forceDisableConfirmNonce = 0,
  resolveAccountLabel,
  formatDateTime,
  formatLatencyMs,
  onRetryLoad,
  onConsumeForceDisableConfirm,
  onUpdateConfig,
  onProbePool,
}: CodexQualityGuardPanelProps) {
  const { t } = useTranslation();
  const config = qualityState?.config ?? DEFAULT_QUALITY_GUARD_CONFIG;
  const [disableConfirmOpen, setDisableConfirmOpen] = useState(false);
  const [pendingDisableConfig, setPendingDisableConfig] =
    useState<CodexQualityGuardConfig | null>(null);
  const [historyExpanded, setHistoryExpanded] = useState(false);
  const [selectedEvidence, setSelectedEvidence] =
    useState<CodexQualityGuardProbeRecord | null>(null);
  const [customModelMode, setCustomModelMode] = useState(false);
  const [customModelInput, setCustomModelInput] = useState(config.probeModel);
  const [nowMs, setNowMs] = useState(() => Date.now());
  const confirmDialogRef = useRef<HTMLDivElement>(null);
  const lastConsumedDisableNonceRef = useRef(0);
  const confirmTitleId = useId();
  const confirmBodyId = useId();

  useEffect(() => {
    setCustomModelInput(config.probeModel);
  }, [config.probeModel]);

  useEffect(() => {
    const decision = consumeForceDisableConfirmNonce(
      forceDisableConfirmNonce,
      lastConsumedDisableNonceRef.current,
    );
    lastConsumedDisableNonceRef.current = decision.nextLastConsumedNonce;
    if (decision.shouldOpen) {
      setDisableConfirmOpen(true);
      onConsumeForceDisableConfirm?.();
    }
  }, [forceDisableConfirmNonce, onConsumeForceDisableConfirm]);

  useEffect(() => {
    setNowMs(Date.now());
    const breakerMs = normalizeQualityGuardTimestampMs(
      qualityState?.circuitBreakerUntil,
    );
    if (!breakerMs || breakerMs <= Date.now()) return undefined;
    const timer = window.setInterval(() => setNowMs(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, [qualityState?.circuitBreakerUntil]);

  const closeConfirmModal = () => {
    setDisableConfirmOpen(false);
    setPendingDisableConfig(null);
  };
  useEscCloseTopmost(disableConfirmOpen, closeConfirmModal, confirmDialogRef);
  useModalFocusTrap(confirmDialogRef, disableConfirmOpen);
  useModalScrollLock(disableConfirmOpen);

  const summary = useMemo(
    () => summarizeQualityGuardAccounts(qualityState, collection),
    [qualityState, collection],
  );
  const quarantinedCount = useMemo(
    () => countQuarantinedAccounts(qualityState, collection),
    [qualityState, collection],
  );

  const modelOptions = useMemo<SingleSelectOption[]>(() => {
    const knownModels = buildQualityGuardProbeModelOptions(
      modelIds,
      config.probeModel,
    );
    return [
      ...knownModels.map((modelId) => ({ value: modelId, label: modelId })),
      {
        value: CUSTOM_MODEL_OPTION,
        label: t("codex.qualityGuard.customModelOption"),
      },
    ];
  }, [config.probeModel, modelIds, t]);

  const modeOptions = useMemo<SingleSelectOption[]>(
    () => [
      {
        value: "auto_quarantine",
        label: t("codex.qualityGuard.modes.auto_quarantine"),
      },
      {
        value: "monitor_only",
        label: t("codex.qualityGuard.modes.monitor_only"),
      },
    ],
    [t],
  );

  const effortOptions = useMemo<SingleSelectOption[]>(
    () =>
      QUALITY_GUARD_REASONING_EFFORTS.map((effort) => ({
        value: effort,
        label: t(reasoningEffortKey(effort)),
      })),
    [t],
  );

  const intervalOptions = useMemo<SingleSelectOption[]>(
    () =>
      QUALITY_GUARD_PATROL_INTERVAL_MINUTES.map((minutes) => ({
        value: String(minutes),
        label: t(patrolIntervalKey(minutes)),
      })),
    [t],
  );

  const submitConfigUpdate = async (nextConfig: CodexQualityGuardConfig) => {
    setPendingDisableConfig(
      resolvePendingDisableConfigForSubmit(config.enabled, nextConfig),
    );
    let outcome: QualityGuardConfigUpdateOutcome | void = "failed";
    try {
      outcome = await onUpdateConfig(nextConfig);
    } finally {
      setPendingDisableConfig((current) =>
        resolvePendingDisableConfigAfterSubmit(current, outcome),
      );
    }
  };

  const handleToggleEnabled = (nextEnabled: boolean) => {
    if (busy) return;
    if (shouldPromptDisableConfirmation(nextEnabled, qualityState, collection)) {
      setPendingDisableConfig({ ...config, enabled: false });
      setDisableConfirmOpen(true);
      return;
    }
    submitConfigUpdate({ ...config, enabled: nextEnabled });
  };

  const handleConfirmDisable = async (clearQuarantinedOnDisable: boolean) => {
    const nextConfig = pendingDisableConfig ?? { ...config, enabled: false };
    setDisableConfirmOpen(false);
    setPendingDisableConfig(null);
    await onUpdateConfig(
      { ...nextConfig, enabled: false },
      clearQuarantinedOnDisable,
    );
  };

  const handleSaveCustomModel = () => {
    const trimmed = customModelInput.trim();
    if (!trimmed || busy) return;
    setCustomModelMode(false);
    if (trimmed !== config.probeModel) {
      submitConfigUpdate({ ...config, probeModel: trimmed });
    }
  };

  const breakerMs = normalizeQualityGuardTimestampMs(
    qualityState?.circuitBreakerUntil,
  );
  const breakerCountdown =
    breakerMs && breakerMs > nowMs
      ? formatQualityCountdown(breakerMs, nowMs)
      : "";

  const recentHistory = qualityState?.recentHistory ?? [];
  const runningProbeAccountId = qualityState?.runningProbeAccountId ?? null;
  const queuedCount = qualityState?.queuedProbeAccountIds?.length ?? 0;
  const controlsDisabled = busy || !qualityState;

  return (
    <section className="codex-api-service-panel codex-quality-guard-panel">
      <div className="codex-api-service-panel-head">
        <div className="codex-quality-guard-head-left">
          <h2 className="codex-api-service-title-with-icon">
            <ShieldCheck size={16} />
            {t("codex.qualityGuard.title")}
          </h2>
          <p className="codex-api-service-panel-desc">
            {t("codex.qualityGuard.desc")}
          </p>
        </div>
        <div className="codex-api-service-head-actions">
          <label className="codex-quality-guard-switch">
            <span>{t("codex.qualityGuard.enabledLabel")}</span>
            <input
              type="checkbox"
              role="switch"
              checked={config.enabled}
              disabled={controlsDisabled}
              onChange={(event) => handleToggleEnabled(event.target.checked)}
            />
          </label>
        </div>
      </div>

      {loadError && (
        <div className="codex-api-service-message error" role="alert">
          <AlertTriangle size={15} />
          <span>{t("codex.qualityGuard.loadFailed", { error: loadError })}</span>
          {onRetryLoad && (
            <button
              type="button"
              className="btn btn-secondary btn-sm"
              onClick={onRetryLoad}
              disabled={busy}
            >
              <RefreshCw size={12} />
              {t("common.retry")}
            </button>
          )}
        </div>
      )}

      <div className="codex-quality-guard-controls">
        <div className="codex-quality-guard-field">
          <span>{t("codex.qualityGuard.modeLabel")}</span>
          <SingleSelectDropdown
            value={config.mode}
            options={modeOptions}
            onChange={(nextMode) =>
              submitConfigUpdate({
                ...config,
                mode: nextMode as CodexQualityGuardMode,
              })
            }
            disabled={controlsDisabled}
            ariaLabel={t("codex.qualityGuard.modeLabel")}
          />
        </div>

        <div className="codex-quality-guard-field">
          <span>{t("codex.qualityGuard.probeModelLabel")}</span>
          <SingleSelectDropdown
            value={customModelMode ? CUSTOM_MODEL_OPTION : config.probeModel}
            options={modelOptions}
            onChange={(nextValue) => {
              if (nextValue === CUSTOM_MODEL_OPTION) {
                setCustomModelInput(config.probeModel);
                setCustomModelMode(true);
                return;
              }
              setCustomModelMode(false);
              submitConfigUpdate({ ...config, probeModel: nextValue });
            }}
            disabled={controlsDisabled}
            ariaLabel={t("codex.qualityGuard.probeModelLabel")}
          />
          {customModelMode && (
            <div className="codex-quality-guard-custom-model-row">
              <input
                type="text"
                value={customModelInput}
                onChange={(event) => setCustomModelInput(event.target.value)}
                onKeyDown={(event) => {
                  if (event.key === "Enter") {
                    event.preventDefault();
                    handleSaveCustomModel();
                  } else if (event.key === "Escape") {
                    setCustomModelMode(false);
                    setCustomModelInput(config.probeModel);
                  }
                }}
                placeholder={t("codex.qualityGuard.customModelPlaceholder")}
                disabled={controlsDisabled}
              />
              <button
                type="button"
                className="btn btn-primary btn-sm"
                onClick={handleSaveCustomModel}
                disabled={controlsDisabled || !customModelInput.trim()}
              >
                {t("codex.qualityGuard.applyCustomModel")}
              </button>
            </div>
          )}
        </div>

        <div className="codex-quality-guard-field">
          <span>{t("codex.qualityGuard.reasoningEffortLabel")}</span>
          <SingleSelectDropdown
            value={config.reasoningEffort}
            options={effortOptions}
            onChange={(nextEffort) =>
              submitConfigUpdate({ ...config, reasoningEffort: nextEffort })
            }
            disabled={controlsDisabled}
            ariaLabel={t("codex.qualityGuard.reasoningEffortLabel")}
          />
        </div>

        <div className="codex-quality-guard-field">
          <span>{t("codex.qualityGuard.patrolIntervalLabel")}</span>
          <SingleSelectDropdown
            value={String(config.patrolIntervalMinutes)}
            options={intervalOptions}
            onChange={(nextMinutes) => {
              const parsed = Number(nextMinutes);
              if (!Number.isFinite(parsed) || parsed <= 0) return;
              submitConfigUpdate({
                ...config,
                patrolIntervalMinutes: parsed,
              });
            }}
            disabled={controlsDisabled}
            ariaLabel={t("codex.qualityGuard.patrolIntervalLabel")}
          />
        </div>
      </div>

      {breakerCountdown && (
        <div className="codex-api-service-message warning" role="status">
          <ShieldAlert size={15} />
          <span>
            {t("codex.qualityGuard.circuitBreakerBanner", {
              countdown: breakerCountdown,
            })}
          </span>
        </div>
      )}

      <div className="codex-quality-guard-status-bar">
        <div className="codex-quality-guard-pills">
          <span className="codex-api-service-pill success">
            <span aria-hidden="true">🟢</span> {t("codex.qualityGuard.status.healthy")}{" "}
            {summary.healthy}
          </span>
          <span className="codex-api-service-pill codex-quality-guard-pill-warning">
            <span aria-hidden="true">🟡</span> {t("codex.qualityGuard.status.suspected")}{" "}
            {summary.suspected}
          </span>
          <span className="codex-api-service-pill codex-quality-guard-pill-info">
            <span aria-hidden="true">🔵</span> {t("codex.qualityGuard.status.observing")}{" "}
            {summary.observing}
          </span>
          <span className="codex-api-service-pill error">
            <span aria-hidden="true">🔴</span> {t("codex.qualityGuard.status.quarantined")}{" "}
            {quarantinedCount}
          </span>
          <span className="codex-api-service-pill muted">
            {t("codex.qualityGuard.dailyBudget", {
              used: qualityState?.dailyProbesUsed ?? 0,
              budget: config.dailyProbeBudget,
            })}
          </span>
          {runningProbeAccountId && (
            <span className="codex-quality-guard-running" role="status">
              <RefreshCw size={12} className="loading-spinner" />
              <span>
                {t("codex.qualityGuard.probingAccount", {
                  account: resolveAccountLabel(runningProbeAccountId),
                })}
                {queuedCount > 0
                  ? ` · ${t("codex.qualityGuard.queuedCount", {
                      count: queuedCount,
                    })}`
                  : ""}
              </span>
            </span>
          )}
        </div>

        <div className="codex-api-service-head-actions">
          <button
            type="button"
            className="btn btn-secondary btn-sm"
            onClick={() => void onProbePool(false)}
            disabled={
              controlsDisabled ||
              !hasEligibleMembers ||
              Boolean(runningProbeAccountId)
            }
          >
            <Play size={13} />
            {t("codex.qualityGuard.probeAllAction")}
          </button>
          <button
            type="button"
            className="btn btn-secondary btn-sm"
            onClick={() => void onProbePool(true)}
            disabled={
              controlsDisabled ||
              quarantinedCount === 0 ||
              Boolean(runningProbeAccountId)
            }
          >
            <RefreshCw size={13} />
            {t("codex.qualityGuard.probeQuarantinedAction")}
          </button>
        </div>
      </div>

      <div className="codex-quality-guard-history-section">
        <button
          type="button"
          className="codex-quality-guard-history-toggle"
          aria-expanded={historyExpanded}
          onClick={() => setHistoryExpanded((current) => !current)}
        >
          <span>
            {t("codex.qualityGuard.recentHistoryTitle", {
              count: recentHistory.length,
            })}
          </span>
          {historyExpanded ? <ChevronUp size={15} /> : <ChevronDown size={15} />}
        </button>

        {historyExpanded && (
          <div className="codex-quality-guard-history-list">
            {recentHistory.length === 0 ? (
              <div className="codex-quality-guard-history-empty">
                {t("codex.qualityGuard.recentHistoryEmpty")}
              </div>
            ) : (
              recentHistory.map((record) => {
                const tuple = formatCandyTuple(record.parsedAnswer);
                const triggerKey = triggerReasonKey(record.triggerReason);
                return (
                  <button
                    key={record.id}
                    type="button"
                    className="codex-quality-guard-history-row"
                    onClick={() => setSelectedEvidence(record)}
                  >
                    <span className="codex-quality-guard-history-account">
                      {resolveAccountLabel(record.accountId)}
                    </span>
                    <span className="codex-quality-guard-history-meta">
                      {triggerKey ? t(triggerKey) : record.triggerReason}
                    </span>
                    <span className="codex-quality-guard-history-meta">
                      {record.model} · {record.reasoningEffort}
                    </span>
                    <span className="codex-quality-guard-history-meta">
                      {tuple || "--"}
                    </span>
                    <span className={verdictPillClass(record.verdict)}>
                      {t(verdictKey(record.verdict))}
                    </span>
                    <span className="codex-quality-guard-history-meta">
                      {formatLatencyMs(record.latencyMs)} ·{" "}
                      {formatDateTime(
                        normalizeQualityGuardTimestampMs(record.createdAt),
                      )}
                    </span>
                  </button>
                );
              })
            )}
          </div>
        )}
      </div>

      {disableConfirmOpen &&
        createPortal(
          <div
            className="modal-overlay codex-quality-guard-modal-overlay"
            onClick={closeConfirmModal}
          >
            <div
              ref={confirmDialogRef}
              className="modal codex-quality-guard-confirm-modal"
              role="alertdialog"
              aria-modal="true"
              aria-labelledby={confirmTitleId}
              aria-describedby={confirmBodyId}
              tabIndex={-1}
              onClick={(event) => event.stopPropagation()}
            >
              <div className="modal-header">
                <h2 id={confirmTitleId}>
                  {t("codex.qualityGuard.disableModal.title")}
                </h2>
                <button
                  type="button"
                  className="modal-close"
                  onClick={closeConfirmModal}
                  aria-label={t("common.close")}
                >
                  <X size={18} />
                </button>
              </div>
              <div className="modal-body" id={confirmBodyId}>
                <p>
                  {t("codex.qualityGuard.disableModal.message", {
                    count: quarantinedCount,
                  })}
                </p>
              </div>
              <div className="modal-footer codex-quality-guard-confirm-footer">
                <button
                  type="button"
                  className="btn btn-secondary"
                  onClick={closeConfirmModal}
                >
                  {t("common.cancel")}
                </button>
                <button
                  type="button"
                  className="btn btn-secondary"
                  onClick={() => void handleConfirmDisable(false)}
                >
                  {t("codex.qualityGuard.disableModal.keepAndDisable")}
                </button>
                <button
                  type="button"
                  className="btn btn-primary"
                  onClick={() => void handleConfirmDisable(true)}
                >
                  {t("codex.qualityGuard.disableModal.releaseAndDisable")}
                </button>
              </div>
            </div>
          </div>,
          document.body,
        )}

      <CodexQualityGuardEvidenceModal
        open={selectedEvidence !== null}
        records={selectedEvidence ? [selectedEvidence] : []}
        resolveAccountLabel={resolveAccountLabel}
        formatDateTime={formatDateTime}
        formatLatencyMs={formatLatencyMs}
        onClose={() => setSelectedEvidence(null)}
      />
    </section>
  );
}
