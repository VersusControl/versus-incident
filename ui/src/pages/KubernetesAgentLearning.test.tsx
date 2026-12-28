// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, createKubernetesApi, type KubernetesAgentSettings, type KubernetesLearningFinding, type KubernetesLearningFindingsPage, type KubernetesLearningStatus, type KubernetesLearningWorkload, type KubernetesLogSourceType } from "@/lib/api";
import { amountText, evidenceSource, findingsCountText, findingValueText, findingWorkloadLabel, laneName, laneState, layerName, layerStateLabel, learnedText, learningWarnings, noAlertReason, notReadyPods, ratioText, rolloutPods, scaleMax, seenText, subjectKindLabel, titleUnit, unitWord } from "@/lib/kubernetesLearning";
import { machineWords } from "@/lib/machineWords";
import { KubernetesClusterContext, kubernetesKey } from "@/lib/useKubernetesCluster";
import { KubernetesAgentTab } from "./KubernetesAgentTab";

const types: KubernetesLogSourceType[] = ["loki", "elasticsearch", "cloudwatchlogs", "graylog", "splunk", "signoz"];
const fields = { namespace: "namespace", pod: "pod", container: "container" };
const settings: KubernetesAgentSettings = {
  learning: { logs: true, events: true, metrics: true, traces: false, scope: { include: [], exclude: [] } },
  break_logs: { linked_source: "", fields: Object.fromEntries(types.map((type) => [type, fields])) as KubernetesAgentSettings["break_logs"]["fields"] },
  sources: [],
  detected: { metrics_server: true, traces: null, workloads: 8, namespaces: 2, trace_toggle: { state: "disabled", reason: "no_backend", message: "No tracing backend was found in this cluster. Link one as a trace data source.", linked_source: { name: "tempo-stg", answered: false, class: "timeout" } } },
  can_write: true, linked_source_missing: false,
};

const running: KubernetesLearningStatus = {
  state: "running", reason: "", workers: 1, observed_at: "2026-12-18T18:05:00Z",
  clusters: [{ cluster: "east", owner: "worker-1", stale: false, updated_at: "2026-12-18T18:04:30Z", first_grace_ends_at: "2026-12-19T09:12:00Z", findings_today: { total: 7, shadow: 6, notified: 1 }, lanes: [
    { lane: "logs", state: "learning", reason: "Follows the logs of 24 of 310 workloads, the most it can at once. To choose which, narrow the namespaces in Edit scope, which applies to logs, events, metrics and traces.", detail: "logs followed for 24 of 310 workloads: stream budget 32 (logs.streams)", paused: false, learned: 24, target: 310 },
    { lane: "metrics", state: "learning", reason: "Metrics Server is not answering, so CPU and memory are not checked. Check that it runs in the cluster.", paused: true, learned: 301, target: 310 },
    { lane: "events", state: "learning", reason: "", paused: false, learned: null, target: null },
  ] }],
  warnings: [{ lane: "metrics", text: "Metrics Server is not answering, so CPU and memory are not checked. Check that it runs in the cluster." }, { lane: "logs", text: "The cluster is not sending logs. Check the cluster connection." }],
  effective_settings: { first_grace: { value: "24h", source: "default" } },
};

function finding(index: number, overrides: Partial<KubernetesLearningFinding> = {}): KubernetesLearningFinding {
  return {
    cluster: "east", key: `f-${index}`, state: "open", layer: "sibling", subject_kind: "pod", subject: `shop/api-${index}`, workload: "shop/api", verdict: "CPU is far above the other Pods of api", verdict_code: "busy_pod",
    delivery: "shadow", end_reason: "", incident_id: "", values: [{ name: "CPU", code: "cpu", unit: "m", value: 217.10000000000002, against: 10.9, against_what: "typical level of the other Pods", ratio: 19.9 }], churn: "", shadow_reason: "layer_in_shadow",
    first_seen: "2026-12-18T17:54:00Z", last_seen: "2026-12-18T18:03:00Z", repeats: 5, ...overrides,
  };
}
const rollout = finding(2, {
  key: "rollout", layer: "version", subject_kind: "rollout", subject: "payments/payment-service-7f9c8d6b5", workload: "payments/payment-service", shadow_reason: "first_grace", repeats: 20, first_seen: "2026-12-18T17:31:00Z",
  verdict: "The rollout is stuck: the new Pods are not ready since 17:29 UTC. 1 new Pod waiting for a node.",
  values: [{ name: "New Pods ready", code: "new_pods_ready", unit: "pods", value: 0, against: null, against_what: "", ratio: null }, { name: "New Pods wanted", code: "new_pods_wanted", unit: "pods", value: 1, against: null, against_what: "", ratio: null }, { name: "New Pods waiting for a node", code: "new_pods_not_scheduled", unit: "pods", value: 1, against: null, against_what: "", ratio: null }],
});
const cpu = finding(3, {
  key: "cpu", layer: "baseline", subject_kind: "workload", subject: "checkout/checkout-api", workload: "checkout/checkout-api", verdict: "CPU above its usual level", delivery: "notified", shadow_reason: "", incident_id: "inc-9", repeats: 8, first_seen: "2026-12-18T17:24:00Z",
  values: [{ name: "CPU", code: "cpu", unit: "cores", value: 0.42, against: 0.11, against_what: "usual level", ratio: 3.8 }],
});
const notServed = { state: "disabled", reason: "not_served", message: "Metrics Server was not found in this cluster. Install it, then turn Metrics on." } as const;
const page = (items: KubernetesLearningFinding[] | null, next: string | null = null): KubernetesLearningFindingsPage => ({ items, next_cursor: next });
const workload = (overrides: Partial<KubernetesLearningWorkload> = {}): KubernetesLearningWorkload => ({
  cluster: "east", namespace: "payments", workload: "payment-service", state: "known", open_findings: 1, updated_at: "2026-12-18T18:00:00Z",
  layer_states: [{ layer: "baseline", state: "learning", reason: "" }, { layer: "sibling", state: "too_few_replicas", reason: "One replica" }, { layer: "version", state: "watching_rollout", reason: "" }], ...overrides,
});

type StatusSource = KubernetesLearningStatus | Error | (() => Promise<KubernetesLearningStatus>);
type FindingsSource = KubernetesLearningFindingsPage | ((cursor?: string, state?: string) => KubernetesLearningFindingsPage);

function tree(client: QueryClient, cluster: string) {
  return <QueryClientProvider client={client}><KubernetesClusterContext.Provider value={{ client: api, cluster, multiple: true, clusters: [], key: (...parts) => kubernetesKey(cluster, ...parts) }}><MemoryRouter><KubernetesAgentTab /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>;
}

function mount({ value = settings, status = running as StatusSource, findings = page([]) as FindingsSource, lookup = workload() as KubernetesLearningWorkload | ((namespace: string, name: string) => KubernetesLearningWorkload) } = {}) {
  vi.spyOn(api, "kubernetesAgentSettings").mockResolvedValue(value);
  const statusRead = vi.spyOn(api, "kubernetesLearningStatus").mockImplementation(async () => { if (status instanceof Error) throw status; return typeof status === "function" ? status() : status; });
  const findingsRead = vi.spyOn(api, "kubernetesLearningFindings").mockImplementation(async (options) => typeof findings === "function" ? findings(options.cursor, options.state) : findings);
  const lookupRead = vi.spyOn(api, "kubernetesLearningWorkload").mockImplementation(async (namespace, name) => typeof lookup === "function" ? lookup(namespace, name) : lookup);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  const view = render(tree(client, "east"));
  return { client, statusRead, findingsRead, lookupRead, rerender: (cluster: string) => view.rerender(tree(client, cluster)) };
}

const learning = () => screen.getByRole("region", { name: "Agent learning" });
// The card mounts once the Agent settings answer, so wait for it before reading its text.
const ready = async (text: string) => within(await screen.findByRole("region", { name: "Agent learning" })).findByText(text);
const findingsCard = () => screen.getByRole("region", { name: "Findings" });
const switches = () => within(learning()).getAllByRole("switch") as HTMLInputElement[];
const laneRow = (lane: string) => learning().querySelector(`tr[data-lane="${lane}"]`) as HTMLElement;
const openGuide = () => fireEvent.click(within(learning()).getByRole("button", { name: "Anomaly detection guide" }));

/** The rules every render of the tab keeps: no dot separators, no update time, no ellipsis. */
function expectCleanText() {
  const text = document.body.textContent ?? "";
  expect(text).not.toMatch(/[·•∙…]| \. /);
  expect(text).not.toMatch(/Updated|Last update/i);
  // Read node by node, so two lines do not join into one word; config examples are shown as they are typed.
  const nodes = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  const shown: string[] = [];
  for (let node = nodes.nextNode(); node; node = nodes.nextNode()) if (!node.parentElement?.closest("code, pre, style, script")) shown.push(node.textContent ?? "");
  expect(machineWords(shown.join("\n"))).toEqual([]);
}

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

describe("Kubernetes learning card", () => {
  it("shows workers, first grace, findings today and one row per lane in order, with no update time", async () => {
    mount();
    await ready("Running");
    const summary = screen.getByLabelText("Learning summary");
    expect(summary.textContent).toContain("Learning workers1");
    expect(summary.textContent).toContain("Ready to alertDec 1909:12 UTC");
    expect(summary.children).toHaveLength(3);
    expect(summary.className).toContain("sm:grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)_minmax(0,2fr)]");
    expect(summary.textContent).toContain("Findings today7");
    expect(within(summary).getByText("6 not alerted")).toBeTruthy();
    expect(within(summary).getByText("1 alerted")).toBeTruthy();
    const lanes = [...learning().querySelectorAll("tr[data-lane]")].map((row) => row.getAttribute("data-lane"));
    expect(lanes).toEqual(["logs", "events", "metrics", "traces"]);
    expect(switches().map((control) => control.getAttribute("aria-label"))).toEqual(["Logs learning", "Events learning", "Metrics learning", "Traces learning"]);
    expect(within(laneRow("metrics")).getByText("Paused")).toBeTruthy();
    expect(within(laneRow("metrics")).getByText("301 of 310 workloads")).toBeTruthy();
    expect(within(laneRow("metrics")).getByText("Metrics Server is not answering, so CPU and memory are not checked. Check that it runs in the cluster.")).toBeTruthy();
    // Events shows its normal state; its unknown progress is Unknown, never 0.
    expect(within(laneRow("events")).getByRole("switch", { name: "Events learning" })).toBeTruthy();
    expect(within(laneRow("events")).getByText("Learning")).toBeTruthy();
    expect(within(laneRow("events")).getByText("Unknown")).toBeTruthy();
    expect(laneRow("events").textContent).not.toMatch(/limit/i);
    expect(within(laneRow("traces")).getByText("Off")).toBeTruthy();
    expect(within(laneRow("traces")).getByText("Not learning")).toBeTruthy();
    expect(within(laneRow("traces")).getByText("tempo-stg did not answer. It took too long to answer. Check its load.")).toBeTruthy();
    expectCleanText();
  });

  it("shows every null as Unknown, never as zero or an empty bar", async () => {
    mount({ status: { ...running, workers: null, clusters: [{ ...running.clusters![0], first_grace_ends_at: null, findings_today: null, lanes: null }] } });
    await ready("Running");
    const summary = screen.getByLabelText("Learning summary");
    // An unknown grace is not drawn at all, and the two cells left share the row.
    expect(summary.textContent).toBe("Learning workersUnknownFindings todayUnknown");
    expect(summary.children).toHaveLength(2);
    expect(summary.className).toContain("sm:grid-cols-[minmax(0,1fr)_minmax(0,2fr)]");
    expect(within(summary).getByRole("img", { name: "Findings today unknown" }).className).toContain("border-dashed");
    for (const lane of ["metrics", "logs"]) {
      expect(within(laneRow(lane)).getAllByText("Unknown").length).toBeGreaterThan(0);
      expect(laneRow(lane).textContent).not.toMatch(/\b0 of\b/);
    }
    expectCleanText();
  });

  it("puts every warning behind one marker next to the title, with unknown and empty lanes under General, and none in the page", async () => {
    mount({ status: { ...running, warnings: [...running.warnings, { lane: "", text: "The learning workers run with different settings." }, { lane: "network", text: "A line from a newer server." }] } });
    await ready("Running");
    const marker = screen.getByRole("button", { name: "Warnings 4" });
    expect(marker.closest("header")?.querySelector("h2")?.textContent).toBe("Agent");
    expect(screen.getAllByRole("button", { name: /^Warnings/ })).toHaveLength(1);
    // No warning text outside the popover: the metrics reason sits in its lane row, the others nowhere.
    expect(document.body.textContent).not.toContain("The learning workers run with different settings.");
    fireEvent.focus(marker);
    const items = within(await screen.findByRole("list", { name: "Learning warnings" })).getAllByRole("listitem").map((item) => item.textContent);
    expect(items).toEqual(["MetricsMetrics Server is not answering, so CPU and memory are not checked. Check that it runs in the cluster.", "LogsThe cluster is not sending logs. Check the cluster connection.", "GeneralThe learning workers run with different settings.", "GeneralA line from a newer server."]);
    expectCleanText();
    cleanup();
    mount({ status: { ...running, warnings: [] } });
    await ready("Running");
    expect(screen.queryByRole("button", { name: /^Warnings/ })).toBeNull();
  });

  it("says how to turn learning on when the worker is not running, with a one-line Findings card", async () => {
    const { findingsRead } = mount({ status: { state: "not_running", reason: "No learning worker is running. Turn it on in your Helm values, or check that its Pods are running.", workers: 0, clusters: [], warnings: [], effective_settings: null, observed_at: null } });
    await ready("Learning is not running");
    expect(within(learning()).getByText(/Turn it on in your Helm values/)).toBeTruthy();
    expect(within(learning()).getByRole("link", { name: "How to turn on learning" }).getAttribute("href")).toBe("https://docs.versusincident.com/#/agent/kubernetes/agent-learning");
    expect(within(learning()).queryByText("Running")).toBeNull();
    expect(within(findingsCard()).queryByRole("tablist")).toBeNull();
    expect(within(findingsCard()).getByText("Learning is not running")).toBeTruthy();
    expect(findingsRead).not.toHaveBeenCalled();
    openGuide();
    expect(within(within(learning()).getByRole("region", { name: "Anomaly detection guide" })).getAllByRole("heading")[0].textContent).toBe("Learning worker");
    expectCleanText();
  });

  it("disables every learning control with Needs Enterprise and shows the Findings card with one line and no tabs", async () => {
    const { findingsRead, lookupRead } = mount({ status: { state: "needs_enterprise", reason: "Learning needs Versus Enterprise.", workers: null, clusters: null, warnings: [], effective_settings: null, observed_at: null } });
    await ready("Needs Enterprise");
    expect(switches().every((control) => control.disabled)).toBe(true);
    expect((within(learning()).getByRole("button", { name: "Edit scope" }) as HTMLButtonElement).disabled).toBe(true);
    expect(within(findingsCard()).getByText("Needs Enterprise")).toBeTruthy();
    expect(within(findingsCard()).queryByRole("tab")).toBeNull();
    expect(findingsRead).not.toHaveBeenCalled();
    expect(lookupRead).not.toHaveBeenCalled();
    expectCleanText();
  });

  it("shows the Postgres reason", async () => {
    mount({ status: { state: "needs_postgres", reason: "Learning keeps its data in Postgres. Switch the Versus main storage to Postgres to use it.", workers: null, clusters: null, warnings: [], effective_settings: null, observed_at: null } });
    await ready("Needs a Postgres database");
    expect(screen.getByText("Learning keeps its data in Postgres. Switch the Versus main storage to Postgres to use it.")).toBeTruthy();
  });

  it("shows a stale record as stale, withholds its lanes and gives no update time", async () => {
    mount({ status: { ...running, clusters: [{ ...running.clusters![0], stale: true }] } });
    await ready("Status is out of date");
    expect(within(learning()).queryByText("Running")).toBeNull();
    expect(screen.queryByText(/301 of 310/)).toBeNull();
    expectCleanText();
  });

  const pill = (name: string) => within(learning()).getByText(name, { selector: "[role=status]" });
  const lanesAre = (state: string, reason = "") => running.clusters![0].lanes!.map((lane) => ({ ...lane, state, reason, paused: false }));

  it("says in amber that nothing is learned, why, and keeps the rows and numbers", async () => {
    const failing = "Learning from logs stopped on an internal error. Versus tries again at 14:20 UTC. Everything else keeps learning. If this repeats, report it with the learning worker's log.";
    const nothing = "Nothing is learned right now. The reason for each kind of learning says what to do.";
    const lanes = lanesAre("unavailable", "Versus could not read this from the cluster.").map((lane) => lane.lane === "logs" ? { ...lane, reason: failing } : lane);
    mount({ status: { ...running, state: "not_learning", reason: nothing, warnings: [], clusters: [{ ...running.clusters![0], lanes }] } });
    await waitFor(() => expect(pill("Not learning").className).toContain("pill-warn"));
    expect(within(learning()).queryByText("Running")).toBeNull();
    expect(within(learning()).getByText(nothing)).toBeTruthy();
    const logs = learning().querySelector<HTMLElement>('tr[data-lane="logs"]')!;
    expect(within(logs).getByText("Unavailable")).toBeTruthy();
    expect(within(logs).getByText("24 of 310 workloads")).toBeTruthy();
    expect(within(logs).getByText(failing)).toBeTruthy();
    expect(within(learning()).getByText("Findings today").closest("div")!.textContent).toContain("7");
    expect(within(findingsCard()).getAllByRole("tab").length).toBeGreaterThan(1);
    expectCleanText();
  });

  it("shows a first start as starting, and a cluster that stopped on an error as not learning", async () => {
    const nothing = "Nothing is learned right now. The reason for each kind of learning says what to do.";
    const starting = lanesAre("starting").map((lane, index) => index ? { ...lane, state: "waiting for inventory" } : lane);
    const from = (reason: string, warnings: KubernetesLearningStatus["warnings"]): KubernetesLearningStatus => ({ ...running, state: "not_learning", reason, warnings, clusters: [{ ...running.clusters![0], lanes: starting }] });
    mount({ status: from(nothing, [{ lane: "", text: "Saved history is behind." }]) });
    await ready("Findings today");
    expect(pill("Starting").className).toContain("pill-accent");
    expect(learning().querySelector(".pill-warn, .pill-bad")).toBeNull();
    expect(within(learning()).queryByText(nothing)).toBeNull();
    cleanup();
    const stopped = "Learning for this cluster stopped on an internal error. Versus tries again on its own, from what it last saved.";
    mount({ status: from(stopped, [{ lane: "", text: stopped }]) });
    await waitFor(() => expect(pill("Not learning").className).toContain("pill-warn"));
    expect(within(learning()).getByText(stopped)).toBeTruthy();
    cleanup();
    const noLanes = "Learning is starting for this cluster. If this lasts over 10 minutes, check the learning worker's log.";
    mount({ status: { ...running, state: "not_learning", reason: noLanes, warnings: [], clusters: [{ ...running.clusters![0], lanes: [] }] } });
    await ready(noLanes);
    expect(learning().querySelector(".pill-bad, [role=alert]")).toBeNull();
  });

  it("still reads an older server, which sends running with every kind unavailable", async () => {
    mount({ status: { ...running, clusters: [{ ...running.clusters![0], lanes: lanesAre("unavailable") }] } });
    await ready("Running");
    expect(within(learning()).getAllByText("Unavailable")).toHaveLength(3);
  });

  it("keeps stale and no owner ahead of not learning", async () => {
    mount({ status: { ...running, state: "not_learning", clusters: [{ ...running.clusters![0], stale: true }] } });
    await ready("Status is out of date");
    cleanup();
    mount({ status: { ...running, state: "not_learning", clusters: [{ ...running.clusters![0], owner: "" }] } });
    await ready("Waiting for a learning worker");
  });

  it("tells no owner, unknown owner and all lanes off apart", async () => {
    mount({ status: { ...running, reason: "Every learning worker is busy.", clusters: [{ cluster: "east", owner: "", stale: false, updated_at: null, lanes: [] }] } });
    await ready("Waiting for a learning worker");
    expect(screen.getByText("Every learning worker is busy.")).toBeTruthy();
    cleanup();
    mount({ status: { ...running, clusters: [{ ...running.clusters![0], owner: null }] } });
    await ready("Status unknown");
    cleanup();
    mount({ value: { ...settings, learning: { ...settings.learning, logs: false, events: false, metrics: false } }, status: { ...running, state: "not_running" } });
    await ready("Anomaly detection is off");
    cleanup();
    // Events alone keeps detection on.
    mount({ value: { ...settings, learning: { ...settings.learning, logs: false, metrics: false } }, status: { ...running, state: "not_running" } });
    await ready("Learning is not running");
    cleanup();
    mount({ value: { ...settings, learning: { ...settings.learning, logs: false, events: false, metrics: false } }, status: { ...running, state: "not_running" } });
    await ready("Anomaly detection is off");
  });

  it("shows an unavailable status as unavailable, never as zero or running", async () => {
    mount({ status: new ApiError(500, "unavailable") });
    await ready("Could not load the learning status.");
    expect(within(learning()).queryByText("Running")).toBeNull();
    expect(screen.queryByText("Learning workers")).toBeNull();
  });

  it("polls the status and the findings about every 30 seconds", async () => {
    const { client } = mount();
    await ready("Running");
    for (const key of [kubernetesKey("east", "kubernetes-learning-status"), kubernetesKey("east", "kubernetes-learning-findings", "open")]) {
      const query = client.getQueryCache().find({ queryKey: key });
      expect((query?.options as { refetchInterval?: unknown }).refetchInterval).toBe(30_000);
    }
  });

  it("keeps the guide to the worker how-to and the connectors.yaml example, with no effective settings", async () => {
    mount();
    await ready("Running");
    openGuide();
    const guide = within(learning()).getByRole("region", { name: "Anomaly detection guide" });
    expect(within(guide).getAllByRole("heading").map((heading) => heading.textContent)).toEqual(["Change in connectors.yaml", "Learning worker"]);
    expect(within(guide).queryByRole("table")).toBeNull();
    expect(screen.queryByText("Effective settings")).toBeNull();
    expect(screen.queryByText(/Rebuild/)).toBeNull();
    expect(within(guide).getByRole("link", { name: "Guide" }).getAttribute("href")).toBe("https://docs.versusincident.com/#/agent/kubernetes/agent-learning");
  });
});

describe("Kubernetes learning card layout", () => {
  it("opens the guide on its own row of the header, outside the title", async () => {
    mount();
    await ready("Running");
    openGuide();
    const guide = within(learning()).getByRole("region", { name: "Anomaly detection guide" });
    expect(guide.parentElement).toBe(learning().querySelector("header"));
    expect(guide.className.split(" ")).toEqual(expect.arrayContaining(["basis-full", "min-w-0"]));
    openGuide();
    expect(within(learning()).queryByRole("region", { name: "Anomaly detection guide" })).toBeNull();
  });

  it("reaches the lanes' scroll box by keyboard and keeps Edit scope on one line", async () => {
    mount();
    await ready("Running");
    const box = within(learning()).getByRole("region", { name: "What Versus learns from" });
    expect(box.tabIndex).toBe(0);
    expect(box.contains(screen.getByRole("table", { name: "What Versus learns from" }))).toBe(true);
    expect(within(laneRow("logs")).getByRole("button", { name: "Edit scope" }).className).toContain("whitespace-nowrap");
  });
});

describe("Kubernetes traces lane reason", () => {
  const unlinked = "Found tempo in namespace monitoring. Link it as a trace data source to learn from it.";
  const found = { traces: { kind: "tempo", namespace: "monitoring" }, trace_toggle: { state: "enabled", reason: "trace_store_found", message: "Found tempo in namespace monitoring." } } as const;
  const mountTraces = (lane: { state: string; reason: string; paused: boolean; learned?: number; target?: number }, on = true, detected: Partial<KubernetesAgentSettings["detected"]> = found) => mount({
    value: { ...settings, learning: { ...settings.learning, traces: on }, detected: { ...settings.detected, ...detected } },
    status: { ...running, clusters: [{ ...running.clusters![0], lanes: [{ lane: "traces", learned: null, target: null, ...lane }] }] },
  });
  const why = () => (laneRow("traces") as HTMLTableRowElement).cells[4].textContent;
  const tracesSwitch = () => within(laneRow("traces")).getByRole("switch", { name: "Traces learning" }) as HTMLInputElement;

  it.each([
    ["the backend to link", unlinked, unlinked],
    ["how to link a source", "Link a trace data source to this cluster to learn from its traces.", "Link a trace data source to this cluster to learn from its traces."],
    ["an unknown reason in the server's words", "A newer worker's reason.", "A newer worker's reason."],
    ["a reason of two sentences in full", `${unlinked} 5 traces were skipped.`, `${unlinked} 5 traces were skipped.`],
    ["nothing when the worker gives no reason", "", ""],
  ])("shows %s while paused", async (_, reason, text) => {
    mountTraces({ state: "paused", reason, paused: true });
    await ready("Running");
    expect(within(laneRow("traces")).getByText("Paused")).toBeTruthy();
    expect(why()).toBe(text);
    // The switch is open, so nothing describes it as locked.
    expect(tracesSwitch().disabled).toBe(false);
    expect(tracesSwitch().hasAttribute("aria-describedby")).toBe(false);
    expectCleanText();
  });

  it.each([
    ["a short error", "The data source tempo did not send traces: it took too long to answer. Check its load."],
    ["a long unbroken error", `The data source ${"x".repeat(400)} did not send traces.`],
  ])("shows %s in the server's words while unavailable, wrapping in its cell", async (_, reason) => {
    mountTraces({ state: "unavailable", reason, paused: false });
    await ready("Running");
    expect(why()).toBe(reason);
    // Unlike break-words, this lets a table column shrink below its longest word.
    expect((laneRow("traces") as HTMLTableRowElement).cells[4].className).toContain("[overflow-wrap:anywhere]");
    expect(tracesSwitch().disabled).toBe(false);
    expect(tracesSwitch().hasAttribute("aria-describedby")).toBe(false);
    expectCleanText();
  });

  it("keeps the other lines ahead of an unavailable reason when off, being turned off or locked", async () => {
    const lane = { state: "unavailable", reason: "The data source tempo did not send traces: it took too long to answer. Check its load.", paused: false };
    mountTraces(lane, false);
    await ready("Running");
    expect(why()).toBe("Found Tempo in the monitoring namespace.Link Tempo as a trace data source to learn from it.");
    cleanup();
    mountTraces(lane);
    await ready("Running");
    fireEvent.click(tracesSwitch());
    expect(why()).toBe("Stops learning when you save");
    cleanup();
    const message = "No tracing backend was found in this cluster. Link one as a trace data source.";
    mountTraces(lane, true, { traces: null, trace_toggle: { state: "disabled", reason: "no_backend", message } });
    await ready("Running");
    expect(why()).toBe(`${message}Traces is on. Learning starts when a trace data source answers.`);
  });

  it.each([
    ["learning", "Learning", "pill-accent"],
    ["starting", "Starting", "pill-accent"],
    ["paused", "Paused", "pill-warn"],
    ["unavailable", "Unavailable", "pill-bad"],
    ["waiting for inventory", "Waiting for workloads", "pill-accent"],
    ["waiting for the first read", "Waiting for first read", "pill-accent"],
    ["map stale", "Out of date", "pill-warn"],
    ["inputs not available in this version", "Versions differ", ""],
  ])("labels the worker's lane state %s as %s", async (state, label, tone) => {
    mountTraces({ state, reason: "", paused: state === "paused" });
    await ready("Running");
    const pill = (laneRow("traces") as HTMLTableRowElement).cells[2].firstElementChild!;
    expect(pill.textContent).toBe(label);
    expect(pill.className.trim()).toBe(`pill ${tone}`.trim());
    expectCleanText();
  });

  it.each([
    ["the worker's reason while short of its target", "8 services sent no traces. Check that they send traces.", 86, "8 services sent no traces. Check that they send traces."],
    ["nothing when the worker gives no reason", "", 94, ""],
  ])("shows %s while learning", async (_, reason, learned, text) => {
    mountTraces({ state: "learning", reason, paused: false, learned, target: 94 });
    await ready("Running");
    expect(within(laneRow("traces")).getByText("Learning")).toBeTruthy();
    expect(within(laneRow("traces")).getByText(`${learned} of 94 operations`)).toBeTruthy();
    expect(why()).toBe(text);
    expectCleanText();
  });

  it("shows the worker's reason for Metrics that is on, and nothing without one", async () => {
    const mountMetrics = (reason: string) => mount({
      value: { ...settings, detected: { ...settings.detected, metrics_toggle: notServed } },
      status: { ...running, clusters: [{ ...running.clusters![0], lanes: [{ lane: "metrics", state: "paused", reason, paused: true, learned: null, target: null }] }] },
    });
    const metricsWhy = () => (laneRow("metrics") as HTMLTableRowElement).cells[4].textContent;
    mountMetrics("Metrics Server is not answering. Check that it runs in the cluster.");
    await ready("Running");
    expect(metricsWhy()).toBe("Metrics Server is not answering. Check that it runs in the cluster.");
    cleanup();
    mountMetrics("");
    await ready("Running");
    expect(metricsWhy()).toBe("");
  });

  it("shows no pause reason when Traces is off or being turned off", async () => {
    mountTraces({ state: "paused", reason: unlinked, paused: true }, false);
    await ready("Running");
    expect(why()).toBe("Found Tempo in the monitoring namespace.Link Tempo as a trace data source to learn from it.");
    cleanup();
    mountTraces({ state: "paused", reason: unlinked, paused: true });
    await ready("Running");
    fireEvent.click(tracesSwitch());
    expect(why()).toBe("Stops learning when you save");
  });

  it("keeps the gate's line, which describes the switch, while the switch is locked", async () => {
    const message = "No tracing backend was found in this cluster. Link one as a trace data source.";
    mountTraces({ state: "paused", reason: message, paused: true }, true, { traces: null, trace_toggle: { state: "disabled", reason: "no_backend", message } });
    await ready("Running");
    expect(tracesSwitch().disabled).toBe(true);
    const described = tracesSwitch().getAttribute("aria-describedby")!.split(" ").map((id) => document.getElementById(id)?.textContent);
    expect(described).toEqual([message, "Traces is on. Learning starts when a trace data source answers."]);
    expect(why()).toBe(`${message}Traces is on. Learning starts when a trace data source answers.`);
  });
});

describe("Kubernetes learning settings and the save bar", () => {
  const bar = () => screen.queryByRole("region", { name: "Unsaved changes" });

  it("shows the bar only with unsaved changes, counts them, and saves lanes and scope", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    mount();
    await ready("Running");
    expect(bar()).toBeNull();
    const metrics = screen.getByRole("switch", { name: "Metrics learning" });
    fireEvent.click(metrics);
    expect(bar()?.textContent).toContain("1 unsaved change");
    expect(within(laneRow("metrics")).getByText("Unsaved")).toBeTruthy();
    expect(within(laneRow("metrics")).getByText("Stops learning when you save")).toBeTruthy();
    fireEvent.click(within(learning()).getByRole("button", { name: "Edit scope" }));
    fireEvent.change(screen.getByLabelText("Include namespaces"), { target: { value: "shop, pay" } });
    expect(bar()?.textContent).toContain("2 unsaved changes");
    fireEvent.click(within(bar()!).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].learning).toEqual({ logs: true, events: true, metrics: false, traces: false, scope: { include: ["shop", "pay"], exclude: [] } });
    await waitFor(() => expect(bar()).toBeNull());
    expectCleanText();
  });

  it("hides Edit scope while logs is switched off and unsaved, and Discard puts everything back", async () => {
    mount();
    await ready("Running");
    fireEvent.click(screen.getByRole("switch", { name: "Logs learning" }));
    expect(within(laneRow("logs")).queryByRole("button", { name: "Edit scope" })).toBeNull();
    expect(within(laneRow("logs")).getByText("Unsaved")).toBeTruthy();
    expect(laneRow("logs").className).toContain("sev-rail-warn");
    // Switching back is no change at all.
    fireEvent.click(screen.getByRole("switch", { name: "Logs learning" }));
    expect(bar()).toBeNull();
    fireEvent.click(screen.getByRole("switch", { name: "Logs learning" }));
    fireEvent.click(within(bar()!).getByRole("button", { name: "Discard" }));
    expect(bar()).toBeNull();
    expect((screen.getByRole("switch", { name: "Logs learning" }) as HTMLInputElement).checked).toBe(true);
    expect(within(laneRow("logs")).getByRole("button", { name: "Edit scope" })).toBeTruthy();
  });

  it("keeps the bar while the save is pending and after it fails, with the error in the bar", async () => {
    let fail: (error: Error) => void = () => {};
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(() => new Promise((_, reject) => { fail = reject; }));
    mount();
    await ready("Running");
    fireEvent.click(screen.getByRole("switch", { name: "Metrics learning" }));
    fireEvent.click(within(bar()!).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(within(bar()!).getByRole("button", { name: "Saving..." })).toBeTruthy();
    await act(async () => fail(new ApiError(500, "boom")));
    expect(await within(bar()!).findByRole("alert")).toBeTruthy();
    expect(within(bar()!).getByText(/^Changes not saved\./)).toBeTruthy();
    expect(bar()!.textContent).toContain("1 unsaved change");
    expect((within(bar()!).getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("switches Events like any lane, with no gate, and saves it", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    // Neither a missing metrics-server nor a missing trace backend locks Events.
    mount({ value: { ...settings, learning: { ...settings.learning, events: false, metrics: false }, detected: { ...settings.detected, metrics_toggle: notServed } } });
    await ready("Running");
    const events = screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement;
    expect(events.disabled).toBe(false);
    expect(events.checked).toBe(false);
    fireEvent.click(events);
    expect(bar()?.textContent).toContain("1 unsaved change");
    expect(within(laneRow("events")).getByText("Unsaved")).toBeTruthy();
    expect(within(laneRow("events")).getByText("Starts learning when you save")).toBeTruthy();
    expect(laneRow("events").className).toContain("sev-rail-warn");
    // Switching back is no change at all.
    fireEvent.click(events);
    expect(bar()).toBeNull();
    fireEvent.click(events);
    fireEvent.click(within(bar()!).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].learning).toMatchObject({ events: true, metrics: false });
    await waitFor(() => expect(bar()).toBeNull());
    expect((screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement).checked).toBe(true);
    expectCleanText();
  });

  it("sends the saved Events value on a save that changes another lane", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    mount();
    await ready("Running");
    fireEvent.click(screen.getByRole("switch", { name: "Logs learning" }));
    fireEvent.click(within(bar()!).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].learning).toMatchObject({ logs: false, events: true });
  });

  it.each([
    ["enabled", { state: "enabled", reason: "served", message: "metrics-server found" }],
    ["unknown", { state: "unknown", reason: "cannot_check", message: "cannot check for metrics-server: permission" }],
    ["absent", undefined],
  ] as const)("leaves the Metrics switch usable when the metrics gate is %s", async (_, gate) => {
    mount({ value: { ...settings, learning: { ...settings.learning, metrics: false }, detected: { ...settings.detected, metrics_toggle: gate } } });
    await ready("Running");
    const metrics = screen.getByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    expect(metrics.disabled).toBe(false);
    expect(metrics.hasAttribute("aria-describedby")).toBe(false);
    // The gate's message is a reason only when it locks the switch.
    if (gate) expect(within(laneRow("metrics")).queryByText(gate.message)).toBeNull();
    fireEvent.click(metrics);
    expect(metrics.checked).toBe(true);
    expect(bar()?.textContent).toContain("1 unsaved change");
  });

  it("locks the Metrics switch off, with the reason in its row, when the cluster does not serve metrics", async () => {
    mount({ value: { ...settings, learning: { ...settings.learning, metrics: false }, detected: { ...settings.detected, metrics_toggle: notServed } } });
    await ready("Running");
    const metrics = screen.getByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    expect(metrics.disabled).toBe(true);
    expect(metrics.checked).toBe(false);
    const reason = within(laneRow("metrics")).getByText("Metrics Server was not found in this cluster. Install it, then turn Metrics on.");
    expect(metrics.getAttribute("aria-describedby")).toBe(reason.id);
    fireEvent.click(metrics);
    expect(metrics.checked).toBe(false);
    expect(bar()).toBeNull();
    // Only Metrics is locked.
    expect((screen.getByRole("switch", { name: "Logs learning" }) as HTMLInputElement).disabled).toBe(false);
    expect((screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement).disabled).toBe(false);
    expectCleanText();
  });

  it("keeps a Metrics switch that is on usable when the cluster does not serve metrics, so it can be turned off", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input, detected: { ...settings.detected, metrics_toggle: notServed } }));
    mount({ value: { ...settings, detected: { ...settings.detected, metrics_toggle: notServed } } });
    await ready("Running");
    const metrics = () => screen.getByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    expect(metrics().disabled).toBe(false);
    expect(metrics().checked).toBe(true);
    fireEvent.click(metrics());
    expect(metrics().checked).toBe(false);
    expect(within(laneRow("metrics")).getByText("Stops learning when you save")).toBeTruthy();
    // Until it is saved off, it can be turned back on.
    expect(metrics().disabled).toBe(false);
    fireEvent.click(metrics());
    expect(metrics().checked).toBe(true);
    expect(bar()).toBeNull();
    fireEvent.click(metrics());
    fireEvent.click(within(bar()!).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].learning?.metrics).toBe(false);
    // Saved off, it cannot be turned on again.
    await waitFor(() => expect(metrics().disabled).toBe(true));
    expect(metrics().checked).toBe(false);
  });

  it("says what to do in the bar when it refuses a save because metrics are not served", async () => {
    vi.spyOn(api, "kubernetesSaveAgentSettings").mockRejectedValue(new ApiError(400, "Metrics Server was not found in this cluster. Install it, then turn Metrics on.", { code: "metrics_not_served", error: "Metrics Server was not found in this cluster. Install it, then turn Metrics on.", action: "Install metrics-server, then turn Metrics on" }));
    mount({ value: { ...settings, learning: { ...settings.learning, metrics: false } } });
    await ready("Running");
    fireEvent.click(screen.getByRole("switch", { name: "Metrics learning" }));
    fireEvent.click(within(bar()!).getByRole("button", { name: "Save changes" }));
    const alert = await within(bar()!).findByRole("alert");
    expect(alert.textContent).toBe("Metrics Server was not found in this cluster. Install it, then turn Metrics on.");
    expect(within(bar()!).queryByText(/Changes not saved/)).toBeNull();
    expect(bar()!.textContent).toContain("1 unsaved change");
    expect((within(bar()!).getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(false);
    expectCleanText();
  });

  it("keeps switches locked and shows no save bar for a read-only user", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings");
    mount({ value: { ...settings, can_write: false } });
    await ready("Running");
    expect(screen.getByText("Read only")).toBeTruthy();
    expect(switches()).toHaveLength(4);
    expect(switches().every((control) => control.disabled)).toBe(true);
    for (const control of switches()) fireEvent.click(control);
    expect(bar()).toBeNull();
    expect((within(learning()).getByRole("button", { name: "Edit scope" }) as HTMLButtonElement).disabled).toBe(true);
    expect(save).not.toHaveBeenCalled();
  });

  it("keeps the toggles locked until the learning status is known", async () => {
    let resolve: (value: KubernetesLearningStatus) => void = () => {};
    mount({ status: () => new Promise((done) => { resolve = done; }) });
    await screen.findByText("Loading learning status...");
    expect(switches().every((control) => control.disabled)).toBe(true);
    fireEvent.click(switches()[0]);
    expect(bar()).toBeNull();
    resolve(running);
    await ready("Running");
    expect(screen.getByRole("switch", { name: "Metrics learning" }).hasAttribute("disabled")).toBe(false);
  });
});

describe("Kubernetes findings table", () => {
  it("shows kind, workload, verdict, values, status, first seen and times, without a Layer column", async () => {
    mount({ findings: page([finding(1), rollout, cpu, finding(4, { values: [{ name: "Memory", code: "memory", unit: "MiB", value: 612, against: 300, against_what: "usual level", ratio: 2.04 }] }), finding(5, { values: [{ name: "Restarts", code: "restarts", unit: "", value: 4, against: null, against_what: "in 10 minutes", ratio: null }], first_seen: "2026-12-17T08:00:00Z" })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    const headers = within(table).getAllByRole("columnheader").map((cell) => cell.textContent);
    expect(headers).toEqual(["Resource", "Workload", "What happened", "Values", "Status", "First seen", "Seen"]);
    const rows = within(table).getAllByRole("row").slice(1);
    const values = rows.map((row) => within(row).getByRole("group", { name: "Values" }).textContent);
    expect(values).toEqual(["0.22 CPU cores20 timescompared with 0.011 CPU cores (typical level of the other Pods)", "0 of 1new Pod ready", "0.42 CPU cores3.8 timescompared with 0.11 CPU cores (usual level)", "Memory 612 MiB2 timescompared with 300 MiB (usual level)", "Restarts 4in 10 minutes"]);
    expect(within(rows[0]).getByText("Not alerted").className).not.toContain("pill-good");
    expect(within(rows[2]).getByText("Alerted").className).toContain("pill-good");
    expect(rows[0].textContent).toContain("17:54 UTC");
    expect(rows[4].textContent).toContain("Dec 17 08:00 UTC");
    expect(rows.map((row) => row.lastElementChild?.textContent)).toEqual(["5 times", "20 times", "8 times", "5 times", "5 times"]);
    expectCleanText();
  });

  it("names a rollout row by its workload on one line, a Pod by its Pod, and draws the newest-first arrow on First seen", async () => {
    mount({ findings: page([finding(1), rollout]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    const [pod, stalled] = within(table).getAllByRole("row").slice(1).map((row) => row.querySelector("td:nth-child(2) button") as HTMLElement);
    expect(stalled.textContent).toBe("payments/payment-service");
    expect(stalled.getAttribute("title")).toBe(rollout.subject);
    expect(stalled.className).toContain("whitespace-nowrap");
    expect(pod.textContent).toBe(finding(1).subject);
    const firstSeen = within(table).getByRole("columnheader", { name: "First seen" });
    expect(firstSeen.getAttribute("aria-sort")).toBe("descending");
    expect(firstSeen.querySelector("[data-sort-arrow]")).not.toBeNull();
    expect(within(firstSeen).queryByRole("button")).toBeNull();
  });

  it("shows the Ended count while Open is selected, with + when more are left, and no number when the list is not known", async () => {
    mount({ findings: (_cursor, state) => state === "ended" ? page(Array.from({ length: 50 }, (_, index) => finding(index + 10, { key: `e-${index}`, state: "ended" })), "next") : page([finding(1), rollout]) });
    await screen.findByRole("table", { name: "Open findings" });
    await within(findingsCard()).findByRole("tab", { name: "Ended 50+" });
    expect(within(findingsCard()).getByRole("tab", { name: "Open 2" }).getAttribute("aria-selected")).toBe("true");
    cleanup();
    vi.restoreAllMocks();
    mount({ findings: (_cursor, state) => state === "ended" ? page(null) : page([finding(1)]) });
    await screen.findByRole("table", { name: "Open findings" });
    await waitFor(() => expect(within(findingsCard()).getByRole("tab", { name: "Open 1" })).toBeTruthy());
    expect(within(findingsCard()).getByRole("tab", { name: "Ended" }).textContent).toBe("Ended");
  });

  it("writes one Pod and several Pods right", async () => {
    mount({ findings: page([finding(1, { key: "three", values: [{ name: "New Pods ready", code: "new_pods_ready", unit: "pods", value: 1, against: null, against_what: "", ratio: null }, { name: "New Pods wanted", code: "new_pods_wanted", unit: "pods", value: 3, against: null, against_what: "", ratio: null }] })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(within(table).getByRole("group", { name: "Values" }).textContent).toBe("1 of 3new Pods ready");
  });

  it("shows a long verdict whole in its cell, with nothing cut or left to hover", async () => {
    mount({ findings: page([rollout]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    const cell = within(table).getByRole("cell", { name: rollout.verdict });
    expect(cell.className).not.toMatch(/line-clamp|truncate/);
    expect(cell.querySelector("[class*=line-clamp], .truncate, [tabindex]")).toBeNull();
  });

  it("keeps the server's row order within a page and never re-sorts it by first seen", async () => {
    // The server's order on purpose not by time: a client sort on first seen,
    // either way, moves a row.
    mount({ findings: page([finding(1, { key: "mid", first_seen: "2026-12-18T17:30:00Z" }), finding(2, { key: "new", first_seen: "2026-12-18T18:00:00Z" }), finding(3, { key: "old", first_seen: "2026-12-17T08:00:00Z" }), finding(4, { key: "newest", first_seen: "2026-12-18T18:04:00Z" })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(Array.from(table.querySelectorAll("tbody tr")).map((row) => row.getAttribute("data-finding"))).toEqual(["mid", "new", "old", "newest"]);
  });

  it("pages with Load more in the server's order and counts 50+ until the last page", async () => {
    const first = Array.from({ length: 50 }, (_, index) => finding(index));
    const { findingsRead } = mount({ findings: (cursor) => cursor === "c2" ? page([finding(50, { first_seen: "2026-12-18T18:00:00Z" })]) : page(first, "c2") });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(within(table).getAllByRole("row")).toHaveLength(51);
    expect(screen.getByRole("tab", { name: "Open 50+" })).toBeTruthy();
    expect(findingsRead.mock.calls[0][0]).toEqual({ state: "open", cursor: undefined, limit: 50 });
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(within(screen.getByRole("table", { name: "Open findings" })).getAllByRole("row")).toHaveLength(52));
    // A newer row on a later page stays where the server put it.
    expect(screen.getByRole("table", { name: "Open findings" }).querySelector("tbody tr:last-child")?.getAttribute("data-finding")).toBe("f-50");
    expect(screen.getByRole("tab", { name: "Open 51" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  });

  it("starts over when the server refuses an expired cursor", async () => {
    let calls = 0;
    mount({ findings: (cursor) => {
      calls++;
      if (cursor === "c2") throw new ApiError(400, "invalid cursor", { error: "invalid cursor", code: "invalid_cursor" });
      return page([finding(1)], "c2");
    } });
    await screen.findByRole("table", { name: "Open findings" });
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await screen.findByText("This list changed since you opened it.");
    const before = calls;
    fireEvent.click(screen.getByRole("button", { name: "Reload" }));
    await screen.findByRole("button", { name: "Load more" });
    expect(calls).toBe(before + 1);
  });

  it("follows empty pages at the read limit and says none in the newest records when they run on", async () => {
    const { findingsRead } = mount({ findings: (cursor) => cursor === "c3" ? page([finding(1)]) : page([], cursor === "c2" ? "c3" : "c2") });
    await screen.findByRole("table", { name: "Open findings" });
    expect(findingsRead.mock.calls.filter(([options]) => options.state === "open").map(([options]) => options.cursor)).toEqual([undefined, "c2", "c3"]);
    cleanup();
    vi.restoreAllMocks();
    let next = 0;
    mount({ findings: () => page([], `c${++next}`) });
    await screen.findByText("Nothing in the newest findings. Load more to see older ones.");
    expect(screen.queryByText("No open findings")).toBeNull();
  });

  it("shows an empty list with a way to the ended findings, and an unknown list as unknown", async () => {
    const { findingsRead } = mount();
    await screen.findByText("No open findings");
    fireEvent.click(screen.getByRole("button", { name: "See ended findings" }));
    await screen.findByText("No ended findings");
    expect(screen.getByRole("tab", { name: "Ended 0" }).getAttribute("aria-selected")).toBe("true");
    expect(findingsRead.mock.calls.at(-1)?.[0].state).toBe("ended");
    cleanup();
    mount({ findings: page(null) });
    await screen.findByText("The findings could not be read. Check the Versus server log.");
    expect(screen.queryByText("No open findings")).toBeNull();
  });
});

describe("Kubernetes finding panel", () => {
  const panel = () => screen.getByRole("dialog", { name: "Finding details" });
  async function openRow(subject: string) {
    const table = await screen.findByRole("table", { name: "Open findings" });
    fireEvent.click(within(table).getByRole("button", { name: subject }));
    return panel();
  }

  it("draws a rollout stall as Pods ready and a tile per new Pod not ready, with the layers and the raising one outlined", async () => {
    const { lookupRead } = mount({ findings: page([rollout]) });
    const details = await openRow("payments/payment-service");
    expect(within(details).getByText(rollout.verdict)).toBeTruthy();
    expect(details.textContent).toContain("0of 1 ready");
    expect(details.textContent).toContain("Waiting for a node 1");
    const tiles = within(details).getByRole("list", { name: "New Pod not ready" });
    expect(within(tiles).getAllByRole("listitem").map((tile) => tile.textContent)).toEqual(["New PodWaiting for a node"]);
    expect(details.textContent).toContain("20 times");
    expect(details.textContent).toContain("First seen 17:31 UTC");
    const layers = await within(details).findByRole("list", { name: "Compared with" });
    await within(layers).findByText("Too few Pods");
    expect(lookupRead).toHaveBeenCalledWith("payments", "payment-service", expect.anything());
    expect(layers.querySelector("[data-raised]")?.getAttribute("data-layer")).toBe("version");
    expect(within(layers).getByText("Watching rollout")).toBeTruthy();
    fireEvent.focus(within(layers).getByRole("button", { name: "About Other Pods" }));
    expect((await screen.findByRole("tooltip")).textContent).toBe("One replica");
    fireEvent.focus(within(details).getByRole("button", { name: "Why no alert was sent" }));
    await waitFor(() => expect(screen.getAllByRole("tooltip").some((tip) => tip.textContent === "Found while Versus was still learning this cluster, so no alert was sent.Ready to alert Dec 19 09:12 UTC.")).toBe(true));
    expectCleanText();
  });

  it("shows a Trend tile, outlined and with no state, only on a finding Trend raised", async () => {
    mount({ findings: page([{ ...rollout, layer: "trend" }]) });
    const layers = await within(await openRow("payments/payment-service")).findByRole("list", { name: "Compared with" });
    await within(layers).findByText("Too few Pods");
    expect(within(layers).getAllByRole("listitem")).toHaveLength(4);
    const raised = layers.querySelector("[data-raised]");
    expect(raised?.getAttribute("data-layer")).toBe("trend");
    expect(raised?.textContent).toBe("Trend");
    expect(within(layers).queryByText("Unknown")).toBeNull();
    cleanup();
    mount({ findings: page([rollout]) });
    const others = await within(await openRow("payments/payment-service")).findByRole("list", { name: "Compared with" });
    expect(others.querySelector('[data-layer="trend"]')).toBeNull();
  });

  const layers = [["baseline", "Usual level"], ["sibling", "Other Pods"], ["version", "Last version"], ["trend", "Trend"]] as const;
  const alertsList = (value: string, source: string): KubernetesLearningStatus => ({ ...running, effective_settings: { alert_layers: { value, source } } });
  const why = (area: HTMLElement) => within(area).getByRole("button", { name: "Why no alert was sent" });
  /** The help's paragraphs and its example, as the reader sees them. */
  const helpText = async () => {
    const tip = await screen.findByRole("tooltip");
    expect(tip.textContent).not.toMatch(/[·•∙]/);
    return { lines: [...tip.querySelectorAll("p")].map((line) => line.textContent), example: tip.querySelector("pre")?.textContent };
  };

  it.each(layers)("says in the row and in the panel what to add to turn on alerts for %s", async (layer, label) => {
    mount({ findings: page([{ ...rollout, layer, shadow_reason: "layer_in_shadow" }]) });
    const expected = {
      lines: [
        `Alerts are off for findings from ${label}. To turn them on, add ${layer} to alert_layers in connectors.yaml.`,
        "Keep the values already in the list.",
        "The learning worker reads the saved file within about 30 seconds, without a restart.",
        "With Helm, set it under anomalyDetection in your values file, then run helm upgrade.",
      ],
      example: `connectors:\n  kubernetes:\n    anomaly_detection:\n      alert_layers: [${layer}]`,
    };
    const table = await screen.findByRole("table", { name: "Open findings" });
    fireEvent.focus(why(table));
    expect(await helpText()).toEqual(expected);
    // The setting, its value and the file are marked as code; every other word is plain.
    expectCleanText();
    fireEvent.blur(why(table));
    await waitFor(() => expect(screen.queryByRole("tooltip")).toBeNull());
    const details = await openRow("payments/payment-service");
    fireEvent.focus(why(details));
    expect(await helpText()).toEqual(expected);
    expect(within(details).getByRole("link", { name: "How to turn on alerts" }).getAttribute("href")).toBe("https://docs.versusincident.com/#/agent/kubernetes/agent-learning?id=to-start-alerting");
    expectCleanText();
  });

  it("shows the whole list to write when the cluster's list is known, under the cluster when it has its own", async () => {
    const off = { ...rollout, shadow_reason: "layer_in_shadow" as const };
    mount({ status: alertsList("[baseline, trend]", "connector"), findings: page([off]) });
    await ready("Running");
    fireEvent.focus(why(await screen.findByRole("table", { name: "Open findings" })));
    const shared = await helpText();
    expect(shared.example).toBe("connectors:\n  kubernetes:\n    anomaly_detection:\n      alert_layers: [baseline, trend, version]");
    expect(shared.lines).not.toContain("Keep the values already in the list.");
    cleanup();
    mount({ status: alertsList("[baseline]", "cluster"), findings: page([off]) });
    await ready("Running");
    fireEvent.focus(why(await screen.findByRole("table", { name: "Open findings" })));
    const own = await helpText();
    expect(own.lines[0]).toBe("Alerts are off for findings from Last version. To turn them on, add version to this cluster's alert_layers in connectors.yaml.");
    expect(own.example).toBe("connectors:\n  kubernetes:\n    clusters:\n      - cluster_id: east\n        anomaly_detection:\n          alert_layers: [baseline, version]");
  });

  it("does not ask to add a layer that is already in the list", async () => {
    mount({ status: alertsList("[version]", "connector"), findings: page([{ ...rollout, shadow_reason: "layer_in_shadow" }]) });
    await ready("Running");
    fireEvent.focus(why(await screen.findByRole("table", { name: "Open findings" })));
    expect(await helpText()).toEqual({ lines: ["Alerts were off for findings from Last version when this one was found. They are on now."], example: undefined });
  });

  it.each([
    ["layer_in_shadow", "new_layer", ["Alerts are off for findings like this one."]],
    ["agent_mode", "version", ["The agent is not in Detect mode, so it sends no alerts. To turn them on, choose Detect in Admin > Agent mode."]],
    ["first_grace", "version", ["Found while Versus was still learning this cluster, so no alert was sent.", "Ready to alert Dec 19 09:12 UTC."]],
    ["covered_by_data_source", "version", ["A linked data source already watches this."]],
    ["notify_pending", "version", ["The alert is waiting to be sent."]],
  ] as const)("explains %s on a %s finding in the row, with no setting to change", async (shadow_reason, layer, lines) => {
    mount({ findings: page([{ ...rollout, layer, shadow_reason }]) });
    await ready("Running");
    fireEvent.focus(why(await screen.findByRole("table", { name: "Open findings" })));
    expect(await helpText()).toEqual({ lines: [...lines], example: undefined });
    expectCleanText();
  });

  it("opens the help on hover and on a tap of the label, without opening the row, and closes it when the pointer leaves", async () => {
    mount({ findings: page([finding(1)]) });
    const label = within(await screen.findByRole("table", { name: "Open findings" })).getByText("Not alerted");
    expect(label.getAttribute("title")).toBeNull();
    fireEvent.mouseEnter(label);
    const tip = await screen.findByRole("tooltip");
    // Moving from the label into the help keeps it open.
    fireEvent.mouseLeave(label);
    fireEvent.mouseEnter(tip);
    fireEvent.click(tip);
    expect(screen.queryByRole("dialog", { name: "Finding details" })).toBeNull();
    fireEvent.mouseLeave(tip);
    await waitFor(() => expect(screen.queryByRole("tooltip")).toBeNull());
    fireEvent.mouseEnter(label);
    fireEvent.mouseLeave(label);
    await waitFor(() => expect(screen.queryByRole("tooltip")).toBeNull());
    fireEvent.click(label);
    expect(await screen.findByRole("tooltip")).toBeTruthy();
    expect(screen.queryByRole("dialog", { name: "Finding details" })).toBeNull();
  });

  it("titles a rollout with its workload, the full subject as a tooltip, and a Pod with its Pod name", async () => {
    const pod = finding(1);
    mount({ findings: page([rollout, pod]) });
    const rolloutTitle = (await openRow("payments/payment-service")).querySelector("[data-finding-title]") as HTMLElement;
    expect(rolloutTitle.textContent).toBe("payments/payment-service");
    expect(rolloutTitle.getAttribute("title")).toBe("payments/payment-service-7f9c8d6b5");
    fireEvent.keyDown(panel(), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Finding details" })).toBeNull());
    const podTitle = (await openRow("shop/api-1")).querySelector("[data-finding-title]") as HTMLElement;
    expect(podTitle.textContent).toBe("shop/api-1");
    expect(podTitle.getAttribute("title")).toBe("shop/api-1");
  });

  it("draws a value finding as two bars on one scale and the ratio from 1, with no chart", async () => {
    mount({ findings: page([cpu]), lookup: workload({ namespace: "checkout", workload: "checkout-api", layer_states: [{ layer: "baseline", state: "learned", reason: "" }, { layer: "sibling", state: "learned", reason: "" }, { layer: "version", state: "no_rollout", reason: "" }] }) });
    const details = await openRow("checkout/checkout-api");
    expect(within(details).getByRole("img", { name: "Value 0.42 CPU cores" })).toBeTruthy();
    expect(within(details).getByRole("img", { name: "Usual level 0.11 CPU cores" })).toBeTruthy();
    expect(within(details).getByRole("img", { name: "3.8 times, compared with usual level" })).toBeTruthy();
    expect(details.textContent).toContain("5 times");
    expect(details.textContent).not.toContain("×");
    expect(details.textContent).toContain("8 times");
    expect(details.querySelector("svg path[d*='L'], polyline")).toBeNull();
    expect(within(details).getByText("Alerted").className).toContain("pill-good");
    expect(within(details).getByRole("link", { name: "Incident" }).getAttribute("href")).toBe("/incidents/inc-9");
    const layers = await within(details).findByRole("list", { name: "Compared with" });
    await within(layers).findByText("No rollout");
    expect(layers.querySelector("[data-raised]")?.getAttribute("data-layer")).toBe("baseline");
    expectCleanText();
  });

  it("fills the width on a narrow screen and caps it only from the sm breakpoint, with the layer tiles in one column", async () => {
    mount({ findings: page([cpu]) });
    const details = await openRow("checkout/checkout-api");
    const aside = details.querySelector("aside") as HTMLElement;
    const classes = aside.className.split(/\s+/);
    expect(classes).toContain("w-full");
    expect(classes.filter((name) => /^max-w-/.test(name))).toEqual([]);
    expect(classes.some((name) => /^sm:max-w-/.test(name))).toBe(true);
    const layers = await within(details).findByRole("list", { name: "Compared with" });
    const columns = layers.className.split(/\s+/).filter((name) => name.includes("grid-cols-"));
    expect(columns.every((name) => name.startsWith("sm:"))).toBe(true);
  });

  it("shows each panel value in its own unit: CPU in cores, memory in MiB, and no unit added to a count", async () => {
    mount({ findings: page([finding(1, { values: [
      { name: "CPU", code: "cpu", unit: "m", value: 217, against: 10.9, against_what: "typical level of the other Pods", ratio: 19.9 },
      { name: "Memory", code: "memory", unit: "MiB", value: 612, against: 300, against_what: "usual level", ratio: 2.04 },
      { name: "Restarts", code: "restarts", unit: "", value: 4, against: 1, against_what: "usual level", ratio: 4 },
    ] })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(within(table).getByRole("group", { name: "Values" }).textContent).toBe("0.22 CPU cores20 timescompared with 0.011 CPU cores (typical level of the other Pods)Memory 612 MiB2 timescompared with 300 MiB (usual level)Restarts 44 timescompared with 1 (usual level)");
    const details = await openRow("shop/api-1");
    const titles = Array.from(details.querySelectorAll("h4")).map((heading) => heading.textContent);
    expect(titles).toEqual(expect.arrayContaining(["CPU in cores", "Memory in MiB", "Restarts"]));
    expect(titles.filter((title) => title?.startsWith("Restarts"))).toEqual(["Restarts"]);
    for (const name of ["Value 0.22 CPU cores", "Typical level of the other Pods 0.011 CPU cores", "Value 612 MiB", "Usual level 300 MiB", "Value 4", "Usual level 1"]) expect(within(details).getByRole("img", { name })).toBeTruthy();
    expect(details.textContent).not.toMatch(/\d m\b|\d(MiB|cores)|4 m|undefined/);
  });

  it("shows a null ratio and null times as Unknown", async () => {
    mount({ findings: page([finding(1, { values: [{ name: "CPU", code: "cpu", unit: "m", value: 40, against: 0, against_what: "usual level", ratio: null }], repeats: null, last_seen: null })]) });
    const details = await openRow("shop/api-1");
    expect(within(details).getByRole("img", { name: "Ratio unknown" }).className).toContain("border-dashed");
    expect(details.textContent).toContain("Count unknown");
    expect(within(details).getByRole("img", { name: "Timeline unknown" })).toBeTruthy();
  });

  it("looks up the learned state by the finding's workload, never by its subject, and makes no lookup when the workload is unknown", async () => {
    const pod = finding(6, { key: "fluent", subject: "logging/fluent-bit-hs4cf", workload: "logging/fluent-bit" });
    const orphan = finding(7, { key: "orphan", subject: "default/debug-shell", workload: "" });
    const { lookupRead } = mount({ findings: page([pod, rollout, orphan]) });
    let details = await openRow("logging/fluent-bit-hs4cf");
    await within(details).findByText("Too few Pods");
    expect(lookupRead).toHaveBeenCalledWith("logging", "fluent-bit", expect.anything());
    fireEvent.click(within(screen.getByRole("table", { name: "Open findings" })).getByRole("button", { name: "payments/payment-service" }));
    details = panel();
    await waitFor(() => expect(lookupRead).toHaveBeenCalledWith("payments", "payment-service", expect.anything()));
    expect(lookupRead.mock.calls.map(([namespace, name]) => `${namespace}/${name}`)).not.toContain("payments/payment-service-7f9c8d6b5");
    lookupRead.mockClear();
    fireEvent.click(within(screen.getByRole("table", { name: "Open findings" })).getByRole("button", { name: "default/debug-shell" }));
    details = panel();
    const layers = within(details).getByRole("list", { name: "Compared with" });
    expect(within(layers).getAllByText("Unknown")).toHaveLength(3);
    expect(lookupRead).not.toHaveBeenCalled();
  });

  it("shows Ready and Waiting for a node with Wanted unknown for a rollout that sends no wanted count", async () => {
    const pods = (name: string, value: number) => ({ name, unit: "pods", value, against: null, against_what: "", ratio: null });
    const stateful = finding(8, { key: "sts", layer: "version", subject_kind: "rollout", subject: "data/postgres-0", workload: "data/postgres", values: [pods("new_pods_ready", 1), pods("new_pods_not_scheduled", 1)] });
    mount({ findings: page([stateful]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(within(table).getByRole("group", { name: "Values" }).textContent).toBe("1 readyWaiting for a node 1Wanted Unknown");
    const details = await openRow("data/postgres");
    expect(details.textContent).toContain("1ready");
    expect(details.textContent).toContain("Ready 1");
    expect(details.textContent).toContain("Waiting for a node 1");
    expect(details.textContent).toContain("Wanted Unknown");
    const tiles = within(details).getByRole("list", { name: "New Pod not ready" });
    expect(within(tiles).getAllByRole("listitem").map((tile) => tile.textContent)).toEqual(["New PodWaiting for a node"]);
    expect(details.textContent).not.toMatch(/NaN|null/);
  });

  it.each([
    ["notify_pending", "The alert is waiting to be sent."],
    ["other", "No alert was sent for this finding."],
    ["covered_by_data_source", "A linked data source already watches this."],
  ] as const)("names the shadow reason %s in words, never as its code", async (code, words) => {
    mount({ findings: page([finding(1, { shadow_reason: code })]) });
    const details = await openRow("shop/api-1");
    fireEvent.focus(within(details).getByRole("button", { name: "Why no alert was sent" }));
    expect((await screen.findByRole("tooltip")).textContent).toBe(words);
    expect(screen.queryByText(code)).toBeNull();
  });

  it("draws no first grace cell once the grace time is past, and the finding gives the reason with no end time", async () => {
    const ended = { ...running, clusters: [{ ...running.clusters![0], first_grace_ends_at: "2026-12-18T09:12:00Z" }] };
    mount({ status: ended, findings: page([rollout]) });
    await ready("Running");
    const summary = screen.getByLabelText("Learning summary");
    expect(summary.textContent).toBe("Learning workers1Findings today76 not alerted1 alerted");
    expect(summary.children).toHaveLength(2);
    expect(summary.className).toContain("sm:grid-cols-[minmax(0,1fr)_minmax(0,2fr)]");
    expect(within(summary).queryByRole("button", { name: "About when alerts start" })).toBeNull();
    const details = await openRow("payments/payment-service");
    fireEvent.focus(within(details).getByRole("button", { name: "Why no alert was sent" }));
    await waitFor(() => expect(screen.getAllByRole("tooltip").some((tip) => tip.textContent === "Found while Versus was still learning this cluster, so no alert was sent.")).toBe(true));
    for (const tip of screen.getAllByRole("tooltip")) expect(tip.textContent).not.toMatch(/Ready to alert|UTC/);
  });

  it("keeps the same finding open across list refreshes, shows it ended, and keeps its last data when it is no longer listed", async () => {
    let items = [finding(1), cpu];
    const { client } = mount({ findings: () => page(items) });
    const details = await openRow("checkout/checkout-api");
    expect(details.textContent).toContain("8 times");
    // A refresh is done once the table shows the new read: its first row is
    // the newest finding, f-9. The panel must follow in the same render.
    const refresh = async () => {
      await act(async () => { await client.refetchQueries({ queryKey: kubernetesKey("east", "kubernetes-learning-findings", "open") }); });
      await waitFor(() => expect(screen.getByRole("table", { name: "Open findings" }).querySelectorAll("tbody tr").length).toBe(items.length));
      expect(screen.getByRole("table", { name: "Open findings" }).querySelector("tbody tr")?.getAttribute("data-finding")).toBe("f-9");
    };
    // A new finding comes first and the open one repeats.
    items = [finding(9), finding(1), { ...cpu, repeats: 9 }];
    await refresh();
    expect(panel().textContent).toContain("9 times");
    expect(panel().textContent).toContain("checkout/checkout-api");
    items = [finding(9), { ...cpu, state: "ended", end_reason: "back to usual" }];
    await refresh();
    expect(within(panel()).getByText("Ended")).toBeTruthy();
    items = [finding(9)];
    await refresh();
    expect(within(panel()).getByText("No longer listed")).toBeTruthy();
    expect(panel().textContent).toContain("CPU above its usual level");
  });

  it("closes the panel and resets the tab when the cluster changes", async () => {
    const { rerender } = mount({ findings: (_, state) => page(state === "ended" ? [] : [cpu]) });
    await openRow("checkout/checkout-api");
    rerender("west");
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Finding details" })).toBeNull());
    await screen.findByRole("table", { name: "Open findings" });
    expect(screen.getByRole("tab", { name: /^Open/ }).getAttribute("aria-selected")).toBe("true");
  });
});

describe("Kubernetes workload lookup tab", () => {
  async function lookUp(namespace: string, name: string) {
    fireEvent.click(await screen.findByRole("tab", { name: "Look up" }));
    const region = screen.getByRole("region", { name: "Workload lookup" });
    fireEvent.change(within(region).getByLabelText("Namespace"), { target: { value: namespace } });
    fireEvent.change(within(region).getByLabelText("Workload"), { target: { value: name } });
    fireEvent.click(within(region).getByRole("button", { name: "Look up" }));
    return within(region).findByRole("status", { name: "Workload state" });
  }

  it("shows the state, the open findings count as plain text and one tile per layer, with no update time", async () => {
    mount({ findings: page([rollout]) });
    await ready("Running");
    const result = await lookUp("payments", "payment-service");
    await within(result).findByText("1 open finding");
    expect(within(result).getAllByRole("listitem").map((tile) => tile.textContent)).toEqual(["Usual levelLearning", "Other PodsToo few Pods", "Last versionWatching rollout"]);
    expectCleanText();
    expect(within(result).getByText("1 open finding").closest("a, button")).toBeNull();
    expect(within(result).queryByRole("link")).toBeNull();
    expect(screen.getByRole("tab", { name: "Look up" }).getAttribute("aria-selected")).toBe("true");
  });

  it.each([
    [null, "Open findings unknown"],
    [0, "No open findings"],
    [3, "3 open findings"],
  ] as const)("shows open findings %s as %s, never a guessed zero", async (count, text) => {
    mount({ lookup: workload({ open_findings: count }) });
    await ready("Running");
    const result = await lookUp("payments", "payment-service");
    expect(await within(result).findByText(text)).toBeTruthy();
  });

  it("shows a state code named like a built-in object property as Unknown, with its reason, and keeps the tab on screen", async () => {
    mount({ lookup: workload({ layer_states: [{ layer: "baseline", state: "learned", reason: "" }, { layer: "sibling", state: "constructor", reason: "A newer worker's note" }, { layer: "version", state: "no_rollout", reason: "" }] }) });
    await ready("Running");
    const result = await lookUp("payments", "payment-service");
    await within(result).findByText("1 open finding");
    expect(result.querySelector('[data-layer="sibling"]')?.textContent).toBe("Other PodsUnknown");
    expect(within(result).getByRole("button", { name: "About Other Pods" })).toBeTruthy();
  });

  it("says an unknown workload has no learning data, shows an unknown state as Unknown, and Needs Enterprise apart", async () => {
    mount({ lookup: (_, name) => name === "ghost" ? workload({ state: "unknown", layer_states: [], open_findings: null }) : name === "odd" ? workload({ layer_states: [{ layer: "sibling", state: "new_state", reason: "" }] }) : workload({ state: "needs_enterprise", layer_states: [], open_findings: null }) });
    await ready("Running");
    let result = await lookUp("payments", "ghost");
    expect(await within(result).findByText("Versus has no learning data for this workload. Check the namespace and the name.")).toBeTruthy();
    expect(within(result).queryByRole("listitem")).toBeNull();
    result = await lookUp("payments", "odd");
    await within(result).findByText("1 open finding");
    expect(result.querySelector('[data-layer="sibling"]')?.textContent).toBe("Other PodsUnknown");
    result = await lookUp("payments", "job");
    await within(result).findByText("Needs Enterprise");
  });
});

describe("Kubernetes learning formatting", () => {
  it("names a rollout row by its workload and every other row by its subject", () => {
    expect(findingWorkloadLabel({ subject_kind: "rollout", subject: "payments/payment-service-7f9c8d6b5", workload: "payments/payment-service" })).toBe("payments/payment-service");
    expect(findingWorkloadLabel({ subject_kind: "Rollout", subject: "data/postgres-6c8d9f7b4", workload: "data/postgres" })).toBe("data/postgres");
    // A rollout with no workload keeps its subject rather than showing nothing.
    expect(findingWorkloadLabel({ subject_kind: "rollout", subject: "payments/payment-service-7f9c8d6b5", workload: "" })).toBe("payments/payment-service-7f9c8d6b5");
    expect(findingWorkloadLabel({ subject_kind: "rollout", subject: "payments/payment-service-7f9c8d6b5", workload: null })).toBe("payments/payment-service-7f9c8d6b5");
    // A Pod is named by its own Pod, not by the workload that owns it.
    expect(findingWorkloadLabel({ subject_kind: "pod", subject: "orders/orders-worker-5d7c9-x2b8k", workload: "orders/orders-worker" })).toBe("orders/orders-worker-5d7c9-x2b8k");
  });

  it("counts a findings tab as N, N+ when more pages are left, and nothing when the list is not known", () => {
    expect(findingsCountText([1, 2], false)).toBe("2");
    expect(findingsCountText(Array.from({ length: 50 }), true)).toBe("50+");
    expect(findingsCountText([], false)).toBe("0");
    expect(findingsCountText(undefined, false)).toBeUndefined();
    expect(findingsCountText(undefined, true)).toBeUndefined();
  });

  it("formats CPU in cores whatever its unit, and MiB, percent and no unit as they are", () => {
    expect(amountText(217.10000000000002, "m")).toBe("0.22 CPU cores");
    expect(amountText(0.42, "cores")).toBe("0.42 CPU cores");
    expect(amountText(10.9, "m")).toBe("0.011 CPU cores");
    expect(amountText(2500, "m")).toBe("2.5 CPU cores");
    expect(amountText(1000, "m")).toBe("1 CPU core");
    expect(amountText(1840, "MiB")).toBe("1,840 MiB");
    expect(amountText(12, "%")).toBe("12%");
    expect(amountText(612, "MiB")).toBe("612 MiB");
    expect(amountText(4, "")).toBe("4");
    expect(amountText(null, "m")).toBe("Unknown");
  });

  it("reads rollout counts by their stable code, or by name from an older server, and leaves an absent count unknown", () => {
    const pods = (name: string, value: number) => ({ name, unit: "pods", value, against: null, against_what: "", ratio: null });
    expect(rolloutPods([pods("new_pods_ready", 0), pods("new_pods_wanted", 2)])).toEqual({ ready: 0, wanted: 2, notScheduled: null });
    expect(rolloutPods([pods("new_pods_wanted", 2)])).toEqual({ ready: null, wanted: 2, notScheduled: null });
    expect(rolloutPods([{ ...pods("New Pods ready", 1), code: "new_pods_ready" }])).toEqual({ ready: 1, wanted: null, notScheduled: null });
    expect(rolloutPods([{ ...pods("restarts", 4), unit: "" }])).toBeUndefined();
    expect(rolloutPods(null)).toBeUndefined();
    expect(notReadyPods({ ready: 1, wanted: 3, notScheduled: 1 })).toBe(2);
    expect(notReadyPods({ ready: 1, wanted: null, notScheduled: 2 })).toBe(2);
    expect(notReadyPods({ ready: 1, wanted: null, notScheduled: null })).toBe(0);
  });

  it("names every reason no alert was sent in words, and an unknown code by the general sentence", () => {
    expect(["agent_mode", "layer_in_shadow", "first_grace", "covered_by_data_source", "notify_pending", "other", "new_code"].map((reason) => noAlertReason(reason)))
      .toEqual(["The agent is not in Detect mode, so it sends no alerts.", "Alerts are off for findings like this one.", "Found while Versus was still learning this cluster, so no alert was sent.", "A linked data source already watches this.", "The alert is waiting to be sent.", "No alert was sent for this finding.", "No alert was sent for this finding."]);
  });

  it("writes a ratio as the finding's own sentence does, and says a unit once", () => {
    expect([3.82, 2.04, 19.9, 1234.4, 1.05, 1, 0.6, 0.001, null, NaN, -1].map(ratioText)).toEqual(["3.8 times", "2 times", "20 times", "1,234 times", "1.1 times", "About the same", "40% below", "99% below", undefined, undefined, undefined]);
    const value = (name: string, unit: string) => ({ name, unit, value: 4, against: null, against_what: "", ratio: null });
    expect(findingValueText(value("Pods running", "Pods"))).toBe("Pods running 4");
    expect([value("Pods running", "Pods"), value("Restarts", "restarts"), value("CPU", "cores"), value("Memory", "MiB"), value("Log message in container api", "in 5 minutes"), value("Failed requests", "")].map(titleUnit)).toEqual(["", "", " in cores", " in MiB", " in 5 minutes", ""]);
  });

  it("names a finding's layer by its label where the server sends it as the source of evidence", () => {
    expect(["Sibling", "Baseline", "Version", "Trend", "get_metrics", "Grafana Loki"].map(evidenceSource)).toEqual(["Other Pods", "Usual level", "Last version", "Trend", "Get metrics", "Grafana Loki"]);
  });

  it("says what each lane counts", () => {
    expect(["logs", "metrics", "events", "traces", "new_lane"].map((lane) => learnedText(lane, 24, 310))).toEqual(["24 of 310 workloads", "24 of 310 workloads", "24 of 310 warning events", "24 of 310 operations", "24 of 310 workloads"]);
  });

  it("maps layer states from the closed set and anything else to Unknown", () => {
    expect(["learning", "learned", "too_few_replicas", "not_comparable", "watching_rollout", "no_rollout", "unknown", "other", ""].map(layerStateLabel))
      .toEqual(["Learning", "Learned", "Too few Pods", "Can't compare", "Watching rollout", "No rollout", "Unknown", "Unknown", "Unknown"]);
  });

  it("never reads a built-in object property as a label for a code it does not know", () => {
    const codes = ["constructor", "__proto__", "toString", "hasOwnProperty", "valueOf"];
    expect.soft(codes.map((code) => noAlertReason(code))).toEqual(codes.map(() => "No alert was sent for this finding."));
    expect.soft(codes.map(layerStateLabel)).toEqual(codes.map(() => "Unknown"));
    expect.soft(codes.map(subjectKindLabel)).toEqual(["Constructor", "__proto__", "ToString", "HasOwnProperty", "ValueOf"]);
    for (const label of [laneName, layerName]) for (const text of codes.map(label)) expect.soft(typeof text, label.name).toBe("string");
    expect.soft(codes.map(unitWord)).toEqual(codes);
    expect.soft(laneState({ lane: "logs", state: "constructor", reason: "", paused: false, learned: null, target: null })).toBe("Constructor");
  });

  it("keeps warnings of no lane and of an unknown lane under no lane", () => {
    expect(learningWarnings([{ lane: "logs", text: "First line." }, { lane: "", text: "Second line." }, { lane: "network", text: "Third line." }, { lane: "logs", text: "" }])).toEqual([{ lane: "logs", text: "First line." }, { lane: "", text: "Second line." }, { lane: "", text: "Third line." }]);
    expect(learningWarnings(null)).toEqual([]);
  });

  it("rounds a scale top and writes times in UTC", () => {
    expect(scaleMax(0.42)).toBe(0.5);
    expect(scaleMax(217)).toBe(250);
    const now = Date.parse("2026-12-18T18:05:00Z");
    expect(seenText("2026-12-18T17:54:00Z", now)).toBe("17:54 UTC");
    expect(seenText("2026-12-17T08:00:00Z", now)).toBe("Dec 17 08:00 UTC");
    expect(seenText(null, now)).toBe("Unknown");
  });
});

describe("Kubernetes learning client", () => {
  it("scopes reads to the cluster and caps the findings limit at 100", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async () => new Response(JSON.stringify({ items: [] }), { status: 200 }));
    const client = createKubernetesApi("east");
    await client.kubernetesLearningFindings({ state: "ended", cursor: "abc", limit: 500 });
    await client.kubernetesLearningStatus();
    await client.kubernetesLearningWorkload("shop", "api");
    const urls = fetchMock.mock.calls.map(([url]) => new URL(String(url), "http://x"));
    expect(urls[0].pathname).toBe("/api/admin/kubernetes/learning/findings");
    expect(Object.fromEntries(urls[0].searchParams)).toEqual({ state: "ended", limit: "100", cursor: "abc", cluster: "east" });
    expect(urls[1].pathname).toBe("/api/admin/kubernetes/learning/status");
    expect(urls[2].pathname).toBe("/api/admin/kubernetes/learning/workloads");
    expect(Object.fromEntries(urls[2].searchParams)).toEqual({ namespace: "shop", workload: "api", cluster: "east" });
    expect(Object.keys(client)).not.toContain("kubernetesLearningRebuild");
  });
});
