import type { Page } from "@playwright/test";

// One story behind the docs pages on decisions, analysis and chat: checkout-api
// logs a payment error the agent has not seen, and declined cards far above
// their usual rate. The answers have the shape and the words the server gives.

const now = Date.parse("2026-12-24T12:35:20Z");
const ago = (seconds: number) => new Date(now - seconds * 1000).toISOString();
const second = (seconds: number) => ago(seconds).replace(".000Z", "Z");
const hour = 3600;

const service = "checkout-api";
const source = "loki:quickstart-loki";
const orders = ["62514", "84005", "17710"];

const timeout = {
  id: "p-6acb9d5646ad",
  template: 'service = checkout-api message = " checkout error: payment processor acme-pay did not answer within <*> , charge aborted " order_id = <*>',
  title: 'New log message in checkout-api: service = checkout-api message = " checkout error: payment processor acme-pay did not answer within <*> , charge aborted…',
  line: (order: string) => `service=checkout-api message="checkout error: payment processor acme-pay did not answer within 30s, charge aborted" order_id=ORD-${order}`,
};
const declined = {
  id: "p-2bd5c51c0edc",
  template: 'service = checkout-api message = " payment declined for order <*> ( card_expired ) "',
  title: 'Spike in checkout-api: service = checkout-api message = " payment declined for order <*> ( card_expired ) "',
  line: (order: string) => `service=checkout-api message="payment declined for order ORD-${order} (card_expired)"`,
};

const newLine = { source, service, pattern_id: timeout.id, template: timeout.template, verdict: "unknown", frequency: 60, baseline: 0, samples: orders.map(timeout.line), model: "heuristic", outcome: "emitted_basic", finding: { Title: timeout.title, Severity: "medium", Category: "anomaly", Confidence: 0 } };
const spike = { source, service, pattern_id: declined.id, template: declined.template, verdict: "spike", frequency: 90, baseline: 1.5, baseline_std: 0.3, score: 15, explanation: "Seen 6 times a second, usually 1.5 times a second (4 times as often), in the last check.", samples: orders.map(declined.line), model: "heuristic", outcome: "emitted_basic", finding: { Title: declined.title, Severity: "critical", Category: "anomaly", Confidence: 0 } };

const detected = [
  { ...newLine, id: "5d0c8a1f4be24c7d", timestamp: ago(13), episode_action: "coalesced", notification_outcome: "not_applicable" },
  { ...newLine, id: "a81f3c6e90d74b52", timestamp: ago(28), episode_action: "opened", notification_outcome: "sent" },
  { ...spike, id: "c27e5b90d1f348a6", timestamp: ago(3 * hour), episode_action: "opened", notification_outcome: "sent" },
];
const shadowed = [
  { pattern_id: timeout.id, template: timeout.template, source, service, rule_name: "default", verdict: "unknown", sample_message: timeout.line(orders[0]), count: 60, occurrences: 1, first_seen: ago(29), last_seen: ago(29) },
  { pattern_id: declined.id, template: declined.template, source, service, rule_name: "default", verdict: "spike", sample_message: declined.line(orders[0]), count: 180, occurrences: 2, first_seen: ago(3 * hour + 15), last_seen: ago(3 * hour) },
];

const counts = (open: number) => {
  const none = { ai_detect: 0, webhook: 0, total: 0 };
  const some = { ai_detect: open, webhook: 0, total: open };
  return { ...some, count_window: "7d", by_status: { open: some, acked: none, resolved: none, all: some } };
};

type Answers = Record<string, unknown>;

async function answer(page: Page, mode: "shadow" | "detect", ai: boolean, open: number, answers: Answers): Promise<void> {
  await page.clock.setFixedTime(now);
  const all: Answers = {
    "/api/agent/status": { status: "ok", mode, patterns: 24, dirty: false, shadow_events: 0, detect_events: 0 },
    "/api/admin/config/agent": { enable: true, mode, ai: { enable: ai }, sources: [], catalog: {}, miner: {}, regex: { rules: [] }, redaction: {}, service_patterns: [] },
    "/api/admin/incidents/counts": counts(open),
    "/api/admin/teams": { teams: [] },
    "/api/admin/members": { members: [] },
    ...answers,
  };
  await page.route("**/api/**", (route) => {
    const found = all[new URL(route.request().url()).pathname];
    return route.fulfill(found ? { json: found } : { status: 404, json: { error: "not found" } });
  });
}

/** AI → Decisions. In Shadow mode nothing was alerted; in Detect mode the shadow entries are from the week before. */
export async function decisionsFixture(page: Page, mode: "shadow" | "detect"): Promise<void> {
  const detect = mode === "detect" ? detected : [];
  const shadow = mode === "shadow" ? shadowed : shadowed.map((event) => ({ ...event, first_seen: ago(7 * 24 * hour), last_seen: ago(7 * 24 * hour) }));
  const spikes = (events: { verdict: string }[]) => events.filter((event) => event.verdict === "spike").length;
  const sum = (values: number[]) => values.reduce((total, value) => total + value, 0);
  await answer(page, mode, false, mode === "detect" ? 2 : 0, {
    "/api/agent/detect": { events: detect },
    "/api/agent/detect/stats": { events: detect.length, outcome_emitted_basic: detect.length, verdict_spike: spikes(detect), verdict_unknown: detect.length - spikes(detect) },
    "/api/agent/shadow": { events: shadow },
    "/api/agent/shadow/stats": { events: shadow.length, total_signals: sum(shadow.map((event) => event.count)), total_occurrences: sum(shadow.map((event) => event.occurrences)), verdict_spike: spikes(shadow), verdict_unknown: shadow.length - spikes(shadow) },
  });
}

const timeoutIncident = { id: "51405122-0909-4ca3-af21-f1680d5fdc88", title: "checkout-api: acme-pay timeouts abort checkouts", service, source };
const declinedIncident = { id: "f4d9e4ed-8691-4292-859f-0b013f372226", title: "checkout-api: declined card payments far above normal", service, source };

const stream = (events: object[]) => ({ status: 200, contentType: "text/event-stream", body: events.map((event) => `data: ${JSON.stringify(event)}\n\n`).join("") });

/** The open acme-pay incident with AI on, and the analysis a run gives. Returns the incident's ID. */
export async function analysisFixture(page: Page): Promise<string> {
  const { id } = timeoutIncident;
  const analysisID = "ffe2ca56-3b0d-4a7e-9c41-7d5e08a1b263";
  const seen = ago(55);
  const summary = "checkout-api can't finish checkouts, because the payment processor acme-pay does not answer within 30 seconds. The error started a minute ago and is new to this service.";
  const steps = ["Check the acme-pay status page.", "Check recent network and DNS changes for checkout-api."];
  const logs = Array.from({ length: 20 }, (_, i) => ({ timestamp: second(50 + Math.floor(i / 4)), severity: "error", source, message: timeout.line(orders[i] ?? String(20000 + i * 137)) }));
  const range = { limit: 20, service, time_range_minutes: 30 };
  const query = { limit: 20, query: service, service };
  const analysis = {
    id: analysisID, incident_id: id, requested_at: ago(9), duration_ms: 8400, model: "demo-model", status: "ok",
    finding: {
      Title: "checkout-api: calls to acme-pay time out", Severity: "high", Category: "dependency", Confidence: 0.78,
      Summary: "checkout-api is failing checkouts because calls to acme-pay time out. The failures started together and match one new log pattern, which points to the dependency rather than checkout-api itself.",
      root_cause_hypotheses: [
        { hypothesis: "acme-pay is slow or unreachable from checkout-api", confidence: 0.78, rationale: "All 60 failing lines report that acme-pay did not answer within 30 seconds." },
        { hypothesis: "A recent checkout-api change lowered its connection pool", confidence: 0.34, rationale: "Possible if a deploy landed just before the first failure. Check recent changes." },
        { hypothesis: "The network path or DNS between checkout-api and acme-pay is degraded", confidence: 0.21, rationale: "Timeouts without error responses can also come from dropped connections." },
      ],
      evidence: [
        { source: "get_related_logs", summary: "60 error lines from checkout-api in the last 30 minutes, all of them acme-pay timeouts.", detail: timeout.line(orders[0]) },
        { source: "list_patterns", summary: "The acme-pay timeout is a new pattern. The only other checkout-api pattern, declined cards, was learned as normal.", detail: timeout.template },
        { source: "snapshot", summary: "The incident says that acme-pay timeouts abort checkouts." },
      ],
      next_steps: ["Check the acme-pay status page and its latency dashboard.", "Compare the first checkout-api timeout with its last deploy time.", "Retry a single payment from inside the checkout-api Pod.", "Turn on the fallback processor if acme-pay stays degraded."],
    },
    tool_calls: [
      { name: "get_related_logs", args: range, duration_ms: 49, output: { tool: "get_related_logs", found: true, available: true, data: { count: 20, end: second(9), logs, logs_total: 60, service, source: "", start: second(9 + 1800), time_range_minutes: 30, truncated: true } } },
      { name: "list_patterns", args: query, duration_ms: 3, output: { tool: "list_patterns", found: true, available: true, data: { count: 2, has_more: false, limit: 20, offset: 0, patterns: [
        { id: timeout.id, template: timeout.template, service, count: 60, baseline: 0, samples: [timeout.line(orders[0])], samples_total: 1, samples_truncated: false },
        { id: declined.id, template: declined.template, service, count: 41230, baseline: 1.5, verdict: "known", samples: [declined.line(orders[0])], samples_total: 1, samples_truncated: false },
      ], query: service, service, total: 2, truncated: false } } },
    ],
  };
  await answer(page, "detect", true, 1, {
    [`/api/admin/incidents/${id}`]: {
      ...timeoutIncident, origin: "ai_detect", severity: "high", resolved: false, channels_enabled: ["slack"], channels_notified: ["slack"], oncall_triggered: false, notify_status: "sent",
      created_at: seen, detection_first_seen: seen, detection_last_seen: seen, occurrence_count: 60,
      content: { AlertName: timeoutIncident.title, Summary: summary, Severity: "high", Category: "dependency", Confidence: 0.82, Suggestions: steps, PatternID: timeout.id, PatternTemplate: timeout.template, Frequency: 60, Baseline: 0, Verdict: "unknown", ServiceName: service, Service: service, Source: source, Logs: timeout.line(orders[0]), Status: "firing" },
    },
    [`/api/admin/incidents/${id}/analyses`]: { analyses: [] },
    [`/api/admin/analyses/${analysisID}`]: analysis,
  });
  await page.route(`**/api/admin/incidents/${id}/analyze/stream`, (route) => route.fulfill(stream([
    { seq: 1, at: ago(9), kind: "run_started" },
    { seq: 2, at: ago(1), kind: "run_finished", analysis_id: analysisID },
  ])));
  return id;
}

/** Chat with AI on, where the first question gets the saved answer. */
export async function chatFixture(page: Page): Promise<void> {
  const session = { id: "0b7c1e52-6f0a-4b7e-8d3c-2a9f41c7d605", status: "idle", seeded: true, created_at: ago(8), updated_at: ago(1) };
  const base = "/api/admin/chat/sessions";
  const found = (incident: typeof timeoutIncident, seconds: number) => ({ id: incident.id, title: incident.title, service, source, resolved: false, created_at: second(seconds) });
  const output = { tool: "search_incidents", found: true, available: true, data: { count: 2, has_more: false, incidents: [found(timeoutIncident, 55), found(declinedIncident, 3 * hour)], limit: 20, offset: 0, total: 2, total_exact: true, truncated: false } };
  const citations = [{ tool: "search_incidents", label: "Searching incident history", locator: "tool-call-call_1" }];
  const content = [
    "### Validated",
    "",
    "- 2 unresolved incidents in the last 24 hours:",
    `  - ${timeoutIncident.title} (opened 55 seconds ago)`,
    `  - ${declinedIncident.title} (opened 3 hours ago)`,
    "",
    "### Speculative",
    "",
    "- Both incidents are about payments in checkout-api, so they may share one cause. Run an analysis on the newest to check.",
  ].join("\n");
  let question = "";
  await answer(page, "detect", true, 2, {});
  await page.route(`**${base}`, (route) => route.fulfill({ json: route.request().method() === "POST" ? { ...session, turns: [] } : { sessions: question ? [session] : [] } }));
  await page.route(`**${base}/${session.id}`, (route) => route.fulfill({ json: { ...session, turns: question ? [
    { id: "turn-1", role: "user", content: question, created_at: ago(0) },
    { id: "turn-2", role: "assistant", content, created_at: ago(0), citations, tool_calls: [{ call_id: "call_1", Name: "search_incidents", Args: '{"limit":20}', Output: JSON.stringify(output), DurationMs: 12, Error: "" }] },
  ] : [] } }));
  await page.route(`**${base}/${session.id}/messages`, (route) => {
    question = (route.request().postDataJSON() as { message: string }).message;
    return route.fulfill(stream([{ seq: 1, at: ago(1), kind: "run_started" }, { seq: 2, at: ago(0), kind: "run_finished" }]));
  });
}
