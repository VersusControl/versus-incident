import type { Page } from "@playwright/test";

// The log patterns the agent learns in the quickstart in five minutes, from the
// demo log generator (scripts/generate_noisy_logs.py).

const now = Date.parse("2026-12-24T12:35:20Z");
const ago = (seconds: number) => new Date(now - seconds * 1000).toISOString();

type Learned = [id: string, service: string, count: number, perSecond: number, lastSeen: number, template: string];

const quickstart: Learned[] = [
  ["p-a735f67d8fb3", "kubelet", 30, 0.103, 5, 'kubelet [ <*> ] : Failed to pull image " <*> " : rpc error: code = NotFound desc = manifest not known'],
  ["p-cf66895f7e1e", "_unknown", 29, 0.109, 20, '2026/05/02 <*> [ error ] <*> <*> upstream timed out ( 110: Connection timed out ) while reading response header from upstream , client: <*> , server: api.example.com , upstream: " <*> "'],
  ["p-7faf3677677a", "jobrunner", 23, 0.102, 5, '{ " level " : " error " , " ts " : " <*> " , " caller " : " <*> " , " msg " : " failed to enqueue job " , " service " : " jobrunner " , " queue " : " emails " , " err " : " redis: nil " }'],
  ["p-7e46505f95da", "_unknown", 20, 0.114, 20, '<*> <*> ERROR <*> --- [ <*> ] [ payments-service ] c.e.p.PaymentController : org.springframework.web.client.HttpServerErrorException$ServiceUnavailable: <*> from upstream'],
  ["p-02687f552c21", "checkout-api", 18, 0.091, 20, '{ " level " :50 , " time " <*> , " pid " <*> , " hostname " : " <*> " , " service " : " checkout-api " , " msg " : " stripe charge failed " , " err " : { " type " : " StripeCardError " , " code " : " card_declined " , " statusCode " :402 } }'],
  ["p-f49a935b1f71", "_unknown", 17, 0.077, 5, '[ <*> <*> , <*> ] ERROR [ ReplicaManager broker = <*> ] Error processing fetch with max size <*> from consumer on partition <*> ( kafka.server.ReplicaManager )'],
  ["p-335d1f6865ea", "orders-api", 15, 0.09, 20, '{ " timestamp " : " <*> " , " severity " : " ERROR " , " resource " : { " type " : " cloud_run_revision " , " labels " : { " service_name " : " orders-api " } } , " jsonPayload " : { " service.name " : " orders-api " , " message " : " context deadline exceeded " } }'],
  ["p-466d49ef1967", "billing-reconciler", 15, 0.093, 5, '<*> ERROR billing::reconciler: service = billing-reconciler mismatch detected account_id = <*> delta_cents = <*>'],
  ["p-ad153477a881", "orders-api", 15, 0.09, 20, '{ " timestamp " : " <*> " , " level " : " Error " , " cloud_RoleName " : " orders-api " , " service " : " orders-api " , " operation_Id " : " <*> " , " message " : " SqlException: Timeout expired " }'],
  ["p-16d4c27db4b7", "worker", 13, 0.118, 5, 'kernel: worker [ <*> ] : segfault at <*> ip <*> sp <*> error <*> in <*>'],
  ["p-6c9d325d8b66", "worker", 13, 0.098, 20, 'service = worker message = " panic: runtime error: invalid memory address or nil pointer dereference "'],
  ["p-f078b806e111", "storefront-jobs", 13, 0.096, 50, '<*> <*> E [ <*> ] service = storefront-jobs Sidekiq -- Job failed: ChargeJob error = " ActiveRecord::RecordNotFound: Couldn\'t find Order "'],
  ["p-14dd69da71e7", "order-processor", 12, 0.072, 5, '{ " timestamp " : " <*> " , " level " : " ERROR " , " service " : " order-processor " , " message " : " DynamoDB ProvisionedThroughputExceededException " , " aws_request_id " : " <*> " , " function_name " : " order-processor-prod " , " function_version " : " $LATEST " }'],
  ["p-372b9284147f", "orders-worker", 12, 0.08, 5, '{ " asctime " : " <*> <*> , <*> " , " name " : " orders.api " , " levelname " : " ERROR " , " service " : " orders-worker " , " message " : " sqlalchemy IntegrityError on orders.idx_user_id " , " trace_id " : " <*> " }'],
  ["p-d229de92c2c7", "django.request", 12, 0.08, 5, '[ django.request ] [ orders ] Internal Server Error: /checkout/ Traceback ( most recent call last ) : File " views.py " , line <*> , in checkout — django.db.utils.OperationalError: server closed the connection'],
  ["p-d7273f486865", "recommendations", 11, 0.085, 20, '{ " @timestamp " : " <*> " , " log.level " : " error " , " service.name " : " recommendations " , " service.version " : " 3.4.1 " , " trace.id " : " <*> " , " span.id " : " <*> " , " message " : " vector store query failed: OOM on shard <*> " }'],
  ["p-574ccbad2d29", "_unknown", 9, 0.077, 20, 'kernel: Out of memory: Killed process <*> ( <*> ) score <*> <*> <*>'],
  ["p-48a1add08bed", "_unknown", 8, 0.077, 35, '<*> <*> UTC [ <*> ] postgres@orders ERROR: duplicate key value violates unique constraint " orders_pkey "'],
  ["p-f083261c893c", "_unknown", 8, 0.077, 20, 'kernel: Out of memory: Killed process <*> ( worker ) <*>'],
];

// What the Docker Compose log examples (file, Elasticsearch, Graylog and SigNoz)
// learn in half a minute: they all write the same demo lines, level included.
const example: Learned[] = [
  ["p-1b3e135f98ce", "jobrunner", 6, 0.2, 2, 'ERROR { " level " : " error " , " ts " : " <*> " , " caller " : " <*> " , " msg " : " failed to enqueue job " , " service " : " jobrunner " , " queue " : " emails " , " err " : " redis: nil " }'],
  ["p-3fbe3aef326a", "cache", 6, 0.2, 2, 'ERROR service = cache message = " redis command timeout host = <*> after <*> "'],
  ["p-6d111b346d40", "archiver", 6, 0.2, 2, 'ERROR service = archiver message = " <*> upload failed: AccessDenied " target = <*>'],
  ["p-609a529218b7", "scheduler", 6, 0.2, 2, 'ERROR service = scheduler message = " cron job failed: exit status <*> " job = <*>'],
  ["p-93db754f053c", "checkout-api", 6, 0.2, 2, 'ERROR { " level " :50 , " time " <*> , " pid " <*> , " hostname " : " <*> " , " service " : " checkout-api " , " msg " : " stripe charge failed " , " err " : { " type " : " StripeCardError " , " code " : " card_declined " , " statusCode " :402 } }'],
  ["p-e29b7d7887ad", "db-pool", 6, 0.2, 2, 'ERROR service = db-pool message = " pool connection recycled after idle timeout error " pool = primary active = <*> idle = <*> retried = true'],
];

type Answers = Record<string, unknown>;

const agentConfig = (mode: string, needed: number, sources: unknown[] = []) => ({ enable: true, mode, ai: { enable: false }, sources, catalog: { auto_promote_after: needed }, miner: {}, regex: { default_pattern: "(?i).*error.*", rules: [] }, redaction: {}, service_patterns: [] });
const agentStatus = (mode: string, patterns: number) => ({ status: "ok", mode, patterns, dirty: false, shadow_events: 0, detect_events: 0 });
const incidentCounts = (open: number) => {
  const none = { ai_detect: 0, webhook: 0, total: 0 };
  const some = { ai_detect: open, webhook: 0, total: open };
  return { ...some, count_window: "7d", by_status: { open: some, acked: none, resolved: none, all: some } };
};

/** Answers these paths. A community deployment has nothing else; a licensed one keeps the routes set up before. */
async function answer(page: Page, edition: "community" | "licensed", answers: Answers): Promise<void> {
  await page.clock.setFixedTime(now);
  const all: Answers = { "/api/admin/incidents/counts": incidentCounts(0), ...answers };
  await page.route("**/api/**", (route) => {
    const found = all[new URL(route.request().url()).pathname];
    if (found) return route.fulfill({ json: found });
    return edition === "licensed" ? route.fallback() : route.fulfill({ status: 404, json: { error: "not found" } });
  });
}

/**
 * Agent Learning → Logs while training: the quickstart after five minutes, or
 * one of the Docker Compose log examples after its first half minute.
 */
export async function learnedLogsFixture(page: Page, from: "quickstart" | "example" = "quickstart"): Promise<void> {
  const [learned, needed, source, since] = from === "quickstart"
    ? [quickstart, 5, "loki:quickstart-loki", 300] as const
    : [example, 10, "file:sample-app", 30] as const;
  const patterns = learned.map(([id, service, count, rate, lastSeen, template]) => ({
    id, service, count, template, source, baseline_frequency: rate, rule_name: "default",
    verdict: count >= needed ? "known" : "", first_seen: ago(since), last_seen: ago(lastSeen),
    // The examples check every 15 seconds and see each pattern three times a check.
    readiness: { ready: count >= needed, seen: count, needed, rate_per_min: count >= needed ? 0 : 12 },
  }));
  await answer(page, "community", {
    "/api/agent/status": agentStatus("training", patterns.length),
    "/api/agent/patterns": { patterns, total: patterns.length, offset: 0, next_offset: null },
    "/api/admin/config/agent": agentConfig("training", needed),
  });
}

// Mean, variance and number of checks for each UTC hour, from eight days of checks
// every 15 seconds on a service that is busiest around noon.
const declinedByHour: [mean: number, variance: number, count: number][] = [
  [0.3725, 0.0354, 1868], [0.5222, 0.0824, 1862], [0.4509, 0.0493, 1854], [0.566, 0.016, 1837],
  [0.8349, 0.03, 1838], [0.9311, 0.0525, 1862], [1.1677, 0.0882, 1821], [1.3317, 0.0265, 1856],
  [1.4669, 0.0294, 1821], [1.4456, 0.0501, 1854], [1.6848, 0.0245, 1861], [1.4782, 0.0606, 1826],
  [1.5322, 0.0761, 1861], [1.6179, 0.0215, 1835], [1.454, 0.0121, 1852], [1.4109, 0.0697, 1859],
  [1.2314, 0.0328, 1838], [1.0062, 0.0255, 1835], [1.0591, 0.0265, 1850], [0.7999, 0.0893, 1852],
  [0.7029, 0.0172, 1849], [0.5451, 0.0154, 1859], [0.3548, 0.0443, 1852], [0.3864, 0.0339, 1843],
];

/** Agent Learning → Logs → one pattern: declined cards in checkout-api, learned for eight days. Returns its ID. */
export async function learnedPatternFixture(page: Page): Promise<string> {
  const id = "p-2bd5c51c0edc";
  const line = (order: string) => `service=checkout-api message="payment declined for order ORD-${order} (card_expired)"`;
  await answer(page, "community", {
    "/api/agent/status": agentStatus("detect", 24),
    "/api/admin/config/agent": agentConfig("detect", 5),
    "/api/agent/services": { services: {}, total: 0, next_offset: null },
    "/api/agent/service-overrides": { overrides: [] },
    "/api/admin/agent/spike-settings": { baseline_mode: "default" },
    [`/api/agent/patterns/${id}`]: {
      id, service: "checkout-api", source: "loki:quickstart-loki", rule_name: "default", verdict: "known", count: 693239,
      template: 'service = checkout-api message = " payment declined for order <*> ( card_expired ) "',
      first_seen: ago(8 * 24 * 3600 + 20), last_seen: ago(20),
      baseline_frequency: 1.5322, baseline_variance: 0.0761, baseline_avg: 0.9999,
      seasonal: declinedByHour.map(([mean, variance, count]) => ({ mean, variance, count })),
      samples: [line("10465"), line("10471"), line("10482")],
    },
  });
  return id;
}

/** Agent Learning → Metrics in the licensed metrics example, after 15 minutes of steady traffic. */
export async function learnedMetricsFixture(page: Page): Promise<void> {
  const row = (signal: string, kind: string, unit: string, mean: number, spread: number, seen: number, sample: string) => ({
    type: "metric", source: "prometheus", service: "checkout", signal, kind, unit, display_mean: mean, display_std: spread,
    expected_mean: mean, expected_std: spread, confident: true, observations: seen, threshold: 20,
    readiness: { ready: true, seen, needed: 20, rate_per_min: 0 }, last_updated: ago(20), latest_sample: `${signal}{service=checkout} = ${sample}`,
  });
  const baselines = [
    row("error_rate", "errors", "%", 0.49177, 0.04723, 34, "0.00518135"),
    row("latency_p99", "latency", "ms", 247.716, 0.23315, 41, "0.247902"),
    row("request_rate", "traffic", "req/s", 11.10914, 0.04033, 41, "11.122"),
  ];
  await answer(page, "licensed", {
    "/api/agent/status": agentStatus("detect", 0),
    "/api/admin/config/agent": agentConfig("detect", 5),
    "/api/agent/baselines": { org: "acme", count: baselines.length, baselines },
  });
}

/** Settings → Data sources in the licensed metrics and traces example. */
export async function dataSourcesFixture(page: Page): Promise<void> {
  await answer(page, "licensed", {
    "/api/agent/status": agentStatus("detect", 0),
    "/api/admin/config/agent": agentConfig("detect", 5, [
      { name: "demo-prom", type: "prometheus", enable: true },
      { name: "demo-traces", type: "traces", enable: true },
    ]),
  });
}

// Log events and patterns of each service in the last five minutes.
const health: [service: string, logs: number, patterns: number][] = [
  ["_unknown", 99, 6],
  ["billing-reconciler", 18, 1],
  ["checkout-api", 74, 2],
  ["django.request", 18, 1],
  ["jobrunner", 80, 1],
  ["kubelet", 29, 1],
  ["order-processor", 25, 1],
  ["orders-api", 29, 2],
  ["orders-worker", 10, 1],
  ["recommendations", 17, 1],
  ["storefront-jobs", 24, 1],
  ["worker", 30, 2],
];

/** Agent Learning → Overview → Services: one incident in checkout-api, and a surge in jobrunner that is over. */
export async function serviceHealthFixture(page: Page): Promise<void> {
  const at = ago(20);
  const ready = { state: "ready" };
  const premium = { state: "restricted", reason_code: "enterprise_required", action_id: "review_enterprise_capability" };
  const severity = (service: string) => service === "checkout-api" ? "degraded" : service === "jobrunner" ? "pressure" : "nominal";
  await answer(page, "community", {
    "/api/agent/status": agentStatus("detect", 20),
    "/api/admin/config/agent": agentConfig("detect", 5),
    "/api/admin/incidents/counts": incidentCounts(1),
    "/api/agent/service-topology": { availability: "not_configured", provenance: [], nodes: [], edges: [] },
    "/api/agent/service-health/settings": { interval_seconds: 60, window_seconds: 300, revision: 0 },
    "/api/agent/service-health": {
      snapshot_id: "ced3527bb9e1f8c76374394f8d92885a", generated_at: at, latest_attempt: at, latest_success: at, next_collection_at: ago(-40),
      settings_revision: 0, window_seconds: 300,
      services: health.map(([service, logs, patterns]) => ({
        org_id: "default", service, domain: "Ungrouped", kind: "unknown", severity: severity(service), assessment_basis: "Logs + patterns + incidents",
        logs: {
          service, source_id: "", matched_logs: logs, unique_patterns: patterns, new_patterns: 0, unknown_patterns: service === "checkout-api" ? 1 : 0,
          spiking_patterns: service === "jobrunner" ? 1 : 0, severity_counts: {}, latest_observation: ago(21), estimated: true,
        },
        availability: { internal: ready, logs: ready }, active_incidents: service === "checkout-api" ? 1 : 0,
      })),
      domains: [{ name: "Ungrouped", severity: "degraded", service_count: 12, observed_count: 12, affected_count: 2 }],
      facets: { degraded: 1, nominal: 10, pressure: 1 },
      coverage: { total_services: 12, observed_services: 12, partial: false },
      capabilities: [
        { family: "logs", measures: { activity: ready, anomalies: ready, patterns: ready } },
        { family: "internal", measures: { incidents: ready, patterns: ready } },
        { family: "metrics", measures: { latency: premium, request_error_ratio: premium, throughput: premium } },
        { family: "traces", measures: { request_context: premium } },
      ],
    },
  });
}

// Services in the order the agent first found them, with the check (one every 15 seconds) that found each.
const found: [service: string, check: number][] = [
  ["_unknown", 0], ["checkout-api", 0], ["orders-api", 0], ["recommendations", 0], ["storefront-jobs", 0], ["worker", 0],
  ["kubelet", 1], ["order-processor", 1], ["billing-reconciler", 2], ["jobrunner", 2], ["django.request", 5], ["orders-worker", 5],
];

/**
 * Agent Learning → Services three days after the agent started, with the
 * default grace of 24 hours: payments-api was added by hand and orders is new.
 */
export async function learnedServicesFixture(page: Page): Promise<void> {
  const grace = 24 * 3600;
  const row = (age: number, manual = false) => ({ first_seen: ago(age), manual, in_grace: age < grace, grace_seconds_remaining: Math.max(0, grace - age) });
  const services = {
    ...Object.fromEntries(found.map(([service, check]) => [service, row(3 * grace + 9500 - check * 15)])),
    "payments-api": row(2 * grace + 4000, true),
    orders: row(6400),
  };
  await answer(page, "community", {
    "/api/agent/status": agentStatus("detect", 20),
    "/api/admin/config/agent": agentConfig("detect", 5),
    "/api/agent/services": { services, total: Object.keys(services).length, offset: 0, next_offset: null },
    "/api/agent/services/orders/grace": { in_grace: true },
  });
}

// Twelve services with logs and traces. POST /checkout normally takes 178.9 ms and slowed down in the last check.
const traced: [service: string, operation: string, logs: number, patterns: number, lastLog: number, p99: number, score: number, weight: number][] = [
  ["auth", "POST /login", 29, 2, 30, 60.176, 0, 0.979],
  ["cart", "GET /cart", 23, 2, 38, 35.053, 0, 0],
  ["catalog", "GET /products", 33, 2, 25, 26.854, 0, 0.196],
  ["checkout", "POST /checkout", 137, 5, 24, 210.529, 84.345, 3.53],
  ["inventory", "GET /stock", 26, 2, 30, 23.081, 9.426, 1.283],
  ["notifications", "POST /send", 51, 3, 22, 71.082, 0, 0],
  ["orders", "GET /orders", 70, 3, 23, 43.999, 0, 0],
  ["payments", "POST /charge", 62, 3, 22, 105.98, 0, 0.132],
  ["recommendations", "GET /recommendations", 30, 2, 34, 115.266, 0, 0.854],
  ["search", "GET /search", 47, 3, 29, 68.785, 0, 0],
  ["shipping", "POST /quote", 27, 2, 30, 83.76, 0, 0.057],
  ["users", "GET /profile", 23, 2, 24, 35.918, 9.254, 1.278],
];

/** Agent Learning → Overview → Services in a licensed deployment with a log and a trace source: checkout is slower than usual. */
export async function licensedServiceHealthFixture(page: Page): Promise<void> {
  const at = ago(20);
  const ready = { state: "ready" };
  const training = { state: "collecting", reason_code: "insufficient_baseline" };
  const services = traced.map(([service, operation, logs, patterns, lastLog, p99, score, weight]) => {
    const slower = score >= 80;
    const seen = { observed_at: ago(21), window_start: ago(320), window_end: at, fresh_until: ago(-279) };
    const measured = (measure: string, value: number, unit: string, signal_ref: string) => ({
      org_id: "acme", service, operation, family: "traces", measure, value, unit, availability: ready, source_ref: "traces", signal_ref, ...seen, provenance: "learned_latest",
    });
    return {
      org_id: "acme", service, domain: "Ungrouped", kind: "unknown", severity: slower ? "critical" : "nominal", ...(slower ? { base_severity: "nominal" } : {}),
      assessment_basis: "Logs + patterns + incidents + Traces",
      logs: { service, source_id: "", matched_logs: logs, unique_patterns: patterns, new_patterns: 0, unknown_patterns: 0, spiking_patterns: 0, severity_counts: { info: logs }, latest_observation: ago(lastLog), estimated: true },
      availability: { internal: ready, logs: ready, "traces.latency": ready, "traces.request_error_ratio": ready }, active_incidents: 0,
      evidence: [measured("latency", p99, "ms", "latency_p99"), measured("request_error_ratio", 0, "ratio", "error_rate")],
      assessment: {
        org_id: "acme", service, regression_score: score, silent: slower ? true : null, confidence: 0.996, reason_code: slower ? "baseline_regression" : "no_regression",
        drivers: [{ family: "traces", measure: "latency", operation, weight }], included_families: ["traces"], algorithm_version: "learned-adverse-z-v2",
        baseline_reference: "learned:traces:latency_p99", assessed_at: at, fresh_until: ago(-279),
        ...(slower ? { regressing: true, severity: "critical", raise_severity: true, alert_state_known: true } : {}),
      },
    };
  });
  await answer(page, "licensed", {
    "/api/agent/status": agentStatus("detect", 31),
    "/api/admin/config/agent": agentConfig("detect", 5),
    "/api/agent/service-topology": { availability: "not_configured", provenance: [], nodes: [], edges: [] },
    "/api/agent/service-health/settings": { interval_seconds: 60, window_seconds: 300, revision: 0 },
    "/api/agent/service-health": {
      snapshot_id: "eafc37863b08ebf415a6be1b288126ba", generated_at: at, latest_attempt: ago(22), latest_success: ago(22), next_collection_at: ago(-40),
      settings_revision: 0, window_seconds: 300, services,
      domains: [{ name: "Ungrouped", severity: "critical", service_count: 12, observed_count: 12, affected_count: 1 }],
      facets: { critical: 1, nominal: 11, regressing: 1, silent_regressions: 1 },
      coverage: { total_services: 12, observed_services: 12, partial: false },
      capabilities: [
        { family: "assessment", measures: { regression_score: ready, silent: ready } },
        { family: "internal", measures: { incidents: ready, patterns: ready } },
        { family: "logs", measures: { activity: ready, anomalies: ready, patterns: ready } },
        { family: "metrics", measures: { latency: training, request_error_ratio: training, throughput: training } },
        { family: "traces", measures: { latency: ready, request_error_ratio: ready, throughput: training } },
      ],
    },
  });
}

/** Agent Learning → Traces in the licensed traces example, after 15 minutes of steady traffic. */
export async function learnedTracesFixture(page: Page): Promise<void> {
  const row = (service: string, operation: string, signal: string, mean: number, spread: number, seen: number, latest: string) => ({
    type: "trace", source: "traces", service, operation, signal, kind: signal === "error_rate" ? "errors" : "latency", unit: signal === "error_rate" ? "%" : "ms",
    display_mean: mean, display_std: spread, expected_mean: mean, expected_std: spread, confident: true, observations: seen, threshold: 20,
    readiness: { ready: true, seen, needed: 20, rate_per_min: 0 }, last_updated: ago(24), latest_sample: `${service} ${operation} ${signal} = ${latest}`,
  });
  const baselines = [
    row("checkout", "GET /orders", "latency_p99", 127.848, 27.417, 47, "149.552"),
    row("checkout", "GET /orders", "error_rate", 0, 0, 59, "0"),
    row("checkout", "POST /checkout", "latency_p99", 129.828, 17.576, 58, "140.883"),
    row("checkout", "POST /checkout", "error_rate", 0, 0, 60, "0"),
    // The query from the example's config, learned as one extra row pair.
    row("_custom_", "service request", "latency_p99", 144.17, 7.589, 43, "149.552"),
    row("_custom_", "service request", "error_rate", 0, 0, 60, "0"),
  ];
  await answer(page, "licensed", {
    "/api/agent/status": agentStatus("detect", 0),
    "/api/admin/config/agent": agentConfig("detect", 5),
    "/api/agent/baselines": { org: "acme", count: baselines.length, baselines },
  });
}

/** AI → SLIs/SLOs: the first proposals for two services whose requests, errors and latency are measured. */
export async function sloProposalsFixture(page: Page): Promise<void> {
  const budget = (left: number, used: number) => ({ ratio: left, minutes: left * 30 * 24 * 60, consumed_ratio: used });
  const alerts = (left: number) => [
    { name: "fast", long_window: "1h0m0s", short_window: "5m0s", burn_rate: 14.4, bad_ratio_threshold: Number((14.4 * left).toFixed(6)), budget_pct_per_window: 2, enforced: true },
    { name: "slow", long_window: "6h0m0s", short_window: "30m0s", burn_rate: 6, bad_ratio_threshold: Number((6 * left).toFixed(6)), budget_pct_per_window: 5, enforced: true },
  ];
  const proposal = (service: string, priority: number, answered: number, answeredRoom: number, answeredUsed: number, seen: number, score: number, fast: number, fastRoom: number, fastUsed: number, p99: number) => {
    const title = service[0].toUpperCase() + service.slice(1);
    const failed = ((1 - answered) * 100).toFixed(1);
    const common = { window_days: 30, breaching: false, valid_events: "all requests the service handled in the window", adoptable: true, adopted: false };
    const evidence = (observations: number, s: number) => ({ observations, confident: true, incident_count: 0, window_days: 14, score: s });
    return {
      service, generated_at: ago(1220), version: 1, priority,
      summary: `${title} answers almost every request without an error, and nearly all of them within 250 ms.`,
      slis: [
        {
          ...common, name: `${title} availability`, type: "availability", signal: "error_rate", objective: 0.99, confidence: 0.9,
          rationale: `About ${failed}% of requests fail, so 99% leaves room for a bad hour without hiding a real problem.`,
          query: `sum(rate(demo_http_requests_total{service="${service}",code=~"5.."}[5m])) / sum(rate(demo_http_requests_total{service="${service}"}[5m]))`,
          good_events: "requests the service answered without a server error", observed: answered, headroom_pp: answeredRoom,
          error_budget: budget(0.01, answeredUsed), burn_alerts: alerts(0.01), evidence: evidence(seen, score),
        },
        {
          ...common, name: `${title} latency`, type: "latency", signal: "latency_p99", objective: 250, confidence: 0.85,
          rationale: `The slowest 1% of requests take about ${Math.round(p99)} ms, so 250 ms is a limit the service can keep.`,
          query: `1 - (sum(rate(demo_http_request_duration_seconds_bucket{service="${service}",le="0.25"}[5m])) / sum(rate(demo_http_request_duration_seconds_count{service="${service}"}[5m])))`,
          threshold_ms: 250, objective_ratio: 0.995, good_events: "requests served in under 250 ms", observed: fast, observed_p99_ms: p99, headroom_pp: fastRoom,
          error_budget: budget(0.005, fastUsed), burn_alerts: alerts(0.005), evidence: evidence(41, 0.532),
        },
      ],
    };
  };
  const recommendations = [
    proposal("payments", 0.073, 0.9978, 0.7811, 0.2189, 41, 0.532, 0.9979, 0.2924, 0.4151, 246.8798),
    proposal("checkout", 0.072, 0.9951, 0.5082, 0.4918, 34, 0.518, 0.9959, 0.0929, 0.8141, 247.7158),
  ];
  const status = { enabled: true };
  await answer(page, "licensed", {
    "/api/agent/status": agentStatus("detect", 0),
    "/api/admin/config/agent": { ...agentConfig("detect", 5), ai: { enable: true } },
    "/api/agent/slo-recommendations": { org: "acme", count: recommendations.length, recommendations, status },
    "/enterprise/api/agent/slo-autodefine/config": { cadence: "24h0m0s", enabled: true, min_cadence: "1h0m0s", status },
  });
}

/** AI → Alert fatigue in the licensed webhook quickstart, after the same warning alert came five times. */
export async function alertFatigueFixture(page: Page): Promise<void> {
  const labels = { alertname: "DiskSpaceLow", severity: "warning", instance: "worker-03:9100", job: "node" };
  const summary = "Disk /var is 91% full";
  // The first message was sent four minutes ago and the alert came again a minute ago, so the spam mark still runs.
  const finding = {
    id: 1, fingerprint: "||t:455e7f8734ee0833e447269529e98daa|warning", source: "", service: "", severity: "warning",
    alert_content: {
      receiver: "versus", status: "firing",
      alerts: [{ status: "firing", labels, annotations: { summary, description: "worker-03 has less than 10% free space on /var." }, startsAt: ago(300), fingerprint: "f0e1d2c3b4a59687" }],
      groupLabels: { alertname: "DiskSpaceLow" }, commonLabels: labels, commonAnnotations: { summary }, externalURL: "http://localhost:9093", version: "4",
    },
    repeat_count: 5, detection_occurrence_count: 0, first_seen: ago(240), last_seen: ago(60), status: "fatigued", mark_ended: false, routed_channel: "suppressed",
    priority_score: 0.4294, priority_reason: "score=0.4294 severity=0.5 novelty=0.2 service_tier=0.5", floor: false, unreachable: false,
  };
  const api = "/enterprise/api/alert-fatigue";
  await answer(page, "licensed", {
    "/api/agent/status": agentStatus("training", 0),
    "/api/admin/config/agent": agentConfig("training", 5),
    [`${api}/config`]: { enabled: true, pending_review: false },
    [`${api}/custom-channel`]: { configured: false },
    [`${api}/fingerprints`]: { fingerprints: [finding], total: 1, page: 1, page_size: 50 },
    [`${api}/analytics`]: {
      window: "7d", total: 1, by_status: { fatigued: 1 }, noise_ratio: 1, diverted: 1, routed: 0, suppressed: 1, divert_failed: 0,
      reclaim_count: 0, reclaim_rate: 0, top_noisy: [], trend: [{ day: "2026-12-24", total: 1, fatigued: 1 }],
    },
  });
}
