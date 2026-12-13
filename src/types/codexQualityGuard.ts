export type CodexQualityGuardMode = 'monitor_only' | 'auto_quarantine';

export type CodexQualityGuardAccountStatus =
  | 'untested'
  | 'healthy'
  | 'suspected'
  | 'quarantined'
  | 'observing';

export type CodexCandyGradeVerdict =
  | 'passed'
  | 'failed'
  | 'format_warn'
  | 'inconclusive'
  | 'transport_error';

export interface CodexCandyParsedAnswer {
  minTotal: number;
  stars: number;
  rounds: number;
}

export interface CodexQualityGuardConfig {
  enabled: boolean;                 // default: false
  mode: CodexQualityGuardMode;      // default: 'auto_quarantine'
  probeModel: string;               // default: 'gpt-5.4'
  reasoningEffort: string;          // default: 'high' ('low' | 'medium' | 'high' | 'xhigh')
  patrolIntervalMinutes: number;    // default: 360
  activeWindowMinutes: number;      // default: 360
  suspectedRetestMinutes: number;   // default: 5
  observationMinutes: number;       // default: 120
  dailyProbeBudget: number;         // default: 48
  quotaFloorMarginPercent: number;  // default: 5
}

export interface CodexQualityGuardAccountRecord {
  accountId: string;
  sourceAccountId: string;
  authMode: string; // 'codex' | 'official'
  bindingFingerprint: string;
  status: CodexQualityGuardAccountStatus;
  quarantineGeneration: number;
  consecutiveFailures: number;
  backoffStep: number;
  quarantinedAt: number | null;
  nextProbeAt: number | null;
  observationUntil: number | null;
  lastProbeAt: number | null;
  lastVerdict: CodexCandyGradeVerdict | null;
  lastParsedAnswer: CodexCandyParsedAnswer | null;
  lastErrorCode: string | null;
  lastErrorMessage: string | null;
  lastLatencyMs: number | null;
  pendingGatewaySync: string | null;
  lastGuardWarning: string | null;
  updatedAt: number;
}

export interface CodexQualityGuardProbeRecord {
  id: number;
  accountId: string;
  authMode: string;
  triggerReason: string; // 'patrol' | 'confirm_suspected' | 'quarantine_retest' | 'observation' | 'manual'
  model: string;
  reasoningEffort: string;
  verdict: CodexCandyGradeVerdict;
  parsedAnswer: CodexCandyParsedAnswer | null;
  replyExcerpt: string;
  errorCode: string | null;
  errorMessage: string | null;
  latencyMs: number;
  hourlyUsedPercent: number | null;
  weeklyUsedPercent: number | null;
  createdAt: number;
}

export interface CodexQualityGuardState {
  config: CodexQualityGuardConfig;
  runningProbeAccountId: string | null;
  queuedProbeAccountIds: string[];
  dailyProbesUsed: number;
  circuitBreakerUntil: number | null;
  accounts: Record<string, CodexQualityGuardAccountRecord>;
  recentHistory: CodexQualityGuardProbeRecord[];
}
