// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, createKubernetesApi, type KubernetesAgentSettings, type KubernetesLearningFinding, type KubernetesLearningFindingsPage, type KubernetesLearningStatus, type KubernetesLearningWorkload, type KubernetesLogSourceType } from "@/lib/api";
import { amountText, findingsCountText, findingWorkloadLabel, laneName, laneState, layerName, layerStateLabel, learningWarnings, notReadyPods, rolloutPods, scaleMax, seenText, shadowReason, subjectKindLabel, unitWord } from "@/lib/kubernetesLearning";
import { KubernetesClusterContext, kubernetesKey } from "@/lib/useKubernetesCluster";
import { KubernetesAgentTab } from "./KubernetesAgentTab";

const types: KubernetesLogSourceType[] = ["loki", "elasticsearch", "cloudwatchlogs", "graylog", "splunk", "signoz"];
const fields = { namespace: "namespace", pod: "pod", container: "container" };
const settings: KubernetesAgentSettings = {
  learning: { logs: true, events: true, metrics: true, traces: false, scope: { include: [], exclude: [] } },
  break_logs: { linked_source: "", fields: Object.fromEntries(types.map((type) => [type, fields])) as KubernetesAgentSettings["break_logs"]["fields"] },
  sources: [],
  detected: { metrics_server: true, traces: null, workloads: 8, namespaces: 2, trace_toggle: { state: "disabled", reason: "no_backend", message: "No tracing backend found in this cluster", linked_source: { name: "tempo-stg", answered: false, class: "timeout" } } },
  can_write: true, linked_source_missing: false,
};

const running: KubernetesLearningStatus = {
  state: "running", reason: "", workers: 1, observed_at: "2026-12-18T18:05:00Z",
  clusters: [{ cluster: "east", owner: "worker-1", stale: false, updated_at: "2026-12-18T18:04:30Z", first_grace_ends_at: "2026-12-19T09:12:00Z", findings_today: { total: 7, shadow: 6, notified: 1 }, lanes: [
    { lane: "logs", state: "learning", reason: "24 at a time", paused: false, learned: 24, target: 310 },
    { lane: "metrics", state: "learning", reason: "metrics-server not answering since 17:52 UTC", paused: true, learned: 301, target: 310 },
    { lane: "events", state: "learning", reason: "", paused: false, learned: null, target: null },
  ] }],
  warnings: [{ lane: "metrics", text: "metrics-server not answering since 17:52 UTC" }, { lane: "logs", text: "log source not answering" }],
  effective_settings: { first_grace: { value: "24h", source: "default" } },
};

function finding(index: number, overrides: Partial<KubernetesLearningFinding> = {}): KubernetesLearningFinding {
  return {
    cluster: "east", key: `f-${index}`, state: "open", layer: "sibling", subject_kind: "pod", subject: `shop/api-${index}`, workload: "shop/api", verdict: "CPU busy Pod compared with the other api Pods",
    delivery: "shadow", end_reason: "", incident_id: "", values: [{ name: "cpu", unit: "m", value: 217.10000000000002, against: 10.9, against_what: "median of the other Pods", ratio: 19.9 }], churn: "", shadow_reason: "layer_in_shadow",
    first_seen: "2026-12-18T17:54:00Z", last_seen: "2026-12-18T18:03:00Z", repeats: 5, ...overrides,
  };
}
const rollout = finding(2, {
  key: "rollout", layer: "version", subject_kind: "rollout", subject: "payments/payment-service-7f9c8d6b5", workload: "payments/payment-service", shadow_reason: "first_grace", repeats: 20, first_seen: "2026-12-18T17:31:00Z",
  verdict: "Rollout stalled: progress deadline exceeded; 1 new Pod not scheduled (Unschedulable); new Pods not Ready since 17:29 UTC",
  values: [{ name: "new_pods_ready", unit: "pods", value: 0, against: null, against_what: "", ratio: null }, { name: "new_pods_wanted", unit: "pods", value: 1, against: null, against_what: "", ratio: null }, { name: "new_pods_not_scheduled", unit: "pods", value: 1, against: null, against_what: "", ratio: null }],
});
const cpu = finding(3, {
  key: "cpu", layer: "baseline", subject_kind: "workload", subject: "checkout/checkout-api", workload: "checkout/checkout-api", verdict: "CPU above its usual level", delivery: "notified", shadow_reason: "", incident_id: "inc-9", repeats: 8, first_seen: "2026-12-18T17:24:00Z",
  values: [{ name: "cpu", unit: "cores", value: 0.42, against: 0.11, against_what: "usual", ratio: 3.8 }],
});
const notServed = { state: "disabled", reason: "not_served", message: "metrics-server not found in this cluster" } as const;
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
}

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

describe("Kubernetes learning card", () => {
  it("shows workers, first grace, findings today and one row per lane in order, with no update time", async () => {
    mount();
    await ready("Running");
    const summary = screen.getByLabelText("Learning summary");
    expect(summary.textContent).toContain("Workers1");
    expect(summary.textContent).toContain("First grace endsDec 1909:12 UTC");
    expect(summary.children).toHaveLength(3);
    expect(summary.className).toContain("sm:grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)_minmax(0,2fr)]");
    expect(summary.textContent).toContain("Findings today7");
    expect(within(summary).getByText("6 shadow")).toBeTruthy();
    expect(within(summary).getByText("1 notified")).toBeTruthy();
    const lanes = [...learning().querySelectorAll("tr[data-lane]")].map((row) => row.getAttribute("data-lane"));
    expect(lanes).toEqual(["logs", "events", "metrics", "traces"]);
    expect(switches().map((control) => control.getAttribute("aria-label"))).toEqual(["Logs learning", "Events learning", "Metrics learning", "Traces learning"]);
    expect(within(laneRow("metrics")).getByText("Paused")).toBeTruthy();
    expect(within(laneRow("metrics")).getByText("301 of 310")).toBeTruthy();
    expect(within(laneRow("metrics")).getByText("metrics-server not answering since 17:52 UTC")).toBeTruthy();
    // Events shows its normal state; its unknown progress is Unknown, never 0.
    expect(within(laneRow("events")).getByRole("switch", { name: "Events learning" })).toBeTruthy();
    expect(within(laneRow("events")).getByText("Learning")).toBeTruthy();
    expect(within(laneRow("events")).getByText("Unknown")).toBeTruthy();
    expect(laneRow("events").textContent).not.toMatch(/limit/i);
    expect(within(laneRow("traces")).getByText("Off")).toBeTruthy();
    expect(within(laneRow("traces")).getByText("Not learning")).toBeTruthy();
    expect(within(laneRow("traces")).getByText("Linked source tempo-stg did not answer: timeout")).toBeTruthy();
    expectCleanText();
  });

  it("shows every null as Unknown, never as zero or an empty bar", async () => {
    mount({ status: { ...running, workers: null, clusters: [{ ...running.clusters![0], first_grace_ends_at: null, findings_today: null, lanes: null }] } });
    await ready("Running");
    const summary = screen.getByLabelText("Learning summary");
    // An unknown grace is not drawn at all, and the two cells left share the row.
    expect(summary.textContent).toBe("WorkersUnknownFindings todayUnknown");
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
    mount({ status: { ...running, warnings: [...running.warnings, { lane: "", text: "workers have different settings" }, { lane: "network", text: "a lane from a newer server" }] } });
    await ready("Running");
    const marker = screen.getByRole("button", { name: "Warnings 4" });
    expect(marker.closest("header")?.querySelector("h2")?.textContent).toBe("Agent");
    expect(screen.getAllByRole("button", { name: /^Warnings/ })).toHaveLength(1);
    // No warning text outside the popover: the metrics reason sits in its lane row, the others nowhere.
    expect(document.body.textContent).not.toContain("workers have different settings");
    fireEvent.focus(marker);
    const items = within(await screen.findByRole("list", { name: "Learning warnings" })).getAllByRole("listitem").map((item) => item.textContent);
    expect(items).toEqual(["Metricsmetrics-server not answering since 17:52 UTC", "Logslog source not answering", "Generalworkers have different settings", "Generala lane from a newer server"]);
    expectCleanText();
    cleanup();
    mount({ status: { ...running, warnings: [] } });
    await ready("Running");
    expect(screen.queryByRole("button", { name: /^Warnings/ })).toBeNull();
  });

  it("names the chart value when the worker is not running, with a one-line Findings card", async () => {
    const { findingsRead } = mount({ status: { state: "not_running", reason: "", workers: 0, clusters: [], warnings: [], effective_settings: null, observed_at: null } });
    await ready("Learning worker is not running");
    expect(learning().textContent).toContain("learningWorker.enabled: true");
    expect(within(learning()).queryByText("Running")).toBeNull();
    expect(within(findingsCard()).queryByRole("tablist")).toBeNull();
    expect(within(findingsCard()).getByText("Learning worker is not running")).toBeTruthy();
    expect(findingsRead).not.toHaveBeenCalled();
    openGuide();
    expect(within(within(learning()).getByRole("region", { name: "Anomaly detection guide" })).getAllByRole("heading")[0].textContent).toBe("Learning worker");
    expectCleanText();
  });

  it("disables every learning control with Needs Enterprise and shows the Findings card with one line and no tabs", async () => {
    const { findingsRead, lookupRead } = mount({ status: { state: "needs_enterprise", reason: "Learning needs Versus Enterprise", workers: null, clusters: null, warnings: [], effective_settings: null, observed_at: null } });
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
    mount({ status: { state: "needs_postgres", reason: "Main storage is file mode", workers: null, clusters: null, warnings: [], effective_settings: null, observed_at: null } });
    await ready("Needs Postgres main storage");
    expect(screen.getByText("Main storage is file mode")).toBeTruthy();
  });

  it("shows a stale record as stale, withholds its lanes and gives no update time", async () => {
    mount({ status: { ...running, clusters: [{ ...running.clusters![0], stale: true }] } });
    await ready("Status is stale");
    expect(within(learning()).queryByText("Running")).toBeNull();
    expect(screen.queryByText("301 of 310")).toBeNull();
    expectCleanText();
  });

  it("tells no owner, unknown owner and all lanes off apart", async () => {
    mount({ status: { ...running, reason: "no capacity", clusters: [{ cluster: "east", owner: "", stale: false, updated_at: null, lanes: [] }] } });
    await ready("No worker owns this cluster");
    expect(screen.getByText("no capacity")).toBeTruthy();
    cleanup();
    mount({ status: { ...running, clusters: [{ ...running.clusters![0], owner: null }] } });
    await ready("Owner unknown");
    cleanup();
    mount({ value: { ...settings, learning: { ...settings.learning, logs: false, events: false, metrics: false } }, status: { ...running, state: "not_running" } });
    await ready("Anomaly detection is off");
    cleanup();
    // Events alone keeps detection on.
    mount({ value: { ...settings, learning: { ...settings.learning, logs: false, metrics: false } }, status: { ...running, state: "not_running" } });
    await ready("Learning worker is not running");
    cleanup();
    mount({ value: { ...settings, learning: { ...settings.learning, logs: false, events: false, metrics: false } }, status: { ...running, state: "not_running" } });
    await ready("Anomaly detection is off");
  });

  it("shows an unavailable status as unavailable, never as zero or running", async () => {
    mount({ status: new ApiError(500, "unavailable") });
    await ready("Learning status unavailable");
    expect(within(learning()).queryByText("Running")).toBeNull();
    expect(screen.queryByText("Workers")).toBeNull();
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
    const box = within(learning()).getByRole("region", { name: "Lanes" });
    expect(box.tabIndex).toBe(0);
    expect(box.contains(screen.getByRole("table", { name: "Learning lanes" }))).toBe(true);
    expect(within(laneRow("logs")).getByRole("button", { name: "Edit scope" }).className).toContain("whitespace-nowrap");
  });
});

describe("Kubernetes traces lane reason", () => {
  const unlinked = "tracing backend tempo found in monitoring: link it as a trace data source";
  const found = { traces: { kind: "tempo", namespace: "monitoring" }, trace_toggle: { state: "enabled", reason: "trace_store_found", message: "tracing backend tempo found in monitoring" } } as const;
  const mountTraces = (lane: { state: string; reason: string; paused: boolean; learned?: number; target?: number }, on = true, detected: Partial<KubernetesAgentSettings["detected"]> = found) => mount({
    value: { ...settings, learning: { ...settings.learning, traces: on }, detected: { ...settings.detected, ...detected } },
    status: { ...running, clusters: [{ ...running.clusters![0], lanes: [{ lane: "traces", learned: null, target: null, ...lane }] }] },
  });
  const why = () => (laneRow("traces") as HTMLTableRowElement).cells[4].textContent;
  const tracesSwitch = () => within(laneRow("traces")).getByRole("switch", { name: "Traces learning" }) as HTMLInputElement;

  it.each([
    ["the backend to link", unlinked, "Link tempo in monitoring as a trace data source"],
    ["how to link a source", "no trace data source is linked to this cluster: link one with kubernetes_cluster", "Link a trace data source to this cluster with kubernetes_cluster"],
    ["an unknown reason in the server's words", "a newer worker's reason", "a newer worker's reason"],
    ["a known reason with more after it in full", `${unlinked}; 5 traces dropped`, `${unlinked}; 5 traces dropped`],
    ["what was found when the worker gives no reason", "", "tracing backend tempo found in monitoring"],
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
    ["a short error", "cannot read tempo: timeout"],
    ["a long unbroken error", `cannot read tempo: ${"x".repeat(400)}`],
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
    const lane = { state: "unavailable", reason: "cannot read tempo: timeout", paused: false };
    mountTraces(lane, false);
    await ready("Running");
    expect(why()).toBe("tracing backend tempo found in monitoring");
    cleanup();
    mountTraces(lane);
    await ready("Running");
    fireEvent.click(tracesSwitch());
    expect(why()).toBe("Stops learning when you save");
    cleanup();
    const message = "No tracing backend found in this cluster";
    mountTraces(lane, true, { traces: null, trace_toggle: { state: "disabled", reason: "no_backend", message } });
    await ready("Running");
    expect(why()).toBe(`${message}Saved setting kept: on`);
  });

  it.each([
    ["learning", "Learning", "pill-accent"],
    ["starting", "Starting", "pill-accent"],
    ["paused", "Paused", "pill-warn"],
    ["unavailable", "Unavailable", "pill-bad"],
    ["waiting for inventory", "Waiting for inventory", "pill-accent"],
    ["waiting for the first read", "Waiting for first read", "pill-accent"],
    ["map stale", "Inventory stale", "pill-warn"],
    ["inputs not available in this version", "Not in this version", ""],
  ])("labels the worker's lane state %s as %s", async (state, label, tone) => {
    mountTraces({ state, reason: "", paused: state === "paused" });
    await ready("Running");
    const pill = (laneRow("traces") as HTMLTableRowElement).cells[2].firstElementChild!;
    expect(pill.textContent).toBe(label);
    expect(pill.className.trim()).toBe(`pill ${tone}`.trim());
    expectCleanText();
  });

  it.each([
    ["the worker's reason while short of its target", "8 services with no traces yet", 86, "8 services with no traces yet"],
    ["what was found when the worker gives no reason", "", 94, "tracing backend tempo found in monitoring"],
  ])("shows %s while learning", async (_, reason, learned, text) => {
    mountTraces({ state: "learning", reason, paused: false, learned, target: 94 });
    await ready("Running");
    expect(within(laneRow("traces")).getByText("Learning")).toBeTruthy();
    expect(within(laneRow("traces")).getByText(`${learned} of 94`)).toBeTruthy();
    expect(why()).toBe(text);
    expectCleanText();
  });

  it("shows the worker's reason for Metrics that is on, and the missing metrics-server only without one", async () => {
    const mountMetrics = (reason: string) => mount({
      value: { ...settings, detected: { ...settings.detected, metrics_toggle: notServed } },
      status: { ...running, clusters: [{ ...running.clusters![0], lanes: [{ lane: "metrics", state: "paused", reason, paused: true, learned: null, target: null }] }] },
    });
    const metricsWhy = () => (laneRow("metrics") as HTMLTableRowElement).cells[4].textContent;
    mountMetrics("metrics API answers 503");
    await ready("Running");
    expect(metricsWhy()).toBe("metrics API answers 503");
    cleanup();
    mountMetrics("");
    await ready("Running");
    expect(metricsWhy()).toBe(notServed.message);
  });

  it("shows no pause reason when Traces is off or being turned off", async () => {
    mountTraces({ state: "paused", reason: unlinked, paused: true }, false);
    await ready("Running");
    expect(why()).toBe("tracing backend tempo found in monitoring");
    cleanup();
    mountTraces({ state: "paused", reason: unlinked, paused: true });
    await ready("Running");
    fireEvent.click(tracesSwitch());
    expect(why()).toBe("Stops learning when you save");
  });

  it("keeps the gate's line, which describes the switch, while the switch is locked", async () => {
    const message = "No tracing backend found in this cluster";
    mountTraces({ state: "paused", reason: message, paused: true }, true, { traces: null, trace_toggle: { state: "disabled", reason: "no_backend", message } });
    await ready("Running");
    expect(tracesSwitch().disabled).toBe(true);
    const described = tracesSwitch().getAttribute("aria-describedby")!.split(" ").map((id) => document.getElementById(id)?.textContent);
    expect(described).toEqual([message, "Saved setting kept: on"]);
    expect(why()).toBe(`${message}Saved setting kept: on`);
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
    expect(within(bar()!).getByText("Save failed")).toBeTruthy();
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
    const reason = within(laneRow("metrics")).getByText("metrics-server not found in this cluster");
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

  it("shows the server's error and action in the bar when it refuses a save because metrics are not served", async () => {
    vi.spyOn(api, "kubernetesSaveAgentSettings").mockRejectedValue(new ApiError(400, "metrics-server not found in this cluster", { code: "metrics_not_served", error: "metrics-server not found in this cluster", action: "Install metrics-server, then turn Metrics on" }));
    mount({ value: { ...settings, learning: { ...settings.learning, metrics: false } } });
    await ready("Running");
    fireEvent.click(screen.getByRole("switch", { name: "Metrics learning" }));
    fireEvent.click(within(bar()!).getByRole("button", { name: "Save changes" }));
    const alert = await within(bar()!).findByRole("alert");
    expect([...alert.children].map((part) => part.textContent)).toEqual(["metrics-server not found in this cluster", "Install metrics-server, then turn Metrics on"]);
    expect(within(bar()!).queryByText("Save failed")).toBeNull();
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
    mount({ findings: page([finding(1), rollout, cpu, finding(4, { values: [{ name: "memory", unit: "MiB", value: 612, against: 300, against_what: "usual", ratio: 2.04 }] }), finding(5, { values: [{ name: "restarts", unit: "", value: 4, against: null, against_what: "in 10 minutes", ratio: null }], first_seen: "2026-12-17T08:00:00Z" })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    const headers = within(table).getAllByRole("columnheader").map((cell) => cell.textContent);
    expect(headers).toEqual(["Kind", "Workload", "What happened", "Values", "Status", "First seen", "Times"]);
    const rows = within(table).getAllByRole("row").slice(1);
    const values = rows.map((row) => within(row).getByRole("group", { name: "Values" }).textContent);
    expect(values).toEqual(["217.1musual 10.9m19.9×", "0 of 1new Pod Ready", "0.42usual 0.11 cores3.8×", "612usual 300 MiB2.04×", "4in 10 minutes"]);
    expect(within(rows[0]).getByText("Shadow").className).not.toContain("pill-good");
    expect(within(rows[2]).getByText("Notified").className).toContain("pill-good");
    expect(rows[0].textContent).toContain("17:54 UTC");
    expect(rows[4].textContent).toContain("Dec 17 08:00 UTC");
    expect(rows.map((row) => row.lastElementChild?.textContent)).toEqual(["5", "20", "8", "5", "5"]);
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
    mount({ findings: page([finding(1, { key: "three", values: [{ name: "new_pods_ready", unit: "pods", value: 1, against: null, against_what: "", ratio: null }, { name: "new_pods_wanted", unit: "pods", value: 3, against: null, against_what: "", ratio: null }] })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(within(table).getByRole("group", { name: "Values" }).textContent).toBe("1 of 3new Pods Ready");
  });

  it("fades a long verdict with CSS and shows the full text on keyboard focus", async () => {
    mount({ findings: page([rollout]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    const cell = table.querySelector("[data-verdict]") as HTMLElement;
    expect(cell.textContent).toBe(rollout.verdict);
    // The fade is on an inner element, so it cannot clip the cell's focus ring.
    expect(cell.className).not.toContain("mask-image");
    expect(cell.className).toContain("focus-visible:outline");
    expect(cell.querySelector("[data-verdict-fade]")?.className).toContain("mask-image");
    expect(cell.getAttribute("tabindex")).toBe("0");
    expect(document.querySelector("[data-verdict-full]")).toBeNull();
    fireEvent.focus(cell);
    expect(document.querySelector("[data-verdict-full]")?.textContent).toBe(rollout.verdict);
    fireEvent.blur(cell);
    expect(document.querySelector("[data-verdict-full]")).toBeNull();
  });

  it("keeps the server's row order within a page and never re-sorts it by first seen", async () => {
    // The server's order on purpose not by time: a client sort on first seen,
    // either way, moves a row.
    mount({ findings: page([finding(1, { key: "mid", first_seen: "2026-12-18T17:30:00Z" }), finding(2, { key: "new", first_seen: "2026-12-18T18:00:00Z" }), finding(3, { key: "old", first_seen: "2026-12-17T08:00:00Z" }), finding(4, { key: "newest", first_seen: "2026-12-18T18:04:00Z" })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(Array.from(table.querySelectorAll("tbody tr")).map((row) => row.getAttribute("data-finding"))).toEqual(["mid", "new", "old", "newest"]);
  });

  it("makes the full verdict the cell's accessible name, focusable, and shows it on hover too", async () => {
    mount({ findings: page([rollout]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    const row = within(table).getAllByRole("row")[1];
    expect(within(row).getByRole("cell", { name: rollout.verdict })).toBeTruthy();
    const cell = row.querySelector("[data-verdict]") as HTMLElement;
    expect(cell.closest("[aria-hidden]")).toBeNull();
    fireEvent.focus(cell);
    // The open popover repeats the text for sight only: the name stays the verdict once.
    expect(within(row).getByRole("cell", { name: rollout.verdict })).toBeTruthy();
    fireEvent.blur(cell);
    fireEvent.mouseEnter(cell);
    expect(document.querySelector("[data-verdict-full]")?.textContent).toBe(rollout.verdict);
    fireEvent.mouseLeave(cell);
    expect(document.querySelector("[data-verdict-full]")).toBeNull();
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
    await screen.findByText("The list changed");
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
    await screen.findByText("None in the newest records");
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
    await screen.findByText("Findings unknown");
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

  it("draws a rollout stall as Pods Ready and a tile per new Pod not Ready, with the layers and the raising one outlined", async () => {
    const { lookupRead } = mount({ findings: page([rollout]) });
    const details = await openRow("payments/payment-service");
    expect(within(details).getByText(rollout.verdict)).toBeTruthy();
    expect(details.textContent).toContain("0of 1 Ready");
    expect(details.textContent).toContain("Not scheduled 1");
    const tiles = within(details).getByRole("list", { name: "New Pod not Ready" });
    expect(within(tiles).getAllByRole("listitem").map((tile) => tile.textContent)).toEqual(["New PodUnschedulable"]);
    expect(details.textContent).toContain("20 times");
    expect(details.textContent).toContain("First seen 17:31 UTC");
    const layers = await within(details).findByRole("list", { name: "Layers" });
    await within(layers).findByText("Too few replicas");
    expect(lookupRead).toHaveBeenCalledWith("payments", "payment-service", expect.anything());
    expect(layers.querySelector("[data-raised]")?.getAttribute("data-layer")).toBe("version");
    expect(within(layers).getByText("Watching rollout")).toBeTruthy();
    fireEvent.focus(within(layers).getByRole("button", { name: "Why Sibling is too few replicas" }));
    expect((await screen.findByRole("tooltip")).textContent).toBe("One replica");
    expect(within(details).getByText("Known")).toBeTruthy();
    fireEvent.focus(within(details).getByRole("button", { name: "Why shadow" }));
    await waitFor(() => expect(screen.getAllByRole("tooltip").some((tip) => tip.textContent === "First graceEnds Dec 19 09:12 UTC")).toBe(true));
    expectCleanText();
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

  it("draws a value finding as two bars on one scale and the ratio from 1× usual, with no chart", async () => {
    mount({ findings: page([cpu]), lookup: workload({ namespace: "checkout", workload: "checkout-api", layer_states: [{ layer: "baseline", state: "learned", reason: "" }, { layer: "sibling", state: "learned", reason: "" }, { layer: "version", state: "no_rollout", reason: "" }] }) });
    const details = await openRow("checkout/checkout-api");
    expect(within(details).getByRole("img", { name: "Value 0.42 cores" })).toBeTruthy();
    expect(within(details).getByRole("img", { name: "Usual 0.11 cores" })).toBeTruthy();
    expect(within(details).getByRole("img", { name: "3.8× usual" })).toBeTruthy();
    expect(details.textContent).toContain("1× usual");
    expect(details.textContent).toContain("8 times");
    expect(details.querySelector("svg path[d*='L'], polyline")).toBeNull();
    expect(within(details).getByText("Notified").className).toContain("pill-good");
    expect(within(details).getByRole("link", { name: "Incident" }).getAttribute("href")).toBe("/incidents/inc-9");
    const layers = await within(details).findByRole("list", { name: "Layers" });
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
    const layers = await within(details).findByRole("list", { name: "Layers" });
    const columns = layers.className.split(/\s+/).filter((name) => name.includes("grid-cols-"));
    expect(columns.every((name) => name.startsWith("sm:"))).toBe(true);
  });

  it("formats each panel value from its own unit: millicores joined, MiB spaced, and no unit added to a count", async () => {
    mount({ findings: page([finding(1, { values: [
      { name: "cpu", unit: "m", value: 217, against: 10.9, against_what: "median of the other Pods", ratio: 19.9 },
      { name: "memory", unit: "MiB", value: 612, against: 300, against_what: "usual", ratio: 2.04 },
      { name: "restarts", unit: "", value: 4, against: 1, against_what: "usual", ratio: 4 },
    ] })]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(within(table).getByRole("group", { name: "Values" }).textContent).toBe("217musual 10.9m19.9×612usual 300 MiB2.04×4usual 14×");
    const details = await openRow("shop/api-1");
    const titles = Array.from(details.querySelectorAll("h4")).map((heading) => heading.textContent);
    expect(titles).toEqual(expect.arrayContaining(["cpu in millicores", "memory in MiB", "restarts"]));
    expect(titles.filter((title) => title?.startsWith("restarts"))).toEqual(["restarts"]);
    for (const name of ["Value 217m", "Usual 10.9m", "Value 612 MiB", "Usual 300 MiB", "Value 4", "Usual 1"]) expect(within(details).getByRole("img", { name })).toBeTruthy();
    expect(details.textContent).not.toMatch(/\d m\b|\d(MiB|cores)|4 m|undefined/);
  });

  it("shows a null ratio and null times as Unknown", async () => {
    mount({ findings: page([finding(1, { values: [{ name: "cpu", unit: "m", value: 40, against: 0, against_what: "usual", ratio: null }], repeats: null, last_seen: null })]) });
    const details = await openRow("shop/api-1");
    expect(within(details).getByRole("img", { name: "Ratio unknown" }).className).toContain("border-dashed");
    expect(details.textContent).toContain("Times unknown");
    expect(within(details).getByRole("img", { name: "Timeline unknown" })).toBeTruthy();
  });

  it("looks up the learned state by the finding's workload, never by its subject, and makes no lookup when the workload is unknown", async () => {
    const pod = finding(6, { key: "fluent", subject: "logging/fluent-bit-hs4cf", workload: "logging/fluent-bit" });
    const orphan = finding(7, { key: "orphan", subject: "default/debug-shell", workload: "" });
    const { lookupRead } = mount({ findings: page([pod, rollout, orphan]) });
    let details = await openRow("logging/fluent-bit-hs4cf");
    await within(details).findByText("Known");
    expect(lookupRead).toHaveBeenCalledWith("logging", "fluent-bit", expect.anything());
    fireEvent.click(within(screen.getByRole("table", { name: "Open findings" })).getByRole("button", { name: "payments/payment-service" }));
    details = panel();
    await waitFor(() => expect(lookupRead).toHaveBeenCalledWith("payments", "payment-service", expect.anything()));
    expect(lookupRead.mock.calls.map(([namespace, name]) => `${namespace}/${name}`)).not.toContain("payments/payment-service-7f9c8d6b5");
    lookupRead.mockClear();
    fireEvent.click(within(screen.getByRole("table", { name: "Open findings" })).getByRole("button", { name: "default/debug-shell" }));
    details = panel();
    const layers = within(details).getByRole("list", { name: "Layers" });
    expect(within(layers).getAllByText("Unknown")).toHaveLength(3);
    expect(within(details).queryByText("Known")).toBeNull();
    expect(lookupRead).not.toHaveBeenCalled();
  });

  it("shows Ready and Not scheduled with Wanted unknown for a rollout that sends no wanted count", async () => {
    const pods = (name: string, value: number) => ({ name, unit: "pods", value, against: null, against_what: "", ratio: null });
    const stateful = finding(8, { key: "sts", layer: "version", subject_kind: "rollout", subject: "data/postgres-0", workload: "data/postgres", values: [pods("new_pods_ready", 1), pods("new_pods_not_scheduled", 1)] });
    mount({ findings: page([stateful]) });
    const table = await screen.findByRole("table", { name: "Open findings" });
    expect(within(table).getByRole("group", { name: "Values" }).textContent).toBe("1 ReadyNot scheduled 1Wanted Unknown");
    const details = await openRow("data/postgres");
    expect(details.textContent).toContain("1Ready");
    expect(details.textContent).toContain("Ready 1");
    expect(details.textContent).toContain("Not scheduled 1");
    expect(details.textContent).toContain("Wanted Unknown");
    const tiles = within(details).getByRole("list", { name: "New Pod not Ready" });
    expect(within(tiles).getAllByRole("listitem").map((tile) => tile.textContent)).toEqual(["New PodUnschedulable"]);
    expect(details.textContent).not.toMatch(/NaN|null/);
  });

  it.each([
    ["notify_pending", "Waiting to notify"],
    ["other", "Other reason"],
    ["covered_by_data_source", "Covered by a data source"],
  ] as const)("names the shadow reason %s in words, never as its code", async (code, words) => {
    mount({ findings: page([finding(1, { shadow_reason: code })]) });
    const details = await openRow("shop/api-1");
    fireEvent.focus(within(details).getByRole("button", { name: "Why shadow" }));
    expect((await screen.findByRole("tooltip")).textContent).toBe(words);
    expect(screen.queryByText(code)).toBeNull();
  });

  it("draws no first grace cell once the grace time is past, and the finding gives the reason with no end time", async () => {
    const ended = { ...running, clusters: [{ ...running.clusters![0], first_grace_ends_at: "2026-12-18T09:12:00Z" }] };
    mount({ status: ended, findings: page([rollout]) });
    await ready("Running");
    const summary = screen.getByLabelText("Learning summary");
    expect(summary.textContent).toBe("Workers1Findings today76 shadow1 notified");
    expect(summary.children).toHaveLength(2);
    expect(summary.className).toContain("sm:grid-cols-[minmax(0,1fr)_minmax(0,2fr)]");
    expect(within(summary).queryByRole("button", { name: "About first grace" })).toBeNull();
    const details = await openRow("payments/payment-service");
    fireEvent.focus(within(details).getByRole("button", { name: "Why shadow" }));
    await waitFor(() => expect(screen.getAllByRole("tooltip").some((tip) => tip.textContent === "First grace")).toBe(true));
    for (const tip of screen.getAllByRole("tooltip")) expect(tip.textContent).not.toMatch(/Ended|Ends|UTC/);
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
    await within(result).findByText("Known");
    expect(within(result).getAllByRole("listitem").map((tile) => tile.textContent)).toEqual(["BaselineLearning", "SiblingToo few replicas", "VersionWatching rollout"]);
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
    await within(result).findByText("Known");
    expect(result.querySelector('[data-layer="sibling"]')?.textContent).toBe("SiblingUnknown");
    expect(within(result).getByRole("button", { name: "Why Sibling is unknown" })).toBeTruthy();
  });

  it("shows an unknown workload and an unknown state as Unknown on every tile, and Needs Enterprise apart", async () => {
    mount({ lookup: (_, name) => name === "ghost" ? workload({ state: "unknown", layer_states: [], open_findings: null }) : name === "odd" ? workload({ layer_states: [{ layer: "sibling", state: "new_state", reason: "" }] }) : workload({ state: "needs_enterprise", layer_states: [], open_findings: null }) });
    await ready("Running");
    let result = await lookUp("payments", "ghost");
    await waitFor(() => expect(within(result).getAllByText("Unknown")).toHaveLength(4));
    result = await lookUp("payments", "odd");
    await within(result).findByText("Known");
    expect(result.querySelector('[data-layer="sibling"]')?.textContent).toBe("SiblingUnknown");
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

  it("formats each value from its own unit: millicores, cores, MiB and none", () => {
    expect(amountText(217.10000000000002, "m")).toBe("217.1m");
    expect(amountText(0.42, "cores")).toBe("0.42 cores");
    expect(amountText(612, "MiB")).toBe("612 MiB");
    expect(amountText(4, "")).toBe("4");
    expect(amountText(null, "m")).toBe("Unknown");
  });

  it("reads rollout counts only by their names and leaves an absent count unknown", () => {
    const pods = (name: string, value: number) => ({ name, unit: "pods", value, against: null, against_what: "", ratio: null });
    expect(rolloutPods([pods("new_pods_ready", 0), pods("new_pods_wanted", 2)])).toEqual({ ready: 0, wanted: 2, notScheduled: null });
    expect(rolloutPods([pods("new_pods_wanted", 2)])).toEqual({ ready: null, wanted: 2, notScheduled: null });
    expect(rolloutPods([{ ...pods("restarts", 4), unit: "" }])).toBeUndefined();
    expect(rolloutPods(null)).toBeUndefined();
    expect(notReadyPods({ ready: 1, wanted: 3, notScheduled: 1 })).toBe(2);
    expect(notReadyPods({ ready: 1, wanted: null, notScheduled: 2 })).toBe(2);
    expect(notReadyPods({ ready: 1, wanted: null, notScheduled: null })).toBe(0);
  });

  it("names every shadow reason in words and an unknown code as Other reason", () => {
    expect(["agent_mode", "layer_in_shadow", "first_grace", "covered_by_data_source", "notify_pending", "other", "new_code"].map(shadowReason))
      .toEqual(["Agent in shadow mode", "Layer in shadow", "First grace", "Covered by a data source", "Waiting to notify", "Other reason", "Other reason"]);
  });

  it("maps layer states from the closed set and anything else to Unknown", () => {
    expect(["learning", "learned", "too_few_replicas", "not_comparable", "watching_rollout", "no_rollout", "unknown", "other", ""].map(layerStateLabel))
      .toEqual(["Learning", "Learned", "Too few replicas", "Not comparable", "Watching rollout", "No rollout", "Unknown", "Unknown", "Unknown"]);
  });

  it("never reads a built-in object property as a label for a code it does not know", () => {
    const codes = ["constructor", "__proto__", "toString", "hasOwnProperty", "valueOf"];
    expect.soft(codes.map(shadowReason)).toEqual(codes.map(() => "Other reason"));
    expect.soft(codes.map(layerStateLabel)).toEqual(codes.map(() => "Unknown"));
    expect.soft(codes.map(subjectKindLabel)).toEqual(["Constructor", "__proto__", "ToString", "HasOwnProperty", "ValueOf"]);
    for (const label of [laneName, layerName, unitWord]) expect.soft(codes.map(label), label.name).toEqual(codes);
    expect.soft(laneState({ lane: "logs", state: "constructor", reason: "", paused: false, learned: null, target: null })).toBe("constructor");
  });

  it("keeps warnings of no lane and of an unknown lane under no lane", () => {
    expect(learningWarnings([{ lane: "logs", text: "a" }, { lane: "", text: "b" }, { lane: "network", text: "c" }, { lane: "logs", text: "" }])).toEqual([{ lane: "logs", text: "a" }, { lane: "", text: "b" }, { lane: "", text: "c" }]);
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
