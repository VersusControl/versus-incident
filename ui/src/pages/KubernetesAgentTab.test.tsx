// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, type KubernetesAgentSettings, type KubernetesLogSourceType } from "@/lib/api";
import { KubernetesClusterContext, kubernetesKey } from "@/lib/useKubernetesCluster";
import { KubernetesAgentTab } from "./KubernetesAgentTab";

const types: KubernetesLogSourceType[] = ["loki", "elasticsearch", "cloudwatchlogs", "graylog", "splunk", "signoz"];
const settings: KubernetesAgentSettings = {
  learning: { logs: true, events: true, metrics: false, traces: true, scope: { include: [], exclude: [] } },
  break_logs: { linked_source: "source-loki", fields: {
    loki: { namespace: "namespace", pod: "pod", container: "container" },
    elasticsearch: { namespace: "kubernetes.namespace_name", pod: "kubernetes.pod_name", container: "kubernetes.container_name", time: "@timestamp", message: "message" },
    cloudwatchlogs: { namespace: "kubernetes.namespace_name", pod: "kubernetes.pod_name", container: "kubernetes.container_name", message: "log" },
    graylog: { namespace: "kubernetes_namespace_name", pod: "kubernetes_pod_name", container: "kubernetes_container_name" },
    splunk: { namespace: "namespace", pod: "pod", container: "container_name" },
    signoz: { namespace: "k8s.namespace.name", pod: "k8s.pod.name", container: "k8s.container.name" },
  } },
  sources: types.map((type, index) => ({ name: `source-${type}`, type, scope: `configured ${type} scope`, health: index === 0 ? "healthy" : index === 1 ? "not_checked" : index === 2 ? "failing" : "slow" })),
  detected: { metrics_server: true, traces: { kind: "tempo", namespace: "telemetry" }, workloads: 8, namespaces: 2 },
  can_write: true, linked_source_missing: false,
};

function mount(value = settings, container?: HTMLElement) {
  const get = vi.spyOn(api, "kubernetesAgentSettings").mockResolvedValue(value);
  vi.spyOn(api, "kubernetesLearningStatus").mockResolvedValue({ state: "running", reason: "", workers: 1, clusters: [{ cluster: "east", owner: "worker-1", stale: false, updated_at: null, lanes: [] }], warnings: [], effective_settings: {}, observed_at: null });
  vi.spyOn(api, "kubernetesLearningFindings").mockResolvedValue({ items: [], next_cursor: null });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(<QueryClientProvider client={client}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter><KubernetesAgentTab /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>, container ? { container } : undefined);
  return { get, client };
}
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

describe("Kubernetes Agent tab", () => {
  it("holds learning and Findings only; Log capture lives in the cluster settings", async () => {
    mount({ ...settings, linked_source_missing: true });
    const agent = await screen.findByRole("region", { name: "Kubernetes Agent" });
    await within(agent).findByRole("region", { name: "Agent learning" });
    expect(within(agent).getByRole("region", { name: "Findings" })).toBeTruthy();
    expect(within(agent).queryByRole("region", { name: "Log capture at break" })).toBeNull();
    expect(within(agent).queryByRole("spinbutton")).toBeNull();
    // The missing log source is a log capture warning, shown in the cluster settings.
    expect(within(agent).queryByRole("button", { name: /^Warnings/ })).toBeNull();
  });

  it("counts only lane and scope changes and saves learning alone", async () => {
    const stored = { ...settings, break_logs: { ...settings.break_logs, ingest_delay: 45 } };
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...stored, ...input }));
    mount(stored);
    const metrics = await screen.findByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    await unlocked(metrics);
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull();
    fireEvent.click(metrics);
    fireEvent.click(screen.getByRole("button", { name: "Edit scope" }));
    fireEvent.change(screen.getByLabelText("Include namespaces"), { target: { value: "shop" } });
    const bar = screen.getByRole("region", { name: "Unsaved changes" });
    expect(bar.textContent).toContain("2 unsaved changes");
    fireEvent.click(within(bar).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].learning).toEqual({ ...settings.learning, metrics: true, scope: { include: ["shop"], exclude: [] } });
    expect(save.mock.calls[0][0]).not.toHaveProperty("break_logs");
    await screen.findByText("Agent settings saved.");
  });

  it("stretches a short tab to the bottom of the page's scroll area while the Save bar shows, so the bar rests on the window bottom", async () => {
    const area = document.body.appendChild(document.createElement("main"));
    Object.defineProperty(area, "clientHeight", { configurable: true, value: 900 });
    mount(settings, area.appendChild(document.createElement("div")));
    const metrics = await screen.findByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    await unlocked(metrics);
    const root = area.querySelector<HTMLElement>("[data-agent-settings]")!;
    expect(root.className.split(" ")).toEqual(expect.arrayContaining(["flex", "flex-col"]));
    expect(root.style.minHeight).toBe("");
    fireEvent.click(metrics);
    const bar = screen.getByRole("region", { name: "Unsaved changes" });
    // The bar is the last item and takes the free height above it; sticky keeps it on the window bottom in a long tab.
    expect(root.lastElementChild).toBe(bar);
    expect(bar.className.split(" ")).toEqual(expect.arrayContaining(["mt-auto", "sticky", "bottom-0"]));
    expect(root.style.minHeight).toBe("900px");
    fireEvent.click(within(bar).getByRole("button", { name: "Discard" }));
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull();
    expect(root.style.minHeight).toBe("");
    area.remove();
  });

  it("saves learning while the saved log source is missing, and caches the log capture the server answers with", async () => {
    const stored = { ...settings, linked_source_missing: true };
    // The server answers with log capture another admin saved meanwhile.
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...stored, break_logs: { ...stored.break_logs, linked_source: "source-splunk" }, linked_source_missing: false, ...input }));
    const { client } = mount(stored);
    const metrics = await screen.findByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    await unlocked(metrics);
    fireEvent.click(metrics);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await screen.findByText("Agent settings saved.");
    expect(save).toHaveBeenCalledTimes(1);
    expect(Object.keys(save.mock.calls[0][0])).toEqual(["learning"]);
    expect(save.mock.calls[0][0].learning).toHaveProperty("events", true);
    const cached = client.getQueryData<KubernetesAgentSettings>(kubernetesKey("east", "kubernetes-agent-settings"));
    expect(cached?.learning.metrics).toBe(true);
    expect(cached?.break_logs.linked_source).toBe("source-splunk");
    expect(cached?.linked_source_missing).toBe(false);
  });

  describe("on a page loaded before another admin's change", () => {
    const theirs = { ...settings, learning: { ...settings.learning, events: false, scope: { include: ["payments"], exclude: [] } } };
    const change = async (name: string) => {
      const input = await screen.findByRole("switch", { name }) as HTMLInputElement;
      await unlocked(input);
      fireEvent.click(input);
      return input;
    };

    it("sends their value with only this user's change, and then shows it", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...theirs, ...input }));
      const { get } = mount();
      await change("Metrics learning");
      get.mockResolvedValue(theirs);
      expect((screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement).checked).toBe(true);
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await screen.findByText("Agent settings saved.");
      expect(save.mock.calls).toEqual([[{ learning: { ...theirs.learning, metrics: true } }]]);
      expect((screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement).checked).toBe(false);
      expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull();
    });

    it("keeps their excluded namespaces when this user edits only the included ones", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...theirs, ...input }));
      const { get } = mount();
      await unlocked(await screen.findByRole("switch", { name: "Logs learning" }) as HTMLInputElement);
      fireEvent.click(screen.getByRole("button", { name: "Edit scope" }));
      fireEvent.change(screen.getByLabelText("Include namespaces"), { target: { value: "shop" } });
      get.mockResolvedValue({ ...theirs, learning: { ...theirs.learning, scope: { include: [], exclude: ["sandbox"] } } });
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
      expect(save.mock.calls[0][0].learning?.scope).toEqual({ include: ["shop"], exclude: ["sandbox"] });
    });

    const withScope = (include: string[], exclude: string[]) => ({ ...settings, learning: { ...settings.learning, scope: { include, exclude } } });
    const openScope = async () => {
      await unlocked(await screen.findByRole("switch", { name: "Logs learning" }) as HTMLInputElement);
      fireEvent.click(screen.getByRole("button", { name: "Edit scope" }));
    };

    it("adds a namespace to the list they saved", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
      const { get } = mount(withScope([], ["sandbox"]));
      await openScope();
      fireEvent.change(screen.getByLabelText("Exclude namespaces"), { target: { value: "sandbox, dev" } });
      get.mockResolvedValue(withScope([], ["sandbox", "hr"]));
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
      expect(save.mock.calls[0][0].learning?.scope).toEqual({ include: [], exclude: ["sandbox", "hr", "dev"] });
    });

    it("does not add back a name they removed while this user was typing", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
      const { get, client } = mount(withScope([], ["sandbox", "hr"]));
      await openScope();
      const exclude = screen.getByLabelText("Exclude namespaces") as HTMLInputElement;
      fireEvent.focus(exclude);
      fireEvent.change(exclude, { target: { value: "sandbox, hr, d" } });
      const now = { ...withScope([], ["sandbox"]), learning: { ...theirs.learning, scope: { include: [], exclude: ["sandbox"] } } };
      get.mockResolvedValue(now);
      await act(async () => { client.setQueryData(kubernetesKey("east", "kubernetes-agent-settings"), now); });
      await waitFor(() => expect((screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement).checked).toBe(false));
      // The text is left alone under the cursor, and follows their list after.
      expect(exclude.value).toBe("sandbox, hr, d");
      fireEvent.change(exclude, { target: { value: "sandbox, hr, dev" } });
      fireEvent.blur(exclude);
      expect(exclude.value).toBe("sandbox, dev");
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
      expect(save.mock.calls[0][0].learning?.scope.exclude).toEqual(["sandbox", "dev"]);
    });

    it("asks before two removals together include all namespaces", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
      const { get } = mount(withScope(["shop", "pay"], []));
      await openScope();
      fireEvent.change(screen.getByLabelText("Include namespaces"), { target: { value: "pay" } });
      get.mockResolvedValue(withScope(["shop"], []));
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      expect((await screen.findByRole("alert")).textContent).toBe("This includes all namespaces. Save again to confirm.");
      expect(save).not.toHaveBeenCalled();
      expect((screen.getByLabelText("Include namespaces") as HTMLInputElement).value).toBe("");
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
      expect(save.mock.calls[0][0].learning?.scope.include).toEqual([]);
    });

    it("sends a merged list over the server's limit whole, and shows it with the edit kept when refused", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockRejectedValue(new ApiError(400, "invalid arguments"));
      const { get } = mount(withScope([], ["sandbox"]));
      await openScope();
      fireEvent.change(screen.getByLabelText("Exclude namespaces"), { target: { value: "sandbox, dev" } });
      const hundred = Array.from({ length: 100 }, (_, index) => `ns-${index}`);
      get.mockResolvedValue(withScope([], hundred));
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      expect((await screen.findByRole("alert")).textContent).toMatch(/^Changes not saved\. /);
      expect(save.mock.calls[0][0].learning?.scope.exclude).toEqual([...hundred, "dev"]);
      await waitFor(() => expect((screen.getByLabelText("Exclude namespaces") as HTMLInputElement).value).toBe([...hundred, "dev"].join(", ")));
      expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("1 unsaved change");
    });

    it("lets an unsaved Metrics on be turned off after the cluster stops serving metrics", async () => {
      const metricsGone: KubernetesAgentSettings = { ...theirs, detected: { ...settings.detected, metrics_toggle: { state: "disabled", reason: "not_served", message: "Metrics Server was not found in this cluster. Install it, then turn Metrics on." } } };
      vi.spyOn(api, "kubernetesSaveAgentSettings").mockRejectedValue(new ApiError(400, "Metrics Server was not found in this cluster. Install it, then turn Metrics on.", { code: "metrics_not_served", error: "Metrics Server was not found in this cluster. Install it, then turn Metrics on." }));
      const { get } = mount();
      const metrics = await change("Metrics learning");
      await change("Logs learning");
      get.mockResolvedValue(metricsGone);
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await screen.findByRole("alert");
      // The failed save shows what it read: their Events off, and the gate.
      await waitFor(() => expect((screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement).checked).toBe(false));
      expect(metrics.checked).toBe(true);
      expect(metrics.disabled).toBe(false);
      expect(metrics.hasAttribute("aria-describedby")).toBe(false);
      fireEvent.click(metrics);
      expect(metrics.checked).toBe(false);
      // Off again, it is locked with its reason, and the other edit is still there.
      expect(metrics.disabled).toBe(true);
      expect(describedBy(metrics)).toBe("Metrics Server was not found in this cluster. Install it, then turn Metrics on.");
      expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("1 unsaved change");
      expect((screen.getByRole("switch", { name: "Logs learning" }) as HTMLInputElement).checked).toBe(false);
    });

    it("keeps the form and its edits when a background read fails, behind the warnings icon", async () => {
      const { get, client } = mount();
      const metrics = await change("Metrics learning");
      get.mockRejectedValue(new Error("offline"));
      await act(async () => { await client.refetchQueries({ queryKey: kubernetesKey("east", "kubernetes-agent-settings") }); });
      fireEvent.focus(await screen.findByRole("button", { name: "Warnings 1" }));
      expect((await screen.findByRole("list", { name: "Learning warnings" })).textContent).toContain("The settings shown may be out of date.");
      expect(screen.queryByText(/Could not load the Agent settings/)).toBeNull();
      expect(document.body.contains(metrics)).toBe(true);
      expect(metrics.checked).toBe(true);
      expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("1 unsaved change");
    });

    it("sends nothing when they already made the same change", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings");
      const { get } = mount();
      const events = await change("Events learning");
      get.mockResolvedValue(theirs);
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await screen.findByText("Agent settings saved.");
      expect(save).not.toHaveBeenCalled();
      expect(events.checked).toBe(false);
      expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull();
    });

    it("drops an edit once the settings read again hold it, and keeps the others", async () => {
      const { client } = mount();
      await change("Events learning");
      await change("Metrics learning");
      expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("2 unsaved changes");
      const store = (value: KubernetesAgentSettings) => act(async () => { client.setQueryData(kubernetesKey("east", "kubernetes-agent-settings"), value); });
      await store(theirs);
      await waitFor(() => expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("1 unsaved change"));
      // It was dropped, not hidden: a later change of theirs is not undone by it.
      await store(settings);
      await waitFor(() => expect((screen.getByRole("switch", { name: "Events learning" }) as HTMLInputElement).checked).toBe(true));
      expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("1 unsaved change");
    });

    it("saves nothing and says so when the settings cannot be read first", async () => {
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings");
      const { get } = mount();
      const metrics = await change("Metrics learning");
      get.mockRejectedValue(new Error("offline"));
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      expect((await screen.findByRole("alert")).textContent).toMatch(/^Changes not saved\. /);
      expect(save).not.toHaveBeenCalled();
      expect(metrics.checked).toBe(true);
      expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("1 unsaved change");
    });
  });

  it("reads the settings again when the save's answer has no log capture", async () => {
    const saved = { ...settings, learning: { ...settings.learning, metrics: true }, break_logs: { ...settings.break_logs, linked_source: "source-splunk" } };
    const { get, client } = mount();
    vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => { get.mockResolvedValue(saved); return { can_write: true, ...input } as KubernetesAgentSettings; });
    const metrics = await screen.findByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    await unlocked(metrics);
    const reads = get.mock.calls.length;
    fireEvent.click(metrics);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await screen.findByText("Agent settings saved.");
    // One read before the save and one after it.
    expect(get).toHaveBeenCalledTimes(reads + 2);
    expect(client.getQueryData(kubernetesKey("east", "kubernetes-agent-settings"))).toEqual(saved);
    expect(metrics.checked).toBe(true);
  });
});
function traceSettings(detected: Partial<KubernetesAgentSettings["detected"]>, traces = false): KubernetesAgentSettings {
  return { ...settings, learning: { ...settings.learning, traces }, detected: { ...settings.detected, ...detected } };
}
const tempo = { kind: "tempo", namespace: "telemetry", object_kind: "Service", object: "tempo", matched_on: "app.kubernetes.io/name", store: true };
const tempoDeployment = { ...tempo, object_kind: "Deployment" };
const collector = { kind: "otel-collector", namespace: "observability", object_kind: "DaemonSet", object: "otel-agent", matched_on: "app.kubernetes.io/component", store: false };
const searched = { checked: ["DaemonSet", "Deployment", "Service", "StatefulSet"], searched_for: ["tempo", "jaeger", "zipkin", "signoz", "otel-collector"] };

async function tracesSwitch() {
  return await screen.findByRole("switch", { name: "Traces learning" }) as HTMLInputElement;
}
// The learning status arrives after the settings; switches unlock only then.
async function unlocked(input: HTMLInputElement) {
  await waitFor(() => expect(input.disabled).toBe(false));
}
function tracesRow() {
  return document.querySelector('tr[data-lane="traces"]') as HTMLElement;
}
function describedBy(input: HTMLInputElement) {
  return (input.getAttribute("aria-describedby") ?? "").split(" ").filter(Boolean).map((id) => document.getElementById(id)?.textContent).join(" ");
}

describe("Kubernetes Agent traces toggle", () => {
  it.each([
    ["none", { state: "none", trace_store_found: false, matches: [] }, { reason: "no_backend", message: "No tracing backend was found in this cluster. Link one as a trace data source." }],
    ["collector_only", { state: "collector_only", trace_store_found: false, matches: [collector] }, { reason: "collector_only", message: "Traces are collected here, but not stored in this cluster. Link the place they go to as a trace data source." }],
    ["cannot_check", { state: "cannot_check", reason: "permission", trace_store_found: false, matches: [], unreadable: ["Service: permission"] as string[] }, { reason: "cannot_check", message: "Versus is not allowed to look for a tracing backend. Check its Kubernetes role, or link a trace data source." }],
  ] as const)("disables the switch with the reason when detection is %s", async (_, detection, gate) => {
    mount(traceSettings({ traces: detection.matches[0] ? { kind: detection.matches[0].kind, namespace: detection.matches[0].namespace } : null, trace_detection: { ...searched, ...detection, matches: [...detection.matches] }, trace_toggle: { state: "disabled", ...gate } }));
    const input = await tracesSwitch();
    await waitFor(() => expect(screen.getByRole("switch", { name: "Logs learning" }).hasAttribute("disabled")).toBe(false));
    expect(input.disabled).toBe(true);
    expect(input.checked).toBe(false);
    expect(within(tracesRow()).getByText(gate.message)).toBeTruthy();
    expect(describedBy(input)).toBe(gate.message);
    expect(within(tracesRow()).queryByText(/Traces is on/)).toBeNull();
  });

  it("lists every detected backend once per kind and namespace when enabled", async () => {
    mount(traceSettings({ trace_detection: { ...searched, state: "store_found", trace_store_found: true, matches: [tempo, tempoDeployment, collector] }, trace_toggle: { state: "enabled", reason: "trace_store_found", message: "Found tempo in namespace telemetry." } }));
    const input = await tracesSwitch();
    await unlocked(input);
    expect(input.hasAttribute("aria-describedby")).toBe(false);
    const lines = within(tracesRow()).getAllByText(/^Found /).map((line) => line.textContent);
    expect(lines).toEqual(["Found Tempo in the telemetry namespace.", "Found OpenTelemetry Collector in the observability namespace."]);
  });

  it("names the linked source that answered when nothing is detected", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async input => ({ ...settings, ...input }));
    mount(traceSettings({ traces: { kind: "otel-collector", namespace: "observability" }, trace_detection: { ...searched, state: "collector_only", trace_store_found: false, matches: [collector] }, trace_toggle: { state: "enabled", reason: "linked_source_answers", message: "The linked trace source tempo-prod is answering." } }));
    const input = await tracesSwitch();
    await unlocked(input);
    expect(within(tracesRow()).getByText("The linked trace source tempo-prod is answering.")).toBeTruthy();
    fireEvent.click(input);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].learning?.traces).toBe(true);
  });

  it("keeps a stored on value when the gate is now disabled, and saves it unchanged", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async input => ({ ...settings, ...input }));
    mount(traceSettings({ traces: null, trace_detection: { ...searched, state: "none", trace_store_found: false, matches: [] }, trace_toggle: { state: "disabled", reason: "no_backend", message: "No tracing backend was found in this cluster. Link one as a trace data source." } }, true));
    const input = await tracesSwitch();
    const metrics = screen.getByRole("switch", { name: "Metrics learning" }) as HTMLInputElement;
    await waitFor(() => expect(metrics.disabled).toBe(false));
    expect(input.disabled).toBe(true);
    expect(input.checked).toBe(true);
    expect(within(tracesRow()).getByText("Traces is on. Learning starts when a trace data source answers.")).toBeTruthy();
    expect(describedBy(input)).toBe("No tracing backend was found in this cluster. Link one as a trace data source. Traces is on. Learning starts when a trace data source answers.");
    fireEvent.click(input);
    expect(input.checked).toBe(true);
    fireEvent.click(metrics);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].learning).toMatchObject({ metrics: true, traces: true });
  });

  it.each([
    ["a backend", { kind: "tempo", namespace: "telemetry" }, "Found Tempo in the telemetry namespace."],
    ["no backend", null, "No tracing backend was found in this cluster. Link one as a trace data source."],
  ] as const)("falls back to the single detected line and an open switch for an older server with %s", async (_, traces, line) => {
    const older = traceSettings({ traces });
    delete older.detected.trace_detection;
    delete older.detected.trace_toggle;
    expect(Object.keys(older.detected)).not.toContain("trace_toggle");
    mount(older);
    const input = await tracesSwitch();
    await unlocked(input);
    expect(input.hasAttribute("aria-describedby")).toBe(false);
    expect(within(tracesRow()).getByText(line)).toBeTruthy();
  });

  it("separates trace lines without dot separators", async () => {
    mount(traceSettings({ trace_detection: { ...searched, state: "store_found", trace_store_found: true, matches: [tempo, collector] }, trace_toggle: { state: "disabled", reason: "cannot_check", message: "Versus is not allowed to look for a tracing backend. Check its Kubernetes role, or link a trace data source." } }, true));
    await tracesSwitch();
    const text = screen.getByRole("region", { name: "Agent learning" }).textContent ?? "";
    expect(text).toContain("Traces is on. Learning starts when a trace data source answers.");
    expect(text).not.toMatch(/[·•∙]| \. /);
  });
});
