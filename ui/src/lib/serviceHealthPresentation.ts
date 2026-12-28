import { displayService } from "@/lib/format";
import type { ServiceHealthSnapshot, ServiceHealthState } from "@/lib/api";
import { readableLabel } from "@/lib/plainText";

export function healthDataLabel(basis: string): string {
  const parts = new Set(basis.split(" + ").map((part) => part.toLowerCase()));
  const known = new Set(["logs", "patterns", "incidents", "incidents only", "internal data only", "metrics", "traces"]);
  if ([...parts].some((part) => !known.has(part))) return "Service records";

  const sources: string[] = [];
  if (parts.has("internal data only")) sources.push("Service records");
  if (parts.has("logs")) sources.push("Logs");
  if (parts.has("patterns") && !parts.has("logs")) sources.push("Log patterns");
  if (parts.has("patterns") && parts.has("logs") && !parts.has("incidents")) sources.push("learned patterns");
  if (parts.has("incidents") || parts.has("incidents only")) sources.push("incident records");
  if (parts.has("metrics")) sources.push("metrics");
  if (parts.has("traces")) sources.push("traces");
  if (sources.length === 0) return "Service records";
  if (sources.length === 1) return sources[0];
  if (sources.length === 2) return `${sources[0]} and ${sources[1]}`;
  return `${sources.slice(0, -1).join(", ")}, and ${sources.at(-1)}`;
}

/** Display name for a service key; the unmatched-signal bucket reads as a word, not a key. */
export function serviceDisplayName(service: string): string {
  return displayService(service);
}

export const SERVICE_HEALTH_REASON_COPY: Record<string, string> = {
  assessor_error: "Could not be assessed",
  availability_is_service_scoped: "Shown per service",
  awaiting_first_collection: "Waiting for first data",
  internal_read_failed: "Could not be read",
  join_truncated: "Partly read",
  no_internal_evidence: "No recent data",
  older_logs_dropped: "Oldest logs missing",
  pattern_cardinality_limited: "Pattern counts too low",
  provider_partial: "Partly read",
  settings_changed: "Settings changed, reading again",
  source_error: "Source did not answer",
  source_partial: "Partly read",
  source_stale: "Out of date",
  alert_state_unknown: "Incident state unknown",
  assessment_withheld: "Not enough data to judge",
  authentication: "Source refused the sign-in",
  baseline_regression: "Outside the usual range",
  entitlement: "Restricted",
  enterprise_required: "Restricted",
  incident_state_unknown: "Incident state unknown",
  incompatible_baseline: "Learning what is usual",
  insufficient_baseline: "Learning what is usual",
  low_confidence: "Low confidence",
  missing_distribution: "Unsupported",
  missing_service_attribution: "Not linked to a service",
  missing_target: "Unsupported",
  no_observations_in_window: "No recent data",
  no_regression: "Within the usual range",
  permission: "Restricted",
  provider_status_unavailable: "Unavailable",
  sampled_data: "Unsupported",
  score_withheld: "Not enough data to judge",
  source_not_configured: "Not connected",
  stale_baseline: "Stale",
  timeout: "Source took too long",
  unsupported_measure: "Unsupported",
  zero_traffic: "No recent data",
};

/** One reason why the heatmap misses data. `readLess` offers the ways to give Versus less to keep. */
export interface HealthGap {
  text: string;
  readLess: boolean;
}

const LOG_GAPS: Record<string, string> = {
  older_logs_dropped:
    "There were more logs than the heatmap can keep, so the oldest ones of this window are missing. Counts are too low, and a service that had problems earlier in the window can look normal or show no data.",
  pattern_cardinality_limited:
    "Some services had more log patterns than the heatmap can keep, so their pattern counts are too low. This doesn't change their log totals or states.",
};

/** Whether the page's warning explains this reason in full. */
export function isLogGap(reason: string | undefined): boolean {
  return reason !== undefined && Object.hasOwn(LOG_GAPS, reason);
}

const OTHER_GAP =
  "Some of the data is missing, so counts can be too low and a service with a problem can look normal.";

/** Why a partial heatmap is partial, each reason once. A reason without its own sentence gets the general one. */
export function healthGaps(snapshot: ServiceHealthSnapshot): HealthGap[] {
  if (!snapshot.coverage.partial) return [];
  const measures = [
    ...snapshot.services.flatMap((service) => Object.values(service.availability ?? {})),
    ...snapshot.capabilities.flatMap((capability) => Object.values(capability.measures)),
  ].filter((measure) => measure.state === "partial");
  const reasons = new Set(measures.map((measure) => measure.reason_code ?? ""));
  const known = Object.keys(LOG_GAPS).filter((reason) => reasons.has(reason));
  const gaps = known.map((reason) => ({ text: LOG_GAPS[reason], readLess: true }));
  return known.length < reasons.size || gaps.length === 0 ? [...gaps, { text: OTHER_GAP, readLess: false }] : gaps;
}

export function healthReasonLabel(reason: string | undefined, state: ServiceHealthState): string {
  if (reason && Object.hasOwn(SERVICE_HEALTH_REASON_COPY, reason)) return SERVICE_HEALTH_REASON_COPY[reason];
  const stateLabels: Partial<Record<ServiceHealthState, string>> = {
    collecting: "Learning what is usual",
    no_data: "No recent data",
    stale: "Stale",
    unsupported: "Unsupported",
    restricted: "Restricted",
  };
  return stateLabels[state] ?? SERVICE_HEALTH_STATE_COPY[state].label;
}

export function healthMeasureLabel(measure: string): string {
  const labels: Record<string, string> = {
    activity: "Log activity",
    anomalies: "Log anomalies",
    incidents: "Incidents",
    latency: "Latency P99",
    patterns: "Log patterns",
    request_context: "Request context",
    request_error_ratio: "Request error rate",
    regression_score: "Regression",
    silent: "No Versus incident",
    throughput: "Throughput",
  };
  return labels[measure] ?? readableLabel(measure);
}

export const SERVICE_HEALTH_STATE_COPY: Record<
  ServiceHealthState,
  { label: string; detail: string }
> = {
  ready: { label: "Reporting", detail: "Current data is available." },
  partial: { label: "Partial", detail: "Some of the data could not be read." },
  not_configured: { label: "Not connected", detail: "Connect a data source to see this." },
  collecting: { label: "Collecting", detail: "Waiting for the first collection to finish." },
  no_data: { label: "No data", detail: "No data in this time range." },
  unsupported: { label: "Unsupported", detail: "The connected source does not provide this." },
  error: { label: "Source error", detail: "The source did not answer, so there is no current data." },
  stale: { label: "Stale", detail: "Showing the last data that was read." },
  restricted: { label: "Restricted", detail: "Your role does not allow this. Ask an admin for access." },
};