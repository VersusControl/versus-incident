// Centralized API client for the agent admin endpoints.
//
// OSS sign-in exchanges X-Gateway-Secret once for an HttpOnly same-origin
// session cookie. The secret is never retained after the exchange.

import type { LearnExclusions } from "@/lib/learnExclude";
import { serverError, statusSentence } from "@/lib/plainText";
import { ANALYSIS_SSE_LIMITS, readEventStream, type ServerSentEvent } from "@/lib/sse";
import {
  changesQueryString,
  compareQueryString,
  groupQueryString,
  type ChangesGroupPage,
  type ChangesQuery,
  type ChangesPreferences,
  type ChangesView,
  type CompareQuery,
  type CompareView,
} from "@/lib/awsChanges";
import {
  scopeQueryString,
  topologyQueryString,
  type AccountLabelEntry,
  type AccountLabelsView,
  type CollectionCostView,
  type CoverageNote,
  type CoverageRow,
  type CoverageView,
  type GroupCorrection,
  type GroupCorrectionRequest,
  type GroupCorrectionsView,
  type IssueSeverity,
  type IssueTier,
  type OverviewView,
  type SearchResult,
  type TopologyQuery,
  type TopologyView,
} from "@/lib/awsEstate";
import { RESOURCES_PATH, type ResourceListView } from "@/lib/awsResources";

// LearnExclusionsWire is the raw enterprise learn-exclusion policy shape ON THE
// WIRE. It differs from the UI's LearnExclusions in ONE field name: the
// per-log-pattern grain is `log_patterns` on the wire (the UI models it as
// `patterns`). The api client maps across this seam so a caller never has to
// know the wire name — and never silently reads the wrong field, which is what
// left an ignored log pattern stranded in the Active tab.
interface LearnExclusionsWire {
  services?: string[];
  metrics?: string[];
  log_patterns?: string[];
}

// fromLearnExclusionsWire is the ONE place the `log_patterns` ⇄ `patterns` seam
// is crossed, so every read/write of the policy returns the same UI shape.
function fromLearnExclusionsWire(r: LearnExclusionsWire): LearnExclusions {
  return {
    services: r.services ?? [],
    metrics: r.metrics ?? [],
    patterns: r.log_patterns ?? [],
  };
}

const SECRET_KEY = "versus.gatewaySecret";
const API_BASE = import.meta.env.VITE_API_BASE_URL || ""; // empty → uses Vite proxy

function removeLegacySecret() {
  try {
    sessionStorage.removeItem(SECRET_KEY);
  } catch {
    // Storage may be unavailable in a restricted browser context.
  }
  try {
    localStorage.removeItem(SECRET_KEY);
  } catch {
    // Storage may be unavailable in a restricted browser context.
  }
}

export interface KubernetesPodLogLine {
  text: string;
  container: string;
  timestamp?: string;
  sequence?: number;
  ordinal?: number;
  cursor?: string;
}

export type KubernetesPodLogEvent = KubernetesPodLogLine & {
  event: "line" | "heartbeat" | "limit" | "error" | "end";
  reason?: string;
  code?: string;
  message?: string;
  action?: string;
  retryable?: boolean;
  replay_uncertain?: boolean;
  // The server's own word that the cursor on a terminal limit is behind the
  // newest retained line and cannot serve as the next resume point.
  cursor_lagging?: boolean;
};

export interface KubernetesPodLogOptions {
  container?: string;
  previous?: boolean;
  since_seconds?: number;
  tail_lines?: number;
  timestamps?: boolean;
  cursor?: string;
  since_time?: string;
}

// The workload stream resumes from a wall-clock time instead of a cursor: one
// cursor covering every source Pod grows with the Deployment and overflows the
// request line, while a timestamp stays small no matter how wide the workload is.
export type KubernetesWorkloadLogOptions = Omit<KubernetesPodLogOptions, "cursor"> & { pod_uid?: string[] };

export interface KubernetesWorkloadLogSource {
  source_id: string;
  pod_uid: string;
  pod: string;
  namespace: string;
  container: string;
  incarnation: string;
  admitted: boolean;
  reason?: string;
}
export interface KubernetesWorkloadLogPod {
  uid: string;
  name: string;
  containers: string[];
  init_containers: string[];
  admitted: boolean;
  all_pods_admitted?: boolean;
  all_pods_reason?: "source_limit" | "container_unavailable";
  main_container?: string;
  truncated?: boolean;
  reason?: string;
}
export type KubernetesWorkloadLogEvent = Omit<KubernetesPodLogEvent, "event"> & {
  event: KubernetesPodLogEvent["event"] | "sources" | "source_status";
  workload_uid?: string;
  pod_uid?: string;
  pod?: string;
  namespace?: string;
  incarnation?: string;
  source_id?: string;
  sources?: KubernetesWorkloadLogSource[];
  pods?: KubernetesWorkloadLogPod[];
  truncated?: boolean;
};
export interface KubernetesUsageHistory {
  observed_at: string;
  source: "capture";
  availability: "available" | "unavailable";
  live_since?: string;
  samples: Array<{ timestamp: string; cpu_milli: number; memory_bytes: number }>;
  retention_seconds: number;
}

export class ApiError extends Error {
  status: number;
  body?: unknown;
  retryAfterMs?: number;
  constructor(status: number, message: string, body?: unknown) {
    super(message);
    this.status = status;
    this.body = body;
  }
}

/** What a live answer in an unexpected shape means to the reader; its details are for the network log. */
const unreadableStream = "The live answer could not be read. Try again.";
const unreadableLogs = "The log data could not be read. Reload logs to try again.";

async function logStreamError(response: Response, label: string): Promise<ApiError> {
  const text = await response.text().catch(() => "");
  let body: unknown = null;
  try { body = text ? JSON.parse(text) : null; } catch { /* Non-JSON proxy errors use the HTTP fallback. */ }
  const payload = body && typeof body === "object" && "error" in body ? body.error : undefined;
  const message = typeof payload === "string" ? payload
    : payload && typeof payload === "object" && "message" in payload && typeof payload.message === "string" ? payload.message
    : "";
  if (response.status === 401) notifyAuthExpired();
  const failure = new ApiError(response.status, serverError(message, `${label} logs could not be opened. ${statusSentence(response.status)}`), body);
  const retryAfter = response.headers.get("Retry-After");
  // Accept only short delta-second hints; admission retries also have a session budget.
  if (retryAfter && /^\d+$/.test(retryAfter)) failure.retryAfterMs = Math.min(Number(retryAfter) * 1000, 2000);
  return failure;
}

// Older builds kept the gateway secret in browser storage. Purge it as soon as
// the client loads so a stale copy never outlives the upgrade.
removeLegacySecret();

// clearSecret removes any gateway secret an older build left in browser
// storage. The client itself never holds one: after sign-in every request
// authenticates with the HttpOnly session cookie.
export function clearSecret() {
  removeLegacySecret();
}

export async function signIn(value: string): Promise<void> {
  clearSecret();
  const res = await fetch(`${API_BASE}/api/auth/gateway-session`, {
    method: "POST",
    headers: { "X-Gateway-Secret": value.trim() },
    credentials: "same-origin",
  });
  if (!res.ok) {
    throw new ApiError(res.status, res.status === 401 ? "unauthorized" : statusSentence(res.status));
  }
}

// gatewaySessionLogout clears the OSS HttpOnly session cookie. It is always
// best-effort so local sign-out still completes if the server is unavailable.
export async function gatewaySessionLogout(): Promise<void> {
  try {
    await fetch(`${API_BASE}/api/auth/gateway-session`, {
      method: "DELETE",
      credentials: "same-origin",
    });
  } catch {
    // ignore — logout is best-effort
  }
}

// AUTH_EXPIRED_EVENT fires when an authenticated request returns 401. The
// listener distinguishes an expired OSS gateway session from an expired
// enterprise session.
export const AUTH_EXPIRED_EVENT = "versus:auth-expired";

function notifyAuthExpired() {
  window.dispatchEvent(new Event(AUTH_EXPIRED_EVENT));
}

// errorText is the message shown for a failed request: the server's own words,
// except for a missing permission, where the user needs to know what to do.
function errorText(body: unknown, fallback: string): string {
  if (!body || typeof body !== "object") return fallback;
  if ("code" in body && body.code === "permission_required") {
    return "Your role doesn't allow this. Ask an admin for access.";
  }
  const sent = "error" in body ? body.error : undefined;
  // Some endpoints nest the message: {"error": {"code", "message"}}.
  const message = sent && typeof sent === "object" ? "message" in sent ? sent.message : undefined : sent;
  return serverError(message, "code" in body && typeof body.code === "string" ? serverError(body.code, fallback) : fallback);
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  // The browser authenticates with an HttpOnly session cookie only (the OSS
  // gateway session or versus_enterprise_session), carried via
  // credentials: same-origin. It never sends a header credential.
  if (init.body && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }

  // credentials: "same-origin" so an established session cookie
  // (versus_enterprise_session) rides along and authenticates the data plane
  // on the enterprise path (built-in default admin or SSO).
  //
  // cache: "no-store" — the admin surfaces show live agent state (patterns,
  // shadow/detect events, incidents). Without it the browser HTTP cache can
  // hand back a stale GET body on reload, so an operator hits F5 and sees old
  // numbers. no-store forces every request to the network for fresh data.
  const res = await fetch(`${API_BASE}${path}`, {
    ...init,
    headers,
    credentials: "same-origin",
    cache: "no-store",
  });

  if (res.status === 204) return undefined as T;

  let body: unknown = null;
  const text = await res.text();
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!res.ok) {
    if (res.status === 401) notifyAuthExpired();
    const msg = errorText(body, statusSentence(res.status));
    const failure = new ApiError(res.status, msg, body);
    const retryAfter = retryAfterMilliseconds(res.headers?.get("Retry-After") ?? null);
    if (retryAfter !== undefined) failure.retryAfterMs = retryAfter;
    throw failure;
  }
  return body as T;
}

/**
 * A Retry-After header in milliseconds from now: either delta seconds or an
 * HTTP date. Anything else, or a time already past, is no hint.
 */
export function retryAfterMilliseconds(value: string | null, now = Date.now()): number | undefined {
  if (!value) return undefined;
  const text = value.trim();
  if (/^\d+$/.test(text)) return Number(text) * 1000;
  const at = Date.parse(text);
  return Number.isFinite(at) && at > now ? at - now : undefined;
}

// ---------- Types matching pkg/agent shapes ----------

// Readiness mirrors the OSS core.Readiness shape — how close a signal is to its
// settled/known state. It is present on every pattern and baseline row (logs
// always; metrics/traces only where the enterprise brain runs). Presentation
// (remaining, ETA, progress bar) is DERIVED by the UI from these facts — see
// lib/readiness.ts. Log patterns always ship a positive `needed` (a non-positive
// auto_promote_after is normalized to the default upstream); `needed === 0` is a
// defensive sentinel only. rate_per_min === 0 ⇒ no honest ETA (no rate yet /
// stalled / already ready).
export interface Readiness {
  ready: boolean;
  seen: number;
  needed: number; // always positive for logs; 0 is a defensive sentinel
  rate_per_min: number; // 0 ⇒ unknown/stalled ⇒ no ETA
}

// SeasonalBucket is one hour-of-day (0–23) EWMA bucket backing the time-of-day
// spike baseline: the learned mean rate for that hour, its variance (spread),
// and how many samples have folded into it. An unwarmed hour reads count === 0
// and its mean is not yet meaningful — the UI renders those as "—".
export interface SeasonalBucket {
  mean: number;
  variance: number;
  count: number;
}

export interface Pattern {
  id: string;
  template: string;
  first_seen: string;
  last_seen: string;
  count: number;
  // baseline_frequency is the default (EWMA) baseline — the smoothed normal
  // per-second rate the spike detector scores against by default.
  baseline_frequency: number;
  // baseline_variance is the EWMA baseline's variance; its square root is the
  // standard deviation the "several σ above normal" spike test uses.
  baseline_variance?: number;
  // baseline_avg is the cumulative-mean baseline — the "average" spike mode's
  // center, which never decays (distinct from the decaying EWMA above).
  baseline_avg?: number;
  // seasonal is the 24 hour-of-day EWMA buckets backing the time-of-day spike
  // mode (index === hour). Empty/unwarmed hours carry count 0.
  seasonal?: SeasonalBucket[];
  // spike_baseline_mode is set only when this pattern has its own choice of
  // rate to compare a surge with; it wins over the spike settings.
  spike_baseline_mode?: string;
  verdict: string; // "" | "known" | operator-set
  rule_name: string;
  source: string;
  service?: string;
  tags?: string[];
  readiness?: Readiness; // learning progress; the list read carries it, the detail read does not
  // samples is the bounded ring of the most recent POST-REDACTION example log
  // lines this pattern was learned from (oldest→newest, latest last). Present
  // only on the pattern detail read (getPattern) — the list rows strip it.
  samples?: string[];
}

export interface Status {
  patterns: number;
  dirty: boolean;
  shadow_events?: number;
  shadow_dirty?: boolean;
  detect_events?: number;
  detect_dirty?: boolean;
  runbooks_available?: boolean;
}

// BaselineRow mirrors the enterprise pkg/intel BaselineRow — one learned
// metric or trace signal as the Metrics / Traces views render it. The endpoint
// is Enterprise-gated (403 without an `intelligence` license; absent entirely
// on an OSS binary) — the page renders the locked upsell state in that case.
// The server carries the display `unit` plus already-converted `display_mean`
// /`display_std`, so the UI formats numbers but never converts a wire unit.
export interface BaselineRow {
  type: "metric" | "trace";
  source: string; // "prometheus" | "traces" | "cloudwatch_metrics" | future source types
  service: string;
  signal: string;
  operation?: string; // trace rows only
  kind: string; // traffic | errors | latency | saturation | other
  expected_mean: number; // raw learned value, in the wire unit
  expected_std: number;
  unit: string; // display unit — a real backend unit like "req/s" | "ms" | "%" | "Bytes/Second" | "Percent" | "" (raw gauge)
  display_mean: number; // expected_mean converted into `unit`
  display_std: number; // expected_std converted into `unit`
  confident: boolean; // still-learning (false) vs ready-to-detect (true)
  observations: number; // samples folded so far
  threshold: number; // samples needed before the signal is ready
  last_updated: string;
  readiness: Readiness; // same shape as logs; ready === confident
  // latest_sample is the most recent POST-REDACTION compact example this
  // signal was learned from — the metric/trace parity of the log pattern's
  // "Example log line". The peek renders it as "Example metric" / "Example
  // trace". Enterprise-gated with the rest of the row: absent (omitempty) on a
  // community/OSS build or until the signal has folded at least one sample, so
  // the peek degrades to "No example captured yet".
  latest_sample?: string;
}

export interface BaselinesResponse {
  org: string;
  count: number;
  baselines: BaselineRow[];
}

// --- SLI/SLO auto-define ----------------------------------------------------
// The "SLO Advisor" recommends SLIs/SLOs per service. The read endpoint is
// Enterprise-gated (403 without an `intelligence` license; absent on an OSS
// binary) and carries an AI-gate status so the page can show a clear OFF
// reason when AI is disabled. Advisory only — adopting an objective is a human
// action; the page never mutates cluster state.

// SLOErrorBudget is the failure allowance implied by the objective over the
// window: `ratio` of bad events and `minutes` of downtime, plus how much of it
// is already spent.
export interface SLOErrorBudget {
  ratio: number;
  minutes: number;
  consumed_ratio?: number;
}

// SLOBurnAlert is one multiwindow burn-rate alert the platform would raise for
// the objective. Windows are Go duration strings ("1h0m0s", "5m0s") — render
// them through formatGoDuration, never raw.
export interface SLOBurnAlert {
  name: string;
  long_window: string;
  short_window: string;
  burn_rate: number;
  bad_ratio_threshold: number; // ratio in (0,1)
  budget_pct_per_window: number; // percent of the window's budget
  // enforced states whether the platform itself raises this alert. Absent on a
  // server that doesn't mark them; the UI then falls back to adoption state.
  enforced?: boolean;
}

// SLOEvidence is the deterministic backing for an SLI: how much signal the
// platform actually observed, and the derived 0–1 score used as the
// confidence (preferred over the model's own `confidence`).
export interface SLOEvidence {
  observations: number;
  confident: boolean;
  incident_count: number;
  window_days: number;
  score: number; // 0..1
}

// SLORecommendationSLI is one recommended indicator. Everything past
// `confidence` is OPTIONAL platform enrichment — an older server omits it and
// the page degrades to the name/target/rationale it has always shown.
export interface SLORecommendationSLI {
  name: string;
  type: string; // availability | latency | error_rate | throughput | saturation
  signal: string;
  objective: number; // ratio in (0,1); an older server sent latency ms here
  window_days: number;
  rationale: string;
  confidence: number; // 0..1
  query?: string; // the measurable expression (PromQL) when discovered
  // threshold_ms is the latency ceiling a latency objective's compliance ratio
  // is measured against — a histogram bucket boundary the platform can
  // actually query. Absent for every other indicator family.
  threshold_ms?: number;
  // objective_ratio is the compliance ratio a LATENCY objective is enforced as:
  // the fraction of requests that must complete under threshold_ms. The error
  // budget and burn rungs are derived from it, never from the milliseconds.
  objective_ratio?: number;
  good_events?: string; // plain-language numerator
  valid_events?: string; // plain-language denominator
  observed?: number; // current attainment as a ratio — for latency, compliance
  // observed_p99_ms is the measured p99 in milliseconds, supporting evidence
  // for a latency indicator whose attainment is a ratio.
  observed_p99_ms?: number;
  headroom_pp?: number; // observed vs objective, in percentage points
  breaching?: boolean;
  error_budget?: SLOErrorBudget;
  burn_alerts?: SLOBurnAlert[];
  evidence?: SLOEvidence;
  adoptable?: boolean;
  // not_adoptable_reason is the server's plain-language explanation, present
  // when adoptable === false.
  not_adoptable_reason?: string;
  adopted?: boolean;
}

// SLOAdoptedSLO is the objective an operator adopted for the service — what the
// burn evaluator enforces right now. Omitted when nothing is adopted.
export interface SLOAdoptedSLO {
  sli?: string;
  sli_type: string;
  objective: number;
  window_days: number;
  threshold_ms?: number; // the enforced latency ceiling; absent for availability
  // threshold_resync records the last time the platform MOVED this adopted
  // latency threshold on its own (the objective is re-pinned to the histogram
  // bucket its query actually measures). to_ms equals threshold_ms. Omitted
  // when the objective was never re-synced; cleared on adopt and revert.
  threshold_resync?: {
    from_ms: number;
    to_ms: number;
    at: string;
  };
  adopted_at?: string;
  by?: string;
}

export interface SLORecommendation {
  service: string;
  generated_at: string;
  version: number;
  run_id?: string;
  model?: string;
  prompt_hash?: string;
  summary: string;
  slis: SLORecommendationSLI[];
  priority?: number; // 0..1 rank; HIGHER = adopt first
  // adopted is the AVAILABILITY objective currently enforced; latency_adopted
  // is the LATENCY one. They are independent slots — adopting one never clears
  // the other, so a service can carry both.
  adopted?: SLOAdoptedSLO;
  latency_adopted?: SLOAdoptedSLO;
}

// SLOAdoptAdjustment is one number the adopt boundary moved from what the
// recommendation proposed, with the server's plain-language reason.
export interface SLOAdoptAdjustment {
  from?: number;
  to?: number;
  reason?: string;
}

// SLOAdoptResponse is the ack for adopting one objective. Every field is
// optional so a thin `{}`/`{"ok":true}` server ack still resolves.
export interface SLOAdoptResponse {
  ok?: boolean;
  service?: string;
  sli?: string;
  adopted_at?: string;
  // adjusted is present only when adopting changed something the model
  // proposed — notably the latency threshold, which is snapped to the
  // histogram bucket boundary the compliance ratio can be measured against.
  adjusted?: {
    objective?: SLOAdoptAdjustment;
    threshold_ms?: SLOAdoptAdjustment;
    window_days?: SLOAdoptAdjustment;
  };
}

export interface SLOGateStatus {
  enabled: boolean; // the AI hard gate is OPEN
  off_reason?: string; // the clear reason when the gate is CLOSED
}

export interface SLORecommendationsResponse {
  org: string;
  count: number;
  recommendations: SLORecommendation[];
  status: SLOGateStatus;
}

export interface SLOAutodefineConfig {
  cadence: string; // a Go duration string, e.g. "24h0m0s"
  enabled: boolean; // the per-org feature toggle (DISTINCT from status.enabled)
  updated_at?: string;
  updated_by?: string;
  min_cadence: string;
  status: SLOGateStatus; // the AI hard gate; status.enabled gates the toggle
}

export interface ShadowEvent {
  pattern_id: string;
  template: string;
  source: string;
  service?: string; // attributed service (may be blank/_unknown)
  rule_name?: string;
  verdict: string; // "unknown" | "spike"
  sample_message: string;
  count: number;
  occurrences: number;
  first_seen: string;
  last_seen: string;
}

// ShadowStats mirrors the flat map the shadow log returns: per-verdict counts
// are top-level `verdict_<name>` keys, not a nested object.
export interface ShadowStats {
  events: number;
  total_signals: number;
  total_occurrences: number;
  verdict_spike: number;
  verdict_unknown: number;
}

export interface ServiceInfo {
  first_seen: string;
  // manual distinguishes an operator-created service (true — selectable as an
  // override target, renameable/deletable through the admin API) from an
  // auto-discovered one (false). The server always sends it, so the Services
  // table renders an explicit "Manual"/"Auto" origin for every row.
  manual: boolean;
  // in_grace + grace_seconds_remaining are the new-service grace status the
  // server computes with the SAME helper the service-detail endpoint uses, so
  // the Services LIST and the service DETAIL page report the same status. A
  // service inside its grace window is learned-but-not-alerted; the list shows
  // "in grace" and the remaining time, else "tracked" and "—".
  in_grace: boolean;
  grace_seconds_remaining: number;
}

// --- Manual-attribution service overrides ------------------------------------
// One durable operator correction that re-labels a mis-attributed signal's
// service. Logs override is an OSS capability; metric/trace rules ride the SAME
// endpoint but only take effect where the enterprise metric/trace brains run.

export type ServiceOverrideSource = "log" | "metric" | "trace";

export interface ServiceOverride {
  id: string;
  source_type: ServiceOverrideSource;
  // match is the source-appropriate key: a log pattern id / message substring,
  // or a metric/trace signal name (exact or `*`/`?` glob).
  match: string;
  service: string;
  created_at: string;
}


// --- Service detail ----------------------------------------------------------
// The OSS half of the service-detail surface: service meta + grace, the
// log-pattern catalog scoped to the service, and a bounded incident summary.
// It carries NO metrics/traces fields — those ride the Enterprise /intel
// endpoint (ServiceIntel) and the page renders them separately.

export interface ServicePattern {
  id: string;
  template: string;
  count: number;
  verdict: string; // "" | "known" | operator-set
  source: string;
  last_seen: string;
  tags?: string[];
  // samples is the bounded ring of the most recent POST-REDACTION example log
  // lines this pattern was learned from (oldest→newest, latest last). Now
  // carried on the service-detail read so the peek can show them without a
  // second per-pattern fetch.
  samples?: string[];
  // Baselines mirror the Pattern shape: the default (EWMA) per-second rate and
  // its variance, the cumulative-mean "average" baseline, and the 24
  // hour-of-day seasonal buckets — so the peek explains all three spike modes.
  baseline_frequency?: number;
  baseline_variance?: number;
  baseline_avg?: number;
  seasonal?: SeasonalBucket[];
}

export interface ServiceIncidentRecent {
  id: string;
  title?: string;
  severity: string;
  created_at: string;
}

export interface ServiceIncidentSummary {
  count_window: CountWindow;
  count: number;
  severities: Record<string, number>;
  recent: ServiceIncidentRecent[];
}

export interface ServiceDetail {
  service: string;
  first_seen: string;
  in_grace: boolean;
  grace_seconds_remaining: number;
  patterns: ServicePattern[];
  incidents: ServiceIncidentSummary;
  counts: { patterns: number; incidents: number };
}

// ServiceIntel is the Enterprise metrics/traces half of the service-detail
// surface. The endpoint is Enterprise-gated (403 unlicensed) and
// absent on an OSS binary (404) — the page renders the locked upsell in that
// case, driven purely by HTTP status. No enterprise dependency lives in the OSS
// UI; the shape reuses the OSS-local BaselineRow type.
export interface ServiceIntel {
  org?: string;
  service: string;
  metrics?: BaselineRow[];
  traces?: BaselineRow[];
}

// AIFinding is the structured response parsed out of the model's JSON.
export interface AIFinding {
  Title?: string;
  Summary?: string;
  Severity?: string; // critical | high | medium | low
  Category?: string;
  Confidence?: number; // 0..1
  Suggestions?: string[];
  SampleIDs?: string[];
}

// DetectEvent mirrors pkg/agent.DetectEvent — the audit record for one
// detect-mode handling of a pattern.
export interface DetectEvent {
  id: string;
  timestamp: string;
  source: string;
  pattern_id: string;
  template: string;
  service?: string;
  verdict: string; // unknown | spike | known
  frequency: number;
  baseline: number;
  baseline_std?: number; // learned σ the spike z-score was measured against
  score?: number; // spike z-score (σ above the learned baseline)
  explanation?: string; // the detector's own sentence, e.g. "Seen 6 times a second, usually 0.4 times a second (15 times as often), in 3 checks in a row."
  samples?: string[];
  model?: string;
  user_prompt?: string;
  raw_response?: string;
  duration_ms?: number;
  finding?: AIFinding | null;
  episode_id?: string;
  incident_id?: string;
  occurrence_delta?: number;
  occurrence_count?: number;
  episode_action?: "opened" | "coalesced" | "escalated" | "reopened" | "episode_error" | string;
  notification_outcome?: "sent" | "partial" | "failed" | "none" | "suppressed" | "grouped" | "diverted" | "not_applicable" | string;
  episode_error?: string;
  outcome: string; // see detectOutcomes in decisionLabels.ts
  error?: string;
}

// DetectStats is a flat map: keys include `events`, `outcome_<name>`,
// `verdict_<name>`, `severity_<name>`.
export type DetectStats = Record<string, number>;

// Incident shapes — list responses are summaries (no Content blob); the
// detail endpoint returns the full payload.
export interface IncidentSummary {
  id: string;
  team_id?: string;
  title?: string;
  source?: string;
  // origin is the coarse classifier for how the incident entered the
  // system: "ai_detect" (AI detect agent) or "webhook" (inbound alert).
  // The Incidents page separates the two feeds on it. Always present on
  // fresh responses; legacy rows are classified server-side from source.
  origin?: string;
  service?: string;
  resolved: boolean;
  // channels_enabled lists every channel the fan-out tried; channels_notified
  // lists the ones that succeeded, so failed = enabled minus notified. Older
  // servers omit channels_enabled.
  channels_enabled?: string[];
  channels_notified?: string[];
  oncall_triggered?: boolean;
  // oncall_error is the reason an attempted on-call escalation failed; empty
  // when escalation was not attempted or succeeded.
  oncall_error?: string;
  // notify_status "none" means no channel was enabled, so nothing was sent.
  notify_status?:
    | "pending"
    | "sent"
    | "partial"
    | "failed"
    | "none"
    | "suppressed"
    | "grouped"
    | "diverted"
    | string;
  // notify_error joins one "<channel>: <reason>" line per failed channel.
  notify_error?: string;
  // notify_notes says, per channel that got the alert, how the message differs from its template. Not a failure.
  notify_notes?: Record<string, string>;
  // severity is the raw alert severity the server read from the alert body
  // (top level, then label maps, then the first alert's labels); "" when the
  // body carries none. List rows carry it because they omit the content.
  severity?: string;
  created_at: string;
  acked_at?: string | null;
  resolved_at?: string | null;
  detection_fingerprint?: string;
  detection_episode_id?: string;
  occurrence_count?: number;
  detection_first_seen?: string | null;
  detection_last_seen?: string | null;
  highest_observed_severity?: string;
  highest_notified_severity?: string;
  assigned_team_id?: string;
  assigned_member_ids?: string[];
}

// OriginCounts is the per-origin tally the list/search endpoints return
// alongside the rows, computed over the FULL result set so the Incidents
// top-bar can show both feeds (AI and Webhook counts) regardless of the
// active tab. total is ai_detect + webhook.
export interface OriginCounts {
  ai_detect: number;
  webhook: number;
  total: number;
}

// IncidentStatusCounts is the whole-set per-origin × per-status breakdown the
// server computes cheaply (COUNT/FILTER on Postgres, one in-memory pass on
// file/memory — never materializing rows). Every NUMBER the count surfaces
// show (the header badge, the Now KPI tiles + origin badges, the Incidents
// status/origin tabs) is read from here, so those surfaces can never disagree.
// Each status bucket is split ai_detect / webhook / total, and
// open+acked+resolved === all per origin.
export interface IncidentStatusCounts {
  open: OriginCounts;
  acked: OriginCounts;
  resolved: OriginCounts;
  all: OriginCounts;
}

// IncidentCountBreakdown is the numeric counts object nested in list/search
// responses: the back-compat top-level unresolved per-origin tally plus the
// authoritative per-origin × per-status breakdown.
// The server serves counts from a short-lived cache, so the object also says
// how trustworthy its numbers are. When count_unknown is true there is no
// count at all: the number fields are omitted or null and must not be read
// (read them through countsUnavailable in lib/incidentCounts). stale marks a
// count older than two minutes; counted_at is when it was taken.
export interface IncidentCountBreakdown extends OriginCounts {
  by_status?: IncidentStatusCounts;
  counted_at?: string;
  count_unknown?: boolean;
  stale?: boolean;
}

// IncidentCounts is the standalone /counts response. Its count_window is the
// effective setting used to compute the numeric breakdown in this response.
export interface IncidentCounts extends IncidentCountBreakdown {
  count_window: CountWindow;
}

// IncidentIndex is the full list/search response: one bounded, most-recent
// page of rows plus the whole-set origin counts computed cheaply on the
// server (never by loading every row). `total` is the number of rows matching
// the active origin filter — the true total from the cheap count, used to
// drive load-more, not `incidents.length`. `offset` is where this page began
// and `next_offset` is where the caller resumes to load the next chunk (null
// when this page reached the end).
export interface IncidentIndex {
  incidents: IncidentSummary[];
  counts: IncidentCountBreakdown;
  count_window: CountWindow;
  // null when the server has no count (counts.count_unknown).
  total: number | null;
  offset?: number;
  next_offset?: number | null;
  page?: number;
  page_size?: number;
}

export interface IncidentDetail extends IncidentSummary {
  content?: Record<string, unknown>;
}

// AnalysisRecord mirrors pkg/storage.AnalysisRecord. The analyze
// agent's upper-block fields (Title/Summary/Severity/...) ship
// PascalCase because pkg/core.AIFinding declares them without json
// tags; analyze-only fields use snake_case via explicit tags.
export interface RootCauseHypothesis {
  hypothesis: string;
  confidence: number;
  rationale?: string;
}

export interface EvidenceItem {
  source: string;
  summary: string;
  detail?: string;
}

export interface AIFinding {
  Title?: string;
  Summary?: string;
  Severity?: string;
  Category?: string;
  Confidence?: number;
  Suggestions?: string[];
  SampleIDs?: string[];
  root_cause_hypotheses?: RootCauseHypothesis[];
  evidence?: EvidenceItem[];
  related_pattern_ids?: string[];
  next_steps?: string[];
}

export interface AnalysisToolCall {
  name: string;
  args?: unknown;
  output?: unknown;
  duration_ms?: number;
  error?: string;
}

export interface AnalysisRecord {
  id: string;
  incident_id: string;
  requested_at: string;
  requested_by?: string;
  duration_ms?: number;
  model?: string;
  tool_calls?: AnalysisToolCall[];
  finding?: AIFinding;
  raw_response?: string;
  status: "ok" | "error" | "rate_limited" | string;
  error?: string;
}

// AnalyzeEvent mirrors pkg/core.AnalyzeEvent — one observable step of a live
// analyze run. The terminal event (run_finished / run_failed) carries the
// persisted analysis id.
export type AnalyzeEventKind =
  | "run_started"
  | "model_started"
  | "model_delta"
  | "model_finished"
  | "tool_started"
  | "tool_finished"
  | "tool_error"
  | "run_finished"
  | "run_failed";

export interface AnalyzeEvent {
  seq: number;
  at: string;
  kind: AnalyzeEventKind;
  tool?: string;
  tool_display?: string;
  args?: string;
  output?: string;
  duration_ms?: number;
  error?: string;
  turn?: number;
  analysis_id?: string;
}

export type ChatSessionStatus = "idle" | "running" | "failed";
export type ChatTurnRole = "user" | "assistant" | "compaction";
export type ChatEventKind =
  | "run_started"
  | "model_delta"
  | "tool_started"
  | "tool_finished"
  | "compacted"
  | "run_finished"
  | "run_failed"
  | "run_cancelled"
  | "run_throttled"
  | "events_elided"
  | "approval_required"
  | "trace_compacted";

export interface ChatIncidentContext {
  id: string;
  title?: string;
  service?: string;
  severity?: string;
  status?: string;
  created?: string;
}

export interface ChatTimeRange {
  start?: string;
  end?: string;
}

export interface ChatResourceAttachment {
  provider: "kubernetes";
  cluster: string;
  resource_id: string;
  namespace?: string;
  name: string;
  uid?: string;
  include_changes?: boolean;
}

export interface ChatAttachment {
  incident?: ChatIncidentContext;
  service?: string;
  time_range?: ChatTimeRange;
  resource?: ChatResourceAttachment;
}

export interface ChatCitation {
  tool: string;
  label?: string;
  locator?: string;
}

export interface ChatApprovalEvent {
  id: string;
  read_only?: boolean;
  cluster?: string;
  proposal_id: string;
  run_id: string;
  type: string;
  target: string;
  effect: string;
  risk: string;
  state: string;
  expires_at: string;
}

export interface AgentApproval {
  id: string;
  read_only?: boolean;
  proposal: AgentProposal;
  state: string;
  approver?: string;
  expires_at: string;
  executed_at?: string;
  verified_at?: string;
  result?: { summary?: string; metadata?: unknown };
  verification?: { verified: boolean; summary: string };
}

export interface AgentProposal {
  id: string;
  run_id: string;
  type: string;
  target: { cluster?: string; namespace?: string; kind: string; name: string };
  params: unknown;
  params_hash: string;
  binding_hash: string;
  dry_run: string;
  risk: string;
  reason: string;
  proposed_by: string;
  created_at: string;
  expires_at: string;
}

export interface ChatToolCall {
  call_id?: string;
  Name: string;
  Args: string;
  Output: string;
  DurationMs: number;
  Error: string;
}

export interface ChatEvent {
  seq: number;
  at: string;
  kind: ChatEventKind;
  delta?: string;
  tool?: string;
  call_id?: string;
  tool_display?: string;
  args?: string;
  output?: string;
  duration_ms?: number;
  error?: string;
  citations?: ChatCitation[];
  approval?: ChatApprovalEvent;
  approval_nonce?: string;
}

export interface ChatTurn {
  id: string;
  role: ChatTurnRole;
  content: string;
  created_at: string;
  attachment?: ChatAttachment;
  tool_calls?: ChatToolCall[];
  citations?: ChatCitation[];
  events?: ChatEvent[];
}

export interface ChatSessionSummary {
  id: string;
  status: ChatSessionStatus;
  seeded: boolean;
  created_at: string;
  updated_at: string;
}

export interface ChatSession extends ChatSessionSummary {
  turns: ChatTurn[];
}

// AnalysisIndex is the paged analyses list response: one bounded, most-recent
// page of analyses plus the whole-set `total` computed cheaply on the server
// (never by loading every row). `offset` is where this page began and
// `next_offset` is where the caller resumes to load the next chunk (null when
// this page reached the end).
export interface AnalysisIndex {
  analyses: AnalysisRecord[];
  total: number;
  offset?: number;
  next_offset?: number | null;
  page?: number;
  page_size?: number;
}

// PatternIndex is the paged pattern-list envelope: one bounded page of learned
// log patterns plus the whole-set total, so the Patterns page first render is
// fast even on a large learned catalog. It mirrors AnalysisIndex; `next_offset`
// is where to resume (null at the end).
export interface PatternIndex {
  patterns: Pattern[];
  total: number;
  offset?: number;
  next_offset?: number | null;
  page?: number;
  page_size?: number;
}

// ServiceIndex is the paged service-list envelope. It keeps the back-compat
// name→facts MAP shape the reassign dropdown and overview already read, and
// adds the same bounded paging fields as PatternIndex.
export interface ServiceIndex {
  services: Record<string, ServiceInfo>;
  total: number;
  offset?: number;
  next_offset?: number | null;
  page?: number;
  page_size?: number;
}

// ---------- Team / member management ----------

// MemberMeta mirrors pkg/teams.MemberMeta — typed per-channel ids.
export interface MemberMeta {
  email?: string;
  slack_id?: string;
  telegram_id?: string;
  msteams_upn?: string;
  viber_id?: string;
  lark_id?: string;
  pagerduty_user_id?: string;
  awsim_contact_arn?: string;
  phone?: string;
}

export interface Member {
  id: string;
  name: string;
  alias: string;
  meta: MemberMeta;
  created_at: string;
  updated_at: string;
}

export interface Team {
  id: string;
  name: string;
  alias: string;
  description?: string;
  member_ids: string[];
  created_at: string;
  updated_at: string;
}

// MemberInput / TeamInput are the bodies sent on create/update.
// `meta`/`member_ids` use `null` to mean "field omitted" (leave alone).
export interface MemberInput {
  name?: string;
  alias?: string;
  meta?: MemberMeta | null;
}

export interface TeamInput {
  name?: string;
  alias?: string;
  description?: string;
  member_ids?: string[] | null;
}

// Runbook is the metadata shape returned by the list endpoint (no body,
// no embedding vector). `has_vector` is false until the runbook has been
// embedded (requires an embedding model to be configured).
export interface Runbook {
  id: string;
  title: string;
  services?: string[];
  tags?: string[];
  source?: string;
  updated_at: string;
  has_vector: boolean;
}

// RunbookDetail adds the full markdown body for the single-runbook view.
export interface RunbookDetail extends Runbook {
  body: string;
}

export interface RunbookUploadResult {
  ingested: number;
  embeddings: boolean;
}

// uploadMultipart posts a multipart/form-data body. Unlike `request`, it
// must NOT set a JSON Content-Type — the browser sets the multipart
// boundary itself from the FormData.
async function uploadMultipart<T>(path: string, form: FormData): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`, {
    method: "POST",
    body: form,
    credentials: "same-origin",
  });

  if (res.status === 204) return undefined as T;

  let body: unknown = null;
  const text = await res.text();
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!res.ok) {
    if (res.status === 401) notifyAuthExpired();
    const msg = errorText(body, statusSentence(res.status));
    throw new ApiError(res.status, msg, body);
  }
  return body as T;
}

// sessionRequest authenticates the privileged enterprise control plane with
// the SSO session cookie (versus_enterprise_session) instead of a static
// token. The cookie is HttpOnly, so it is sent automatically with
// credentials: "same-origin"; no secret header is attached. The org and the
// caller's RBAC role are derived server-side from the session, so the surface
// is gated by the RBAC permission (sso:manage / runtime:manage / roles:manage
// / audit:view) — fail-closed (401 no session, 403 insufficient role). Unlike
// `request` it does NOT dispatch AUTH_EXPIRED_EVENT (the gateway-secret modal
// must not hijack the SSO surface); the control renders the sign-in / role
// hint itself off the status.
async function sessionRequest<T>(
  path: string,
  init: RequestInit = {},
): Promise<T> {
  const headers = new Headers(init.headers);
  if (init.body && !headers.has("Content-Type")) {
    headers.set("Content-Type", "application/json");
  }

  const res = await fetch(`${API_BASE}${path}`, {
    ...init,
    headers,
    credentials: "same-origin",
  });

  if (res.status === 204) return undefined as T;

  let body: unknown = null;
  const text = await res.text();
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!res.ok) {
    const msg = errorText(body, statusSentence(res.status));
    throw new ApiError(res.status, msg, body);
  }
  return body as T;
}

// ---------- Runtime mode override (Enterprise, RBAC runtime:manage) ----------

export type AgentMode = "training" | "shadow" | "detect";

// AgentModeView mirrors the enterprise pkg/runtimemode handler shape. The
// endpoint is Enterprise-gated and authorized by the caller's RBAC role carried
// by the SSO session (runtime:manage) — the SPA gates upfront on the role, so
// these are terminal "not allowed" answers, not token prompts:
//   403 — community / unlicensed, or a viewer/responder session → upsell / role notice
//   404 — OSS binary (route absent)     → render the locked upsell
//   503 — guard not wired server-side   → treated as "not enterprise"
//   401 — no SSO session                → ask the caller to sign in
export interface AgentModeView {
  effective: AgentMode;
  yaml: AgentMode;
  override: AgentMode | ""; // "" when no override is set
  source: "override" | "yaml";
  unreadable?: boolean; // the saved mode can't be read; effective is still the one in use
}

// ---------- Runtime AI settings (Enterprise, RBAC runtime:manage) ----------

// AISettingsView mirrors the enterprise pkg/runtimeai masked GET/PUT shape. It
// is MASKED by contract — the server NEVER returns the API key, only whether
// one is set (`key_set`) plus its last four chars (`last4`). `enabled` is the
// EFFECTIVE enable (override when set, else the YAML floor); `source` is
// "override" or "yaml"; `yaml_enabled` is the YAML `ai.enable` floor.
//
// The endpoint is Enterprise-gated and authorized by the SSO session's RBAC
// role (runtime:manage), same status surface as the mode control:
//   403 — community / unlicensed, or a viewer/responder session → upsell / role notice
//   404 — OSS binary (route absent)     → render the locked upsell
//   503 — guard not wired server-side   → treated as "not enterprise"
//   401 — no SSO session                → ask the caller to sign in
//   422 — `no_encryption_key` on a key write → server master key not set
export interface AISettingsView {
  enabled: boolean;
  provider: string;
  base_url: string;
  base_url_inherited: boolean;
  yaml_base_url: string;
  key_set: boolean;
  last4: string;
  yaml_enabled: boolean;
  // Where the config file's AI sends its requests. It goes with yaml_base_url.
  yaml_provider: string;
  // The config file's AI works without a key entered in the form.
  yaml_usable: boolean;
  source: "override" | "yaml";
  // Why AI is off although it was turned on: "damaged" when the saved settings
  // can't be read back, else a problem with the key. A newer server may send
  // others, so show problem_text and never the code.
  problem?: string;
  problem_text?: string;
}

// AIProvider is the closed set of model backends the runtime override accepts.
// It mirrors the OSS chat-model registry (eino.SupportedProviders); the server
// re-validates on WRITE and rejects an unknown value with 400, so this list is
// the UI's first line of defence, not the authority.
export type AIProvider =
  | "openai"
  | "deepseek"
  | "qwen"
  | "ollama"
  | "claude"
  | "gemini";

export const AI_PROVIDERS: AIProvider[] = [
  "openai",
  "deepseek",
  "qwen",
  "ollama",
  "claude",
  "gemini",
];

// AISettingsInput is the PUT body. `api_key` and `provider` are both OPTIONAL:
// omit/blank either to leave the stored value untouched while toggling
// `enabled` (the stored key + provider persist). Never persisted client-side —
// held transiently for the single PUT, then cleared.
export interface AISettingsInput {
  enabled: boolean;
  provider?: string;
  api_key?: string;
  base_url?: string;
}

export function buildAISettingsInput(
  enabled: boolean,
  provider?: string,
  apiKey?: string,
  baseURL?: string,
): AISettingsInput {
  const body: AISettingsInput = { enabled };
  const prov = provider?.trim() ?? "";
  const key = apiKey?.trim() ?? "";
  if (prov) body.provider = prov;
  if (key) body.api_key = key;
  if (baseURL !== undefined) body.base_url = baseURL.trim();
  return body;
}

// ---------- Runtime notification-channel settings (Enterprise, RBAC runtime:manage) ----------

// ChannelMaskedField is one field's masked view. It is MASKED by contract — a
// secret field NEVER carries a raw value, only whether one is `set` plus a
// `hint` (last-4 for tokens, scheme+host for webhook URLs). A non-secret field
// echoes its value in `hint`.
export interface ChannelMaskedField {
  set: boolean;
  hint: string;
}

// ChannelSettingsView mirrors the enterprise pkg/runtimechannels masked GET/PUT
// shape for ONE channel. `enabled` is the EFFECTIVE enable (override when set,
// else the YAML floor); `configured` is whether a runtime override exists;
// `source` is "override" or "yaml"; `yaml_enabled` is the YAML floor. `fields`
// is the per-field masked view. NO secret value is ever present.
export interface ChannelSettingsView {
  enabled: boolean;
  configured: boolean;
  source: "override" | "yaml";
  yaml_enabled: boolean;
  fields: Record<string, ChannelMaskedField>;
}

// ChannelSettingsMap is the masked view of all six channels, keyed by channel
// name (slack | telegram | viber | email | msteams | lark).
export type ChannelSettingsMap = Record<string, ChannelSettingsView>;

// ChannelFieldSchema is an optional server-provided per-field descriptor
// (forward-compat). The UI falls back to its static schema when absent.
export type ChannelFieldSchema = Record<string, { secret: boolean }>;

// ChannelSettingsInput is the PUT body for one channel. A secret field is
// OMITTED when blank so the server preserves the stored value (write-only); a
// bool field is a real JSON boolean. Never persisted client-side — held
// transiently for the single PUT, then cleared.
export interface ChannelSettingsInput {
  enable: boolean;
  fields: Record<string, string | boolean>;
}

// ---------- Disable-Learn exclusions (Enterprise, RBAC runtime:manage) ----------

// LearnExclusionsView is the org's Disable-Learn policy as returned by GET
// /enterprise/api/agent/learn-exclusions: `services` are exact service names
// fully excluded from learning; `metrics` are signal entries that are exact
// names AND glob/prefix patterns (e.g. "up", "go_*", "prometheus_*"). Both are
// always present (possibly empty). It doubles as the PUT input (whole-list
// replace). The endpoint is Enterprise-gated and RBAC runtime:manage-guarded
// (401 no session / 403 wrong role / 403 community / 404 OSS binary). The
// canonical shape lives in lib/learnExclude (pure, where the matcher gate
// consumes it); re-exported here so it sits with the other API view/input types.
export type { LearnExclusions as LearnExclusionsView } from "@/lib/learnExclude";

// ---------- Enterprise multi-IdP connections (Keycloak-style, admin-gated) ----------

export type SSOConnectionType = "google" | "azure" | "oidc";

// SSOConnectionView mirrors the enterprise pkg/sso MaskedConnection. MASKED by
// contract — the server NEVER returns the client secret, only whether one is
// set and its last-4 hint. `issuer` is the RESOLVED issuer (derived for
// google/azure, explicit for oidc) so the UI shows where logins go.
export interface SSOConnectionView {
  id: string;
  type: SSOConnectionType;
  display_name: string;
  enabled: boolean;
  client_id: string;
  client_secret_set: boolean;
  client_secret_last4?: string;
  redirect_url: string;
  scopes?: string[];
  allowed_domains: string[];
  azure_tenant?: string;
  issuer: string;
}

export interface SSOConnectionsEnvelope {
  org: string;
  connections: SSOConnectionView[];
}

export interface SSOConnectionEnvelope {
  org: string;
  connection: SSOConnectionView;
}

// SSOConnectionInput is the PUT body for one connection. `client_secret` is
// OPTIONAL: omit/blank to update the non-secret fields without re-sealing the
// stored secret. For google/azure the issuer is derived server-side; for oidc
// supply `issuer`. For azure, `azure_tenant` selects the directory (blank ⇒
// the multi-tenant `common` authority).
export interface SSOConnectionInput {
  type: SSOConnectionType;
  display_name: string;
  enabled: boolean;
  client_id: string;
  client_secret?: string;
  redirect_url: string;
  scopes: string[];
  allowed_domains: string[];
  azure_tenant?: string;
  issuer?: string;
}

// ---------- Enterprise SSO enforcement policy (RBAC sso:manage, per-org) ----------

// SSOPolicyView mirrors the enterprise pkg/sso PolicyView. `require_sso`
// enforces single sign-on for human access to the org: human users sign in
// through a configured IdP (the built-in default admin stays available as a
// break-glass account; the gateway secret is OSS machine/data-plane only and is
// never a human login on a licensed binary). `require_mfa` (only meaningful
// with `require_sso`) is the LIVE multi-factor gate — it additionally rejects
// any SSO login the IdP did not report as multi-factor. The policy + config
// endpoints are authorized by the caller's SSO-session RBAC role (sso:manage),
// so an admin can always lift a misconfigured policy from a live session.
export interface SSOPolicyView {
  require_sso: boolean;
  require_mfa: boolean;
  updated_at?: string;
  by?: string;
}

// SSOPolicyEnvelope is the GET / PUT response wrapper.
export interface SSOPolicyEnvelope {
  org: string;
  policy: SSOPolicyView;
}

// SSOPolicyInput is the PUT body. The server refuses `require_sso` for an org
// with no enabled IdP config (422 `sso_not_configured`) so an admin can't lock
// the org out.
export interface SSOPolicyInput {
  require_sso: boolean;
  require_mfa: boolean;
}

// SSOStatus is the PUBLIC, unauthenticated login-screen probe (no gateway
// secret). It carries NOTHING sensitive — only whether SSO is
// enabled for the org and the enabled IdP connections to render a login button
// for. Any error (OSS binary with the route absent → 404, community mode →
// 403, network) is swallowed to { enabled: false } so the login screen simply
// omits the SSO buttons.
export interface SSOStatus {
  enabled: boolean;
  // require_sso is set when the org ENFORCES SSO for human sign-in. The login
  // screen then offers the IdP button(s) as the way in (on OSS it also drops
  // the gateway-secret fallback; the gateway secret is never a human login on a
  // licensed binary).
  require_sso?: boolean;
  // connections lists the enabled multi-IdP connections: the login screen
  // renders one "Sign in with <display_name>" button per entry. SSO is
  // configured and logged in SOLELY through these — there is no single-config
  // fallback, so an empty/absent list means no SSO button is shown.
  connections?: SSOStatusConnection[];
}

// SSOStatusConnection is one enabled IdP connection on the public login probe:
// nothing sensitive, just enough to render and start one login button.
export interface SSOStatusConnection {
  id: string;
  type: "google" | "azure" | "oidc";
  display_name: string;
  login_url: string;
}

// SSODeployment is the pre-auth deployment-org probe. The single-tenant binary
// serves SSO under ONE org sourced from the LICENSE_KEY (not a hardcoded
// "default"); the UI reads it here — without a session — to
// drive SSO status/config/connections under that org. The endpoint is inside
// the enterprise license gate, so a community/unlicensed binary returns 403
// (the UI treats that as "not enterprise" and offers no SSO).
export interface SSODeployment {
  org: string;
}

// getSSODeployment reads the single-tenant deployment org (license-issued).
// Plain GET, no gateway secret — the endpoint exposes only the
// non-secret org id. THROWS ApiError on a non-2xx response (notably 403 in
// community mode), so the caller can fall back to the non-SSO path.
//
// The answer cannot change without a restart, so one request per page load is
// enough: a licensed org and an authoritative community answer (403/404) are
// kept; a transient failure is not, so the next caller asks again.
let deploymentProbe: Promise<SSODeployment> | null = null;
let communityDeploymentStatus: number | null = null;

export function getSSODeployment(): Promise<SSODeployment> {
  if (!deploymentProbe) {
    const probe = fetchSSODeployment().catch((error: unknown) => {
      if (isCommunityDeploymentError(error)) {
        communityDeploymentStatus = (error as ApiError).status;
      } else if (deploymentProbe === probe) {
        deploymentProbe = null;
      }
      throw error;
    });
    deploymentProbe = probe;
  }
  return deploymentProbe;
}

// knownCommunityDeploymentStatus is the 403/404 the deployment probe already
// answered on this page load, or null when the deployment is licensed or not
// yet known. Callers use it to skip Enterprise-only routes the server would
// refuse, without issuing a request of its own.
export function knownCommunityDeploymentStatus(): number | null {
  return communityDeploymentStatus;
}

async function fetchSSODeployment(): Promise<SSODeployment> {
  const res = await fetch(`${API_BASE}/enterprise/api/sso/deployment`);
  if (!res.ok) {
    throw new ApiError(res.status, statusSentence(res.status), null);
  }
  return (await res.json()) as SSODeployment;
}

// getSsoStatus probes whether an org offers SSO, for the login screen's
// "Sign in with <provider>" button. Deliberately uses a bare fetch (no
// X-Gateway-Secret): the endpoint is public within the
// enterprise license gate. Never throws — failures collapse to disabled.
export async function getSsoStatus(org: string): Promise<SSOStatus> {
  try {
    const res = await fetch(
      `${API_BASE}/enterprise/api/sso/${encodeURIComponent(org)}/status`,
    );
    if (!res.ok) return { enabled: false };
    const body = (await res.json()) as SSOStatus;
    return body?.enabled ? body : { enabled: false };
  } catch {
    return { enabled: false };
  }
}

// ssoLogout revokes the caller's SSO session and clears the cookie. The
// session cookie is sent automatically (same-origin); no secret is involved.
// Best-effort — a failure still lets the UI fall back to clearing local state.
export async function ssoLogout(org: string): Promise<void> {
  try {
    await fetch(
      `${API_BASE}/enterprise/api/sso/${encodeURIComponent(org)}/logout`,
      { method: "POST", credentials: "same-origin" },
    );
  } catch {
    // ignore — logout is best-effort
  }
}

// LocalLoginResult is the non-secret identity the built-in default-admin login
// returns on success: the org-bound owner session it just minted.
export interface LocalLoginResult {
  org: string;
  subject: string;
  role: string;
}

// localLogin signs the built-in default admin in against the licensed local
// login route (POST /enterprise/api/auth/local/login). It carries NO gateway
// secret — the route sets the same HttpOnly enterprise session cookie an SSO
// login does (credentials: "same-origin" so the Set-Cookie is honoured). It
// THROWS ApiError so the form can branch on the status: 401 is a GENERIC
// invalid-credentials answer (the server never distinguishes wrong-password
// from disabled — no enumeration), 429 is the lockout, 403 is a
// community/unlicensed binary.
export async function localLogin(
  username: string,
  password: string,
): Promise<LocalLoginResult> {
  const res = await fetch(`${API_BASE}/enterprise/api/auth/local/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ username, password }),
    credentials: "same-origin",
  });
  let body: unknown = null;
  const text = await res.text();
  if (text) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!res.ok) {
    const msg = errorText(body, statusSentence(res.status));
    throw new ApiError(res.status, msg, body);
  }
  return body as LocalLoginResult;
}

// localLogout revokes the caller's built-in-admin session and clears the cookie
// via the local logout route (POST /enterprise/api/auth/local/logout). Like
// ssoLogout it is best-effort and carries no secret — the session cookie is
// sent automatically (same-origin).
export async function localLogout(): Promise<void> {
  try {
    await fetch(`${API_BASE}/enterprise/api/auth/local/logout`, {
      method: "POST",
      credentials: "same-origin",
    });
  } catch {
    // ignore — logout is best-effort
  }
}

// SSOSession is the caller's whoami: the non-secret identity of the current
// established SSO session bound to the deployment org. The HttpOnly session
// cookie is sent automatically (same-origin); no secret is involved.
export interface SSOSession {
  org: string;
  email: string;
  subject: string;
  mfa: boolean;
  amr?: string[];
  // local marks a built-in default-admin (non-SSO) session. The sign-out
  // affordance uses it to revoke via the local-admin logout route instead of
  // the SSO one. Absent/false for an SSO session.
  local?: boolean;
  // role is the caller's EFFECTIVE RBAC role in the deployment org (viewer /
  // responder / admin / owner). The SPA gates privileged controls on it — only
  // admin/owner may manage; everyone else is read-only. "" / absent when the
  // server could not resolve a role (treated as least-privileged).
  role?: string;
  // roles lists every role the caller's grants carry, most privileged first,
  // and permissions what they add up to. The shell hides the pages a role
  // cannot open from them. Absent on older servers.
  roles?: string[];
  permissions?: string[];
  issued_at: string;
  expires_at: string;
}

// getSsoSession probes whether the browser holds a live SSO session for org.
// The versus_enterprise_session cookie is HttpOnly, so it is sent automatically
// with credentials: "same-origin"; the call carries no gateway secret or admin
// token. THROWS ApiError(401) when there is no active session, and any other
// non-2xx, so AuthGate can fall back to the gateway-secret screen.
export async function getSsoSession(org: string): Promise<SSOSession> {
  const res = await fetch(
    `${API_BASE}/enterprise/api/sso/${encodeURIComponent(org)}/session`,
    { credentials: "same-origin" },
  );
  if (!res.ok) {
    throw new ApiError(res.status, statusSentence(res.status), null);
  }
  return (await res.json()) as SSOSession;
}

// ---------- Enterprise RBAC members + default-admin (roles:manage, per-org) ----------

// MemberRole is the set of assignable RBAC roles. viewer is the least-
// privileged default; admin/owner are the privileged "admin user" roles.
export type MemberRole = "viewer" | "responder" | "admin" | "owner";

// MemberView is one row of the RBAC members surface: a provisioned member
// joined with their EFFECTIVE role (direct assignment OR the highest team-
// derived role). `role` is "" / absent for a member with no resolvable role.
export interface MemberView {
  subject: string;
  clusters?: string[] | null;
  email: string;
  name?: string;
  connection?: string;
  role?: string;
}

export interface MembersEnvelope {
  org: string;
  members: MemberView[];
}

export interface RbacMe {
  role: string;
  permissions: string[];
  clusters?: string[] | null;
}

export interface RoleAssignment {
  subject: string;
  role: MemberRole;
  clusters?: string[];
}

export interface KubernetesClusterSummary {
  id: string;
  display_name?: string;
  provider: string;
  version?: string;
  /**
   * "syncing" marks a cluster whose first sync is still running: its node,
   * pod and issue numbers are placeholders until the first generation
   * publishes, so surfaces must present them as pending rather than as facts.
   * "credential_rejected" marks a cluster whose API server refused the
   * connector's credential; it clears after the next successful sync.
   * Surfaces must treat any value they do not know as not healthy: older and
   * newer servers mix during an upgrade.
   */
  health: "healthy" | "attention" | "partial" | "unreachable" | "credential_rejected" | "unknown" | "syncing";
  nodes: number;
  ready_nodes: number;
  pods: number;
  running_pods: number;
  warnings: number;
  issues?: number;
  broken?: number;
  last_change_at?: string;
  /** Same freshness envelope as every other Kubernetes view, including first-sync progress. */
  sync: KubernetesSync;
  observed_at: string;
  error?: { code: string; message: string; action?: string };
}

export interface KubernetesClusters {
  multiple: boolean;
  clusters: KubernetesClusterSummary[];
}

/**
 * Every consumer of the catalog reads `clusters` as a list and `multiple` as a
 * flag. A body that leaves either out — an older server, a proxy, or a stub —
 * reads as an empty list and a single cluster, never as a page that throws
 * while rendering.
 */
export function normalizeKubernetesClusters(body: Partial<KubernetesClusters> | null | undefined): KubernetesClusters {
  return { multiple: body?.multiple === true, clusters: Array.isArray(body?.clusters) ? body.clusters : [] };
}

export function kubernetesClusterPath(path: string, cluster?: string): string {
  if (!cluster) return path;
  const [pathname, search = ""] = path.split("?");
  const query = new URLSearchParams(search);
  query.set("cluster", cluster);
  return `${pathname}?${query}`;
}

// BootstrapAdminStatus is the deployment default-admin ("admin user") state.
// The default admin is the built-in non-SSO root account created on first
// licensed boot. `can_disable` is the no-lockout guard: it may be turned off
// only when at least one OTHER owner/admin exists, so disabling can never
// strand the deployment.
export interface BootstrapAdminStatus {
  configured: boolean;
  username?: string;
  disabled?: boolean;
  can_disable?: boolean;
}

// AuthProbe is the set of side-effecting checks resolveInitialAuth depends on,
// injected so the decision logic is unit-testable without browser storage, fetch,
// or a DOM. AuthGate wires the real implementations.
export interface AuthProbe {
  // probeGatewaySession verifies the ambient OSS or upstream session cookie
  // against an always-mounted protected endpoint.
  probeGatewaySession: () => Promise<unknown>;
  // deploymentOrg resolves the SSO deployment org (rejects on a non-enterprise
  // / community binary).
  deploymentOrg: () => Promise<string>;
  // probeSession checks for a live SSO session for org (rejects with
  // ApiError(401) when there is none).
  probeSession: (org: string) => Promise<unknown>;
}

export type InitialAuthState =
  | "ok"
  | "needs-gateway-secret"
  | "needs-enterprise-login"
  | "retry";

export function isCommunityDeploymentError(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 403 || error.status === 404);
}

// resolveInitialAuth is the pure decision the AuthGate runs on mount.
//
// Order of resolution:
//   1. Probe the protected config endpoint using ambient cookies. A live OSS or
//      Enterprise session opens the console without retaining a secret.
//   2. Resolve deployment mode. An authoritative community response offers
//      gateway login; transient or ambiguous failures offer retry instead.
//   3. On Enterprise, a missing session offers only local-admin/SSO login.
export async function resolveInitialAuth(
  p: AuthProbe,
): Promise<InitialAuthState> {
  try {
    await p.probeGatewaySession();
    return "ok";
  } catch {
    // No usable ambient credential; continue to enterprise discovery.
  }
  let org: string;
  try {
    org = await p.deploymentOrg();
  } catch (error) {
    if (isCommunityDeploymentError(error)) {
      return "needs-gateway-secret";
    }
    return "retry";
  }
  try {
    await p.probeSession(org);
    return "ok";
  } catch (error) {
    if (error instanceof ApiError && (error.status === 401 || error.status === 403)) {
      return "needs-enterprise-login";
    }
    return "retry";
  }
}

// ReportCapabilities is the report block of the capabilities probe: whether
// the incidents-analytics Reports action is available, the configured default
// channel + window, whether charts are on, the enabled channels to offer, and
// whether a root public_host is set (so a text-only channel fallback can carry
// a link). Sourced from the runtime settings store, not YAML.
export interface ReportCapabilities {
  enable: boolean;
  default_channel: string;
  default_window: string;
  include_chart: boolean;
  channels: string[];
  // configured_disabled are channels that ARE configured but currently
  // disabled, so they are NOT in `channels` (the picker's enabled options).
  // The picker names them so the operator knows to enable them in Alert
  // channels. Always an array (never null); empty on older servers.
  configured_disabled: string[];
  public_host_set: boolean;
}

// Capabilities is the shape of GET /api/admin/capabilities. `search` gates
// server-side full-text search; `report` (optional) gates the incidents
// report action.
export interface Capabilities {
  search: boolean;
  report?: ReportCapabilities;
}

// ReportSettings is the non-secret runtime configuration for the incidents
// analytics report, exchanged with GET/PUT /api/admin/reports/settings.
// schedule_enabled/send_time/timezone drive the daily scheduled delivery:
// send_time is "HH:MM" (24h) and timezone is either "UTC" or a concrete IANA
// name (e.g. "Asia/Ho_Chi_Minh"). The backend gates delivery on
// enable && schedule_enabled and rejects a malformed send_time/timezone with
// a 400.
export interface ReportSettings {
  enable: boolean;
  title: string;
  default_channel: string;
  include_chart: boolean;
  rate_per_minute: number;
  default_window: string;
  schedule_enabled: boolean;
  send_time: string;
  timezone: string;
}

// IntakeSettings is the non-secret runtime configuration for webhook incident
// intake, exchanged with GET/PUT /api/admin/incidents/intake-settings. When
// auto_resolve_webhook is on, incidents created via POST /api/incidents are
// marked resolved immediately after the alert is sent. Defaults ON.
export interface IntakeSettings {
  auto_resolve_webhook: boolean;
}
// SpikeSettings is the non-secret runtime configuration for the log
// volume-spike detector's GLOBAL default baseline mode, exchanged with
// GET/PUT /api/admin/agent/spike-settings. baseline_mode is one of
// "default" | "average" | "time_of_day".
export interface SpikeSettings {
  baseline_mode: string;
}

// CountWindow is how far back every incident-count surface looks. "all" keeps
// the historical whole-set behaviour.
export type CountWindow = "24h" | "7d" | "30d" | "90d" | "all";

// CountSettings is the non-secret runtime configuration for the incident-count
// lookback, exchanged with GET/PUT /api/admin/agent/count-settings.
export interface CountSettings {
  window: CountWindow;
}

// ReportSendResult is the per-channel outcome of POST /reports/incidents.
// `sent` = image delivered; `fallback` = text summary + note delivered
// (image-incapable channel); `failed` = channel returned an error (the PNG is
// still downloadable via GET report.png). `window` echoes the rendered window.
export interface ReportSendResult {
  window: string;
  sent: string[];
  fallback: string[];
  failed: Record<string, string>;
  bytes: number;
}

// ---------- Alert fatigue (Enterprise, RBAC runtime:manage) ----------

// AlertFatigueConfig is the per-org alert-fatigue configuration exchanged with
// GET/PUT /enterprise/api/alert-fatigue/config. `enabled` is the master on/off
// (default OFF); `pending_review` holds newly-fatigued fingerprints for an
// operator OK instead of auto-suppressing (default OFF = auto-fatigue). A PUT
// changes only the fields it has, and answers with all of them. The same goes
// for the correlation and dependency settings.
export interface AlertFatigueConfig {
  enabled: boolean;
  pending_review: boolean;
}

// AlertFatigueCustomChannelField is the non-secret masked view of one custom
// fatigue-channel field: whether a value is set, plus a masked hint. It NEVER
// carries a raw secret — the server masks it before it reaches the UI.
export interface AlertFatigueCustomChannelField {
  set: boolean;
  hint: string;
}

// AlertFatigueCustomChannel is the MASKED fatigue-channel view from
// GET /enterprise/api/alert-fatigue/custom-channel. `configured` is false when
// the org has no fatigue channel (fatigued alerts are then suppressed);
// otherwise it carries the channel type, the enable flag, and a per-field
// set/hint. It NEVER carries a raw secret.
export interface AlertFatigueCustomChannel {
  configured: boolean;
  channel_type?: string;
  enabled?: boolean;
  fields?: Record<string, AlertFatigueCustomChannelField>;
}

// AlertFatigueCustomChannelPut is the set-body for the custom fatigue channel.
// `config` is the field map: secret values are included on WRITE only, and a
// blank/omitted secret preserves the stored one server-side (so an operator can
// toggle enable or edit a routing field without resubmitting the token).
export interface AlertFatigueCustomChannelPut {
  channel_type: string;
  enabled: boolean;
  config: Record<string, string>;
}

// AlertFatigueAnalytics is the per-org noise read-model over a bounded window
// (7d default / 30d) from GET /enterprise/api/alert-fatigue/analytics. Every
// number reconciles to the raw fingerprint rows in the same window. There is no
// MTTA field on this endpoint — the read-model is fingerprint-derived only.
export interface AlertFatigueAnalytics {
  window: string;
  total: number;
  by_status: Record<string, number>;
  noise_ratio: number;
  diverted: number;
  // routed / suppressed split the fatigued count into alerts ROUTED to a custom
  // fatigue channel vs SILENTLY SUPPRESSED (dropped). They are optional: older
  // read-models only expose the (misleading) `diverted` aggregate, so the UI
  // falls back gracefully when either field is absent.
  routed?: number;
  suppressed?: number;
  reclaim_count: number;
  reclaim_rate: number;
  top_noisy: Array<{ service: string; repeat_total: number; findings: number }>;
  trend: Array<{ day: string; total: number; fatigued: number }>;
}

// AlertFatigueCorrelationConfig is the same-service grouping config from
// GET/PUT /enterprise/api/alert-fatigue/correlation. `effective_window_seconds`
// is the window the interceptor actually applies (default when unset, clamped
// otherwise) so the UI shows the real behaviour.
export interface AlertFatigueCorrelationConfig {
  correlation_enabled: boolean;
  correlation_window_seconds: number;
  effective_window_seconds: number;
}

// AlertFatigueCorrelationGroup is one open parent group (the first finding for a
// service pages; later same-service findings in the window fold in as members).
export interface AlertFatigueCorrelationGroup {
  id: number;
  group_key: string;
  service: string;
  parent_fingerprint: string;
  parent_severity: string;
  window_start: string;
  window_end: string;
  member_count: number;
  reason: string;
  created_at: string;
}

export interface AlertFatigueCorrelationGroupsResponse {
  groups: AlertFatigueCorrelationGroup[];
  total: number;
  page: number;
  page_size: number;
}

// AlertFatigueCorrelationMember is one folded child of a group.
export interface AlertFatigueCorrelationMember {
  id: number;
  child_fingerprint: string;
  child_severity: string;
  reason: string;
  created_at: string;
}

export interface AlertFatigueCorrelationMembersResponse {
  group_id: number;
  members: AlertFatigueCorrelationMember[];
}

// AlertFatigueDependencyConfig is the dependency-aware suppression config from
// GET/PUT /enterprise/api/alert-fatigue/dependencies. `effective_lookback_seconds`
// is the open-incident lookback the interceptor actually applies.
export interface AlertFatigueDependencyConfig {
  dependency_suppress_enabled: boolean;
  dependency_lookback_seconds: number;
  effective_lookback_seconds: number;
}

// AlertFatigueDependencyEdge is one operator-declared edge: `downstream`
// depends on `upstream` (a symptom page for downstream is held while upstream
// has an open incident in the lookback window).
export interface AlertFatigueDependencyEdge {
  id: number;
  downstream: string;
  upstream: string;
  created_by?: string;
  created_at: string;
}

export interface AlertFatigueDependencyEdgesResponse {
  edges: AlertFatigueDependencyEdge[];
  total: number;
  page: number;
  page_size: number;
}

// AlertFatigueDependencyHold is one held downstream symptom (diverted while its
// upstream cause was firing). `alert_content` is already redacted.
export interface AlertFatigueDependencyHold {
  id: number;
  fingerprint: string;
  downstream: string;
  upstream: string;
  incident_id: string;
  alert_content: Record<string, unknown> | null;
  source: string;
  service: string;
  severity: string;
  routed_channel?: string;
  hold_count: number;
  reason: string;
  first_seen: string;
  last_seen: string;
}

export interface AlertFatigueDependencyHoldsResponse {
  holds: AlertFatigueDependencyHold[];
  total: number;
  page: number;
  page_size: number;
}

// AlertFatigueStatus is the listable review state of a fingerprint row. The
// server's internal `tracking` (first-occurrence counting) state is NOT
// listable and is rejected 400 if requested — it is deliberately absent here.
export type AlertFatigueStatus = "fatigued" | "reclaimed" | "pending_review";

// AlertFatigueListFilter is what the fingerprint list accepts as `?status=`.
// It is wider than AlertFatigueStatus: `tracking` lists still-paging rows, and
// `unreachable` is a PSEUDO-status (no row is ever stored with it) that is the
// only view returning rows whose fingerprint can no longer match a live alert.
// Every other view excludes them. An older server rejects `unreachable` with
// 400 — callers must tolerate that rather than assume the view exists.
export type AlertFatigueListFilter =
  | AlertFatigueStatus
  | "tracking"
  | "unreachable";

// AlertFatigueFinding is one reviewable fingerprint row. `alert_content` is the
// ALREADY-REDACTED captured alert map (never a raw secret); the peek renders it
// verbatim. `status` is one of AlertFatigueStatus on the wire (the server never
// lists `tracking` rows).
export interface AlertFatigueFinding {
  id: string;
  fingerprint: string;
  alert_content: Record<string, unknown> | null;
  source: string;
  service: string;
  severity: string;
  repeat_count: number;
  // Cumulative raw signal volume for detection episodes. It is absent/zero for
  // webhooks and never participates in repeat novelty scoring.
  detection_occurrence_count?: number;
  first_seen: string;
  last_seen: string;
  status: string;
  decision_by?: string;
  decision_at?: string;
  // The mark Versus gave by itself is over, so the alert is sent when it comes again. A person's mark never ends.
  mark_ended?: boolean;
  routed_channel: string;
  // priority_score / priority_reason are the deterministic (no-LLM) priority
  // scorecard persisted on the row. Optional — absent until the scorer runs or
  // when no priority signal was present. Score is in [0,1]; reason is a legible
  // explanation of the terms that contributed.
  priority_score?: number;
  priority_reason?: string;
  // floor is the interceptor's authoritative page-now flag: when true the
  // fingerprint always pages (high/critical or a severity-only floor) and can
  // never be suppressed, so "Mark as spam" would silently lie for the row.
  floor?: boolean;
  // unreachable marks a stale key from an older fingerprint format that no
  // future alert can ever match, so confirm/reclaim on it is a no-op the server
  // refuses with 409. The server always sends it (false everywhere except the
  // explicit `?status=unreachable` view); it stays optional here so an older
  // server that omits the field reads as reachable rather than crashing.
  unreachable?: boolean;
}

export interface AlertFatigueFindingsResponse {
  fingerprints: AlertFatigueFinding[];
  total: number;
  page: number;
  page_size: number;
}

// AlertFatigueSort is the server-accepted sort column for the fingerprint
// review list. `last_seen` is the default; any other value is rejected 400.
export type AlertFatigueSort = "last_seen" | "repeat_count" | "priority";

// AlertFatigueSortDir is the sort direction; `desc` is the default.
export type AlertFatigueSortDir = "asc" | "desc";

export type AgentToolKind = "chat" | "analyze";
export type AgentToolState =
  | "needs_license"
  | "needs_datasource"
  | "needs_integration"
  | "needs_capability"
  | "needs_permission"
  | "unhealthy"
  | "disabled_by_operator"
  | "available";

export interface AgentToolAvailability {
  group: "versus" | "common" | "k8s";
  name: string;
  display_name: string;
  description: string;
  docs_url?: string;
  ui_path?: string;
  state: AgentToolState;
  reason: string;
  action: string;
  action_label: string;
  enabled: boolean;
  requirement: {
    kind: "none" | "datasource" | "integration" | "capability";
    signal_kind?: string;
    integration?: string;
    capabilities?: string[];
  };
  health?: string;
}

export interface AgentToolsetAvailability {
  id: string;
  section: "connector" | "datasource" | "common";
  display_name: string;
  description: string;
  icon_key: string;
  docs_url?: string;
  ui_path?: string;
  visibility: "always" | "non_default";
  state: AgentToolState;
  reason: string;
  action: string;
  action_label: string;
  enabled: boolean;
  child_count: number;
  requirement: AgentToolAvailability["requirement"];
  health?: string;
}

/** First-sync progress; present until the first cluster-wide ready publication. */
export interface KubernetesSyncProgress {
  step: "connected" | "listing" | "building" | "metrics";
  step_index: number;
  step_total: number;
  steps_done: string[];
  /** Records listed so far, keyed by singular Kubernetes Kind ("Pod", "Deployment"). */
  counts: Record<string, number>;
  kinds_done: number;
  kinds_total: number;
  remaining_kinds?: string[];
  kind_status?: Record<string, string>;
  phase_seconds?: Record<string, number>;
  phase_status?: Record<string, string>;
  cluster_version?: string;
  node_count?: number;
  started_at: string;
  updated_at: string;
}

/** Freshness of a Kubernetes view, shared by every explorer response. */
export interface KubernetesSync {
  state: string;
  age_s: number;
  partial: boolean;
  progress?: KubernetesSyncProgress;
  /** Cluster-wide count of resource types still loading after the core set published; omitted when none. */
  pending_kinds?: number;
  /** Resource ids this response depends on that are not listed yet; omitted when none. */
  pending?: string[];
}

export interface KubernetesOverview {
  sync?: KubernetesSync;
  connector: string;
  cluster_id: string;
  observed_at: string;
  nodes: number;
  ready_nodes: number;
  pods: number;
  running_pods: number;
  namespaces: number;
  active_namespaces: number;
  workloads: number;
  warnings: number;
  requested_cpu?: string;
  limited_cpu?: string;
  allocatable_cpu?: string;
  requested_memory?: string;
  limited_memory?: string;
  allocatable_memory?: string;
  usage_cpu?: string;
  usage_memory?: string;
  usage_source?: "node_metrics" | "pod_metrics" | "unavailable" | null;
  metrics_status?: "available" | "stale" | "unavailable" | null;
  metrics_observed_at?: string;
  metrics_fresh: boolean;
  truncated: boolean;
  omitted_categories?: string[] | null;
  /** Each entry names its subject (`kind`) and says what happened in a plain sentence (`message`), in a stable server order. */
  partial_failures?: { resource_id?: string; scope?: string; group_version?: string; class: string; kind?: string; message?: string }[] | null;
  /** False when the connector identity reads namespaced kinds only inside some namespaces. */
  cluster_wide?: boolean;
  /** The namespaces a namespace-only identity reads, sorted. */
  readable_namespaces?: string[] | null;
}

export interface KubernetesResource {
  resource_id: string;
  api_version?: string;
  kind: string;
  namespace?: string;
  name: string;
  uid?: string;
  created_at?: string;
  owners?: Array<{ api_version?: string; kind: string; namespace?: string; name: string; uid?: string }>;
  labels?: Record<string, string>;
  summary?: Record<string, unknown> | null;
  conditions?: Array<{ type: string; status: string; reason?: string; last_transition_at?: string }> | null;
  projection_truncated?: string[] | null;
}

export interface KubernetesResourcePage extends KubernetesPageTotals {
  items: KubernetesResource[] | null;
  continue?: string;
  truncated: boolean;
  omitted_categories?: string[] | null;
  partial_failures?: Array<{ resource_id?: string; class: string }> | null;
}

async function listKubernetesResources(resourceId: string, fields = "", continuation = "", cluster?: string): Promise<KubernetesResourcePage> {
  const query = new URLSearchParams({ resource_id: resourceId, limit: "20" });
  if (fields) query.set("fields", fields);
  if (continuation) query.set("continue", continuation);
  const page = await request<KubernetesResourcePage>(kubernetesClusterPath(`/api/admin/kubernetes/resources?${query}`, cluster));
  return { ...page, items: page.items ?? [] };
}

export interface KubernetesMetricsSourceStatus {
  availability: "available" | "stale" | "unavailable";
  fresh: boolean;
  complete: boolean;
  total: number;
  cpu?: string;
  memory?: string;
  observed_at?: string;
}

export interface KubernetesUsage {
  observed_at: string;
  /** The Metrics API: "not_installed" (no metrics-server), "forbidden", "unavailable", "syncing" or "available". */
  metrics?: "not_installed" | "forbidden" | "unavailable" | "syncing" | "available";
  availability: "available" | "stale" | "unavailable";
  fresh: boolean;
  pod_metrics: KubernetesMetricsSourceStatus;
  node_metrics: KubernetesMetricsSourceStatus;
  pods?: Array<{ kind: "Pod"; namespace?: string; name: string; timestamp?: string; window?: string; cpu?: string; memory?: string }> | null;
  nodes?: Array<{ kind: "Node"; name: string; timestamp?: string; window?: string; cpu?: string; memory?: string }> | null;
  truncated: boolean;
  omitted_categories?: string[];
  partial_failures?: Array<{ resource_id?: string; class: string }>;
}

export interface KubernetesWorkload {
  resource_id: string;
  kind: string;
  namespace?: string;
  name: string;
  desired?: number;
  current?: number;
  ready?: number;
  available?: number;
  unavailable?: number;
  succeeded?: number;
  failed?: number;
  active?: number;
  generation?: number;
  observed_generation?: number;
  update_strategy?: string;
  conditions?: Array<{ type: string; status: string; reason?: string; last_transition_at?: string }>;
  containers?: Array<{ name: string; image?: string; probes?: string[]; requests?: Record<string, string>; limits?: Record<string, string> }>;
  pods?: Array<{ name: string; uid?: string; phase?: string; node?: string; restart_count: number; started_at?: string }>;
  usage?: Array<{ kind: "Pod"; namespace?: string; name: string; timestamp?: string; window?: string; cpu?: string; memory?: string }>;
  nodes?: string[];
  affinity?: string[];
  topology_spread?: string[];
  truncated: boolean;
  omitted_categories?: string[];
  partial_failures?: Array<{ resource_id?: string; class: string }>;
}

export interface KubernetesWorkloadPage extends KubernetesPageTotals {
  sync?: KubernetesSync;
  items: KubernetesResource[];
  counts?: Record<string, number>;
  next?: string;
  truncated: boolean;
  omitted_categories?: string[];
  partial_failures?: Array<{ resource_id?: string; class: string }>;
}

export interface KubernetesObjectRef {
  api_version?: string;
  kind: string;
  namespace?: string;
  name: string;
  uid?: string;
}

export interface KubernetesIssue {
  occurrence_id?: string;
  state?: "open" | "resolved" | "observed";
  closed_at?: string;
  root: KubernetesObjectRef;
  rule: string;
  severity: "critical" | "warning" | "info";
  count: number;
  examples?: KubernetesObjectRef[];
  first_seen?: string;
  last_seen?: string;
  broken?: boolean;
  of?: number;
  broke_at?: string;
  broke_at_source?: string;
  evidence?: {
    terminations?: Array<{ reason: string; exit_code: number; signal?: string; exit_hint?: string; count: number; restarts?: number; init?: boolean; last: string }>;
    waiting?: Array<{ reason: string; count: number; init?: boolean }>;
    pod_reasons?: Array<{ reason: string; count: number }>;
    nodes?: Array<{ reason: string; count: number }>;
    conditions?: Array<{ type: string; reason: string }>;
    warning_reasons?: Array<{ reason: string; count: number }>;
    warning_events: number;
    restarts?: number;
    partial?: boolean;
    from: string;
    to: string;
  };
  changes?: Array<{ change: KubernetesChange; relation: string; lead_seconds: number }>;
  more_changes?: number;
  history?: "complete" | "gap" | "reconstructed";
  gaps?: Array<{ from: string; to: string }>;
  rebuilt?: string[];
  untracked?: string[];
  /** True only for real evidence failures, never for evidence that is still loading. */
  partial?: boolean;
  /** The changes around this break exceeded the bounded history read. */
  history_truncated?: boolean;
  /** The server ran out of time reading this row's changes; the ones listed are only part of them. */
  changes_partial?: boolean;
  /** Evidence resource ids still loading; history and changes may be incomplete for that reason only. */
  pending?: string[];
}

export interface KubernetesHistoryCounts {
  count_capped?: boolean;
  total?: number;
  /**
   * The server did not count this window. Every page after the first says so
   * and leaves its count fields out; the first page owns the window's count.
   */
  count_unknown?: boolean;
  /** Page size; a positive limit means `total` sizes the pager. */
  limit?: number;
}

/** Exact paging totals a snapshot-backed list reports. */
export interface KubernetesPageTotals {
  /** Items matching the filters across all pages. */
  total?: number;
  /** Page size; a positive limit means `total` is present. */
  limit?: number;
}

/** Continuations carry rows, while the first page owns snapshot count metadata. */
export function retainKubernetesHistoryCounts<T>(first: unknown, page: T): T {
  if (!first || typeof first !== "object") return page;
  const prior = first as Record<string, unknown>;
  if (prior.authority === "denied" || prior.authority === "unknown") return page;
  const incoming = page as { authority?: string; partial_failures?: Array<{ class?: string }> } | undefined;
  if (incoming?.authority === "denied" || incoming?.authority === "unknown"
    || incoming?.partial_failures?.some(failure => ["forbidden", "unauthorized", "namespace_scope", "credential_unavailable"].includes(failure.class ?? ""))) return page;
  // Later pages answer `count_unknown` because they count nothing; whether the
  // window's count is known is the first page's to say, so its state is
  // carried either way.
  const fields = ["total", "counts", "totals", "crash_count", "broken", "count_capped"];
  const carried: Record<string, unknown> = { ...page, ...Object.fromEntries(fields.filter(field => field in prior).map(field => [field, prior[field]])) };
  if (prior.count_unknown === true) carried.count_unknown = true;
  else delete carried.count_unknown;
  return carried as T;
}

export interface KubernetesIssuePage extends KubernetesHistoryCounts {
  authority?: "current" | "stale" | "denied" | "unknown";
  selected_occurrence?: KubernetesIssue;
  selection_status?: "not_requested" | "not_found" | "resolved" | "ambiguous" | "partial";
  /** Persisted UID identity, independent of the selected history window and its totals. */
  root_context?: { root: KubernetesObjectRef; occurrence: KubernetesIssue; retained: true };
  items: KubernetesIssue[];
  /** Absent on pages after the first, which carry no counts. */
  totals?: Record<string, number>;
  /**
   * Every current issue by severity, whatever the request filtered on. Sent
   * only when the request includes `current_totals`.
   */
  current_totals?: Record<string, number>;
  broken?: { total: number; by_severity: Record<string, number> };
  truncated: boolean;
  next?: string;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
  sync: KubernetesSync;
  /** Present on pages served from saved history. */
  capture?: KubernetesCaptureStatus;
}

export type KubernetesChangeType = "created" | "deleted" | "image_changed" | "replicas_changed" | "spec_changed" | "rollout_started" | "rollout_completed" | "rollout_stalled" | "config_ref_changed" | "config_changed" | "warning_burst";

export interface KubernetesChange {
  id: string;
  cluster: string;
  kind: string;
  namespace?: string;
  name: string;
  uid: string;
  type: KubernetesChangeType;
  fields?: Array<{ path: string; from: string; to: string }>;
  at: string;
  service?: string;
  source?: "observed" | "reconstructed";
}

export interface KubernetesCrashEvent {
  id: string;
  sequence: number;
  cluster: string;
  namespace: string;
  pod: string;
  pod_uid: string;
  root_uid: string;
  root_kind: string;
  root_name: string;
  ancestry_partial?: boolean;
  container: string;
  init?: boolean;
  type: "status" | "termination";
  termination_slot?: "current" | "previous";
  waiting_reason?: string;
  reason?: string;
  exit_code: number;
  signal?: number;
  restart_count: number;
  at: string;
  time_source: "observed_at" | "finished_at";
  observed_at: string;
}

export interface KubernetesCrashQuery {
  namespace?: string;
  root_uid?: string;
  pod_uid?: string;
  since?: string;
  until?: string;
  limit?: number;
  cursor?: string;
}

/**
 * Present on a saved-history page only while the latest capture could not be
 * saved: the cluster was read, but saved history ends at `saved_through`. It
 * clears after the next successful save and is never a credential or
 * connector fault.
 */
export interface KubernetesHistorySave {
  /** `history_save_delayed` clears by itself; `history_save_rejected` needs an operator. */
  code: "history_save_delayed" | "history_save_rejected" | (string & {});
  message: string;
  action: string;
  retryable: boolean;
  /** Time of the last saved history checkpoint, when one is known. */
  saved_through?: string;
}

export interface KubernetesCaptureStatus {
  mode: string;
  evidence_mode?: string;
  evidence_error?: string;
  reason?: string;
  last_cycle_at?: string;
  behind: boolean;
  verification?: { stage: string; http_status?: number };
  history_save?: KubernetesHistorySave;
}

export interface KubernetesCrashPage extends KubernetesHistoryCounts {
  authority?: "current" | "stale" | "denied" | "unknown";
  /** "off_namespace_access": no history is kept for a namespace-only identity, so the page is empty by design. */
  history?: "off_namespace_access" | (string & {});
  crash_count?: number;
  items: KubernetesCrashEvent[];
  next?: string;
  since: string;
  until: string;
  retention_from: string;
  retention_basis: string;
  started_at: string;
  gaps: Array<{ from: string; to: string }>;
  capture_gaps: Array<{ from: string; to: string }>;
  coverage: Record<string, { from: string; to: string }>;
  limitations: string[];
  capture: KubernetesCaptureStatus;
  sync: KubernetesSync;
}

export interface KubernetesChangesPage extends KubernetesHistoryCounts {
  authority?: "current" | "stale" | "denied" | "unknown";
  /**
   * Changes per interval across the window, oldest first. A number is a full
   * count (0 is a real zero); null is an interval that was not counted in full.
   */
  buckets?: Array<number | null>;
  /** Start of the first interval in `buckets`. */
  buckets_since?: string;
  /** Length of each interval in `buckets`, in seconds. */
  bucket_seconds?: number;
  /** True when any interval in `buckets` was not counted in full. */
  buckets_capped?: boolean;
  /** "off_namespace_access": no history is kept for a namespace-only identity, so the page is empty by design. */
  history?: "off_namespace_access" | (string & {});
  items: KubernetesChange[];
  next?: string;
  truncated?: boolean;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
  gaps?: Array<{ from: string; to: string }>;
  sync: KubernetesSync;
  /** Present on pages served from saved history. */
  capture?: KubernetesCaptureStatus;
}

export type KubernetesTimelineEntry =
  | { type: "change"; id: string; at: string; change: KubernetesChange }
  | { type: "crash"; id: string; at: string; crash: KubernetesCrashEvent }
  | { type: "break"; id: string; at: string; issue: KubernetesIssue };

export interface KubernetesTimelinePage extends KubernetesHistoryCounts {
  authority?: "current" | "stale" | "denied" | "unknown";
  /** "off_namespace_access": no history is kept for a namespace-only identity, so the page is empty by design. */
  history?: "off_namespace_access" | (string & {});
  items: KubernetesTimelineEntry[];
  next?: string;
  sync: KubernetesSync;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
  gaps: Array<{ from: string; to: string }>;
  /** Counts are absent on pages after the first, which carry no counts. */
  crash_count?: number;
  total?: number;
  counts?: { change: number; crash: number; break: number };
  /**
   * The history store could not count this range, or this is a page after the
   * first: `total`, `crash_count` and `counts` are absent or zero placeholders,
   * not counts. The rows are still real.
   */
  count_unknown?: boolean;
  /** Echoed when the server filtered to breaks only. */
  breaks_only?: boolean;
  since: string;
  until: string;
  /** Present on pages served from saved history. */
  capture?: KubernetesCaptureStatus;
}

export interface KubernetesTimelineQuery {
  since: string;
  until: string;
  namespace?: string;
  kind?: string;
  root_uid?: string;
  pod_uid?: string;
  resource_uid?: string;
  /** 1 returns only break entries; the server filters so paging and counts match. */
  breaks?: 1;
  limit?: number;
  cursor?: string;
}

export interface KubernetesGraphNode {
  id: string;
  kind: string;
  namespace?: string;
  name: string;
  health?: string;
  group: string;
}

export interface KubernetesGraphEdge {
  from: string;
  to: string;
  type: "manages" | "exposes" | "routes-to" | "uses" | "configures" | "scales";
}

export interface KubernetesGraph {
  nodes: KubernetesGraphNode[];
  edges: KubernetesGraphEdge[];
  omitted: Record<string, number>;
  next?: string;
  truncated?: boolean;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
  sync: KubernetesSync;
}

export interface KubernetesTrafficEdge {
  from: { namespace: string; kind: string; name: string };
  to: { namespace: string; kind: string; name: string };
  rate_per_sec?: number | null;
  error_rate?: number | null;
  p95_ms?: number | null;
  bytes_per_sec?: number | null;
}

export interface KubernetesTraffic {
  available: boolean;
  reason?: string;
  source?: string;
  window: string;
  observed_at?: string;
  edges?: KubernetesTrafficEdge[];
  unmapped: number;
  external?: string[];
  truncated: boolean;
}

/**
 * Index state of one resource kind, exactly as the index reports it.
 * `observed_at` and `completed_at` are always present, and the zero time
 * ("0001-01-01T00:00:00Z") means the kind was never observed, so it is never
 * rendered as a date. `error` is the failure class, present only when the kind
 * is not clean; `skipped` is the number of records this listing could not keep.
 * `absent` marks a kind the cluster does not serve; `pending` a known kind that
 * has no listing yet.
 */
export interface KubernetesKindStatus {
  state: "ready" | "partial" | "error" | "warming" | "stale" | "pending";
  observed_at?: string;
  completed_at?: string;
  last_attempt_at?: string;
  records: number;
  partial: boolean;
  error?: string;
  /** The entire current inventory attempt failed, not an isolated unreadable kind. */
  cycle_failure?: boolean;
  skipped?: number;
  /**
   * When this kind's failure began, kept until its state or class changes, so
   * "since" does not move with every retry. Present only on a failing or
   * unreadable kind.
   */
  failing_since?: string;
  /** The cluster does not serve this kind, so it is known, empty and not failing. */
  absent?: boolean;
}

export interface KubernetesIndexStatus {
  state: string;
  age_s: number;
  partial: boolean;
  kinds?: Record<string, KubernetesKindStatus>;
}

/**
 * Cluster-wide sync health: every kind the index knows for this cluster, not
 * only the kinds one view asked for. This is the single authoritative source
 * for the blocking gate, the sync health surface and the top bar.
 */
/** One kind the index could not use, with the class that explains it. */
export interface KubernetesFailingKind {
  kind: string;
  state?: string;
  /** Failure class, e.g. "record_rejected" or "forbidden". */
  class?: string;
  skipped?: number;
  records?: number;
  /** When the failure began; the same time until the kind's state changes. */
  since?: string;
  observed_at?: string;
  /** Set when the kind fails in this one namespace while others read fine. */
  namespace?: string;
}

/**
 * A kind the connector identity is not allowed to read. That is a capability
 * gap rather than a sync fault, so it is excluded from `failing` and from the
 * aggregate state and never closes a view. Same row shape as a failing kind.
 */
export type KubernetesUnreadableKind = KubernetesFailingKind;

export interface KubernetesSyncHealthReport {
  class?: string;
  progress?: KubernetesSyncProgress;
  /** ready | syncing | partial | stale | error, worst state first. */
  state: string;
  partial: boolean;
  age_s: number;
  kinds: Record<string, KubernetesKindStatus>;
  total_kinds: number;
  ready_kinds: number;
  failing_kinds: number;
  pending_kinds: number;
  /** Kinds the connector identity may not read; excluded from every other count. */
  unreadable_kinds?: number;
  truncated: boolean;
  omitted_kinds?: string[] | null;
  /** Rows for the kinds that made the sync unusable, with a stable failure time. */
  failing?: KubernetesFailingKind[] | null;
  /** Kinds the connector identity may not read; never part of `failing`. */
  unreadable?: KubernetesUnreadableKind[] | null;
  /**
   * When this cluster first published a ready generation, as RFC3339. A
   * property of the cluster rather than of the process: it is absent until the
   * first publication and is never cleared by a later failure or restart, so
   * the UI can tell a first boot from a background resync.
   */
  first_ready_at?: string;
  /**
   * False when the connector identity reads namespaced kinds only inside some
   * namespaces; missing or true means cluster-wide.
   */
  cluster_wide?: boolean;
  /** The namespaces a namespace-only identity reads, sorted. */
  readable_namespaces?: string[] | null;
  /**
   * Kinds excluded by configuration (`connectors.kubernetes.exclude_resources`),
   * sorted. Never part of `unreadable` or `failing`: nothing went wrong.
   */
  not_collected?: string[] | null;
  /**
   * Kinds the connector identity reads only inside some namespaces, same row
   * shape as `unreadable`. A permission gap, never a failure.
   */
  namespace_scoped?: KubernetesUnreadableKind[] | null;
  namespace_scoped_kinds?: number;
  /**
   * Seconds, from when this report was produced, until the first collected
   * kind goes stale. Absent when no kind has been collected yet.
   */
  stale_in_s?: number;
}

/**
 * The body a failed sync-health answer carries. The request itself could not be
 * served — a revoked credential, a gateway failure — but when this cluster first
 * published and how old its last snapshot is describe the cluster, not the
 * request, so they are sent with the failure and the UI can keep naming what is
 * on screen instead of going blank.
 */
export interface KubernetesSyncFailureReport {
  error: string;
  first_ready_at?: string;
  age_s?: number;
}

export interface KubernetesTopPage {
  items: Array<{
    kind: string;
    namespace?: string;
    name: string;
    timestamp?: string;
    window?: string;
    cpu?: string;
    memory?: string;
    request_cpu?: string;
    request_memory?: string;
    owner?: KubernetesObjectRef;
  }>;
  items_available?: boolean;
  total: number;
  truncated: boolean;
  /** The Metrics API: "not_installed" (no metrics-server), "forbidden", "unavailable", "syncing" or "available". */
  metrics?: "not_installed" | "forbidden" | "unavailable" | "syncing" | "available";
  availability: "available" | "stale" | "unavailable";
  fresh: boolean;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
  sync: KubernetesSync;
}

type KubernetesTopPageDto = Omit<KubernetesTopPage, "items" | "items_available"> & {
  items: KubernetesTopPage["items"] | null;
};

export interface KubernetesPodLogs {
  cluster_id: string;
  namespace: string;
  pod: string;
  container: string;
  previous: boolean;
  since_seconds: number;
  tail_lines: number;
  text: string;
  truncated: boolean;
  partial_failures?: Array<{ resource_id?: string; scope?: string; class: string }>;
}

export interface KubernetesWorkloadLogs {
  pods: string[];
  lines: Array<{ pod: string; container?: string; at?: string; text: string }>;
  truncated: boolean;
  omitted_pods?: string[];
  partial_failures?: Array<{ resource_id?: string; scope?: string; class: string }>;
}

export interface KubernetesEventsPage {
  items: KubernetesResource[];
  next?: string;
  truncated: boolean;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
}

export interface KubernetesDiagnosis {
  workload: KubernetesWorkload;
  warning_events?: KubernetesResource[];
  worst_pod_logs?: KubernetesPodLogs;
  changes: KubernetesChange[];
  neighborhood: KubernetesGraph;
  partial_failures?: Array<{ resource_id?: string; scope?: string; class: string }>;
  omitted_categories?: string[];
  truncated: boolean;
  sync: KubernetesSync;
}

export interface KubernetesHelmRevision {
  revision: number;
  status: string;
  created?: string;
}

export interface KubernetesHelmRelease {
  namespace: string;
  name: string;
  current: KubernetesHelmRevision;
  history: KubernetesHelmRevision[];
  health: string;
}

export interface KubernetesHelmReleasePage extends KubernetesPageTotals {
  items: KubernetesHelmRelease[];
  next?: string;
  truncated: boolean;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
  /** "needs_secret_list" when releases could not be read at all, so an empty list is never "no releases". */
  access?: "needs_secret_list" | (string & {});
  /** One sentence saying why releases could not be read. */
  access_message?: string;
  docs_url?: string;
}

export interface KubernetesGitOpsApp {
  tool: string;
  kind: string;
  namespace: string;
  name: string;
  sync: string;
  health: string;
  revision?: string;
  last_sync_at?: string;
  message?: string;
  source?: string;
  suspended: boolean;
}

export interface KubernetesGitOpsPage extends KubernetesPageTotals {
  items: KubernetesGitOpsApp[];
  available: boolean;
  reason?: string;
  /** "not_readable" when the kinds are installed but this identity may not list them. */
  access?: "not_readable" | (string & {});
  access_message?: string;
  next?: string;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
  truncated: boolean;
}

export interface KubernetesRolloutPage {
  items: KubernetesRollout[];
  available: boolean;
  reason?: string;
  /** "not_readable" when Rollouts are installed but this identity may not list them. */
  access?: "not_readable" | (string & {});
  access_message?: string;
  next?: string;
  truncated: boolean;
  partial_failures?: Array<{ resource_id?: string; class: string }>;
}

export interface KubernetesRollout {
  namespace: string;
  name: string;
  phase: string;
  strategy?: string;
  step: number;
  total_steps: number;
  stable_rs?: string;
  canary_rs?: string;
  weight?: number;
  message?: string;
}

export type ServiceHealthState =
  | "ready"
  | "partial"
  | "not_configured"
  | "collecting"
  | "no_data"
  | "unsupported"
  | "error"
  | "stale"
  | "restricted";

export interface ServiceHealthAvailability {
  state: ServiceHealthState;
  reason_code?: string;
  action_id?: string;
}

export interface ServiceHealthLogEvidence {
  service: string;
  source_id: string;
  matched_logs: number;
  unique_patterns: number;
  new_patterns: number;
  unknown_patterns: number;
  spiking_patterns: number;
  severity_counts: Record<string, number>;
  latest_observation?: string;
  estimated: boolean;
}

export interface ServiceHealthSignalEvidence {
  org_id: string;
  service: string;
  operation?: string;
  family: string;
  measure: string;
  value: number | null;
  unit?: string;
  numerator?: number;
  denominator?: number;
  availability: ServiceHealthAvailability;
  source_ref: string;
  signal_ref?: string;
  observed_at: string;
  window_start: string;
  window_end: string;
  fresh_until?: string;
  provenance?: string;
}

export interface ServiceHealthAssessmentDriver {
  family: string;
  measure: string;
  operation?: string;
  weight?: number;
}

export interface ServiceHealthAssessment {
  org_id: string;
  service: string;
  regression_score?: number | null;
  regressing?: boolean;
  silent?: boolean | null;
  confidence: number;
  reason_code?: string;
  drivers?: ServiceHealthAssessmentDriver[];
  included_families?: string[];
  algorithm_version: string;
  baseline_reference?: string;
  assessed_at: string;
  fresh_until?: string;
  severity?: string;
  raise_severity?: boolean;
  alert_state_known?: boolean;
}

export interface ServiceHealthService {
  org_id: string;
  service: string;
  domain: string;
  kind: string;
  severity: string;
  base_severity?: string;
  assessment_basis: string;
  logs: ServiceHealthLogEvidence;
  availability: Record<string, ServiceHealthAvailability>;
  active_incidents: number | null;
  evidence?: ServiceHealthSignalEvidence[];
  assessment?: ServiceHealthAssessment;
}

export interface ServiceHealthDomain {
  name: string;
  severity: string;
  service_count: number;
  observed_count: number;
  affected_count: number;
}

export interface ServiceHealthCapability {
  family: string;
  measures: Record<string, ServiceHealthAvailability>;
}

export interface ServiceHealthSettings {
  interval_seconds: number;
  window_seconds: number;
  revision: number;
  diagnostic?: string;
}

export interface ServiceHealthSnapshot {
  snapshot_id: string;
  generated_at: string;
  latest_attempt: string;
  latest_success?: string;
  next_collection_at: string;
  settings_revision: number;
  window_seconds: number;
  services: ServiceHealthService[];
  domains: ServiceHealthDomain[];
  facets: Record<string, number>;
  coverage: {
    total_services: number;
    observed_services: number;
    partial: boolean;
  };
  capabilities: ServiceHealthCapability[];
  pending_settings?: ServiceHealthSettings;
}

export interface ServiceTopologyNode {
  service: string;
}

export interface ServiceTopologyEdge {
  service: string;
  depends_on: string;
  source: string;
}

export interface ServiceTopology {
  availability: ServiceHealthState;
  extensions?: {
    availability: ServiceHealthState;
  };
  provenance: string[];
  nodes: ServiceTopologyNode[];
  edges: ServiceTopologyEdge[];
  omitted_nodes?: number;
  omitted_edges?: number;
}

const agentCapabilitiesApi = {
  listAgentTools: (agent: AgentToolKind) =>
    request<AgentToolAvailability[]>(`/api/admin/agent/tools?agent=${agent}`),
  setAgentToolEnabled: (agent: AgentToolKind, name: string, enabled: boolean) =>
    request<{ agent: AgentToolKind; name: string; enabled: boolean; changed: boolean }>(
      `/api/admin/agent/tools/${agent}/${encodeURIComponent(name)}`,
      { method: "PUT", body: JSON.stringify({ enabled }) },
    ),
  listAgentToolsets: (agent: AgentToolKind) =>
    request<AgentToolsetAvailability[]>(`/api/admin/agent/toolsets?agent=${agent}`),
  setAgentToolsetEnabled: (agent: AgentToolKind, id: string, enabled: boolean) =>
    request<{ agent: AgentToolKind; id: string; enabled: boolean; changed: boolean }>(
      `/api/admin/agent/toolsets/${agent}/${encodeURIComponent(id)}`,
      { method: "PUT", body: JSON.stringify({ enabled }) },
    ),
};

const unscopedRequest = request;

export type KubernetesLogSourceType = "loki" | "elasticsearch" | "cloudwatchlogs" | "graylog" | "splunk" | "signoz";
export interface KubernetesLogFields { namespace: string; pod: string; container: string; time?: string; message?: string }
export interface KubernetesAgentSettingsInput {
  learning: { logs: boolean; events: boolean; metrics: boolean; traces: boolean; scope: { include: string[]; exclude: string[] } };
  break_logs: { linked_source: string; fields: Record<KubernetesLogSourceType, KubernetesLogFields>; ingest_delay?: number };
}
/**
 * One section of the Kubernetes agent settings to save. The server keeps the
 * stored value of the section left out, so the Agent tab and the cluster
 * settings never write each other's fields.
 */
export type KubernetesAgentSettingsSave =
  | { learning: KubernetesAgentSettingsInput["learning"]; break_logs?: never }
  | { break_logs: KubernetesAgentSettingsInput["break_logs"]; learning?: never };
export interface KubernetesTraceBackendMatch {
  kind: string;
  namespace: string;
  object_kind: string;
  object: string;
  matched_on: string;
  /** True for a backend that answers trace queries, false for a collector. */
  store: boolean;
}
export interface KubernetesTraceDetection {
  state: "store_found" | "collector_only" | "none" | "cannot_check";
  /** Set when state is cannot_check. */
  reason?: "permission" | "unavailable";
  trace_store_found: boolean;
  /** Stores first. */
  matches: KubernetesTraceBackendMatch[];
  checked: string[];
  searched_for: string[];
  unreadable?: string[];
}
/** Whether the traces learning toggle may be turned on, and why. */
export interface KubernetesTraceToggleGate {
  state: "enabled" | "disabled";
  reason: "linked_source_answers" | "trace_store_found" | "collector_only" | "no_backend" | "cannot_check";
  message: string;
  /** The linked trace data source the gate names, with its last test answer; null when none is linked or tested. */
  linked_source?: KubernetesTraceLinkedSource | null;
}
/** Whether the metrics learning switch may be turned on: only "disabled" (the cluster does not serve metrics) locks it. */
export interface KubernetesMetricsToggleGate {
  state: "enabled" | "disabled" | "unknown";
  reason: string;
  message: string;
}
/** A linked trace data source and its last test answer. Class is the cause class when it did not answer. */
export interface KubernetesTraceLinkedSource { name: string; answered: boolean; class: string }
export interface KubernetesAgentSettings extends KubernetesAgentSettingsInput {
  sources: Array<{ name: string; type: KubernetesLogSourceType; scope: string; health: "healthy" | "slow" | "failing" | "not_checked"; checked_at?: string }>;
  detected: {
    metrics_server: boolean;
    /** The preferred tracing backend match, kept for one-line summaries. */
    traces: { kind: string; namespace: string } | null;
    /** Absent on servers that predate tracing backend detection. */
    trace_detection?: KubernetesTraceDetection;
    /** Absent on servers that predate the traces toggle gate. */
    trace_toggle?: KubernetesTraceToggleGate;
    /** Absent on servers that predate the metrics switch gate. */
    metrics_toggle?: KubernetesMetricsToggleGate;
    workloads: number;
    namespaces: number;
  };
  linked_source_missing: boolean;
  can_write: boolean;
}
/**
 * The learning worker's state as the main process reads it. JSON null means
 * unknown; an empty list, map or string means known to be empty. Unknown is
 * never shown as zero or none.
 */
export type KubernetesLearningState = "running" | "not_learning" | "not_running" | "needs_enterprise" | "needs_postgres";
export interface KubernetesLearningLane {
  lane: string;
  state: string;
  reason: string;
  /** The worker's own words for support and scripts; never shown. */
  detail?: string;
  learned: number | null;
  target: number | null;
  paused: boolean;
}
export interface KubernetesLearningCluster {
  cluster: string;
  /** The owning replica: "" when none owns the cluster, null when unknown. */
  owner: string | null;
  /** Computed by the server from the database clock. */
  stale: boolean;
  updated_at: string | null;
  lanes: KubernetesLearningLane[] | null;
  /** When the cluster's first grace ends or ended; null when it is not known. */
  first_grace_ends_at?: string | null;
  /** Findings that began today (UTC, database clock); null when the count is not known. */
  findings_today?: KubernetesLearningFindingsCount | null;
}
/** A complete count of findings by delivery; total is shadow plus notified. */
export interface KubernetesLearningFindingsCount { total: number; shadow: number; notified: number }
export interface KubernetesLearningSetting { value: string; source: string }
/** The learning lanes a warning can belong to; "" is a warning of no lane. */
export type KubernetesLearningWarningLane = "metrics" | "events" | "logs" | "traces" | "";
export interface KubernetesLearningWarning {
  lane: KubernetesLearningWarningLane | string;
  text: string;
  /** The worker's own words for support and scripts; never shown. */
  detail?: string;
}
export interface KubernetesLearningStatus {
  state: KubernetesLearningState;
  reason: string;
  workers: number | null;
  clusters: KubernetesLearningCluster[] | null;
  warnings: KubernetesLearningWarning[];
  effective_settings: Record<string, KubernetesLearningSetting> | null;
  observed_at: string | null;
}
export type KubernetesLearningFindingState = "open" | "ended";
export interface KubernetesLearningFinding {
  cluster: string;
  key: string;
  state: KubernetesLearningFindingState | "";
  layer: string;
  subject_kind: string;
  subject: string;
  /** The workload the subject belongs to, "namespace/name"; empty when not known. */
  workload: string;
  verdict: string;
  /** The stored text behind the verdict, for scripts; never shown. */
  verdict_code?: string;
  delivery: string;
  end_reason: string;
  /** The stored text behind the end reason, for scripts; never shown. */
  end_reason_code?: string;
  incident_id: string;
  first_seen: string | null;
  last_seen: string | null;
  repeats: number | null;
  /** The numbers on both sides, already rounded; empty when none were read. */
  values: KubernetesLearningFindingValue[] | null;
  /** What else changed when the finding was made, as it reads after "During" ("node changes"); empty when nothing did. */
  churn: string;
  /** The first delivery check a shadow finding failed; empty when notified. */
  shadow_reason: KubernetesLearningShadowReason | "";
}
export type KubernetesLearningShadowReason = "agent_mode" | "layer_in_shadow" | "first_grace" | "covered_by_data_source" | "notify_pending" | "other";
/** One measured value and what it was compared with. Against and ratio are null when there is no other side. */
export interface KubernetesLearningFindingValue {
  name: string;
  /** The signal's stable name, for scripts; never shown. */
  code?: string;
  unit: string;
  value: number;
  against: number | null;
  against_what: string;
  ratio: number | null;
}
export interface KubernetesLearningFindingsPage { items: KubernetesLearningFinding[] | null; next_cursor: string | null }
export interface KubernetesLearningWorkload {
  cluster: string;
  namespace: string;
  workload: string;
  state: "known" | "unknown" | "needs_enterprise";
  /** One state per layer; empty when not known. */
  layer_states: KubernetesLearningLayerState[];
  /** The workload's open findings; null when the count is not known. */
  open_findings: number | null;
  updated_at: string | null;
}
export type KubernetesLearningLayer = "baseline" | "sibling" | "version" | "trend";
export type KubernetesLearningLayerStateName = "learning" | "learned" | "too_few_replicas" | "not_comparable" | "watching_rollout" | "no_rollout" | "unknown";
export interface KubernetesLearningLayerState { layer: KubernetesLearningLayer | string; state: KubernetesLearningLayerStateName | string; reason: string; /** The worker's own words; never shown. */ detail?: string }
/** The findings list asks for this many rows a page; the server caps at 100. */
export const kubernetesLearningFindingsLimit = 50;
export interface KubernetesTestLinkResult { lines: number; namespace: string; workload: string; duration_ms: number; preview: string; truncated: boolean }
export interface KubernetesIssueAlertsInput {
  enabled: boolean;
  level: "critical" | "warning";
}
export interface KubernetesIssueAlertsSettings extends KubernetesIssueAlertsInput {
  enabled_at?: string;
  can_write: boolean;
  available: boolean;
  reason: "" | "demand_capture";
  links_ready: boolean;
  channels_enabled: boolean;
}
export interface KubernetesBreakLogQuery {
  namespace: string; root_uid: string; since: string; until: string; pods?: string[];
  occurrence_id?: string; center?: string;
  mode?: "merged" | "previous" | "current"; level?: "error" | "warning" | "info" | "debug"; q?: string; cursor?: string; limit?: number;
  /** One container name, or `kubernetesAllContainers`; omitted lets the server pick the main container. */
  container?: string;
}
export const kubernetesAllContainers = "*";
export interface KubernetesBreakLogPage {
  occurrence_id?: string;
  window: { from: string; to: string };
  pods: Array<{ name: string; uid: string; state: string; short: string }>;
  lines: Array<{ at: string; pod?: string; pod_uid: string; container: string; init: boolean; slot: string; level: string; text: string; source: string }>;
  markers: Array<{ type: string; at: string; label: string }>;
  counts: { errors: number; warnings: number; all: number };
  rate: Array<{ minute: string; total: number; errors: number }>;
  patterns: Array<{ template: string; level: string; count: number }>;
  sources: Array<{ kind: string; name: string; type?: string; at: string }>;
  coverage: { state: "complete" | "partial" | "none" | "pending"; gaps: Array<{ from: string; to: string; reason?: string; ready_at?: string; linked_cannot_fill?: boolean }>; reason: string; tip: boolean; linked_cannot_fill?: boolean };
  next?: string;
  /** Applied container filter: a name, or `kubernetesAllContainers`. */
  container?: string;
  main_container?: string;
  /** Every container seen for the break, independent of the filter. */
  containers?: Array<{ name: string; init?: boolean; main?: boolean }>;
}

/**
 * The server refused a history page link because the list it pointed into
 * was replaced. Other 400s are request faults and are never retried as page 1.
 */
function historyCursorExpired(error: unknown): boolean {
  if (!(error instanceof ApiError) || error.status !== 400) return false;
  const body = error.body !== null && typeof error.body === "object" ? error.body as Record<string, unknown> : undefined;
  const payload = body?.error !== null && typeof body?.error === "object" ? body.error as Record<string, unknown> : body;
  return payload?.code === "cursor_expired";
}

export function createKubernetesApi(cluster?: string) {
  const request: typeof unscopedRequest = (path, options) => unscopedRequest(kubernetesClusterPath(path, cluster), options);
  async function historyPage<T extends { items: unknown[]; next?: string; gaps?: unknown[] }>(path: string, original: URLSearchParams, signal?: AbortSignal, pageMode?: "single"): Promise<T> {
    const query = new URLSearchParams(original);
    if (query.has("limit")) query.set("limit", String(Math.min(500, Math.max(1, Number(query.get("limit")) || 100))));
    // Focused scans own one shared HTTP request budget, including empty pages.
    if (pageMode === "single") return request<T>(`${path}?${query}`, { signal });
    const seen = new Set<string>();
    const gaps: unknown[] = [];
    let firstPage: T | undefined;
    let restarted = false;
    // A page the caller asked for by link stays the caller's to restart: the
    // pager must learn the link expired, or it would label page 1 as a later
    // page. Only a link this read followed past empty pages from the first
    // page is restarted here, since the caller is on page 1 either way.
    const fromFirstPage = !original.has("cursor");
    for (let page = 0; ; page++) {
      signal?.throwIfAborted();
      let result: T;
      try {
        result = await request<T>(`${path}?${query}`, { signal });
      } catch (error) {
        if (!fromFirstPage || !historyCursorExpired(error) || !query.has("cursor") || restarted) throw error;
        // File pruning expires a query position, never the retained store.
        query.delete("cursor");
        seen.clear();
        gaps.length = 0;
        firstPage = undefined;
        restarted = true;
        continue;
      }
      const authority = (result as { authority?: string }).authority;
      if (authority === "denied" || authority === "unknown") return result;
      if (!query.has("cursor")) firstPage = result;
      if (firstPage && result !== firstPage) result = retainKubernetesHistoryCounts(firstPage, result);
      gaps.push(...(result.gaps ?? []));
      if (result.items?.length || !result.next || page >= 15) return gaps.length ? { ...result, gaps } : result;
      if (seen.has(result.next) || result.next === query.get("cursor")) throw new ApiError(502, "The next page of history could not be read. Try again.");
      seen.add(result.next);
      query.set("cursor", result.next);
    }
  }
  return {
  kubernetesOverview: () => request<KubernetesOverview>("/api/admin/kubernetes/overview"),
  /**
   * Every kind the index knows, with its own state. The per-view `sync`
   * envelope cannot answer "is anything failing anywhere", so the gate, the
   * surface and the top bar read this instead.
   */
  kubernetesSyncHealth: () => request<KubernetesSyncHealthReport>("/api/admin/kubernetes/sync"),
  kubernetesBreakLogs: (options: KubernetesBreakLogQuery, signal?: AbortSignal) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (Array.isArray(value)) value.forEach((pod) => query.append("pods[]", pod));
      else if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return request<KubernetesBreakLogPage>(`/api/admin/kubernetes/break-logs?${query}`, { signal });
  },
  kubernetesAgentSettings: () => request<KubernetesAgentSettings>("/api/admin/kubernetes/agent-settings"),
  kubernetesIssueAlerts: (signal?: AbortSignal) => request<KubernetesIssueAlertsSettings>("/api/admin/kubernetes/issue-alerts", { signal }),
  kubernetesSaveIssueAlerts: (settings: KubernetesIssueAlertsInput) => request<KubernetesIssueAlertsSettings>("/api/admin/kubernetes/issue-alerts", { method: "PUT", body: JSON.stringify({ enabled: settings.enabled, level: settings.level }) }),
  kubernetesSaveAgentSettings: (settings: KubernetesAgentSettingsSave) => request<KubernetesAgentSettings>("/api/admin/kubernetes/agent-settings", { method: "PUT", body: JSON.stringify(settings.learning ? { learning: { ...settings.learning, events: settings.learning.events === true } } : { break_logs: settings.break_logs }) }),
  kubernetesTestLink: (source: string, fields: KubernetesLogFields) => request<KubernetesTestLinkResult>("/api/admin/kubernetes/agent-settings/test-link", { method: "POST", body: JSON.stringify({ source, fields }) }),
  kubernetesLearningStatus: (signal?: AbortSignal) => request<KubernetesLearningStatus>("/api/admin/kubernetes/learning/status", { signal }),
  kubernetesLearningFindings: (options: { state: KubernetesLearningFindingState; cursor?: string; limit?: number }, signal?: AbortSignal) => {
    const query = new URLSearchParams({ state: options.state, limit: String(Math.min(100, Math.max(1, options.limit ?? kubernetesLearningFindingsLimit))) });
    if (options.cursor) query.set("cursor", options.cursor);
    return request<KubernetesLearningFindingsPage>(`/api/admin/kubernetes/learning/findings?${query}`, { signal });
  },
  kubernetesLearningWorkload: (namespace: string, workload: string, signal?: AbortSignal) =>
    request<KubernetesLearningWorkload>(`/api/admin/kubernetes/learning/workloads?${new URLSearchParams({ namespace, workload })}`, { signal }),
  kubernetesOverviewGraph: () => request<KubernetesGraph>("/api/admin/kubernetes/graph/overview"),
  kubernetesIssues: (options: { since?: string; until?: string; namespace?: string; severity?: string; kind?: string; limit?: number; cursor?: string; broken?: boolean; include?: "changes" | "changes,current_totals"; root_uid?: string; context?: "persisted"; occurrence_id?: string; center?: string } = {}, signal?: AbortSignal) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return historyPage<KubernetesIssuePage>("/api/admin/kubernetes/issues", query, signal);
  },
  kubernetesChanges: (options: { since?: string; until?: string; namespace?: string; kind?: string; name?: string; root_uid?: string; type?: KubernetesChangeType; limit?: number; cursor?: string } = {}, signal?: AbortSignal, pageMode?: "single") => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return historyPage<KubernetesChangesPage>("/api/admin/kubernetes/changes", query, signal, pageMode);
  },
  kubernetesCrashes: (options: KubernetesCrashQuery = {}, signal?: AbortSignal, pageMode?: "single") => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return historyPage<KubernetesCrashPage>("/api/admin/kubernetes/crashes", query, signal, pageMode);
  },
  kubernetesTimeline: (options: KubernetesTimelineQuery, signal?: AbortSignal) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return historyPage<KubernetesTimelinePage>("/api/admin/kubernetes/timeline", query, signal);
  },
  kubernetesGraph: (options: { namespace?: string; group_by?: "namespace" | "app"; max_nodes?: number; connected_only?: boolean; complete?: boolean; limit?: number; cursor?: string } = {}) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return request<KubernetesGraph>(`/api/admin/kubernetes/graph?${query}`);
  },
  kubernetesNeighborhood: (options: { resource_id?: string; kind?: string; namespace?: string; name?: string; hops?: number; max_nodes?: number }) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return request<KubernetesGraph>(`/api/admin/kubernetes/graph/neighborhood?${query}`);
  },
  kubernetesRelated: (options: { resource_id: string; namespace?: string; name: string }, signal?: AbortSignal) => {
    const query = new URLSearchParams({ resource_id: options.resource_id, name: options.name });
    if (options.namespace) query.set("namespace", options.namespace);
    return request<KubernetesGraph>(`/api/admin/kubernetes/graph/related?${query}`, { signal });
  },
  kubernetesTraffic: (options: { namespace?: string; source?: string; window?: "5m" | "15m" | "1h" } = {}) => {
    const query = new URLSearchParams({ window: options.window ?? "15m" });
    if (options.namespace) query.set("namespace", options.namespace);
    if (options.source) query.set("source", options.source);
    return request<KubernetesTraffic>(`/api/admin/kubernetes/traffic?${query}`);
  },
  kubernetesTop: (options: { kind: "pod" | "node"; namespace?: string; sort?: "cpu" | "memory"; limit?: number }): Promise<KubernetesTopPage> => {
    const query = new URLSearchParams({ kind: options.kind });
    if (options.namespace) query.set("namespace", options.namespace);
    if (options.sort) query.set("sort", options.sort);
    if (options.limit !== undefined) query.set("limit", String(options.limit));
    return request<KubernetesTopPageDto>(`/api/admin/kubernetes/top?${query}`)
      .then((page): KubernetesTopPage => ({
        ...page,
        items: page.items ?? [],
        items_available: Array.isArray(page.items),
      }));
  },
  kubernetesNodes: (cursor?: string) => listKubernetesResources("core~v1~nodes", "", cursor, cluster),
  kubernetesNamespaces: (namespace?: string) => request<{ items: string[]; sync: KubernetesSync; partial_failures?: Array<{ resource_id?: string; class: string }> }>(`/api/admin/kubernetes/namespaces${namespace ? `?${new URLSearchParams({ namespace })}` : ""}`),
  kubernetesNodePods: (node: string, cursor?: string) => listKubernetesResources("core~v1~pods", "spec.nodeName=" + node, cursor, cluster),
  kubernetesUsage: (namespace = "") => request<KubernetesUsage>(`/api/admin/kubernetes/usage?namespace=${encodeURIComponent(namespace)}`),
  kubernetesUsageHistory: (namespace: string, pod: string, signal?: AbortSignal) =>
    request<KubernetesUsageHistory>(`/api/admin/kubernetes/usage-history?${new URLSearchParams({ namespace, pod })}`, { signal }),
  /** `owner` (`Kind/name`, with `namespace`) lists only what that workload runs, at any depth. */
  kubernetesWorkloads: async (options: { namespace?: string; kind?: string; q?: string; owner?: string; limit?: number; cursor?: string } = {}, signal?: AbortSignal) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    const page = await request<Omit<KubernetesWorkloadPage, "items"> & { items: KubernetesResource[] | null }>(`/api/admin/kubernetes/workloads?${query}`, { signal });
    return { ...page, items: Array.isArray(page.items) ? page.items : [] };
  },
  kubernetesWorkload: (kind: string, namespace: string, name: string) =>
    request<KubernetesWorkload>(`/api/admin/kubernetes/workloads/${encodeURIComponent(kind)}/${encodeURIComponent(name)}?namespace=${encodeURIComponent(namespace)}`),
  kubernetesWorkloadLogs: async (kind: string, namespace: string, name: string, options: { container?: string; previous?: boolean; since_seconds?: number; tail_lines?: number; grep?: string } = {}) => {
    const query = new URLSearchParams({ namespace });
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    const response = await request<Omit<KubernetesWorkloadLogs, "pods" | "lines"> & { pods?: string[] | null; lines?: KubernetesWorkloadLogs["lines"] | null }>(`/api/admin/kubernetes/workloads/${encodeURIComponent(kind)}/${encodeURIComponent(name)}/logs?${query}`);
    return { ...response, pods: Array.isArray(response.pods) ? response.pods : [], lines: Array.isArray(response.lines) ? response.lines : [] };
  },
  kubernetesPodLogs: (namespace: string, name: string, options: { container?: string; previous?: boolean; since_seconds?: number; tail_lines?: number } = {}) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return request<KubernetesPodLogs>(`/api/admin/kubernetes/pods/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/logs?${query}`);
  },
  kubernetesPodLogStream: async (namespace: string, name: string, options: KubernetesPodLogOptions, onEvent: (event: KubernetesPodLogEvent) => void, signal: AbortSignal): Promise<void> => {
    const query = new URLSearchParams({ timestamps: "true" });
    for (const [key, value] of Object.entries(options)) {
      if (options.cursor && (key === "since_seconds" || key === "tail_lines")) continue;
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    const headers = new Headers({ Accept: "text/event-stream" });
    const response = await fetch(`${API_BASE}${kubernetesClusterPath(`/api/admin/kubernetes/pods/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/logs/stream?${query}`, cluster)}`, { headers, credentials: "same-origin", cache: "no-store", signal });
    if (!response.ok || !response.body) {
      throw await logStreamError(response, "Pod");
    }
    if (!response.headers.get("Content-Type")?.toLowerCase().startsWith("text/event-stream")) {
      await response.body.cancel();
      throw new ApiError(502, unreadableLogs);
    }
    await readEventStream(response.body, ({ event, data }) => {
      if (!["line", "heartbeat", "limit", "error", "end"].includes(event)) return;
      let value: unknown;
      try { value = JSON.parse(data); } catch { throw new ApiError(502, unreadableLogs); }
      if (!value || typeof value !== "object") throw new Error(unreadableLogs);
      const payload = value as Record<string, unknown>;
      if (event === "line" && (typeof payload.text !== "string" || new TextEncoder().encode(payload.text).byteLength > 16 << 10 || typeof payload.container !== "string")) throw new ApiError(502, unreadableLogs);
      for (const field of ["text", "container", "timestamp", "cursor", "reason", "code", "message", "action"]) {
        if (payload[field] !== undefined && typeof payload[field] !== "string") throw new ApiError(502, unreadableLogs);
      }
      for (const field of ["sequence", "ordinal"]) {
        if (payload[field] !== undefined && (typeof payload[field] !== "number" || !Number.isSafeInteger(payload[field]) || Number(payload[field]) < 1)) throw new ApiError(502, unreadableLogs);
      }
      if (typeof payload.cursor === "string" && payload.cursor.length > 16 << 10 || typeof payload.timestamp === "string" && payload.timestamp.length > 64 || ["retryable", "replay_uncertain", "cursor_lagging"].some((field) => payload[field] !== undefined && typeof payload[field] !== "boolean")) throw new ApiError(502, unreadableLogs);
      onEvent({ event, text: payload.text ?? "", container: payload.container ?? "", timestamp: payload.timestamp, sequence: payload.sequence, ordinal: payload.ordinal, cursor: payload.cursor, reason: payload.reason, code: payload.code, message: payload.message, action: payload.action, retryable: payload.retryable, replay_uncertain: payload.replay_uncertain ?? false, cursor_lagging: payload.cursor_lagging ?? false } as KubernetesPodLogEvent);
    }, { maxLineBytes: 128 << 10, maxFrameBytes: 132 << 10, maxTotalBytes: 128 << 20, maxEvents: 1_000_000, maxDurationMs: 31 * 60 * 1000 });
  },
  kubernetesWorkloadLogStream: async (kind: string, namespace: string, name: string, uid: string, options: KubernetesWorkloadLogOptions, onEvent: (event: KubernetesWorkloadLogEvent) => void, signal: AbortSignal): Promise<void> => {
    const query = new URLSearchParams({ namespace, uid });
    for (const [key, value] of Object.entries(options)) {
      // A resume reads forward from the newest line the reader holds, so the
      // opening tail and the wall-clock window are mutually exclusive.
      if (options.since_time && (key === "since_seconds" || key === "tail_lines")) continue;
      if (Array.isArray(value)) value.forEach((item) => query.append(key, item));
      else if (value !== undefined && value !== "") query.set(key, String(value));
    }
    const headers = new Headers({ Accept: "text/event-stream" });
    const response = await fetch(`${API_BASE}${kubernetesClusterPath(`/api/admin/kubernetes/workloads/${encodeURIComponent(kind)}/${encodeURIComponent(name)}/logs/stream?${query}`, cluster)}`, { headers, credentials: "same-origin", cache: "no-store", signal });
    if (!response.ok || !response.body) {
      throw await logStreamError(response, "Workload");
    }
    if (!response.headers.get("Content-Type")?.toLowerCase().startsWith("text/event-stream")) {
      await response.body.cancel();
      throw new ApiError(502, unreadableLogs);
    }
    await readEventStream(response.body, ({ event, data }) => {
      if (!["line", "sources", "source_status", "heartbeat", "limit", "error", "end"].includes(event)) return;
      let value: unknown;
      try { value = JSON.parse(data); } catch { throw new ApiError(502, unreadableLogs); }
      if (!value || typeof value !== "object") throw new ApiError(502, unreadableLogs);
      const payload = value as Record<string, unknown>;
      for (const field of ["text", "container", "timestamp", "reason", "code", "message", "action", "workload_uid", "pod_uid", "pod", "namespace", "incarnation", "source_id"]) {
        if (payload[field] !== undefined && (typeof payload[field] !== "string" || String(payload[field]).length > (field === "text" ? 16384 : 4096))) throw new ApiError(502, unreadableLogs);
      }
      if (event === "line" && (typeof payload.text !== "string" || new TextEncoder().encode(payload.text).byteLength > 16 << 10 || typeof payload.container !== "string" || typeof payload.pod !== "string" || typeof payload.pod_uid !== "string" || typeof payload.source_id !== "string")) throw new ApiError(502, unreadableLogs);
      for (const field of ["sequence", "ordinal"]) {
        if (payload[field] !== undefined && (typeof payload[field] !== "number" || !Number.isSafeInteger(payload[field]) || Number(payload[field]) < 1)) throw new ApiError(502, unreadableLogs);
      }
      for (const field of ["retryable", "replay_uncertain", "truncated", "cursor_lagging"]) {
        if (payload[field] !== undefined && typeof payload[field] !== "boolean") throw new ApiError(502, unreadableLogs);
      }
      if (event === "sources") {
        for (const field of ["sources", "pods"]) {
          payload[field] ??= [];
          if (!Array.isArray(payload[field]) || payload[field].length > (field === "pods" ? 200 : 40)) throw new ApiError(502, unreadableLogs);
          for (const raw of payload[field] as unknown[]) {
            if (!raw || typeof raw !== "object") throw new ApiError(502, unreadableLogs);
            const item = raw as Record<string, unknown>;
            const keys = field === "pods" ? ["uid", "name"] : ["source_id", "pod_uid", "pod", "namespace", "container", "incarnation"];
            if (keys.some((key) => typeof item[key] !== "string" || String(item[key]).length > 512) || typeof item.admitted !== "boolean") throw new ApiError(502, unreadableLogs);
            if (field === "pods" && ["containers", "init_containers"].some((key) => {
              const names = item[key];
              return !Array.isArray(names) || names.length > 128 || names.some((name: unknown) => typeof name !== "string" || name.length > 63);
            })) throw new ApiError(502, unreadableLogs);
            if (field === "pods" && (item.all_pods_admitted !== undefined && typeof item.all_pods_admitted !== "boolean" || item.all_pods_reason !== undefined && (typeof item.all_pods_reason !== "string" || item.all_pods_reason.length > 256))) throw new ApiError(502, unreadableLogs);
          }
        }
      }
      // No cursor crosses this boundary: a workload read resumes from a time.
      delete payload.cursor;
      onEvent({ ...payload, event, text: payload.text ?? "", container: payload.container ?? "" } as KubernetesWorkloadLogEvent);
    }, { maxLineBytes: 1 << 20, maxFrameBytes: (1 << 20) + 4096, maxTotalBytes: 128 << 20, maxEvents: 1_000_000, maxDurationMs: 31 * 60 * 1000 });
  },
  kubernetesDiagnose: (resourceId: string, namespace: string, name: string, logTail = 40) => {
    const query = new URLSearchParams({ namespace, log_tail: String(logTail) });
    return request<KubernetesDiagnosis>(`/api/admin/kubernetes/diagnose/${encodeURIComponent(resourceId)}/${encodeURIComponent(name)}?${query}`);
  },
  kubernetesReleases: (options: { namespace?: string; limit?: number; cursor?: string } = {}) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return request<KubernetesHelmReleasePage>(`/api/admin/kubernetes/releases?${query}`);
  },
  kubernetesRelease: (namespace: string, name: string) =>
    request<KubernetesHelmRelease>(`/api/admin/kubernetes/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`),
  kubernetesGitOpsApps: (options: { namespace?: string; tool?: string; limit?: number; cursor?: string } = {}) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return request<KubernetesGitOpsPage>(`/api/admin/kubernetes/gitops/apps?${query}`);
  },
  kubernetesCommitStream: async (onEvent: (event: ServerSentEvent) => void, signal?: AbortSignal, lastEventID?: string): Promise<void> => {
    const headers = new Headers({ Accept: "text/event-stream" });
    if (lastEventID) headers.set("Last-Event-ID", lastEventID);
    const response = await fetch(`${API_BASE}${kubernetesClusterPath("/api/admin/kubernetes/commits/stream", cluster)}`, {
      headers, credentials: "same-origin", cache: "no-store", signal,
    });
    if (!response.ok || !response.body) {
      if (response.status === 401) notifyAuthExpired();
      const body: unknown = await response.json().catch(() => undefined);
      throw new ApiError(response.status, statusSentence(response.status), body);
    }
    if (!response.headers.get("Content-Type")?.toLowerCase().startsWith("text/event-stream")) {
      await response.body.cancel();
      throw new ApiError(502, unreadableStream);
    }
    await readEventStream(response.body, onEvent, { ...ANALYSIS_SSE_LIMITS, maxTotalBytes: 16 << 20, maxEvents: 10000, maxIdleMs: 60000 });
  },
  kubernetesStream: async (onEvent: (event: ServerSentEvent) => void, signal?: AbortSignal): Promise<void> => {
    const headers = new Headers({ Accept: "text/event-stream" });
    // The record feed for the pods, deployments and nodes views. Its `sync`
    // envelope only covers the kinds this request names, so nothing here
    // decides whether a cluster is healthy: sync health reads the cluster-wide
    // report.
    const response = await fetch(`${API_BASE}${kubernetesClusterPath("/api/admin/kubernetes/stream?kinds=Node,Pod,Deployment", cluster)}`, {
      headers,
      credentials: "same-origin",
      cache: "no-store",
      signal,
    });
    if (!response.ok || !response.body) {
      if (response.status === 401) notifyAuthExpired();
      throw new ApiError(response.status, statusSentence(response.status));
    }
    if (!response.headers.get("Content-Type")?.toLowerCase().startsWith("text/event-stream")) {
      await response.body.cancel();
      throw new ApiError(502, unreadableStream);
    }
    await readEventStream(response.body, onEvent, { ...ANALYSIS_SSE_LIMITS, maxLineBytes: 66 << 10, maxFrameBytes: 66 << 10, maxTotalBytes: 16 << 20, maxEvents: 10_000 });
  },
  kubernetesRollout: (namespace: string, name: string) =>
    request<KubernetesRollout>(`/api/admin/kubernetes/rollouts/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`),
  kubernetesRollouts: (options: { namespace?: string; limit?: number; cursor?: string } = {}) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    return request<KubernetesRolloutPage>(`/api/admin/kubernetes/rollouts?${query}`);
  },
  kubernetesSearch: (namespace: string, query: string, totalLimit = 500) =>
    request<{ items: KubernetesResource[] | null; truncated: boolean; omitted_categories?: string[] | null; partial_failures?: Array<{ resource_id?: string; class: string }> | null }>(
      `/api/admin/kubernetes/resources/search?namespace=${encodeURIComponent(namespace)}&q=${encodeURIComponent(query)}&per_kind_limit=${Math.min(totalLimit, 100)}&limit=${Math.min(totalLimit, 500)}`,
    ),
  kubernetesEvents: async (options: { namespace?: string; limit?: number; cursor?: string } = {}) => {
    const query = new URLSearchParams({ type: "Warning" });
    for (const [key, value] of Object.entries(options)) {
      if (value !== undefined && value !== "") query.set(key, String(value));
    }
    const response = await request<Omit<KubernetesEventsPage, "items"> & { items: KubernetesResource[] | null }>(`/api/admin/kubernetes/events?${query}`);
    return { ...response, items: response.items ?? [] };
  },
  kubernetesDescribe: (resourceId: string, namespace: string, name: string) =>
    request<{ resource: KubernetesResource; related_resources?: Array<{ kind: string; namespace?: string; name: string }>; events?: KubernetesResource[]; partial_failures?: Array<{ resource_id?: string; class: string }> }>(
      `/api/admin/kubernetes/resources/${encodeURIComponent(resourceId)}/${encodeURIComponent(name)}/describe?namespace=${encodeURIComponent(namespace)}`,
    ),
  };
}

// ---------- AWS connector (AWS Harness settings) ----------
//
// The settings surface is read-only by design: the only writes are the connect
// wizard, account bookkeeping and the two option endpoints. Every payload below
// is snake_case on the wire, matching the Go handlers one-for-one.

export type AwsConnectMethod =
  | "cloudformation"
  | "terraform"
  | "role_arn"
  | "profile"
  | "organizations";

export type AwsAccountStatus = "connected" | "disconnected";

export type AwsServiceStatus =
  | "readable"
  | "not_used"
  | "denied"
  | "not_on_plan"
  | "not_checked";

// AwsErrorCode is the CLOSED vocabulary the server reports. Anything else is
// treated as `unknown` and described generically — AWS's own message text is
// never surfaced, because it can carry account ids and resource names.
export type AwsErrorCode =
  | "no_server_identity"
  | "account_mismatch"
  | "role_not_found"
  | "trust_denied"
  | "external_id_mismatch"
  | "session_duration_invalid"
  | "region_disabled"
  | "throttled"
  | "timeout"
  | "network"
  | "refresh_in_progress";

// Counts are numbers; the names behind denials and plan gaps travel beside
// them as arrays, so the row can name the service instead of only counting it.
export interface AwsServiceCounts {
  total: number;
  readable: number;
  not_used: number;
  not_checked: number;
}

export interface AwsAccountRegions {
  selected: string[];
  enabled: number;
  not_enabled: string[];
  /**
   * Selected Regions whose opt-in status was last read as off, but that read
   * is stale. They are still read and collected; never shown as not enabled.
   */
  status_unknown?: string[];
  /** When the opt-in status was last read (RFC 3339), or null. */
  status_read_at?: string | null;
}

export interface AwsApiUse {
  used_rps: number;
  budget_rps: number;
}

export interface AwsAccount {
  account_id: string;
  display_name: string;
  source: "config" | "wizard";
  status: AwsAccountStatus;
  checked_at?: string | null;
  disconnected_since?: string | null;
  error_code?: AwsErrorCode | null;
  services: AwsServiceCounts;
  regions: AwsAccountRegions;
  api_use: AwsApiUse;
  role_arn: string;
  /** Services the role could not read; the row names the first. */
  denied_services: string[];
  /** Services the plan does not include; never counted as denials. */
  not_on_plan_services: string[];
  /**
   * Collection freshness and first-sync progress. Absent from servers that
   * predate collection; state "off" when collection is turned off.
   */
  sync?: AwsAccountSync;
}

/** off | pending | syncing | ok | partial | failed */
export type AwsSyncState = "off" | "pending" | "syncing" | "ok" | "partial" | "failed";

/** One service across the account's regions; units are service × region. */
export interface AwsServiceSync {
  service: string;
  state: AwsSyncState;
  units_done: number;
  units_total: number;
  last_good_at: string | null;
  /**
   * Named gaps, as reason words (throttled | denied | not_checked |
   * capped | …) or as gaps carrying the counts of a capped read.
   */
  gaps: Array<string | AwsGap>;
}

/**
 * One gap in an AWS read. A capped gap counts the items a per-item detail
 * read covered: `seen` were read; `total` is how many exist, or absent/0
 * when the read stopped before it could know.
 */
export interface AwsGap {
  reason: string;
  seen?: number;
  total?: number;
}

export interface AwsAccountSync {
  state: AwsSyncState;
  /** Newest committed unit; the UI renders the age. */
  synced_at: string | null;
  first_sync: boolean;
  units_done: number;
  units_total: number;
  services: AwsServiceSync[];
}

export type AwsOptionalDataKey =
  | "cost_explorer"
  | "config"
  | "security_hub"
  | "trusted_advisor"
  // Set from configuration only: the wizard has no control for it.
  | "credential_report";

// Where an editable setting came from: `config` is explicitly configured and
// therefore read-only in the UI; `default` is unset (editable); `wizard` is a
// value stored through this screen (editable).
export type AwsValueSource = "config" | "default" | "wizard";

export interface AwsOptionalDataEntry {
  /** How many accounts have this paid read turned on. */
  on: number;
  /** Only `config` locks the control; `default` and `wizard` stay editable. */
  source: AwsValueSource;
}

export type AwsOptionalData = Partial<Record<AwsOptionalDataKey, AwsOptionalDataEntry>>;

export interface AwsPrivacy {
  sent: string[];
  never_sent: string[];
  tag_value_allowlist: string[];
  tag_value_allowlist_source: AwsValueSource;
  ai: { enabled: boolean; provider: string; model: string };
  self_test: {
    passing: boolean;
    last_run_at?: string | null;
    leaks_24h: number;
  };
}

export interface AwsCapabilities {
  organizations: boolean;
  can_write: boolean;
}

export interface AwsBudget {
  /** What the limiter is using now, as reported by the server. */
  used_rps: number;
  /** Configured ceiling per account and region. */
  budget_rps: number;
  source: AwsValueSource;
}

export interface AwsSettings {
  enabled: boolean;
  principal_arn?: string | null;
  accounts: AwsAccount[];
  optional_data: AwsOptionalData;
  privacy: AwsPrivacy;
  capabilities: AwsCapabilities;
  budget?: AwsBudget;
  /** What to change when `enabled` is false. */
  enable_hint?: { config_key: string; env_var: string };
}

export interface AwsDraftService {
  service: string;
  status: AwsServiceStatus;
  items?: number;
  /** Closed probe failure code; the reason words are derived from it. */
  error_code?: string | null;
  fix_actions?: string[] | null;
  retryable?: boolean;
}

export interface AwsDraftCounts {
  total: number;
  readable: number;
  not_used: number;
  denied: number;
  not_on_plan: number;
  not_checked: number;
  pending: number;
}

export interface AwsAssumeResult {
  ok: boolean;
  latency_ms?: number | null;
  error_code?: AwsErrorCode | null;
}

export interface AwsConnectDraft {
  draft_id: string;
  method: AwsConnectMethod;
  external_id_masked: string;
  principal_arn?: string | null;
  template_url?: string | null;
  terraform_snippet?: string | null;
  role_arn?: string | null;
  assume?: AwsAssumeResult | null;
  services?: AwsDraftService[];
  counts?: Partial<AwsDraftCounts> | null;
  fix_policy?: string | null;
  probe_id?: string | null;
}

export interface AwsRegionOption {
  region: string;
  enabled: boolean;
  opt_in_status?: string;
  resources_found: number;
}

export interface AwsAccountRemoval {
  purge?: "pending";
}

export interface AwsErrorInfo {
  code: AwsErrorCode | "unknown";
  title: string;
  detail: string;
  fix?: string;
}

// AWS_ERROR_TEXT is the only place an AWS-facing failure is put into words.
// Each entry says what happened and the exact thing to change.
export const AWS_ERROR_TEXT: Record<AwsErrorCode, AwsErrorInfo> = {
  no_server_identity: {
    code: "no_server_identity",
    title: "The Versus server has no AWS identity",
    detail:
      "Versus signs in with the access key in its environment, or the instance profile, task role or profile of the machine it runs on. AWS found none, or rejected it.",
    fix: "Check AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or attach an instance role, task role or profile, then restart Versus.",
  },
  account_mismatch: {
    code: "account_mismatch",
    title: "The AWS credentials belong to another account",
    detail: "Versus signed in, but to a different AWS account than the one configured, so it reads nothing.",
    fix: "Set the account ID to the account of the credentials (aws sts get-caller-identity), or use credentials of the configured account, then restart Versus.",
  },
  role_not_found: {
    code: "role_not_found",
    title: "Role not found",
    detail: "AWS has no role at that ARN, or it lives in another account.",
    fix: "Check the account id and role name in the ARN, then try again.",
  },
  trust_denied: {
    code: "trust_denied",
    title: "The role trust policy refused Versus",
    detail: "The role's trust policy does not allow the Versus principal to assume it.",
    fix: "Add the Versus principal ARN shown above to the role's trust policy.",
  },
  external_id_mismatch: {
    code: "external_id_mismatch",
    title: "Trust policy does not allow this ExternalId",
    detail: "The role trusts a different ExternalId than the one this draft generated.",
    fix: "Copy the ExternalId from this step into the role's trust condition (sts:ExternalId).",
  },
  session_duration_invalid: {
    code: "session_duration_invalid",
    title: "Session duration not allowed",
    detail: "The role's maximum session duration is shorter than Versus asks for.",
    fix: "Raise MaxSessionDuration on the role to at least 15 minutes.",
  },
  region_disabled: {
    code: "region_disabled",
    title: "Region not enabled for this account",
    detail: "The account has not opted in to that region.",
    fix: "Pick an enabled region, or enable the region in the AWS console.",
  },
  throttled: {
    code: "throttled",
    title: "AWS throttled the request",
    detail: "Versus is backing off automatically and will retry.",
    fix: "Nothing to do — the check retries on its own.",
  },
  timeout: {
    code: "timeout",
    title: "AWS did not answer in time",
    detail: "The request timed out before AWS replied.",
    fix: "Retry the check; if it keeps timing out, check the network path to AWS.",
  },
  network: {
    code: "network",
    title: "Could not reach AWS",
    detail: "The connection to the AWS endpoint failed.",
    fix: "Check egress, DNS and any proxy between Versus and AWS.",
  },
  refresh_in_progress: {
    code: "refresh_in_progress",
    title: "A cost refresh is running",
    detail: "Try again in a few seconds.",
  },
};

const UNKNOWN_AWS_ERROR: AwsErrorInfo = {
  code: "unknown",
  title: "The AWS request failed",
  detail: "Versus could not complete the request for an unlisted reason.",
  fix: "Retry; if it persists, check the Versus server logs.",
};

const AWS_ERROR_CODES = new Set<string>(Object.keys(AWS_ERROR_TEXT));

/** Maps a closed error code (or anything else) to human words. */
export function awsErrorText(code: string | null | undefined): AwsErrorInfo {
  if (code && AWS_ERROR_CODES.has(code)) {
    return AWS_ERROR_TEXT[code as AwsErrorCode];
  }
  return UNKNOWN_AWS_ERROR;
}

/** Reads the closed error code out of an ApiError body, when present. */
export function awsErrorFrom(error: unknown): AwsErrorInfo {
  return awsErrorText(errorCodeOf(error));
}

function errorCodeOf(error: unknown): string | undefined {
  if (error instanceof ApiError && error.body && typeof error.body === "object") {
    // The code is in `code`; older answers carry a bare code in `error`.
    const body = error.body as { error?: unknown; code?: unknown };
    if (typeof body.code === "string") return body.code;
    if (typeof body.error === "string") return body.error;
  }
  return undefined;
}

export type FinOpsErrorCode =
  | "paid_request_cap_reached"
  | "reserved_for_scheduled_refresh"
  | "store_unavailable"
  | "cost_data_off"
  | "cost_period_too_large"
  | "reason_required"
  | "until_invalid"
  | "status_change_not_allowed"
  | "already_frozen"
  | "bill_not_closed"
  | "report_not_month"
  | "manual_refresh_used"
  | "account_not_covered"
  | "amount_overflow"
  | "invalid_budget"
  | "bad_query"
  | "not_found";

export interface FinOpsErrorInfo {
  title: string;
  detail?: string;
}

// FINOPS_ERROR_TEXT words the FinOps action failures. A code it does not
// list falls back to the AWS table only for actions that call AWS.
export const FINOPS_ERROR_TEXT: Record<FinOpsErrorCode, FinOpsErrorInfo> = {
  paid_request_cap_reached: { title: "Daily AWS request limit reached", detail: "Try again tomorrow." },
  reserved_for_scheduled_refresh: { title: "Requests kept for the daily refresh", detail: "Try again after it runs." },
  store_unavailable: { title: "Storage is unavailable", detail: "Try again shortly." },
  cost_data_off: { title: "Cost data is off", detail: "Turn it on in AWS settings." },
  cost_period_too_large: { title: "Period too large", detail: "Choose a shorter period." },
  reason_required: { title: "Add a reason" },
  until_invalid: { title: "Pick a valid end date" },
  status_change_not_allowed: { title: "This status can't be changed" },
  already_frozen: { title: "This month's report is already saved" },
  bill_not_closed: { title: "The bill isn't final yet", detail: "Save the report after the 5th." },
  report_not_month: { title: "Pick a whole month" },
  manual_refresh_used: { title: "Today's manual refresh is used", detail: "Try again tomorrow." },
  account_not_covered: { title: "This account isn't in cost data", detail: "Check the account in AWS settings." },
  amount_overflow: { title: "Amount too large", detail: "Enter a smaller amount." },
  invalid_budget: { title: "Check the budget", detail: "Enter a positive amount." },
  bad_query: { title: "Can't show this view", detail: "Reload the page." },
  not_found: { title: "Not found", detail: "It may have been removed." },
};

/** Fallback for FinOps actions that change Versus state only; it never mentions AWS. */
export const FINOPS_LOCAL_FALLBACK: FinOpsErrorInfo = { title: "Could not save", detail: "Try again." };

const FINOPS_ERROR_CODES = new Set<string>(Object.keys(FINOPS_ERROR_TEXT));

/** The FinOps or refresh wording for a known code, or null. */
export function finopsKnownError(error: unknown): FinOpsErrorInfo | null {
  const code = errorCodeOf(error);
  if (code && FINOPS_ERROR_CODES.has(code)) return FINOPS_ERROR_TEXT[code as FinOpsErrorCode];
  if (code === "refresh_in_progress") return AWS_ERROR_TEXT.refresh_in_progress;
  return null;
}

/**
 * Words a FinOps action failure. `aws` actions (the paid drill-down) fall
 * back to the AWS table; `local` actions fall back to a plain "Could not save".
 */
export function finopsErrorFrom(error: unknown, kind: "aws" | "local"): FinOpsErrorInfo {
  return finopsKnownError(error) ?? (kind === "aws" ? awsErrorFrom(error) : FINOPS_LOCAL_FALLBACK);
}

// Account actions (recheck, rename, remove) can fail inside Versus before
// AWS is asked anything; those codes must not read as an AWS failure.
const AWS_ACCOUNT_LOCAL_ERROR_TEXT: Record<string, FinOpsErrorInfo> = {
  storage_unavailable: { title: "Storage is unavailable", detail: "Try again shortly." },
  config_managed: { title: "Set in the config file", detail: "Change it in the config file." },
};

/** Words an AWS account action failure; Versus-side codes never mention AWS. */
export function awsAccountErrorFrom(error: unknown): FinOpsErrorInfo {
  const code = errorCodeOf(error);
  if (code && Object.prototype.hasOwnProperty.call(AWS_ACCOUNT_LOCAL_ERROR_TEXT, code)) {
    return AWS_ACCOUNT_LOCAL_ERROR_TEXT[code];
  }
  return awsErrorFrom(error);
}

// The current contract counts readable/not_used/not_checked as numbers and
// names denials in `denied_services` / `not_on_plan_services`. Older servers
// put arrays (or a bare count) inside `services`, so the normalizer accepts
// that shape and lifts the names to the account, where the view reads them.
type LegacyServiceCounts = AwsServiceCounts & {
  denied?: unknown;
  not_on_plan?: unknown;
  not_checked?: unknown;
};

type LegacyBudget = {
  used_rps?: unknown;
  budget_rps?: unknown;
  max_requests_per_second?: unknown;
  source?: unknown;
};

function asCount(value: unknown): number {
  if (typeof value === "number" && Number.isFinite(value)) {
    return Math.max(0, value);
  }
  return Array.isArray(value) ? value.length : 0;
}

function asStringList(value: unknown): string[] {
  return Array.isArray(value)
    ? value.filter((item): item is string => typeof item === "string" && item.length > 0)
    : [];
}

// A legacy count with no names keeps its size by carrying blank entries; the
// views count the array and only name a non-empty service.
function asServiceNames(primary: unknown, legacy: unknown): string[] {
  const names = asStringList(primary);
  if (names.length > 0) return names;
  const legacyNames = asStringList(legacy);
  if (legacyNames.length > 0) return legacyNames;
  return Array.from({ length: asCount(primary) || asCount(legacy) }, () => "");
}

function normalizeAwsAccount(raw: AwsAccount): AwsAccount {
  const services = (raw.services ?? {}) as LegacyServiceCounts;
  return {
    ...raw,
    services: {
      total: asCount(services.total),
      readable: asCount(services.readable),
      not_used: asCount(services.not_used),
      not_checked: asCount(services.not_checked),
    },
    denied_services: asServiceNames(raw.denied_services, services.denied),
    not_on_plan_services: asServiceNames(
      raw.not_on_plan_services,
      services.not_on_plan,
    ),
    regions: {
      selected: raw.regions?.selected ?? [],
      enabled: asCount(raw.regions?.enabled),
      not_enabled: raw.regions?.not_enabled ?? [],
      status_unknown: raw.regions?.status_unknown ?? [],
      status_read_at: raw.regions?.status_read_at ?? null,
    },
    api_use: {
      used_rps: asCount(raw.api_use?.used_rps),
      budget_rps: asCount(raw.api_use?.budget_rps),
    },
    sync: raw.sync
      ? {
          ...raw.sync,
          units_done: asCount(raw.sync.units_done),
          units_total: asCount(raw.sync.units_total),
          services: (raw.sync.services ?? []).map((sv) => ({
            ...sv,
            units_done: asCount(sv.units_done),
            units_total: asCount(sv.units_total),
            gaps: sv.gaps ?? [],
          })),
        }
      : undefined,
  };
}

function asValueSource(value: unknown): AwsValueSource {
  return value === "config" ? "config" : value === "wizard" ? "wizard" : "default";
}

function normalizeAwsBudget(raw: AwsBudget | LegacyBudget | undefined): AwsBudget | undefined {
  if (!raw) return undefined;
  const legacy = raw as LegacyBudget;
  return {
    used_rps:
      typeof legacy.used_rps === "number" && Number.isFinite(legacy.used_rps)
        ? legacy.used_rps
        : 0,
    budget_rps: asCount(legacy.budget_rps) || asCount(legacy.max_requests_per_second),
    source: asValueSource(legacy.source),
  };
}

function normalizeAwsOptionalData(raw: AwsOptionalData | undefined): AwsOptionalData {
  const out: AwsOptionalData = {};
  for (const [key, entry] of Object.entries(raw ?? {})) {
    if (!entry) continue;
    out[key as AwsOptionalDataKey] = {
      on: asCount(entry.on),
      source: asValueSource(entry.source),
    };
  }
  return out;
}

// A draft probe older than the `error_code` contract carries `reason`; lift it
// so every view only ever reads one field.
function normalizeAwsDraft(raw: AwsConnectDraft): AwsConnectDraft {
  return {
    ...raw,
    services: (raw.services ?? []).map((service) => {
      const legacy = service as AwsDraftService & { reason?: string | null };
      return {
        ...service,
        error_code: service.error_code ?? legacy.reason ?? null,
      };
    }),
  };
}

// The connector-off payload is just `{enabled:false}`. Normalize every
// collection so a page never has to branch on a missing field before it can
// say the connector is off.
export function normalizeAwsSettings(raw: AwsSettings): AwsSettings {
  return {
    ...raw,
    accounts: (raw.accounts ?? []).map(normalizeAwsAccount),
    budget: normalizeAwsBudget(raw.budget),
    optional_data: normalizeAwsOptionalData(raw.optional_data),
    privacy: raw.privacy
      ? {
          ...raw.privacy,
          sent: raw.privacy.sent ?? [],
          never_sent: raw.privacy.never_sent ?? [],
          tag_value_allowlist: raw.privacy.tag_value_allowlist ?? [],
          tag_value_allowlist_source: asValueSource(
            raw.privacy.tag_value_allowlist_source,
          ),
        }
      : {
          sent: [],
          never_sent: [],
          tag_value_allowlist: [],
          tag_value_allowlist_source: "default",
          ai: { enabled: false, provider: "", model: "" },
          self_test: { passing: true, last_run_at: null, leaks_24h: 0 },
        },
    capabilities: raw.capabilities ?? { organizations: false, can_write: false },
  };
}

// ---------------------------------------------------------------------------
// FinOps (/api/admin/aws/finops/*). These types mirror the Go view structs in
// pkg/finops/views.go field for field (JSON tags). Money is integer
// micro-units (*_micros), shares and changes are basis points (*_bp), days
// are "YYYY-MM-DD". Missing data is named (sync, reason, note fields), never
// zero. A disabled source answers 200 with { enabled: false, reason }.
// ---------------------------------------------------------------------------

export type FinOpsDepth = "summary" | "details";
export type FinOpsGroupBy =
  | "service"
  | "account"
  | "account_group"
  | "region"
  | "team"
  | "application"
  | "resource"
  | "cause";

export interface FinOpsDateRange {
  start: string;
  end: string;
}

export interface FinOpsPeriod {
  key: string;
  label: string;
  short: string;
  range: FinOpsDateRange;
  calendar: FinOpsDateRange;
  open: boolean;
  complete_days: number;
}

export interface FinOpsComparison {
  key: string;
  label: string;
  short: string;
  range: FinOpsDateRange;
  available: boolean;
  reason?: string;
  first_full?: string;
}

export interface FinOpsTagStatus {
  key: string;
  active: boolean;
  allowlisted: boolean;
}

export interface FinOpsMissingAccount {
  id: string;
  name: string;
  reason: string;
}

export interface FinOpsCurrencyTotal {
  currency: string;
  amount_micros: number;
}

export interface FinOpsSync {
  last_complete_day: string;
  updated_at?: string;
  partial_days?: string[];
  stale: boolean;
  stale_reason?: string;
  accounts_readable: number;
  accounts_total: number;
  missing_accounts?: FinOpsMissingAccount[];
  skipped_calls?: string[];
  other_currencies?: FinOpsCurrencyTotal[];
  partial: boolean;
  learning: boolean;
  previous_month_open: boolean;
  resource_data: boolean;
  team_tag: FinOpsTagStatus;
  estimated?: string[];
  notes?: string[];
  /** First last-complete day with full detection (while learning). */
  learning_until?: string;
  /** The day the most recent open bill closes. */
  bill_closes_on?: string;
  next_refresh_at?: string;
  /** Set with stale: since when, and the settled days not loaded yet. */
  stale_detail?: { since?: string; days: string[] | null };
}

export interface FinOpsHeader {
  enabled: boolean;
  reason?: string;
  period?: FinOpsPeriod;
  compare?: FinOpsComparison;
  depth?: string;
  currency?: string;
  measure?: string;
  sync?: FinOpsSync;
  links: { ui: string };
  /** The account cost is read through: a management (payer) account or the account itself. */
  cost_source?: FinOpsCostSource;
}

export interface FinOpsCostSource {
  account_id: string;
  /** The account's display name when known. */
  account_name?: string;
  /** management | account */
  kind: string;
  /** With several standalone accounts: how many read their own cost. */
  count?: number;
}

export interface FinOpsDayAmount {
  day: string;
  amount_micros: number;
  partial?: boolean;
}

export interface FinOpsChange {
  base_micros: number;
  change_micros: number;
  change_bp: number;
  direction: "up" | "down" | "same";
  word: string;
}

export interface FinOpsForecast {
  month: string;
  amount_micros: number;
  low_micros?: number;
  high_micros?: number;
  /** provider | estimate | none */
  source: string;
  reason?: string;
}

export interface FinOpsBudget {
  id: string;
  name: string;
  scope: string;
  scope_value?: string;
  monthly_micros: number;
  source: string;
}

export interface FinOpsBudgetLine extends FinOpsBudget {
  read_only: boolean;
  actual_micros: number;
  forecast_micros: number;
  forecast_source: string;
  forecast_diff_micros: number;
  /** on_track | at_risk | over_budget */
  status: string;
  status_word: string;
  estimated?: boolean;
}

export interface FinOpsSavingsTotal {
  monthly_micros: number;
  count: number;
  /** Open commitments, never added to monthly_micros or count. */
  commitment_monthly_micros: number;
  commitment_count: number;
}

export interface FinOpsSummaryBody {
  answer: string;
  total_micros: number;
  change: FinOpsChange | null;
  sparkline: FinOpsDayAmount[] | null;
  forecast: FinOpsForecast;
  budget: FinOpsBudgetLine | null;
  savings: FinOpsSavingsTotal;
  unallocated: { amount_micros: number; share_bp: number };
  meter: { used: number; cap: number };
  /** The scope bar's choices for the period. */
  scope_options: FinOpsScopeOptions;
}

export interface FinOpsScopeOptions {
  accounts: Array<{ id: string; name: string; kind: string }> | null;
  regions: string[] | null;
  teams: string[] | null;
}

export type FinOpsSummaryView = FinOpsHeader & FinOpsSummaryBody;

export interface FinOpsOwner {
  name: string;
  /** tag | account | unallocated */
  rule: string;
  rule_text: string;
  estimated?: boolean;
}

export interface FinOpsWhy {
  /** found | none_found | collectors_pending | account_not_connected */
  state: string;
  text?: string;
}

export interface FinOpsExpected {
  reason: string;
  until: string;
  by: string;
  at: string;
}

export interface FinOpsBridgeRow {
  id: string;
  cause: string;
  label: string;
  amount_micros: number;
  account?: string;
  account_name?: string;
  service?: string;
  service_label?: string;
  usage_type?: string;
  record_type?: string;
  resource_id?: string;
  /** "too_large" when this row's account × service resource lines were too many to read; absent otherwise. */
  resources?: string;
  owner?: FinOpsOwner;
  since?: string;
  increase_id?: string;
  status?: string;
  /** connected | cost_only | payer (bill-level rows: unused Savings Plan, support, credits, tax). */
  account_kind?: string;
  why?: FinOpsWhy;
  lines?: number;
  sentence?: string;
  /** The label without the resource it names; keeps a "(from <date>)" part. Absent on reports frozen before it existed. */
  short_label?: string;
  /** "This row: …" when the row's figure differs from its increase's; not part of `sentence`. Absent on older reports, whose sentence ends with it. */
  row_note?: string;
  expected?: FinOpsExpected;
}

export interface FinOpsColumnRule {
  show: boolean;
  note?: string;
}

export interface FinOpsBridgeBody {
  available: boolean;
  note?: string;
  base_micros: number;
  total_micros: number;
  change_micros: number;
  change_bp: number;
  direction: string;
  rows: FinOpsBridgeRow[] | null;
  other?: FinOpsBridgeRow;
  up_micros: number;
  down_micros: number;
  steady: boolean;
  offset_note?: string;
  steady_note?: string;
  /** Set when resource-level lines were too many to read: rows name no resource, amounts are complete. */
  resource_note?: string;
  min_driver_micros: number;
  owner_column: FinOpsColumnRule;
  account_column: FinOpsColumnRule;
}

export type FinOpsBridgeView = FinOpsHeader & FinOpsBridgeBody;

export interface FinOpsBreakdownOption {
  group_by: string;
  available: boolean;
  /** single_value | dominant_value | no_team_tag | tag_not_active | same_tag | no_groups */
  reason?: string;
  note?: string;
}

export interface FinOpsBreakdownRow {
  key: string;
  label: string;
  amount_micros: number;
  base_micros?: number;
  change_micros?: number;
  share_bp: number;
  owner?: FinOpsOwner;
  estimated?: boolean;
  count?: number;
  inside?: FinOpsBreakdownRow[];
}

export interface FinOpsBreakdownBody {
  group_by: string;
  total_micros: number;
  rows: FinOpsBreakdownRow[] | null;
  options: FinOpsBreakdownOption[] | null;
  default_group_by: string;
}

export type FinOpsBreakdownView = FinOpsHeader & FinOpsBreakdownBody;

export interface FinOpsSuspect {
  /** found | none_found | collectors_pending | account_not_connected */
  state: string;
  summary?: string;
  actor?: string;
  at?: string;
  /** likely | possible */
  confidence?: string;
  /** Likely | Possible */
  confidence_word?: string;
  /** One of several changes that fit equally well (resource-level data off). */
  tied?: boolean;
  ref?: string;
  note?: string;
}

export interface FinOpsIncrease {
  id: string;
  title: string;
  sentence: string;
  account: string;
  account_name: string;
  account_kind?: string;
  service: string;
  service_label: string;
  usage_type?: string;
  started_on: string;
  daily_before_micros: number;
  daily_now_micros: number;
  monthly_impact_micros: number;
  period_change_micros: number;
  /** The amount the title and sentence state; 0 when they state none. */
  stated_change_micros: number;
  cause: string;
  owner: FinOpsOwner;
  suspect_change: FinOpsSuspect;
  /** Up to three ranked candidate changes; the first is suspect_change. */
  suspects: FinOpsSuspect[] | null;
  /** The alert sent for the increase (acknowledgement is not reported back). */
  alert?: { channel: string; sent_at: string };
  status: string;
  expected?: FinOpsExpected;
  alerted_at?: string;
  resolved_on?: string;
}

export interface FinOpsIncreasesView extends FinOpsHeader {
  status: string;
  items: FinOpsIncrease[] | null;
  learning: boolean;
  learning_note?: string;
}

export interface FinOpsCauseNode {
  usage_type: string;
  label: string;
  amount_micros: number;
  resources?: Array<{ id: string; amount_micros: number }>;
  /** by_change: each resource's own increase; by_cost: a share of the increase by what it billed */
  split?: "by_change" | "by_cost";
  /** resource detail covers the baseline and no single resource accounts for the increase */
  no_resource_change?: boolean;
}

export interface FinOpsUsageSignal {
  label: string;
  before_micros: number;
  after_micros: number;
  unit: string;
}

export interface FinOpsGuide {
  steps?: string[];
  console_path?: string;
  snippet?: string;
  doc_url?: string;
}

export interface FinOpsSaving {
  id: string;
  kind: string;
  title: string;
  monthly_micros: number;
  /** minutes | hours | days */
  effort: string;
  /** none | low | needs_testing */
  risk: string;
  account?: string;
  region?: string;
  resource_ids?: string[];
  team?: string;
  guide?: FinOpsGuide;
  /** Where monthly_micros comes from: billed | provider | list_price. */
  basis?: string;
  /** monthly_micros is an upper bound ("up to"). */
  up_to?: boolean;
  /** Resources the item covers. */
  count?: number;
  /** Other actions on the same resource; never added to totals. */
  alternatives?: Array<{ kind: string; title: string; monthly_micros: number; basis?: string }>;
  /** A commitment priced on today's usage, before other savings; outside the total. */
  before_other_savings?: boolean;
  line: string;
  owner: FinOpsOwner;
  /** open | dismissed */
  status: string;
  dismissed?: { dismissed: boolean; reason?: string; by?: string; at?: string };
}

export interface FinOpsStatusEvent {
  at: string;
  by: string;
  from: string;
  to: string;
  reason?: string;
  until?: string;
}

export interface FinOpsIncreaseDetailView extends FinOpsHeader {
  increase: FinOpsIncrease;
  series: FinOpsDayAmount[] | null;
  cause_tree: FinOpsCauseNode[] | null;
  /** available | off (turned off in the provider) | pending (not read yet) | not_read (not read for this increase) | too_large (resources not named; amounts complete) */
  resource_data: string;
  resource_note?: string;
  usage_signal: FinOpsUsageSignal | null;
  related_savings: FinOpsSaving[] | null;
  history: FinOpsStatusEvent[] | null;
}

export interface FinOpsSavingsView extends FinOpsHeader {
  total: FinOpsSavingsTotal;
  items: FinOpsSaving[] | null;
  /** Savings checks that could not run; named, never $0. */
  gaps: Array<{ check: string; reason: string }> | null;
}

export interface FinOpsAccountRow {
  id: string;
  name: string;
  /** connected | cost_only */
  kind: string;
  /** ok | not_readable | new | closed */
  status: string;
  error_code?: string;
  group?: string;
  cost_micros: number;
  change_micros: number | null;
  top_driver: { label: string; amount_micros: number } | null;
  top_team?: string;
  top_team_estimated?: boolean;
  sparkline_micros: number[] | null;
  first_cost?: string;
  closed_on?: string;
}

export interface FinOpsAccountGroupRow {
  name: string;
  cost_micros: number;
  change_micros: number | null;
  count: number;
}

export interface FinOpsAccountsView extends FinOpsHeader {
  total_micros: number;
  accounts: FinOpsAccountRow[] | null;
  groups: FinOpsAccountGroupRow[] | null;
}

export interface FinOpsFrozen {
  at: string;
  by: string;
}

export interface FinOpsReportView extends FinOpsHeader {
  generated_at: string;
  frozen: FinOpsFrozen | null;
  /** False before the bill closes; freeze_note says why. */
  can_freeze: boolean;
  freeze_note?: string;
  /** True while the provider may still change the month's numbers. */
  not_final: boolean;
  summary: FinOpsSummaryBody;
  bridge: FinOpsBridgeBody;
  spend_by_service: FinOpsBreakdownRow[] | null;
  spend_by_account: FinOpsBreakdownRow[] | null;
  /** Null unless team tags split the cost. */
  spend_by_team: FinOpsBreakdownRow[] | null;
  savings: { total: FinOpsSavingsTotal; top: FinOpsSaving[] | null };
  notes: {
    expected: FinOpsIncrease[] | null;
    coverage: { accounts: string; last_complete_day: string; measure_label: string };
    missing: string[] | null;
  };
  copy_summary: string;
}

export interface FinOpsReportRef {
  month: string;
  frozen: FinOpsFrozen;
  /** Left out for a caller limited to some accounts. */
  total_micros?: number;
}

/** Tables the CSV export can write. */
export type FinOpsCsvTable = "breakdown" | "increases" | "savings";

/** Query parameters shared by the FinOps read routes. */
export interface FinOpsQuery {
  period?: string;
  compare?: string;
  accounts?: string[];
  regions?: string[];
  teams?: string[];
  group_by?: FinOpsGroupBy;
  depth?: FinOpsDepth;
}

export function finopsQueryString(q: FinOpsQuery): string {
  const p = new URLSearchParams();
  if (q.period) p.set("period", q.period);
  if (q.compare) p.set("compare", q.compare);
  if (q.accounts?.length) p.set("accounts", q.accounts.join(","));
  if (q.regions?.length) p.set("regions", q.regions.join(","));
  if (q.teams?.length) p.set("teams", q.teams.join(","));
  if (q.group_by) p.set("group_by", q.group_by);
  if (q.depth) p.set("depth", q.depth);
  const s = p.toString();
  return s ? `?${s}` : "";
}

const FINOPS = "/api/admin/aws/finops";

/** Download URL of the CSV export with the active filters. */
export function finopsExportCsvUrl(q: FinOpsQuery, table: FinOpsCsvTable = "breakdown"): string {
  const qs = finopsQueryString(q);
  return `${FINOPS}/export.csv${qs ? `${qs}&` : "?"}table=${table}`;
}

const finopsApi = {
  finopsSummary: (q: FinOpsQuery = {}) =>
    request<FinOpsSummaryView>(`${FINOPS}/summary${finopsQueryString(q)}`),
  finopsBridge: (q: FinOpsQuery = {}) =>
    request<FinOpsBridgeView>(`${FINOPS}/bridge${finopsQueryString(q)}`),
  finopsBreakdown: (q: FinOpsQuery = {}) =>
    request<FinOpsBreakdownView>(`${FINOPS}/breakdown${finopsQueryString(q)}`),
  finopsSavings: (q: FinOpsQuery = {}) =>
    request<FinOpsSavingsView>(`${FINOPS}/savings${finopsQueryString(q)}`),
  finopsIncrease: (id: string, q: FinOpsQuery = {}) =>
    request<FinOpsIncreaseDetailView>(
      `${FINOPS}/increases/${encodeURIComponent(id)}${finopsQueryString(q)}`,
    ),
  finopsAccounts: (q: FinOpsQuery = {}) =>
    request<FinOpsAccountsView>(`${FINOPS}/accounts${finopsQueryString(q)}`),
  finopsReport: (q: FinOpsQuery = {}) =>
    request<FinOpsReportView>(`${FINOPS}/report${finopsQueryString(q)}`),
  /** Freeze a closed month as the monthly report. */
  finopsFreezeReport: (month: string) =>
    request<FinOpsReportView>(`${FINOPS}/reports`, {
      method: "POST",
      body: JSON.stringify({ month }),
    }),
  /**
   * Paid: reads one account and AWS service by usage type and team tag
   * (one request, more for extra pages; cached for the day).
   */
  finopsDrillDown: (body: { account: string; service: string }) =>
    request<{ drilled: boolean }>(`${FINOPS}/drilldown`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
  /** Dismiss a saving with a reason; it leaves the list and the total. Changes nothing in AWS. */
  finopsDismissSaving: (id: string, reason: string) =>
    request<{ dismissed: boolean }>(`${FINOPS}/savings/${encodeURIComponent(id)}/dismiss`, {
      method: "POST",
      body: JSON.stringify({ reason }),
    }),
  /** Mark an increase expected (reason and an end date within 90 days) or open again. */
  finopsSetIncreaseStatus: (
    id: string,
    body: { status: "expected"; reason: string; until: string } | { status: "open" },
  ) =>
    request<FinOpsIncrease>(`${FINOPS}/increases/${encodeURIComponent(id)}/status`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
};

const awsSettingsApi = {
  awsSettings: () =>
    request<AwsSettings>("/api/admin/aws/settings").then(normalizeAwsSettings),

  createAwsDraft: (body: { method: AwsConnectMethod }) =>
    request<AwsConnectDraft>("/api/admin/aws/connect/drafts", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  // The full ExternalId is only handed out to admins through this audited
  // endpoint; the settings payload always carries the masked form.
  revealAwsExternalId: (draftId: string) =>
    request<{ external_id: string }>(
      `/api/admin/aws/connect/drafts/${encodeURIComponent(draftId)}/external-id`,
    ).then((r) => r.external_id),

  verifyAwsDraft: (draftId: string, body: { role_arn: string }) =>
    request<{ probe_id: string }>(
      `/api/admin/aws/connect/drafts/${encodeURIComponent(draftId)}/verify`,
      { method: "POST", body: JSON.stringify(body) },
    ),

  awsDraft: (draftId: string) =>
    request<AwsConnectDraft>(
      `/api/admin/aws/connect/drafts/${encodeURIComponent(draftId)}`,
    ).then(normalizeAwsDraft),

  discoverAwsRegions: (draftId: string) =>
    request<AwsRegionOption[]>(
      `/api/admin/aws/connect/drafts/${encodeURIComponent(draftId)}/regions`,
      { method: "POST" },
    ),

  createAwsAccount: (body: {
    draft_id: string;
    display_name: string;
    regions: string[];
  }) =>
    request<AwsAccount>("/api/admin/aws/accounts", {
      method: "POST",
      body: JSON.stringify(body),
    }).then(normalizeAwsAccount),

  updateAwsAccount: (
    accountId: string,
    body: { display_name?: string; regions?: string[] },
  ) =>
    request<AwsAccount>(`/api/admin/aws/accounts/${encodeURIComponent(accountId)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }).then(normalizeAwsAccount),

  // The account is gone on success. `purge: "pending"` means its cost data
  // is cleared at the next cost refresh rather than right away.
  deleteAwsAccount: (accountId: string) =>
    request<AwsAccountRemoval | undefined>(
      `/api/admin/aws/accounts/${encodeURIComponent(accountId)}`,
      { method: "DELETE" },
    ),

  recheckAwsAccount: (accountId: string) =>
    request<void>(
      `/api/admin/aws/accounts/${encodeURIComponent(accountId)}/recheck`,
      { method: "POST" },
    ),

  updateAwsOptions: (body: {
    optional_data?: Partial<Record<AwsOptionalDataKey, boolean>>;
    max_requests_per_second?: number;
  }) =>
    request<AwsSettings>("/api/admin/aws/settings/options", {
      method: "PUT",
      body: JSON.stringify(body),
    }),

  updateAwsPrivacy: (body: { tag_value_allowlist: string[] }) =>
    request<AwsSettings>("/api/admin/aws/settings/privacy", {
      method: "PUT",
      body: JSON.stringify(body),
    }),
};

// AWS Changes (/api/admin/aws/changes). Read-only; the types and query
// strings live in ./awsChanges with the page's presentation rules.
const AWS_CHANGES = "/api/admin/aws/changes";

const awsChangesApi = {
  awsChanges: (q: ChangesQuery = {}) =>
    request<ChangesView>(`${AWS_CHANGES}${changesQueryString(q)}`),
  awsChangesGroup: (id: string, cursor?: string | null, limit?: number) =>
    request<ChangesGroupPage>(`${AWS_CHANGES}/groups/${encodeURIComponent(id)}${groupQueryString(cursor, limit)}`),
  awsChangesCompare: (q: CompareQuery) =>
    request<CompareView>(`${AWS_CHANGES}/compare${compareQueryString(q)}`),
  /** The signed-in user's service filter; the server answers `["rds","iam"]` when none is saved. */
  awsChangesPreferences: () => request<ChangesPreferences>(`${AWS_CHANGES}/preferences`),
  saveAwsChangesPreferences: (prefs: ChangesPreferences) =>
    request<ChangesPreferences>(`${AWS_CHANGES}/preferences`, { method: "PUT", body: JSON.stringify({ services: prefs.services }) }),
  /**
   * The same save, sent while the page reloads or closes. `keepalive` lets
   * the request outlive the page (sendBeacon can only POST); the headers and
   * cookie handling match `request`.
   */
  saveAwsChangesPreferencesOnUnload: async (prefs: ChangesPreferences): Promise<void> => {
    const res = await fetch(`${API_BASE}${AWS_CHANGES}/preferences`, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ services: prefs.services }),
      credentials: "same-origin",
      cache: "no-store",
      keepalive: true,
    });
    if (!res.ok) throw new ApiError(res.status, `HTTP ${res.status}`);
  },
};

// AWS estate reads (/api/admin/aws/overview, topology, coverage, the
// collection cost) and the two Topology writes: group corrections and
// account labels. Types and wording live in ./awsEstate.
const awsEstateApi = {
  awsOverview: (q: { account?: string; region?: string } = {}) =>
    request<OverviewView>(`/api/admin/aws/overview${scopeQueryString(q)}`),
  awsTopologySearch: (q: { q: string; account?: string; region?: string }) => {
    const p = new URLSearchParams({ q: q.q });
    if (q.account) p.set("account", q.account);
    if (q.region) p.set("region", q.region);
    return request<SearchResult>(`/api/admin/aws/topology/search?${p.toString()}`);
  },
  awsTopology: (q: TopologyQuery) =>
    request<TopologyView>(`/api/admin/aws/topology${topologyQueryString(q)}`),
  awsCoverage: (q: { account?: string; region?: string } = {}) =>
    request<CoverageView>(`/api/admin/aws/coverage${scopeQueryString(q)}`),
  /** One page of the resource list; `query` is built by `resourcesApiQuery`. */
  awsResources: (query: string) => request<ResourceListView>(`${RESOURCES_PATH}?${query}`),
  awsCollectionCost: () => request<CollectionCostView>("/api/admin/aws/settings/cost"),
  awsGroupCorrections: (accountId?: string) =>
    request<GroupCorrectionsView>(
      `/api/admin/aws/groups/corrections${accountId ? `?account_id=${encodeURIComponent(accountId)}` : ""}`,
    ),
  saveAwsGroupCorrection: (body: GroupCorrectionRequest) =>
    request<{ correction: GroupCorrection }>("/api/admin/aws/groups/corrections", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  deleteAwsGroupCorrection: (key: { account_id: string; kind: string; group_id?: string; member_arn?: string }) => {
    const p = new URLSearchParams({ account_id: key.account_id, kind: key.kind });
    if (key.group_id) p.set("group_id", key.group_id);
    if (key.member_arn) p.set("member_arn", key.member_arn);
    return request<void>(`/api/admin/aws/groups/corrections?${p.toString()}`, { method: "DELETE" });
  },
  awsAccountLabels: () => request<AccountLabelsView>("/api/admin/aws/accounts/labels"),
  saveAwsAccountLabel: (accountId: string, body: { label: "known"; name: string }) =>
    request<{ label: AccountLabelEntry }>(`/api/admin/aws/accounts/labels/${encodeURIComponent(accountId)}`, {
      method: "PUT",
      body: JSON.stringify(body),
    }),
};

/** A kept judgement on the Coverage page; defined beside the coverage view. */
export type { CoverageNote };

// AWS issues (/api/admin/aws/issues): the queue, one issue with its
// events, the report, and the writes (acknowledge, reject, reopen, bulk
// reject) that need infrastructure:issues:write. Types follow the server's
// JSON. Reasons and every other user-written text are plain text: render
// them as text, never as markup.

export type AwsIssueKind = "reliability" | "security";
export type AwsIssueState = "open" | "acknowledged" | "rejected" | "resolved" | "regressed";
export type AwsIssueConfirm = "confirmed" | "cant_confirm";
export type AwsEvidenceStatus = "proven" | "assumed" | "not_read";

export interface AwsIssueEvidence {
  text: string;
  status: AwsEvidenceStatus;
  /** Why the link is assumed or not read. */
  reason?: string;
  source?: string;
  as_of?: string;
}

/** One thing to do: a console path or a command the user runs. */
export interface AwsIssueStep {
  text: string;
  console?: string;
  command?: string;
}

/** The likely-cause lookup's answer: found, none, start_unknown or incomplete. */
export interface AwsIssueCause {
  status: string;
  text?: string;
  change?: string;
  resource?: string;
  actor?: string;
  at?: string;
  checked?: string;
}

export interface AwsIssueRejection {
  /** User-written plain text. */
  reason: string;
  by: string;
  at: string;
  /** YYYY-MM-DD; empty keeps the rejection until the evidence or severity changes. */
  review_on?: string;
  severity_at_reject?: IssueSeverity;
}

export interface AwsIssue {
  id: string;
  rule: string;
  kind: AwsIssueKind;
  severity: IssueSeverity;
  tier: IssueTier;
  account: string;
  region?: string;
  /** The stable owner: an ARN, or a key naming the account. */
  owner: string;
  group_id?: string;
  title: string;
  state: AwsIssueState;
  confirm: AwsIssueConfirm;
  since?: string;
  since_known: boolean;
  first_seen: string;
  opened_at: string;
  resolved_at?: string;
  rejection?: AwsIssueRejection;
  evidence?: AwsIssueEvidence[];
  cause?: AwsIssueCause;
  steps?: AwsIssueStep[];
  hygiene_count?: number;
  version: number;
  updated_at: string;
  /** The short place in words ("cluster ci-eks", "the account"); empty when not known. */
  where?: string;
  /** The account's display name, when one is known. */
  account_name?: string;
}

export interface AwsIssueSummary {
  open: number;
  critical: number;
  high: number;
  worth_a_look: number;
  accounts_read: number;
  accounts_total: number;
  rejected_count: number;
}

export interface AwsIssueNotAssessed {
  account: string;
  /** `add` lists the IAM actions that would let the rule be assessed. */
  not_assessed: Array<{
    rule: string;
    region?: string;
    missing: string[];
    add?: string[];
    /** What to do in words, when adding the permission alone is not enough. Plain text. */
    fix?: string;
  }> | null;
  /** What assessed rules left unjudged on purpose, one plain-text line each. They name no permission to add. */
  notes?: Array<{ rule: string; note: string }>;
}

/** One page of the queue. A null or absent `next_cursor` means this is the last page. */
export interface AwsIssuesPage {
  enabled: boolean;
  summary?: AwsIssueSummary;
  warning?: { not_read: number } | null;
  items?: AwsIssue[];
  rejected_count?: number;
  not_assessed?: AwsIssueNotAssessed[];
  next_cursor?: string | null;
  /** The Regions with at least one issue, whatever the filters. */
  regions?: string[];
  /**
   * How many issues the whole filter holds (tab, severity, State, accounts,
   * Regions and search), counted in the same read as the page.
   */
  total: number;
}

export interface AwsIssueEvent {
  issue_id: string;
  seq?: number;
  at: string;
  kind: string;
  actor?: string;
  /** Why; for a rejection the user's reason. Plain text. */
  detail?: string;
}

export interface AwsIssueDetail {
  enabled?: boolean;
  issue: AwsIssue;
  events: AwsIssueEvent[];
  impact: { account: string; region?: string; owner: string; group_id?: string };
}

export interface AwsIssuesQuery {
  kind?: string;
  severity?: string;
  account?: string;
  region?: string;
  state?: string;
  group?: string;
  tier?: string;
  /** Search over title, owner ARN and account name, at most 128 characters. Not applied to the summary. */
  q?: string;
  /** Exactly one resource's issues: its whole ARN. */
  owner?: string;
  limit?: number;
  cursor?: string;
}

export interface AwsIssueReportRow {
  id: string;
  severity: IssueSeverity;
  kind: AwsIssueKind;
  title: string;
  account: string;
  region?: string;
  owner: string;
  state: AwsIssueState;
  confirm: AwsIssueConfirm;
  since?: string;
  since_text: string;
  where?: string;
  account_name?: string;
  likely_cause?: string;
  steps?: AwsIssueStep[];
  rejection?: AwsIssueRejection;
}

export interface AwsIssueReport {
  /** Absent on a report; false when the AWS connector is off. */
  enabled?: boolean;
  filters: Partial<Record<"kind" | "severity" | "account" | "state" | "group" | "region" | "tier" | "q", string>>;
  as_of: string;
  summary: AwsIssueSummary;
  warning: { not_read: number } | null;
  not_read: CoverageRow[];
  sections: { act_now: AwsIssueReportRow[]; worth_a_look: AwsIssueReportRow[]; rejected: AwsIssueReportRow[] };
  rows: number;
  included: number;
  capped: boolean;
  capped_text?: string;
}

export interface AwsIssueBulkResult {
  id: string;
  /** rejected, already_rejected, not_found or conflict. */
  result: string;
}

/** The most issues one bulk reject may name. */
export const AWS_ISSUES_BULK_MAX = 200;

export function awsIssuesQueryString(q: AwsIssuesQuery): string {
  const p = new URLSearchParams();
  for (const k of ["kind", "severity", "account", "region", "state", "group", "tier", "q", "owner", "cursor"] as const) {
    const v = q[k];
    if (v) p.set(k, v);
  }
  if (q.limit) p.set("limit", String(q.limit));
  const qs = p.toString();
  return qs ? `?${qs}` : "";
}

const AWS_ISSUES = "/api/admin/aws/issues";
const issuePath = (id: string) => `${AWS_ISSUES}/${encodeURIComponent(id)}`;

const awsIssuesApi = {
  awsIssues: (q: AwsIssuesQuery = {}) => request<AwsIssuesPage>(`${AWS_ISSUES}${awsIssuesQueryString(q)}`),
  awsIssue: (id: string) => request<AwsIssueDetail>(issuePath(id)),
  awsIssuesReport: (q: AwsIssuesQuery = {}) =>
    request<AwsIssueReport>(`${AWS_ISSUES}/report${awsIssuesQueryString({ ...q, limit: undefined, cursor: undefined })}`),
  awsIssueAcknowledge: (id: string) => request<{ issue: AwsIssue }>(`${issuePath(id)}/acknowledge`, { method: "POST" }),
  awsIssueReject: (id: string, body: { reason: string; review_on?: string }) =>
    request<{ issue: AwsIssue }>(`${issuePath(id)}/reject`, { method: "POST", body: JSON.stringify(body) }),
  awsIssueReopen: (id: string) => request<{ issue: AwsIssue }>(`${issuePath(id)}/reopen`, { method: "POST" }),
  awsIssuesReject: (body: { ids: string[]; reason: string; review_on?: string }) =>
    request<{ results: AwsIssueBulkResult[] }>(`${AWS_ISSUES}/reject`, { method: "POST", body: JSON.stringify(body) }),
};

export const api = {
  ...agentCapabilitiesApi,
  ...awsIssuesApi,
  ...awsSettingsApi,
  ...awsChangesApi,
  ...awsEstateApi,
  ...finopsApi,
  ...createKubernetesApi(),
  kubernetesClusters: async () => normalizeKubernetesClusters(await request<Partial<KubernetesClusters> | null>("/api/admin/kubernetes/clusters")),
  /**
   * The cluster-wide sync report for one named cluster, for surfaces that show
   * several clusters at once and therefore cannot use the scoped client.
   */
  kubernetesClusterSyncHealth: (cluster: string) => request<KubernetesSyncHealthReport>(kubernetesClusterPath("/api/admin/kubernetes/sync", cluster)),
  status: () => request<Status>("/api/agent/status"),
  listPatterns: () =>
    request<{ patterns: Pattern[] }>("/api/agent/patterns").then(
      (r) => r.patterns ?? [],
    ),
  // listPatternsIndex is the Patterns-page variant: it returns one bounded page
  // of learned patterns PLUS the whole-set total in a single request, so the
  // first render is fast on a large catalog. Pass `offset` to load the next
  // chunk; the response's `next_offset` is where to resume (null at the end).
  // `pageSize` overrides the server default; `q` filters by template/id/service.
  // `sort` and `dir` order the whole set on the server (default count, desc;
  // ties break on id), so every page continues the same order.
  listPatternsIndex: (opts?: {
    offset?: number;
    pageSize?: number;
    page?: number;
    q?: string;
    sort?: "count" | "last_seen";
    dir?: "asc" | "desc";
  }) => {
    const p = new URLSearchParams();
    if (opts?.offset) p.set("offset", String(opts.offset));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.q) p.set("q", opts.q);
    if (opts?.sort) p.set("sort", opts.sort);
    if (opts?.dir) p.set("dir", opts.dir);
    const qs = p.toString();
    return request<PatternIndex>(
      `/api/agent/patterns${qs ? `?${qs}` : ""}`,
    );
  },
  getPattern: (id: string) => request<Pattern>(`/api/agent/patterns/${id}`),
  updatePattern: (id: string, body: { verdict?: string; tags?: string[] }) =>
    request<Pattern>(`/api/agent/patterns/${id}`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
  deletePattern: (id: string) =>
    request<void>(`/api/agent/patterns/${id}`, { method: "DELETE" }),
  // clearPatterns wipes every learned log pattern (and resets the drain miner)
  // so the agent relearns log patterns from scratch. Discovered services are
  // left intact — that is a separate clearServices action.
  clearPatterns: () =>
    request<{ ok: boolean; patterns: number }>("/api/agent/patterns", {
      method: "DELETE",
    }),
  // clearServices wipes every discovered/manual service so the agent
  // re-discovers services from scratch. Learned log patterns are left intact.
  clearServices: () =>
    request<{ ok: boolean; services: number }>("/api/agent/services", {
      method: "DELETE",
    }),

  // listBaselines reads the Enterprise learned metric/trace baselines. It
  // does NOT swallow errors: an ApiError with status 403 (unlicensed) or 404
  // (OSS binary — endpoint absent) is how the page knows to render the locked
  // upsell state instead of a table.
  listBaselines: (params?: { type?: "metric" | "trace"; confident?: boolean }) => {
    const qs = new URLSearchParams();
    if (params?.type) qs.set("type", params.type);
    if (params?.confident) qs.set("confident", "true");
    const suffix = qs.toString() ? `?${qs.toString()}` : "";
    // A community binary has no baselines route; once the deployment probe
    // has said so, answer with the same status instead of a request that 404s.
    const community = knownCommunityDeploymentStatus();
    if (community !== null) {
      return Promise.reject(new ApiError(community, "Enterprise feature not available", null));
    }
    return request<BaselinesResponse>(`/api/agent/baselines${suffix}`);
  },

  // listSLORecommendations reads the Enterprise SLI/SLO auto-define output. Like
  // listBaselines it does NOT swallow errors: a 403 (unlicensed) or 404 (OSS
  // binary — endpoint absent) tells the page to render the locked upsell state.
  // The response carries an AI-gate status so the page can show a clear OFF
  // reason when AI is disabled.
  listSLORecommendations: () =>
    request<SLORecommendationsResponse>("/api/agent/slo-recommendations"),

  // SLI/SLO auto-define cadence (Enterprise, RBAC runtime:manage). These ride
  // the SSO session cookie via sessionRequest; the org and role are derived
  // from the session server-side. A non-admin session is 403'd (fail-closed),
  // a below-floor / unparseable cadence is 400'd.
  getSLOAutodefineConfig: () =>
    sessionRequest<SLOAutodefineConfig>(
      "/enterprise/api/agent/slo-autodefine/config",
    ),
  setSLOAutodefineConfig: (cadence: string) =>
    sessionRequest<SLOAutodefineConfig>(
      "/enterprise/api/agent/slo-autodefine/config",
      { method: "PUT", body: JSON.stringify({ cadence }) },
    ),
  // setSLOAutodefineEnabled flips the per-org feature toggle. Enabling is
  // server-validated against the AI hard gate (422 ai_required when AI is off /
  // no key); disabling is always allowed.
  setSLOAutodefineEnabled: (enabled: boolean) =>
    sessionRequest<SLOAutodefineConfig>(
      "/enterprise/api/agent/slo-autodefine/config",
      { method: "PUT", body: JSON.stringify({ enabled }) },
    ),

  // adoptSLORecommendation adopts one recommended objective for a service: the
  // platform starts tracking it and raises a burn-rate alert when the error
  // budget is at risk. Enterprise + RBAC-gated like the cadence config, so it
  // rides the SSO session cookie.
  adoptSLORecommendation: (service: string, sli: string) =>
    sessionRequest<SLOAdoptResponse>(
      `/enterprise/api/agent/slo/recommendations/${encodeURIComponent(service)}/adopt`,
      { method: "POST", body: JSON.stringify({ sli }) },
    ),

  // unadoptSLORecommendation reverts the service to the platform's
  // auto-derived objective. `type` names which of the two independent
  // objectives to revert; omitted means availability, matching the server's
  // default. 409 not_adopted (nothing was adopted) and 422 cannot_revert (no
  // observed attainment to re-derive from) both arrive as an ApiError carrying
  // the server's plain-language message.
  unadoptSLORecommendation: (service: string, type?: "latency") =>
    sessionRequest<SLOAdoptResponse>(
      `/enterprise/api/agent/slo/recommendations/${encodeURIComponent(service)}/adopt${
        type ? `?type=${encodeURIComponent(type)}` : ""
      }`,
      { method: "DELETE" },
    ),

  // Alert fatigue config + fingerprint review (Enterprise, RBAC
  // runtime:manage). These ride the SSO session cookie via sessionRequest; the
  // org and role are derived server-side. Community / unlicensed → 403 (the
  // page gates upfront on the effective role and never issues these). The PUT
  // is write-through (the interceptor picks up the change immediately); the
  // full config body is sent every write so a partial edit never clears a
  // sibling field.
  getAlertFatigueConfig: () =>
    sessionRequest<AlertFatigueConfig>("/enterprise/api/alert-fatigue/config"),
  setAlertFatigueConfig: (cfg: Partial<AlertFatigueConfig>) =>
    sessionRequest<AlertFatigueConfig>("/enterprise/api/alert-fatigue/config", {
      method: "PUT",
      body: JSON.stringify(cfg),
    }),
  // listAlertFatigueFingerprints reads one page of the review table. `status`
  // filters by review state (omit for all listable rows, see
  // AlertFatigueListFilter); passing `tracking` lists the still-paging rows the
  // operator can suppress from the Tracking tab, and `unreachable` is the only
  // view that returns dead keys (400 on an older server).
  // `service` is an optional exact-match filter applied WITHIN the active status
  // (used by the top-noisy drill-down). `sort` (last_seen default /
  // repeat_count / priority) and `dir` (asc / desc, default desc) drive the
  // server-side ordering; an unknown sort is 400. Paged with page/page_size; the
  // response carries the whole-set `total`.
  listAlertFatigueFingerprints: (opts?: {
    status?: string;
    service?: string;
    sort?: AlertFatigueSort;
    dir?: AlertFatigueSortDir;
    page?: number;
    pageSize?: number;
  }) => {
    const p = new URLSearchParams();
    if (opts?.status) p.set("status", opts.status);
    if (opts?.service) p.set("service", opts.service);
    if (opts?.sort) p.set("sort", opts.sort);
    if (opts?.dir) p.set("dir", opts.dir);
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    const qs = p.toString();
    return sessionRequest<AlertFatigueFindingsResponse>(
      `/enterprise/api/alert-fatigue/fingerprints${qs ? `?${qs}` : ""}`,
    );
  },
  // confirmAlertFatigueFingerprint marks a fingerprint as spam (status →
  // fatigued); reclaimAlertFatigueFingerprint marks it NOT spam (status →
  // reclaimed, pages forever). Both 404 when the id is not this org's, and 409
  // with `{ error, unreachable: true }` when the row is a dead key — the write
  // is refused rather than silently applied to something nothing can match.
  confirmAlertFatigueFingerprint: (id: string) =>
    sessionRequest<AlertFatigueFinding>(
      `/enterprise/api/alert-fatigue/fingerprints/${encodeURIComponent(id)}/confirm`,
      { method: "POST" },
    ),
  reclaimAlertFatigueFingerprint: (id: string) =>
    sessionRequest<AlertFatigueFinding>(
      `/enterprise/api/alert-fatigue/fingerprints/${encodeURIComponent(id)}/reclaim`,
      { method: "POST" },
    ),

  // Fatigue channel (Enterprise, RBAC runtime:manage). The GET returns a MASKED
  // view (channel type, enable flag, per-field set/hint) — NEVER a raw secret.
  // The PUT sets the channel fatigued alerts are sent to: a blank/omitted secret
  // preserves the stored one (write-only), so an operator can toggle enable or
  // edit a routing field without resubmitting the token. DELETE clears the
  // channel, so fatigued alerts are suppressed again. All three 503 on a
  // non-Postgres backend.
  getAlertFatigueCustomChannel: () =>
    sessionRequest<AlertFatigueCustomChannel>(
      "/enterprise/api/alert-fatigue/custom-channel",
    ),
  setAlertFatigueCustomChannel: (body: AlertFatigueCustomChannelPut) =>
    sessionRequest<AlertFatigueCustomChannel>(
      "/enterprise/api/alert-fatigue/custom-channel",
      { method: "PUT", body: JSON.stringify(body) },
    ),
  deleteAlertFatigueCustomChannel: () =>
    sessionRequest<{ cleared: boolean }>(
      "/enterprise/api/alert-fatigue/custom-channel",
      { method: "DELETE" },
    ),

  // getAlertFatigueAnalytics reads the per-org noise read-model over the given
  // window (7d default, 30d optional). Read-only; every figure is org-scoped.
  getAlertFatigueAnalytics: (window?: "7d" | "30d") =>
    sessionRequest<AlertFatigueAnalytics>(
      `/enterprise/api/alert-fatigue/analytics${window ? `?window=${window}` : ""}`,
    ),

  // Correlation (same-service grouping). GET/PUT the config; the PUT is
  // write-through and takes effect on the next emit. The full config is sent so
  // a partial edit never clears a sibling. Groups + members are read-only.
  getAlertFatigueCorrelation: () =>
    sessionRequest<AlertFatigueCorrelationConfig>(
      "/enterprise/api/alert-fatigue/correlation",
    ),
  setAlertFatigueCorrelation: (body: {
    correlation_enabled?: boolean;
    correlation_window_seconds?: number;
  }) =>
    sessionRequest<AlertFatigueCorrelationConfig>(
      "/enterprise/api/alert-fatigue/correlation",
      { method: "PUT", body: JSON.stringify(body) },
    ),
  listAlertFatigueCorrelationGroups: (opts?: {
    page?: number;
    pageSize?: number;
  }) => {
    const p = new URLSearchParams();
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    const qs = p.toString();
    return sessionRequest<AlertFatigueCorrelationGroupsResponse>(
      `/enterprise/api/alert-fatigue/correlation/groups${qs ? `?${qs}` : ""}`,
    );
  },
  listAlertFatigueCorrelationMembers: (groupId: number) =>
    sessionRequest<AlertFatigueCorrelationMembersResponse>(
      `/enterprise/api/alert-fatigue/correlation/groups/${encodeURIComponent(
        String(groupId),
      )}/members`,
    ),

  // Dependency-aware suppression. GET/PUT the config (write-through); the edge
  // map is CRUD (add/remove); holds are the read-only reviewable held symptoms.
  getAlertFatigueDependency: () =>
    sessionRequest<AlertFatigueDependencyConfig>(
      "/enterprise/api/alert-fatigue/dependencies",
    ),
  setAlertFatigueDependency: (body: {
    dependency_suppress_enabled?: boolean;
    dependency_lookback_seconds?: number;
  }) =>
    sessionRequest<AlertFatigueDependencyConfig>(
      "/enterprise/api/alert-fatigue/dependencies",
      { method: "PUT", body: JSON.stringify(body) },
    ),
  listAlertFatigueDependencyEdges: (opts?: {
    page?: number;
    pageSize?: number;
  }) => {
    const p = new URLSearchParams();
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    const qs = p.toString();
    return sessionRequest<AlertFatigueDependencyEdgesResponse>(
      `/enterprise/api/alert-fatigue/dependencies/edges${qs ? `?${qs}` : ""}`,
    );
  },
  addAlertFatigueDependencyEdge: (body: {
    downstream: string;
    upstream: string;
  }) =>
    sessionRequest<{ id: number; downstream: string; upstream: string }>(
      "/enterprise/api/alert-fatigue/dependencies/edges",
      { method: "POST", body: JSON.stringify(body) },
    ),
  removeAlertFatigueDependencyEdge: (id: number) =>
    sessionRequest<{ id: number }>(
      `/enterprise/api/alert-fatigue/dependencies/edges/${encodeURIComponent(
        String(id),
      )}`,
      { method: "DELETE" },
    ),
  listAlertFatigueDependencyHolds: (opts?: {
    page?: number;
    pageSize?: number;
  }) => {
    const p = new URLSearchParams();
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    const qs = p.toString();
    return sessionRequest<AlertFatigueDependencyHoldsResponse>(
      `/enterprise/api/alert-fatigue/dependencies/holds${qs ? `?${qs}` : ""}`,
    );
  },
  // reclaimAlertFatigueDependencyHold marks a held downstream symptom NOT
  // suppressed ("should page") so it is released to the on-call channel. 404
  // when the id is not this org's.
  reclaimAlertFatigueDependencyHold: (id: number) =>
    sessionRequest<{ id: number; reclaimed: boolean }>(
      `/enterprise/api/alert-fatigue/dependencies/holds/${encodeURIComponent(
        String(id),
      )}/reclaim`,
      { method: "POST" },
    ),

  // Runtime mode override (Enterprise, RBAC runtime:manage). These ride the
  // SSO session cookie via sessionRequest; the org and role are derived from
  // the session server-side. A non-admin session is 403'd (fail-closed).
  getAgentMode: () =>
    sessionRequest<AgentModeView>("/enterprise/api/agent/mode"),
  setAgentMode: (mode: AgentMode, confirm?: boolean) =>
    sessionRequest<AgentModeView>("/enterprise/api/agent/mode", {
      method: "PUT",
      body: JSON.stringify(confirm ? { mode, confirm: true } : { mode }),
    }),
  clearAgentMode: () =>
    sessionRequest<AgentModeView>("/enterprise/api/agent/mode", {
      method: "DELETE",
    }),

  // Runtime AI settings (Enterprise, RBAC runtime:manage). Same sessionRequest
  // plumbing as the mode control — the SSO session cookie, never a static
  // token. getAISettings returns the MASKED view (no key, ever). setAISettings
  // omits api_key when blank so the caller can toggle `enabled` without
  // resubmitting the key. An omitted base_url preserves the current endpoint;
  // an explicit empty string selects the provider's native endpoint.
  getAISettings: () =>
    sessionRequest<AISettingsView>("/enterprise/api/agent/ai-settings"),
  setAISettings: (
    enabled: boolean,
    provider?: string,
    apiKey?: string,
    baseURL?: string,
  ) => {
    const body = buildAISettingsInput(enabled, provider, apiKey, baseURL);
    return sessionRequest<AISettingsView>("/enterprise/api/agent/ai-settings", {
      method: "PUT",
      body: JSON.stringify(body),
    });
  },
  clearAISettings: () =>
    sessionRequest<AISettingsView>("/enterprise/api/agent/ai-settings", {
      method: "DELETE",
    }),

  // Runtime notification-channel settings (Enterprise, RBAC runtime:manage).
  // Same sessionRequest plumbing as the AI-settings control — the SSO session
  // cookie, never a static token. getChannelSettings returns the MASKED view of
  // all six channels (no secret, ever). setChannelSettings PUTs ONE channel;
  // blank secret fields are omitted by buildChannelPut so the server preserves
  // the stored secret. clearChannelSettings reverts ONE channel to its YAML
  // floor. testChannel triggers a rate-limited synthetic test-send. All return
  // the authoritative post-change masked map (test returns { ok }).
  getChannelSettings: () =>
    sessionRequest<{ channels: ChannelSettingsMap }>(
      "/enterprise/api/agent/channel-settings",
    ).then((r) => r.channels ?? {}),
  setChannelSettings: (channel: string, body: ChannelSettingsInput) =>
    sessionRequest<{ channels: ChannelSettingsMap }>(
      `/enterprise/api/agent/channel-settings/${encodeURIComponent(channel)}`,
      { method: "PUT", body: JSON.stringify(body) },
    ).then((r) => r.channels ?? {}),
  clearChannelSettings: (channel: string) =>
    sessionRequest<{ channels: ChannelSettingsMap }>(
      `/enterprise/api/agent/channel-settings/${encodeURIComponent(channel)}`,
      { method: "DELETE" },
    ).then((r) => r.channels ?? {}),
  testChannel: (channel: string) =>
    sessionRequest<{ ok: boolean }>(
      `/enterprise/api/agent/channel-settings/${encodeURIComponent(channel)}/test`,
      { method: "POST" },
    ),

  // Disable-Learn exclusions (Enterprise, RBAC runtime:manage). Same
  // sessionRequest plumbing as the runtime mode / AI controls — the SSO session
  // cookie, never a static token; the org and role are derived server-side. The
  // GET is the single state source the toggle + per-metric checkboxes read;
  // setServiceLearnExclusion toggles ONE service (POST add / DELETE remove);
  // setServiceLearnExclusions posts an intent for MANY services at once, merged
  // server-side under a per-org lock; setLearnExclusions PUTs the whole list
  // (read-modify-write off the GET),
  // which is ALSO how a per-log-pattern exclusion is toggled (the server has no
  // per-pattern POST/DELETE convenience route — the whole-list PUT is the sole
  // write path for the `patterns` grain, same as metric/trace signals). All
  // return the authoritative post-change lists. Every mutation is audited
  // server-side and takes effect on the next worker tick (no restart). 403/404
  // is the terminal community / OSS / wrong-role answer, never retried.
  //
  // WIRE FIELD NOTE: the enterprise policy serializes the per-log-pattern grain
  // as `log_patterns` (the metric grain is `metrics`, service grain is
  // `services`). The UI models it as `patterns` for brevity, so both the GET
  // response and the PUT body are mapped across the `patterns` ⇄ `log_patterns`
  // seam here — reading the wrong field is exactly what left an ignored log
  // pattern stuck in the Active tab.
  getLearnExclusions: () =>
    sessionRequest<LearnExclusionsWire>(
      "/enterprise/api/agent/learn-exclusions",
    ).then(fromLearnExclusionsWire),
  setLearnExclusions: (input: LearnExclusions) =>
    sessionRequest<LearnExclusionsWire>("/enterprise/api/agent/learn-exclusions", {
      method: "PUT",
      body: JSON.stringify({
        services: input.services,
        metrics: input.metrics,
        log_patterns: input.patterns,
      }),
    }).then(fromLearnExclusionsWire),
  setServiceLearnExclusion: (name: string, excluded: boolean) =>
    sessionRequest<LearnExclusionsWire>(
      `/enterprise/api/agent/learn-exclusions/services/${encodeURIComponent(name)}`,
      { method: excluded ? "POST" : "DELETE" },
    ).then(fromLearnExclusionsWire),
  // setServiceLearnExclusions is the BULK service write. It sends INTENT — the
  // selected names + the direction — and NOT a resulting list, so a stale page
  // can never revert a concurrent change or clobber another grain: the server
  // merges against the current stored policy under a per-org lock and keeps
  // metrics / includes / log patterns, which are never taken from the client.
  setServiceLearnExclusions: (services: string[], exclude: boolean) =>
    sessionRequest<LearnExclusionsWire>(
      "/enterprise/api/agent/learn-exclusions/services/batch",
      { method: "POST", body: JSON.stringify({ services, exclude }) },
    ).then(fromLearnExclusionsWire),

  // getSSODeployment reads the license-issued single-tenant deployment org so
  // the admin controls drive SSO/connections/policy under it (not "default").
  // Pre-auth (no session); 403 in community mode signals "not enterprise".
  getSSODeployment: () => getSSODeployment(),

  // Enterprise multi-IdP connections (Keycloak-style, RBAC sso:manage). Same
  // sessionRequest plumbing as the SSO config control. The list/get views are
  // MASKED (never the client secret). setSSOConnection OMITS client_secret when
  // blank so the caller can toggle/edit without re-sealing the stored secret.
  listSSOConnections: (org: string) =>
    sessionRequest<SSOConnectionsEnvelope>(
      `/enterprise/api/sso/${encodeURIComponent(org)}/connections`,
    ),
  getSSOConnection: (org: string, id: string) =>
    sessionRequest<SSOConnectionEnvelope>(
      `/enterprise/api/sso/${encodeURIComponent(org)}/connections/${encodeURIComponent(id)}`,
    ),
  setSSOConnection: (org: string, id: string, input: SSOConnectionInput) => {
    const secret = input.client_secret?.trim() ?? "";
    const body: SSOConnectionInput = { ...input };
    if (secret) body.client_secret = secret;
    else delete body.client_secret; // blank/omitted preserves the stored seal
    return sessionRequest<SSOConnectionEnvelope>(
      `/enterprise/api/sso/${encodeURIComponent(org)}/connections/${encodeURIComponent(id)}`,
      { method: "PUT", body: JSON.stringify(body) },
    );
  },
  deleteSSOConnection: (org: string, id: string) =>
    sessionRequest<{ org: string; deleted: boolean; connection: string }>(
      `/enterprise/api/sso/${encodeURIComponent(org)}/connections/${encodeURIComponent(id)}`,
      { method: "DELETE" },
    ),

  // Enterprise per-org SSO enforcement policy (RBAC sso:manage). Same
  // sessionRequest plumbing as the SSO config control. setSSOPolicy with
  // require_sso=true ENFORCES SSO for human sign-in (and gates require_mfa); the
  // server rejects it (422 sso_not_configured) unless an enabled IdP config
  // exists, so it can't strand the org.
  getSSOPolicy: (org: string) =>
    sessionRequest<SSOPolicyEnvelope>(
      `/enterprise/api/sso/${encodeURIComponent(org)}/policy`,
    ),
  setSSOPolicy: (org: string, input: SSOPolicyInput) =>
    sessionRequest<SSOPolicyEnvelope>(
      `/enterprise/api/sso/${encodeURIComponent(org)}/policy`,
      { method: "PUT", body: JSON.stringify(input) },
    ),

  // Enterprise RBAC members + role administration (roles:manage, per-org). Same
  // sessionRequest plumbing as the SSO controls — the SSO session cookie, never
  // a static token. listRbacMembers joins the member directory with each
  // subject's effective role; setMemberRole assigns a direct role to one
  // subject. (Named distinctly from the OSS responder-roster listMembers below,
  // which is a different surface — the incident on-call directory.)
  listRbacMembers: (org: string) =>
    sessionRequest<MembersEnvelope>(
      `/enterprise/api/rbac/${encodeURIComponent(org)}/members`,
    ),
  listMemberRoles: (org: string) => sessionRequest<{ assignments: RoleAssignment[] }>(`/enterprise/api/rbac/${encodeURIComponent(org)}/roles`),
  rbacMe: () => sessionRequest<RbacMe>("/enterprise/api/rbac/me"),
  setTeamRole: (org: string, team: string, role: MemberRole, clusters?: string[]) =>
    sessionRequest<{ org: string; team: string; role: string; clusters?: string[] }>(
      `/enterprise/api/rbac/${encodeURIComponent(org)}/team-roles/${encodeURIComponent(team)}`,
      { method: "PUT", body: JSON.stringify({ role, ...(clusters === undefined ? {} : { clusters }) }) },
    ),
  setMemberRole: (org: string, subject: string, role: MemberRole, clusters?: string[]) =>
    sessionRequest<{ org: string; subject: string; role: string; clusters?: string[] }>(
      `/enterprise/api/rbac/${encodeURIComponent(org)}/roles/${encodeURIComponent(subject)}`,
      { method: "PUT", body: JSON.stringify({ role, ...(clusters === undefined ? {} : { clusters }) }) },
    ),

  // Deployment default-admin ("admin user") status + disable (roles:manage).
  // getBootstrapAdmin reports whether one is configured and whether it can be
  // disabled (the no-lockout guard). disableBootstrapAdmin turns off the
  // built-in default admin; the server refuses it (422 no_other_admin) unless
  // another owner/admin exists, so the deployment can never be stranded.
  getBootstrapAdmin: (org: string) =>
    sessionRequest<BootstrapAdminStatus>(
      `/enterprise/api/rbac/${encodeURIComponent(org)}/bootstrap-admin`,
    ),
  disableBootstrapAdmin: (org: string) =>
    sessionRequest<{ org: string; disabled: boolean }>(
      `/enterprise/api/rbac/${encodeURIComponent(org)}/bootstrap-admin/disable`,
      { method: "POST" },
    ),
  // enableBootstrapAdmin turns a disabled built-in default admin back on
  // (owner break-glass). It only widens access, so the server applies no
  // no-lockout check.
  enableBootstrapAdmin: (org: string) =>
    sessionRequest<{ org: string; disabled: boolean }>(
      `/enterprise/api/rbac/${encodeURIComponent(org)}/bootstrap-admin/enable`,
      { method: "POST" },
    ),

  listShadow: () =>
    request<{ events: ShadowEvent[] }>("/api/agent/shadow").then(
      (r) => r.events ?? [],
    ),
  shadowStats: () => request<ShadowStats>("/api/agent/shadow/stats"),
  clearShadow: () =>
    request<{ ok: boolean; cleared: number }>("/api/agent/shadow", {
      method: "DELETE",
    }),
  flushShadow: () =>
    request<{ ok: boolean; events: number }>("/api/agent/shadow/flush", {
      method: "POST",
    }),

  listServices: () =>
    request<{ services: Record<string, ServiceInfo> }>(
      "/api/agent/services",
    ).then((r) => r.services ?? {}),
  getServiceHealth: () =>
    request<ServiceHealthSnapshot>("/api/agent/service-health"),
  getServiceTopology: () =>
    request<ServiceTopology>("/api/agent/service-topology"),
  getServiceHealthSettings: () =>
    request<ServiceHealthSettings>("/api/agent/service-health/settings"),
  updateServiceHealthSettings: (settings: ServiceHealthSettings) =>
    request<ServiceHealthSettings>("/api/agent/service-health/settings", {
      method: "PATCH",
      body: JSON.stringify({
        interval_seconds: settings.interval_seconds,
        window_seconds: settings.window_seconds,
        revision: settings.revision,
      }),
    }),
  // listServicesIndex is the Services-page variant: it returns one bounded page
  // of services (the back-compat name→facts MAP) PLUS the whole-set total in a
  // single request. Pass `offset` to load the next chunk; `next_offset` is
  // where to resume (null at the end). `pageSize` overrides the server default;
  // `q` filters by service name.
  listServicesIndex: (opts?: {
    offset?: number;
    pageSize?: number;
    page?: number;
    q?: string;
  }) => {
    const p = new URLSearchParams();
    if (opts?.offset) p.set("offset", String(opts.offset));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.q) p.set("q", opts.q);
    const qs = p.toString();
    return request<ServiceIndex>(
      `/api/agent/services${qs ? `?${qs}` : ""}`,
    );
  },
  // getServiceDetail reads the OSS service-detail aggregate (meta + grace +
  // patterns + bounded incident summary). 404 means the service is unknown.
  getServiceDetail: (name: string) =>
    request<ServiceDetail>(`/api/agent/services/${encodeURIComponent(name)}`),
  // getServiceIntel reads the Enterprise metrics/traces half. Like
  // listBaselines it does NOT swallow errors: a 403 (unlicensed) or 404 (OSS
  // binary — endpoint absent) tells the page to render the locked upsell state
  // for the Metrics & Traces section instead of a panel.
  getServiceIntel: (name: string) =>
    request<ServiceIntel>(
      `/api/agent/services/${encodeURIComponent(name)}/intel`,
    ),
  controlGrace: (name: string, action: "end" | "restart") =>
    request<{ ok: boolean }>(
      `/api/agent/services/${encodeURIComponent(name)}/grace`,
      { method: "POST", body: JSON.stringify({ action }) },
    ),

  // createService records an operator-created (manual) service so it is
  // selectable as an override target before any signal is attributed to it.
  createService: (name: string) =>
    request<{ service: string; manual: boolean }>("/api/agent/services", {
      method: "POST",
      body: JSON.stringify({ name }),
    }),
  // renameService renames a manual service and repoints any override rules that
  // targeted the old name. Auto-discovered services cannot be renamed (400).
  renameService: (oldName: string, newName: string) =>
    request<{ service: string; manual: boolean; overrides_repointed: number }>(
      `/api/agent/services/${encodeURIComponent(oldName)}`,
      { method: "PUT", body: JSON.stringify({ name: newName }) },
    ),
  // deleteService removes a manual service. The server blocks deletion (409)
  // while any override rule still targets it, so the caller must remove those
  // overrides first.
  deleteService: (name: string) =>
    request<void>(`/api/agent/services/${encodeURIComponent(name)}`, {
      method: "DELETE",
    }),

  // listServiceOverrides reads every manual-attribution override rule.
  listServiceOverrides: () =>
    request<{ overrides: ServiceOverride[] }>(
      "/api/agent/service-overrides",
    ).then((r) => r.overrides ?? []),
  // createServiceOverride creates (or replaces the same-key) override rule. The
  // target service must already exist (create it first).
  createServiceOverride: (input: {
    source_type: ServiceOverrideSource;
    match: string;
    service: string;
  }) =>
    request<ServiceOverride>("/api/agent/service-overrides", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  // deleteServiceOverride removes one override rule by id.
  deleteServiceOverride: (id: string) =>
    request<void>(
      `/api/agent/service-overrides/${encodeURIComponent(id)}`,
      { method: "DELETE" },
    ),

  listDetect: () =>
    request<{ events: DetectEvent[] }>("/api/agent/detect").then(
      (r) => r.events ?? [],
    ),
  detectStats: () => request<DetectStats>("/api/agent/detect/stats"),
  getDetect: (id: string) =>
    request<DetectEvent>(`/api/agent/detect/${encodeURIComponent(id)}`),
  clearDetect: () =>
    request<{ ok: boolean; cleared: number }>("/api/agent/detect", {
      method: "DELETE",
    }),
  flushDetect: () =>
    request<{ ok: boolean; events: number }>("/api/agent/detect/flush", {
      method: "POST",
    }),
  getSystemPrompt: () =>
    request<{ system_prompt: string }>("/api/agent/ai/system-prompt").then(
      (r) => r.system_prompt,
    ),

  // listIncidents returns the newest incidents of both origins, up to `limit`.
  // The server sends them in pages, so this follows next_offset. An incident
  // that arrives in between moves the others, so a row can come twice.
  listIncidents: async (limit = 1000) => {
    const rows = new Map<string, IncidentSummary>();
    let offset: number | null | undefined = 0;
    do {
      const page: IncidentIndex = await request<IncidentIndex>(
        `/api/admin/incidents${offset ? `?offset=${offset}` : ""}`,
      );
      for (const row of page.incidents ?? []) rows.set(row.id, row);
      offset = page.next_offset;
    } while (offset && offset < limit);
    return [...rows.values()].slice(0, limit);
  },
  // incidentCounts fetches the whole-set per-origin × per-status tally WITHOUT
  // loading a single row — the cheap COUNT/FILTER endpoint. The header badge
  // and the Now page read their numbers from here so they never count a
  // bounded, loaded page. The Incidents page reads the same breakdown off its
  // list/search response's `counts.by_status` instead of a second request.
  incidentCounts: () =>
    request<IncidentCounts>("/api/admin/incidents/counts"),
  // listIncidentsIndex is the Incidents-page variant: it returns one bounded,
  // most-recent page of rows for one origin tab PLUS the whole-set per-origin
  // counts (so the top-bar shows both feeds separately and the true total) in
  // a single request. Pass `offset` to load the next chunk on demand; the
  // response's `next_offset` is where to resume (null at the end). `pageSize`
  // asks for a smaller page than the server's own, which is also the largest.
  listIncidentsIndex: (opts?: {
    origin?: string;
    offset?: number;
    pageSize?: number;
    page?: number;
    limit?: number;
  }) => {
    const p = new URLSearchParams();
    if (opts?.origin) p.set("origin", opts.origin);
    if (opts?.offset) p.set("offset", String(opts.offset));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.limit) p.set("limit", String(opts.limit));
    const qs = p.toString();
    return request<IncidentIndex>(
      `/api/admin/incidents${qs ? `?${qs}` : ""}`,
    );
  },
  // capabilities reports which optional storage features the running
  // backend supports. `search` is true only when the backend implements
  // server-side full-text search (Postgres); memory/file return false and
  // the UI falls back to client-side filtering. `report` gates the incident
  // report → channel share action.
  capabilities: () =>
    request<Capabilities>("/api/admin/capabilities"),
  // searchIncidents runs server-side full-text search. Only call it when
  // capabilities().search is true; otherwise the endpoint returns 501.
  searchIncidents: (q: string, limit?: number) => {
    const params = new URLSearchParams({ q });
    if (limit) params.set("limit", String(limit));
    return request<{ incidents: IncidentSummary[] }>(
      `/api/admin/incidents/search?${params.toString()}`,
    ).then((r) => r.incidents ?? []);
  },
  // searchIncidentsIndex mirrors listIncidentsIndex for the server-side
  // search path: origin-scoped rows plus whole-(match)-set origin counts,
  // bounded to one page with `offset`-based load-more.
  searchIncidentsIndex: (
    q: string,
    opts?: {
      origin?: string;
      offset?: number;
      pageSize?: number;
      page?: number;
      limit?: number;
    },
  ) => {
    const p = new URLSearchParams({ q });
    if (opts?.origin) p.set("origin", opts.origin);
    if (opts?.offset) p.set("offset", String(opts.offset));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    if (opts?.page) p.set("page", String(opts.page));
    if (opts?.limit) p.set("limit", String(opts.limit));
    return request<IncidentIndex>(
      `/api/admin/incidents/search?${p.toString()}`,
    );
  },
  getIncident: (id: string) =>
    request<IncidentDetail>(`/api/admin/incidents/${id}`),

  runAnalysis: (incidentID: string, requestedBy?: string) =>
    request<AnalysisRecord>(`/api/admin/incidents/${incidentID}/analyze`, {
      method: "POST",
      body: JSON.stringify({ requested_by: requestedBy ?? "" }),
    }),

  // streamAnalysis runs an analysis and reports each step as it happens.
  //
  // It uses fetch + a stream reader rather than EventSource, because
  // EventSource is GET-only and this endpoint is a POST. The
  // returned promise resolves with the terminal event; callers that want the
  // full record fetch it by `analysis_id`.
  //
  // Aborting only stops the STREAM — the server finishes and persists the run
  // regardless, so a closed tab never discards an expensive analysis.
  streamAnalysis: async (
    incidentID: string,
    onEvent: (ev: AnalyzeEvent) => void,
    opts: { requestedBy?: string; signal?: AbortSignal } = {},
  ): Promise<AnalyzeEvent | null> => {
    const headers = new Headers({ "Content-Type": "application/json" });

    const res = await fetch(
      `${API_BASE}/api/admin/incidents/${incidentID}/analyze/stream`,
      {
        method: "POST",
        headers,
        credentials: "same-origin",
        cache: "no-store",
        body: JSON.stringify({ requested_by: opts.requestedBy ?? "" }),
        signal: opts.signal,
      },
    );
    if (!res.ok || !res.body) {
      const text = await res.text().catch(() => "");
      if (res.status === 401) notifyAuthExpired();
      let body: unknown = null;
      try {
        body = JSON.parse(text);
      } catch {
        // A proxy's plain-text answer is shown as it is.
      }
      throw new ApiError(res.status, errorText(body, statusSentence(res.status)), body);
    }
    if (!res.headers.get("Content-Type")?.toLowerCase().startsWith("text/event-stream")) {
      await res.body.cancel();
      throw new ApiError(502, unreadableStream);
    }

    let last: AnalyzeEvent | null = null;
    await readEventStream(res.body, ({ data }) => {
      try {
        const event = JSON.parse(data) as AnalyzeEvent;
        last = event;
        onEvent(event);
      } catch {
        // The persisted analysis remains the source of truth.
      }
    }, ANALYSIS_SSE_LIMITS);
    return last;
  },

  createChatSession: () =>
    request<ChatSession>("/api/admin/chat/sessions", { method: "POST" }),
  listChatSessions: () =>
    request<{ sessions: ChatSessionSummary[] }>("/api/admin/chat/sessions").then(
      (response) => response.sessions ?? [],
    ),
  getChatSession: (id: string) =>
    request<ChatSession>(`/api/admin/chat/sessions/${encodeURIComponent(id)}`),
  deleteChatSession: (id: string) =>
    request<void>(`/api/admin/chat/sessions/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),
  cancelChatRun: (id: string) =>
    request<void>(`/api/admin/chat/sessions/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
    }),
  streamChatMessage: async (
    id: string,
    message: string,
    attachment: ChatAttachment | undefined,
    onEvent: (event: ChatEvent) => void,
    signal?: AbortSignal,
  ): Promise<ChatEvent | null> => {
    const headers = new Headers({ "Content-Type": "application/json" });
    const response = await fetch(
      `${API_BASE}/api/admin/chat/sessions/${encodeURIComponent(id)}/messages`,
      {
        method: "POST",
        headers,
        credentials: "same-origin",
        cache: "no-store",
        body: JSON.stringify({ message, attachment }),
        signal,
      },
    );
    if (!response.ok || !response.body) {
      const text = await response.text().catch(() => "");
      let body: unknown = text;
      try {
        body = text ? JSON.parse(text) : null;
      } catch {
        // Keep the safe plain-text response.
      }
      if (response.status === 401) notifyAuthExpired();
      throw new ApiError(response.status, errorText(body, statusSentence(response.status)), body);
    }
    if (!response.headers.get("Content-Type")?.toLowerCase().startsWith("text/event-stream")) {
      await response.body.cancel();
      throw new ApiError(502, unreadableStream);
    }

    let last: ChatEvent | null = null;
    await readEventStream(response.body, ({ event: eventType, data }) => {
      try {
        const chatEvent = JSON.parse(data) as ChatEvent;
        if (!chatEvent.kind && eventType !== "message") {
          chatEvent.kind = eventType as ChatEventKind;
        }
        last = chatEvent;
        onEvent(chatEvent);
      } catch {
        // A malformed frame cannot invalidate the durable session transcript.
      }
    });
    const terminal = last as ChatEvent | null;
    if (!terminal || !["run_finished", "run_failed", "run_cancelled", "run_throttled"].includes(terminal.kind)) {
      throw new ApiError(502, "Live stream was interrupted before completion. Refresh the conversation to resync.");
    }
    return terminal;
  },
  // listAnalyses returns the newest analyses of one incident. `more` says that
  // the server left older ones out.
  listAnalyses: (incidentID: string) =>
    request<{ analyses: AnalysisRecord[]; more?: boolean }>(
      `/api/admin/incidents/${incidentID}/analyses`,
    ).then((r) => ({ analyses: r.analyses ?? [], more: r.more === true })),
  listAllAnalyses: (limit?: number) => {
    const qs = limit ? `?limit=${limit}` : "";
    return request<{ analyses: AnalysisRecord[] }>(
      `/api/admin/analyses${qs}`,
    ).then((r) => r.analyses ?? []);
  },
  // listAllAnalysesIndex is the Analyses-page variant: it returns one bounded,
  // most-recent page of analyses PLUS the whole-set total in a single request,
  // so the first render is fast even on a large vs_analyses table. Pass
  // `offset` to load the next chunk on demand; the response's `next_offset` is
  // where to resume (null at the end). `pageSize` overrides the server default.
  listAllAnalysesIndex: (opts?: {
    offset?: number;
    pageSize?: number;
    page?: number;
  }) => {
    const p = new URLSearchParams();
    if (opts?.offset) p.set("offset", String(opts.offset));
    if (opts?.pageSize) p.set("page_size", String(opts.pageSize));
    if (opts?.page) p.set("page", String(opts.page));
    const qs = p.toString();
    return request<AnalysisIndex>(
      `/api/admin/analyses${qs ? `?${qs}` : ""}`,
    );
  },
  getAnalysis: (analysisID: string) =>
    request<AnalysisRecord>(`/api/admin/analyses/${analysisID}`),
  deleteAnalysis: (analysisID: string) =>
    request<void>(`/api/admin/analyses/${analysisID}`, { method: "DELETE" }),

  getIncidentsConfig: () =>
    request<IncidentsConfig>("/api/admin/config/incidents"),
  getAgentConfig: () => request<AgentConfigView>("/api/admin/config/agent"),

  listMembers: () =>
    request<{ members: Member[] }>("/api/admin/members").then(
      (r) => r.members ?? [],
    ),
  createMember: (body: MemberInput) =>
    request<Member>("/api/admin/members", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  updateMember: (id: string, body: MemberInput) =>
    request<Member>(`/api/admin/members/${id}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),
  deleteMember: (id: string) =>
    request<void>(`/api/admin/members/${id}`, { method: "DELETE" }),

  listTeams: () =>
    request<{ teams: Team[] }>("/api/admin/teams").then((r) => r.teams ?? []),
  createTeam: (body: TeamInput) =>
    request<Team>("/api/admin/teams", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  updateTeam: (id: string, body: TeamInput) =>
    request<Team>(`/api/admin/teams/${id}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),
  deleteTeam: (id: string) =>
    request<void>(`/api/admin/teams/${id}`, { method: "DELETE" }),

  assignIncident: (
    id: string,
    body: { team_id?: string | null; member_ids?: string[] | null },
  ) =>
    request<{
      id: string;
      assigned_team_id?: string;
      assigned_member_ids?: string[];
      updated_at: string;
    }>(`/api/admin/incidents/${id}/assign`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  resolveIncident: (id: string) =>
    request<{ id: string; resolved: boolean; resolved_at?: string | null }>(
      `/api/admin/incidents/${id}/resolve`,
      { method: "POST" },
    ),

  // sendIncidentsReport renders the aggregate dashboard for a window and
  // delivers it to a channel. A 502 (partial — at least one channel failed)
  // still resolves with the outcome (the image stays downloadable), so the UI
  // can show per-channel results instead of a bare error; other statuses
  // propagate as ApiError.
  sendIncidentsReport: async (
    window: string,
    channel?: string,
    requestedBy?: string,
  ): Promise<ReportSendResult> => {
    const qs = window ? `?window=${encodeURIComponent(window)}` : "";
    try {
      return await request<ReportSendResult>(
        `/api/admin/reports/incidents${qs}`,
        {
          method: "POST",
          body: JSON.stringify({
            channel: channel ?? "",
            requested_by: requestedBy ?? "",
          }),
        },
      );
    } catch (e) {
      if (
        e instanceof ApiError &&
        e.status === 502 &&
        e.body &&
        typeof e.body === "object" &&
        "sent" in e.body
      ) {
        return e.body as ReportSendResult;
      }
      throw e;
    }
  },

  // fetchIncidentsReportImage fetches the rendered PNG for a window and returns
  // a Blob. Loading the bytes here instead of through <img src> lets an expired
  // session raise the auth-expired event; the preview renders via an object URL.
  fetchIncidentsReportImage: async (window: string): Promise<Blob> => {
    const headers = new Headers();
    const qs = window ? `?window=${encodeURIComponent(window)}` : "";
    const res = await fetch(
      `${API_BASE}/api/admin/reports/incidents/report.png${qs}`,
      { headers, credentials: "same-origin", cache: "no-store" },
    );
    if (!res.ok) {
      if (res.status === 401) notifyAuthExpired();
      let msg = statusSentence(res.status);
      try {
        const b = await res.json();
        if (b && typeof b === "object" && "error" in b) {
          msg = serverError((b as { error: unknown }).error, msg);
        }
      } catch {
        /* non-JSON error body */
      }
      throw new ApiError(res.status, msg);
    }
    return res.blob();
  },

  // getReportSettings reads the runtime report settings (non-secret toggles).
  getReportSettings: () =>
    request<ReportSettings>("/api/admin/reports/settings"),

  // updateReportSettings replaces the runtime report settings and returns the
  // effective (sanitized) values. A malformed send_time/timezone surfaces as
  // an ApiError with status 400.
  updateReportSettings: (s: ReportSettings) =>
    request<ReportSettings>("/api/admin/reports/settings", {
      method: "PUT",
      body: JSON.stringify(s),
    }),

  // getIntakeSettings reads the runtime webhook intake settings (the
  // auto-resolve toggle).
  getIntakeSettings: () =>
    request<IntakeSettings>("/api/admin/incidents/intake-settings"),

  // updateIntakeSettings replaces the runtime webhook intake settings and
  // returns the effective values.
  updateIntakeSettings: (s: IntakeSettings) =>
    request<IntakeSettings>("/api/admin/incidents/intake-settings", {
      method: "PUT",
      body: JSON.stringify(s),
    }),

  // getSpikeSettings reads the global spike-detector baseline mode setting.
  getSpikeSettings: () =>
    request<SpikeSettings>("/api/admin/agent/spike-settings"),

  // getCountSettings reads the incident-count window — how far back every
  // count surface (header badge, Now tiles, Incidents tabs) looks.
  getCountSettings: () =>
    request<CountSettings>("/api/admin/agent/count-settings"),

  // updateCountSettings replaces the count window and returns the effective
  // value. An unknown window is rejected with a 400.
  updateCountSettings: (s: CountSettings) =>
    request<CountSettings>("/api/admin/agent/count-settings", {
      method: "PUT",
      body: JSON.stringify(s),
    }),

  // updateSpikeSettings replaces the global spike baseline mode and returns the
  // effective value. An unknown mode is rejected with a 400.
  updateSpikeSettings: (s: SpikeSettings) =>
    request<SpikeSettings>("/api/admin/agent/spike-settings", {
      method: "PUT",
      body: JSON.stringify(s),
    }),

  listRunbooks: () =>
    request<{ runbooks: Runbook[]; embeddings: boolean }>(
      "/api/agent/runbooks",
    ),
  getRunbook: (id: string) =>
    request<RunbookDetail>(`/api/agent/runbooks/${encodeURI(id)}`),
  deleteRunbook: (id: string) =>
    request<void>(`/api/agent/runbooks/${encodeURI(id)}`, { method: "DELETE" }),
  uploadRunbooks: (files: File[]) => {
    const form = new FormData();
    for (const f of files) form.append("files", f, f.name);
    return uploadMultipart<RunbookUploadResult>("/api/agent/runbooks", form);
  },
};

// ---------- Config view types (read-only, secret-redacted) ----------

export interface ConfigField {
  label: string;
  value: unknown;
  secret?: boolean;
}

export interface ChannelConfig {
  id: string;
  name: string;
  enable: boolean;
  fields: ConfigField[];
}

export interface QueueProviderConfig {
  id: string;
  name: string;
  enable: boolean;
  fields: ConfigField[];
}

export interface IncidentsConfig {
  name: string;
  host: string;
  port: number;
  public_host: string;
  alert: { debug_body: boolean; channels: ChannelConfig[] };
  queue: {
    enable: boolean;
    debug_body: boolean;
    providers: QueueProviderConfig[];
  };
  oncall: {
    enable: boolean;
    initialized_only: boolean;
    wait_minutes: number;
    provider: string;
    aws_incident_manager: {
      response_plan_arn: string;
      other_response_plan_keys: string[];
    };
    pagerduty: {
      routing_key: string;
      other_routing_keys: string[];
    };
    servicenow: {
      instance_url: string;
      username: string;
      table: string;
      other_instance_keys: string[];
    };
    incident_io: {
      api_key: string;
      alert_source_config_id: string;
      other_alert_source_config_keys: string[];
    };
  };
  storage: {
    type: string;
    file: { max_incidents: number };
  };
}

export interface AgentConfigView {
  enable: boolean;
  mode: string;
  poll_interval: string;
  lookback: string;
  batch_max: number;
  signal_max_bytes: number;
  new_service_grace: string;
  service_patterns: string[];
  sources_path: string;
  sources: Array<{
    name: string;
    type: string;
    enable: boolean;
    details?: Record<string, unknown>;
  }>;
  redaction: {
    enable: boolean;
    redact_ips: boolean;
    extra_pattern_count: number;
  };
  catalog: {
    persist_interval: string;
    auto_promote_after: number;
    spike_multiplier: number;
    spike_min_frequency: number;
    spike_min_baseline_count: number;
  };
  miner: {
    similarity_threshold: number;
    tree_depth: number;
    max_children: number;
  };
  regex: {
    default_pattern: string;
    rules: Array<{ name: string; pattern: string }>;
  };
  ai: {
    enable: boolean;
    // Why AI is off and how to turn it on, for whoever runs the server. Empty while AI is on.
    how_to_turn_on?: string;
    // An admin turned AI off before the license ended, and can turn it on again here.
    can_turn_on?: boolean;
    provider?: string;
    model: string;
    temperature: number;
    max_tokens: number;
    max_calls_per_hour: number;
    cache_ttl: string;
    api_key: string;
    analyze?: {
      tools?: string[];
      max_tool_iterations?: number;
    };
  };
}
