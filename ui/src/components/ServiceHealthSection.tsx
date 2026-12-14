import { useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import {
  Activity,
  AlertCircle,
  CheckCircle2,
  CircleDashed,
  Clock3,
  FileWarning,
  LockKeyhole,
  RefreshCw,
  Radio,
  ServerCog,
  ShieldAlert,
  Settings2,
} from "lucide-react";
import {
  ApiError,
  type ServiceHealthAvailability,
  type ServiceHealthSnapshot,
  type ServiceHealthState,
} from "@/lib/api";
import { fmtAbs, fmtRel, fmtUntil } from "@/lib/format";
import { RetryableError } from "@/components/RetryableError";
import { useEffectiveRole } from "@/lib/useEffectiveRole";
import { useServiceHealthQuery } from "@/lib/useServiceHealth";
import { SERVICE_HEALTH_STATE_COPY } from "@/lib/serviceHealthPresentation";
import { ServiceHealthExplorer } from "@/components/ServiceHealthExplorer";
import { ServiceTopologyStrip } from "@/components/ServiceTopologyStrip";
import { busyButtonProps } from "@/lib/busyButton";

const STATE_PRESENTATION: Record<
  ServiceHealthState,
  { label: string; detail: string; icon: typeof Activity; tone: string }
> = {
  ready: { ...SERVICE_HEALTH_STATE_COPY.ready, icon: CheckCircle2, tone: "text-sev-ok" },
  partial: { ...SERVICE_HEALTH_STATE_COPY.partial, icon: AlertCircle, tone: "text-sev-warn" },
  not_configured: { ...SERVICE_HEALTH_STATE_COPY.not_configured, icon: ServerCog, tone: "text-ink-300" },
  collecting: { ...SERVICE_HEALTH_STATE_COPY.collecting, icon: CircleDashed, tone: "text-sev-info" },
  no_data: { ...SERVICE_HEALTH_STATE_COPY.no_data, icon: FileWarning, tone: "text-ink-300" },
  unsupported: { ...SERVICE_HEALTH_STATE_COPY.unsupported, icon: ShieldAlert, tone: "text-sev-warn" },
  error: { ...SERVICE_HEALTH_STATE_COPY.error, icon: AlertCircle, tone: "text-sev-critical" },
  stale: { ...SERVICE_HEALTH_STATE_COPY.stale, icon: Clock3, tone: "text-sev-warn" },
  restricted: { ...SERVICE_HEALTH_STATE_COPY.restricted, icon: LockKeyhole, tone: "text-ink-300" },
};

const STATE_PRIORITY: ServiceHealthState[] = [
  "error",
  "stale",
  "partial",
  "ready",
  "collecting",
  "no_data",
  "not_configured",
  "unsupported",
  "restricted",
];

const PREVIEW_STATES = new Set<ServiceHealthState>([
  "not_configured",
  "collecting",
  "no_data",
  "error",
]);

const KNOWN_ACTION_IDS = new Set([
  "connect_log_source",
  "review_log_source",
  "connect_metric_source",
  "review_metric_source",
  "connect_trace_source",
  "review_trace_source",
]);

const LOG_SOURCE_DOCS = "https://docs.versusincident.com/#/agent/data-sources";

function stateForCapability(snapshot: ServiceHealthSnapshot, family: string): ServiceHealthState {
  const measures = snapshot.capabilities.find((item) => item.family === family)?.measures;
  if (!measures || Object.keys(measures).length === 0) return "unsupported";
  const states = Object.values(measures).map((item) => item.state);
  return STATE_PRIORITY.find((state) => states.includes(state)) ?? "unsupported";
}

function hasUsableEvidence(snapshot: ServiceHealthSnapshot): boolean {
  return snapshot.services.some((service) => {
    const states = Object.values(service.availability ?? {}).map((item) => item.state);
    return (
      service.active_incidents != null ||
      service.logs.matched_logs > 0 ||
      meaningfulTimestamp(service.logs.latest_observation) ||
      states.some((state) => state === "ready")
    );
  });
}

function currentState(snapshot: ServiceHealthSnapshot, hasEvidence: boolean): ServiceHealthState {
  const serviceStates = snapshot.services.flatMap((service) =>
    Object.values(service.availability ?? {}).map((item) => item.state),
  );
  if (hasEvidence) {
    return STATE_PRIORITY.find((state) => serviceStates.includes(state)) ?? "ready";
  }
  return stateForCapability(snapshot, "logs");
}

function meaningfulTimestamp(value?: string): boolean {
  if (!value) return false;
  const date = new Date(value);
  return !Number.isNaN(date.getTime()) && date.getUTCFullYear() > 1970;
}

function HealthStateBadge({ state, prefix }: { state: ServiceHealthState; prefix?: string }) {
  const presentation = STATE_PRESENTATION[state];
  const Icon = presentation.icon;
  return (
    <span className={`inline-flex items-center gap-1.5 text-2xs font-medium ${presentation.tone}`}>
      <Icon size={13} aria-hidden />
      {prefix ? `${prefix}: ` : ""}{presentation.label}
    </span>
  );
}

function ExamplePreview() {
  return (
    <figure className="mt-5" data-testid="service-health-preview">
      <figcaption className="mb-3 text-xs font-semibold text-ink-100">
        Example preview - sample data
      </figcaption>
      <div className="heatmap-canvas">
        <div className="heatmap-grid">
          {[
            { name: "checkout", state: "nominal", label: "Normal", events: "1,284", incidents: "0" },
            { name: "payments", state: "pressure", label: "Warning", events: "386", incidents: "1" },
            { name: "search", state: "unknown", label: "Unknown", events: "Not measured", incidents: "Not assessed" },
          ].map((sample) => <div key={sample.name} className="heatmap-service" data-impact={sample.state}>
            <div><span className="text-xs text-ink-300">{sample.label}</span><h3 className="mt-2 text-sm font-semibold text-ink-100">{sample.name}</h3></div>
            <dl className="grid grid-cols-2 gap-3 text-xs"><div><dt className="text-ink-300">Log events</dt><dd className="mt-1 font-medium">{sample.events}</dd></div><div><dt className="text-ink-300">Active incidents</dt><dd className="mt-1 font-medium">{sample.incidents}</dd></div></dl>
          </div>)}
        </div>
      </div>
    </figure>
  );
}

function actionFor(snapshot: ServiceHealthSnapshot): ServiceHealthAvailability | undefined {
  const candidates = [
    ...snapshot.capabilities
      .filter((capability) => capability.family === "logs" || capability.family === "internal" ||
        Object.values(capability.measures).some((measure) => measure.state !== "restricted"))
      .flatMap((capability) => Object.values(capability.measures)),
    ...snapshot.services.flatMap((service) => Object.values(service.availability ?? {})),
  ];
  const knownAction = (item: ServiceHealthAvailability) => Boolean(item.action_id && KNOWN_ACTION_IDS.has(item.action_id));
  const actionable = candidates.find((item) => knownAction(item) && item.state === "error")
    ?? candidates.find((item) => knownAction(item) && item.state === "stale")
    ?? candidates.find((item) => knownAction(item) && item.state === "partial")
    ?? candidates.find((item) => knownAction(item) && item.state === "not_configured")
    ?? candidates.find((item) => knownAction(item) && item.state === "unsupported")
    ?? candidates.find((item) => knownAction(item) && item.state === "restricted");
  if (actionable || hasUsableEvidence(snapshot)) return actionable;
  return candidates.find((item) => item.state === "collecting")
    ?? candidates.find((item) => item.state === "no_data");
}

function GapAction({ snapshot }: { snapshot: ServiceHealthSnapshot }) {
  const access = useEffectiveRole();
  const gap = actionFor(snapshot);
  if (!gap) return null;
  const canManage = !access.loading && (!access.enterprise || access.isAdmin);

  let title = STATE_PRESENTATION[gap.state].detail;
  let label = "Open settings";
  let href = "/settings?section=agent-sources";
  if (gap.action_id === "connect_log_source") {
    title = "Logs not connected";
    label = "Connect a log source";
    href = LOG_SOURCE_DOCS;
  } else if (gap.action_id === "review_log_source") {
    title = "Log connection needs attention";
    label = "Review connection";
  } else if (gap.action_id === "connect_metric_source") {
    title = "Metrics not connected";
    label = "Connect a metric source";
    href = "/agent/metrics";
  } else if (gap.action_id === "review_metric_source") {
    title = "Metric collection needs attention";
    label = "Review metric source";
    href = "/agent/metrics";
  } else if (gap.action_id === "connect_trace_source") {
    title = "Traces not connected";
    label = "Connect a trace source";
    href = "/agent/traces";
  } else if (gap.action_id === "review_trace_source") {
    title = "Trace collection needs attention";
    label = "Review trace source";
    href = "/agent/traces";
  } else if (gap.state === "collecting") {
    title = meaningfulTimestamp(snapshot.next_collection_at)
      ? `Next update ${fmtUntil(snapshot.next_collection_at)}`
      : "Waiting for logs";
    label = "View timing settings";
    href = "/settings?section=service-health";
  } else if (gap.state === "no_data") {
    title = "No logs in this window";
    label = "Review timing settings";
    href = "/settings?section=service-health";
  }

  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
      <p className="text-xs text-ink-300">{title}</p>
      {canManage ? (
        href.startsWith("https://") ? (
          <a className="shrink-0 font-medium text-link hover:underline" href={href} target="_blank" rel="noreferrer">{label}</a>
        ) : (
          <Link className="shrink-0 font-medium text-link hover:underline" to={href}>{label}</Link>
        )
      ) : (
        <span className="inline-flex items-center gap-1.5 text-xs font-medium text-ink-200">
          <LockKeyhole size={13} aria-hidden /> Ask an administrator
        </span>
      )}
    </div>
  );
}

function actionFamily(gap: ServiceHealthAvailability | undefined): string | null {
  if (gap?.action_id === "connect_log_source" || gap?.action_id === "review_log_source") return "logs";
  if (gap?.action_id === "connect_metric_source" || gap?.action_id === "review_metric_source") return "metrics";
  if (gap?.action_id === "connect_trace_source" || gap?.action_id === "review_trace_source") return "traces";
  if (gap?.state === "collecting" || gap?.state === "no_data") return "logs";
  return null;
}

function ServiceHealthLayout({
  children,
  footer,
  snapshot,
  onSelectService,
  workspace = false,
}: {
  children: ReactNode;
  footer?: ReactNode;
  snapshot?: ServiceHealthSnapshot;
  onSelectService: (service: string) => void;
  workspace?: boolean;
}) {
  return (
    <section
      className={workspace ? "heatmap-workspace" : "min-h-40 pt-3"}
      aria-labelledby="service-health-title"
      data-testid={workspace ? "service-health-section" : undefined}
    >
      {children}
      <ServiceTopologyStrip snapshot={snapshot} onSelectService={onSelectService} />
      {footer}
    </section>
  );
}

export function ServiceHealthSection() {
  const query = useServiceHealthQuery();
  const [selectedService, setSelectedService] = useState<string | null>(null);

  if (query.isPending) {
    return (
      <ServiceHealthLayout onSelectService={setSelectedService}>
        <h2 id="service-health-title" className="inline-flex items-center gap-2 text-base font-semibold text-ink-50"><Radio size={17} className="text-ink-300" aria-hidden />Service Heatmap</h2>
        <p className="mt-3 inline-flex items-center gap-2 text-xs text-ink-300"><RefreshCw size={14} className="animate-spin" aria-hidden /> Loading current assessment…</p>
      </ServiceHealthLayout>
    );
  }

  const accessDenied = query.error instanceof ApiError && [401, 403].includes(query.error.status);
  if (query.isError && (!query.data || accessDenied)) {
    const unauthorized = query.error instanceof ApiError && query.error.status === 401;
    return (
      <ServiceHealthLayout onSelectService={setSelectedService}>
        <h2 id="service-health-title" className="inline-flex items-center gap-2 text-base font-semibold text-ink-50"><Radio size={17} className="text-ink-300" aria-hidden />Service Heatmap</h2>
        {accessDenied ? (
          <div role="alert" className="mt-3 rounded-card border border-sev-critical/40 bg-sev-critical/10 p-3 text-xs font-medium text-ink-50">
            {unauthorized ? "Your session is no longer authorized." : "Service Health is unavailable for this session."}
          </div>
        ) : (
          <div className="mt-3">
            <RetryableError error={query.error} onRetry={() => query.refetch()} retrying={query.isRefetching} context="Couldn't load Service Health" />
          </div>
        )}
      </ServiceHealthLayout>
    );
  }

  const snapshot = query.data;
  const realEvidence = hasUsableEvidence(snapshot);
  const state = query.isError ? "stale" : currentState(snapshot, realEvidence);
  const stateCopy = STATE_PRESENTATION[state];
  const showPreview = !realEvidence && PREVIEW_STATES.has(state);
  const families = ["logs", "internal", "metrics", "traces"].filter((family) =>
    family === "logs" || family === "internal" || snapshot.capabilities.some((capability) =>
      capability.family === family && Object.values(capability.measures).some((measure) => measure.state !== "restricted")));
  const familyIssues = families
    .map((family) => ({ family, state: stateForCapability(snapshot, family) }))
    .filter(({ state }) => state !== "ready");
  const gap = actionFor(snapshot);
  const resolvedFamily = actionFamily(gap);
  const additionalFamilyIssues = familyIssues.filter(({ family }) =>
    family !== resolvedFamily && !(showPreview && family === "logs"));
  const affected = snapshot.services.filter((service) => ["critical", "degraded", "pressure", "creeping"].includes(service.severity)).length;

  return (
    <ServiceHealthLayout
      workspace
      snapshot={snapshot}
      onSelectService={setSelectedService}
      footer={(additionalFamilyIssues.length > 0 || gap) && <section className="mt-5 flex flex-wrap items-center justify-between gap-3" aria-label="Data sources">
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">{additionalFamilyIssues.map(({ family, state }) => <HealthStateBadge key={family} prefix={family === "internal" ? "Incidents" : family[0].toUpperCase() + family.slice(1)} state={state} />)}</div>
        <GapAction snapshot={snapshot} />
      </section>}
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 id="service-health-title" className="inline-flex items-center gap-2 text-lg font-semibold text-ink-50"><Radio size={18} className="text-ink-300" aria-hidden />Service Heatmap</h2>
        <div className="flex flex-wrap items-center gap-3 text-xs text-ink-300">
          <span className="inline-flex items-center gap-1.5"><Clock3 size={13} aria-hidden />Last {Math.round(snapshot.window_seconds / 60)} min</span>
          {meaningfulTimestamp(snapshot.generated_at) && <span title={fmtAbs(snapshot.generated_at)}>Updated {fmtRel(snapshot.generated_at)}</span>}
          <div className="flex items-center gap-1">
            <button type="button" className="btn h-8 w-8 justify-center p-0" aria-label="Refresh service health" title="Refresh service health" {...busyButtonProps(query.isFetching, () => void query.refetch())}><RefreshCw size={14} className={query.isFetching ? "animate-spin" : ""} aria-hidden /></button>
            <Link className="btn h-8 w-8 justify-center p-0" to="/settings?section=service-health" aria-label="Service Health Timing settings" title="Service Health Timing settings"><Settings2 size={14} aria-hidden /></Link>
          </div>
        </div>
      </div>

      <div className="mt-3 flex flex-wrap items-center gap-x-4 gap-y-2 text-xs text-ink-300" data-testid="service-health-coverage-summary">
        <span>{snapshot.coverage.total_services} services</span>
        <span className={affected ? "font-medium text-sev-warning-text" : ""}>{realEvidence ? `${affected} need attention` : "Not yet assessed"}</span>
        <span>{snapshot.coverage.observed_services} with data</span>
        {(snapshot.coverage.partial || snapshot.coverage.observed_services < snapshot.coverage.total_services) && <span className="text-sev-warning-text">Incomplete data</span>}
      </div>
      {query.isError && <p className="mt-3 text-xs text-sev-warning-text" role="status">Refresh failed. Showing the last assessment.</p>}
      {snapshot.pending_settings && <p className="mt-2 text-xs text-ink-400">New timing applies on the next collection</p>}

      {snapshot.services.length > 0 && <ServiceHealthExplorer snapshot={snapshot} selectedService={selectedService} onSelectedServiceChange={setSelectedService} />}
      {!realEvidence && <p className="mt-5 text-sm text-ink-300">{stateCopy.detail}</p>}
      {showPreview && <ExamplePreview />}
    </ServiceHealthLayout>
  );
}