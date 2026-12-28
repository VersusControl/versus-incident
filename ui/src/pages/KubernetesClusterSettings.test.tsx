// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, type KubernetesAgentSettings, type KubernetesLogSourceType } from "@/lib/api";
import { KubernetesClusterContext, kubernetesKey } from "@/lib/useKubernetesCluster";
import { KubernetesAgentTab } from "./KubernetesAgentTab";
import { KubernetesClusterSettings } from "./KubernetesClusterSettings";

const types: KubernetesLogSourceType[] = ["loki", "elasticsearch", "cloudwatchlogs", "graylog", "splunk", "signoz"];
const settings: KubernetesAgentSettings = {
  learning: { logs: true, events: false, metrics: false, traces: true, scope: { include: ["shop"], exclude: ["sandbox"] } },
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

function mount(value = settings) {
  const get = vi.spyOn(api, "kubernetesAgentSettings").mockResolvedValue(value);
  const status = vi.spyOn(api, "kubernetesLearningStatus");
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(<QueryClientProvider client={client}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter><KubernetesClusterSettings /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>);
  return { get, status, client };
}
const card = () => screen.getByRole("region", { name: "Log capture at break" });
const delayInput = () => screen.getByRole("spinbutton", { name: "Wait for logs (seconds)" }) as HTMLInputElement;
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

describe("Kubernetes cluster settings view", () => {
  it("is headed Settings with the cluster pill and holds only the Log capture card, with no dot separators", async () => {
    const { status } = mount();
    const view = await screen.findByRole("region", { name: "Cluster settings" });
    expect(within(view).getByRole("heading", { level: 2 }).textContent).toBe("Settings");
    expect(within(view).getByText("cluster east", { selector: "header span" })).toBeTruthy();
    await within(view).findByRole("region", { name: "Log capture at break" });
    expect(within(view).queryByRole("region", { name: "Agent learning" })).toBeNull();
    expect(within(view).queryByRole("switch")).toBeNull();
    // No warnings, no marker.
    expect(within(view).queryByRole("button", { name: /^Warnings/ })).toBeNull();
    expect(status).not.toHaveBeenCalled();
    expect(view.textContent).not.toMatch(/[·•∙]| \. /);
  });

  it("puts the ingestion delay under the mapping fields and before the query", async () => {
    mount();
    const mapping = await screen.findByRole("region", { name: "Loki mapping" });
    const container = within(mapping).getByLabelText("Container label");
    const delay = within(mapping).getByRole("spinbutton", { name: "Wait for logs (seconds)" });
    const preview = within(mapping).getByText("Query sent to Loki");
    expect(container.compareDocumentPosition(delay) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(delay.compareDocumentPosition(preview) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect((delay as HTMLInputElement).placeholder).toBe("Usual time for this source");
  });

  it("shows the default hint only for a value that differs from the default", async () => {
    mount();
    const mapping = await screen.findByRole("region", { name: "Loki mapping" });
    expect(within(mapping).queryByText(/^default/)).toBeNull();
    fireEvent.change(within(mapping).getByLabelText("Pod label"), { target: { value: "pod_name" } });
    expect(within(mapping).getAllByText(/^default/).map((hint) => hint.textContent)).toEqual(["default: pod"]);
    fireEvent.change(within(mapping).getByLabelText("Pod label"), { target: { value: "" } });
    expect(within(mapping).queryByText(/^default/)).toBeNull();
  });

  it("shows the Test link result on one line with no response time, the range in UTC and the query alone, not the settings around it", async () => {
    vi.spyOn(api, "kubernetesTestLink").mockResolvedValue({ lines: 1284, namespace: "payments", workload: "payment-service", duration_ms: 4800, preview: JSON.stringify([{ type: "loki", query: "{cluster=\"east\"}", from: "2026-12-22T17:14:00Z", to: "2026-12-22T17:29:00Z", limit: 500 }]), truncated: false });
    mount();
    const mapping = await screen.findByRole("region", { name: "Loki mapping" });
    expect(within(mapping).getByText("Test the link to see the query.")).toBeTruthy();
    expect(within(mapping).getByText(/^Reads log lines that match/)).toBeTruthy();
    fireEvent.click(within(mapping).getByRole("button", { name: "Test link" }));
    const found = await within(mapping).findByText("Found 1,284 lines");
    const workload = within(mapping).getByText("payments/payment-service in the last 15 minutes");
    expect(within(mapping).getByLabelText("Query").textContent).toBe('{cluster="east"}');
    // Result, workload and Save share the action row.
    const row = within(mapping).getByRole("button", { name: "Test link" }).parentElement!;
    expect(found.parentElement).toBe(row);
    expect(workload.parentElement).toBe(row);
    expect(within(row).getByRole("button", { name: "Save" })).toBeTruthy();
    expect(mapping.textContent).not.toMatch(/responded|\d\.\d s/);
    expect(within(mapping).getByText("17:14 to 17:29 UTC")).toBeTruthy();
    expect(mapping.textContent).not.toMatch(/[·•∙]| \. /);
    // Test link and Save keep at least 25px (pb-7, 28px) above the card's bottom border.
    expect(mapping.className.split(" ")).toContain("pb-7");
  });

  it("marks a test read cut at its limit with a plus", async () => {
    vi.spyOn(api, "kubernetesTestLink").mockResolvedValue({ lines: 500, namespace: "shop", workload: "api", duration_ms: 100, preview: "[]", truncated: true });
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Test link" }));
    await screen.findByText("Found 500+ lines");
    expect(card().textContent).not.toMatch(/truncated|incomplete/);
  });

  it("saves only log capture from the card, and caches the learning switches the server answers with", async () => {
    // The server answers with learning another admin saved meanwhile.
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, learning: { ...settings.learning, metrics: true }, ...input }));
    const { client } = mount();
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
    // The card's Save is the only save; there is no sticky bar here.
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(Object.keys(save.mock.calls[0][0])).toEqual(["break_logs"]);
    expect(save.mock.calls[0][0].break_logs!.fields.loki.namespace).toBe("custom_namespace");
    await screen.findByText("Log capture saved.");
    const cached = client.getQueryData<KubernetesAgentSettings>(kubernetesKey("east", "kubernetes-agent-settings"));
    expect(cached?.learning).toEqual({ ...settings.learning, metrics: true });
    expect(cached?.break_logs.fields.loki.namespace).toBe("custom_namespace");
  });

  describe("with learning another admin changed", () => {
    /** A server that holds the settings: a save replaces only the section it carries. */
    function mountViews(views: "settings" | "both") {
      let stored = settings;
      vi.spyOn(api, "kubernetesAgentSettings").mockImplementation(async () => stored);
      const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => { stored = { ...stored, ...input }; return stored; });
      vi.spyOn(api, "kubernetesLearningStatus").mockResolvedValue({ state: "running", reason: "", workers: 1, clusters: [], warnings: [], effective_settings: null, observed_at: null });
      vi.spyOn(api, "kubernetesLearningFindings").mockResolvedValue({ items: [], next_cursor: null });
      // The app's own stale time: opening the other view does not read again.
      const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity }, mutations: { retry: false } } });
      const tree = (shown: "settings" | "agent" | "both") => <QueryClientProvider client={client}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter>{shown !== "agent" && <KubernetesClusterSettings />}{shown !== "settings" && <KubernetesAgentTab />}</MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>;
      const view = render(tree(views));
      return { save, showAgent: () => view.rerender(tree("agent")), otherAdmin: () => { stored = { ...stored, learning: { ...stored.learning, events: true } }; } };
    }
    const learningSwitch = async (name: string) => {
      const input = await screen.findByRole("switch", { name }) as HTMLInputElement;
      await waitFor(() => expect(input.disabled).toBe(false));
      return input;
    };
    const saveLogCapture = async () => {
      fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
      fireEvent.click(within(card()).getByRole("button", { name: "Save" }));
      await screen.findByText("Log capture saved.");
    };

    it("does not write the older learning back with the next learning save", async () => {
      const { save, showAgent, otherAdmin } = mountViews("settings");
      await screen.findByRole("region", { name: "Loki mapping" });
      otherAdmin();
      await saveLogCapture();
      showAgent();
      fireEvent.click(await learningSwitch("Metrics learning"));
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
      expect(save.mock.calls[1][0]).toEqual({ learning: { ...settings.learning, events: true, metrics: true } });
    });

    it("keeps an unsaved learning edit when log capture is saved", async () => {
      const { save } = mountViews("both");
      const metrics = await learningSwitch("Metrics learning");
      fireEvent.click(metrics);
      await saveLogCapture();
      expect(metrics.checked).toBe(true);
      expect(screen.getByRole("region", { name: "Unsaved changes" }).textContent).toContain("1 unsaved change");
      expect(Object.keys(save.mock.calls[0][0])).toEqual(["break_logs"]);
    });
  });

  it("applies only this user's log capture changes to what another admin saved", async () => {
    const theirs = { ...settings, break_logs: { ...settings.break_logs, ingest_delay: 45, fields: { ...settings.break_logs.fields, loki: { namespace: "namespace", pod: "pod_name", container: "container" } } } };
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...theirs, ...input }));
    const { get } = mount();
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
    get.mockResolvedValue(theirs);
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByText("Log capture saved.");
    expect(save.mock.calls).toEqual([[{ break_logs: { ...theirs.break_logs, fields: { ...theirs.break_logs.fields, loki: { namespace: "custom_namespace", pod: "pod_name", container: "container" } } } }]]);
    expect(delayInput().value).toBe("45");
    expect((screen.getByLabelText("Pod label") as HTMLInputElement).value).toBe("pod_name");
  });

  it("shows the settings it read when the save after them fails, and keeps the edit", async () => {
    vi.spyOn(api, "kubernetesSaveAgentSettings").mockRejectedValue(new ApiError(400, "invalid arguments"));
    const { get } = mount();
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
    get.mockResolvedValue({ ...settings, break_logs: { ...settings.break_logs, ingest_delay: 45 } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/^Changes not saved\. /);
    await waitFor(() => expect(delayInput().value).toBe("45"));
    expect((screen.getByLabelText("Namespace label") as HTMLInputElement).value).toBe("custom_namespace");
  });

  it("warns that the source is gone, and still says the save failed, when the save finds it missing", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockRejectedValue(new ApiError(400, "invalid arguments"));
    const { get } = mount();
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
    get.mockResolvedValue({ ...settings, sources: settings.sources.filter((source) => source.name !== "source-loki"), linked_source_missing: true });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("button", { name: "Warnings 1" })).toBeTruthy();
    // The mapping went with its source; the card still says so and can save.
    expect(screen.queryByRole("region", { name: / mapping$/ })).toBeNull();
    expect(within(card()).getByRole("alert").textContent).toMatch(/^Changes not saved\. /);
    fireEvent.click(within(card()).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    expect(save.mock.calls[1][0].break_logs?.fields.loki.namespace).toBe("custom_namespace");
  });

  it("keeps the form and its edits when a background read fails, behind the warnings icon", async () => {
    const { get, client } = mount();
    const namespace = await screen.findByLabelText("Namespace label") as HTMLInputElement;
    fireEvent.change(namespace, { target: { value: "custom_namespace" } });
    get.mockRejectedValue(new Error("offline"));
    await act(async () => { await client.refetchQueries({ queryKey: kubernetesKey("east", "kubernetes-agent-settings") }); });
    fireEvent.focus(await screen.findByRole("button", { name: "Warnings 1" }));
    expect((await screen.findByRole("list", { name: "Settings warnings" })).textContent).toContain("Settings could not be refreshed");
    expect(screen.queryByText(/Could not load the settings/)).toBeNull();
    expect(document.body.contains(namespace)).toBe(true);
    expect(namespace.value).toBe("custom_namespace");
  });

  it("saves nothing and says so when the settings cannot be read first", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings");
    const { get } = mount();
    const namespace = await screen.findByLabelText("Namespace label") as HTMLInputElement;
    fireEvent.change(namespace, { target: { value: "custom_namespace" } });
    get.mockRejectedValue(new Error("offline"));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/^Changes not saved\. /);
    expect(save).not.toHaveBeenCalled();
    expect(namespace.value).toBe("custom_namespace");
  });

  it("reads the settings again when the save's answer has no learning", async () => {
    const saved = { ...settings, learning: { ...settings.learning, events: true } };
    const { get, client } = mount();
    vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => { get.mockResolvedValue(saved); return { can_write: true, ...input } as KubernetesAgentSettings; });
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByText("Log capture saved.");
    // The page's read, one before the save and one after it.
    expect(get).toHaveBeenCalledTimes(3);
    expect(client.getQueryData(kubernetesKey("east", "kubernetes-agent-settings"))).toEqual(saved);
  });

  it("sends log capture alone in the request body", async () => {
    const fetch = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(JSON.stringify(settings), { status: 200, headers: { "Content-Type": "application/json" } }));
    const stored = { ...settings, learning: { ...settings.learning } } as KubernetesAgentSettings;
    delete (stored.learning as Partial<KubernetesAgentSettings["learning"]>).events;
    mount(stored);
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(fetch.mock.calls.some(([, init]) => init?.method === "PUT")).toBe(true));
    const [, init] = fetch.mock.calls.find(([, call]) => call?.method === "PUT")!;
    const body = JSON.parse(String(init?.body));
    expect(Object.keys(body)).toEqual(["break_logs"]);
    expect(body.break_logs.fields.loki.namespace).toBe("custom_namespace");
  });

  it("names a failed save beside the card's Save", async () => {
    vi.spyOn(api, "kubernetesSaveAgentSettings").mockRejectedValue(new ApiError(500, "boom"));
    mount();
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom_namespace" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/^Changes not saved\. /);
  });

  it.each(types)("preserves absent defaults when saving a %s source and mapping without an override", async (type) => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: /source-loki/ }));
    fireEvent.click(within(screen.getByLabelText("Configured log sources")).getByRole("button", { name: new RegExp(`source-${type}`) }));
    fireEvent.change(screen.getAllByRole("textbox")[0], { target: { value: "custom_namespace" } });
    fireEvent.click(screen.getByRole("button", { name: type === "loki" ? "Save" : "Use this source" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].break_logs).not.toHaveProperty("ingest_delay");
    expect(save.mock.calls[0][0].break_logs!.linked_source).toBe(`source-${type}`);
    expect(delayInput().value).toBe("");
  });

  it.each([0, 3600])("saves the optional ingestion delay boundary %s and restores defaults by clearing", async (seconds) => {
    const { get } = mount();
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => { const stored = { ...settings, ...input }; get.mockResolvedValue(stored); return stored; });
    await screen.findByRole("region", { name: "Loki mapping" });
    expect(delayInput().value).toBe("");
    fireEvent.change(delayInput(), { target: { value: String(seconds) } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].break_logs!.ingest_delay).toBe(seconds);
    await screen.findByText("Log capture saved.");
    fireEvent.change(delayInput(), { target: { value: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    expect(save.mock.calls[1][0].break_logs).not.toHaveProperty("ingest_delay");
  });

  it.each(["-1", "3601", "0.5"])("blocks an invalid ingestion delay %s", async (value) => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings");
    mount();
    await screen.findByRole("region", { name: "Loki mapping" });
    fireEvent.change(delayInput(), { target: { value } });
    expect(delayInput().getAttribute("aria-invalid")).toBe("true");
    expect(screen.getByRole("alert").textContent).toBe("Enter a whole number from 0 to 3600, or leave empty.");
    const button = screen.getByRole("button", { name: "Save" }) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    fireEvent.click(button);
    expect(save).not.toHaveBeenCalled();
  });

  it("keeps the persisted override on mapping edits", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    mount({ ...settings, break_logs: { ...settings.break_logs, ingest_delay: 90 } });
    fireEvent.change(await screen.findByLabelText("Namespace label"), { target: { value: "custom" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].break_logs!.ingest_delay).toBe(90);
  });

  it("shows saved values read-only, with no inputs, Test link, Save or write requests, for a read-only caller", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings");
    const test = vi.spyOn(api, "kubernetesTestLink");
    mount({ ...settings, can_write: false, break_logs: { ...settings.break_logs, ingest_delay: 90 } });
    const view = await screen.findByRole("region", { name: "Cluster settings" });
    await within(view).findByText("Read only", { selector: "header span" });
    const mapping = screen.getByRole("region", { name: "Loki mapping" });
    expect(within(mapping).getByText("90")).toBeTruthy();
    expect(within(mapping).getByText("namespace")).toBeTruthy();
    expect(screen.queryAllByRole("textbox")).toEqual([]);
    expect(screen.queryByRole("spinbutton")).toBeNull();
    expect(screen.queryByRole("button", { name: "Test link" })).toBeNull();
    expect(screen.queryByRole("button", { name: /^Save|Use this source/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /source-loki/ })).toBeNull();
    expect(save).not.toHaveBeenCalled(); expect(test).not.toHaveBeenCalled();
  });

  it("puts each source's health right after its name and only the field kind on the line below, with the dot hidden", async () => {
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "source-loki" }));
    const picker = screen.getByLabelText("Configured log sources");
    const expected: Array<[string, string, string, string]> = [
      ["source-loki", "labels", "healthy", "bg-sev-ok"],
      ["source-elasticsearch", "fields", "not checked yet", "bg-ink-400"],
      ["source-cloudwatchlogs", "log group", "failing", "bg-sev-critical"],
      ["source-graylog", "stream", "slow", "bg-sev-warn"],
    ];
    for (const [name, hint, health, tone] of expected) {
      const button = within(picker).getByRole("button", { name: new RegExp(`^${name}.*${hint}$`) });
      const nameText = within(button).getByText(name, { exact: true });
      const status = within(button).getByText(health, { exact: true });
      const hintText = within(button).getByText(hint, { exact: true });
      // The status follows the name on the name line; the field kind line holds nothing else.
      expect(nameText.nextElementSibling).toBe(status);
      expect(hintText.parentElement).toBe(button);
      expect(hintText.textContent).toBe(hint);
      expect(status.className).toContain("text-ink-300");
      const dot = status.querySelector("i")!;
      expect(dot.getAttribute("aria-hidden")).toBe("true");
      expect(dot.className).toContain(tone);
      expect(button.textContent).not.toMatch(/[·•∙]| \. /);
    }
  });

  it("shows long names that share a prefix whole, wrapped at their hyphens, with the health after the name", async () => {
    const names = ["qa-break-elasticsearch", "qa-break-elasticsearch-missing"];
    mount({ ...settings, sources: [...settings.sources, ...names.map((name) => ({ name, type: "elasticsearch" as const, scope: "logs-*", health: "not_checked" }))] });
    fireEvent.click(await screen.findByRole("button", { name: "source-loki" }));
    const picker = screen.getByLabelText("Configured log sources");
    for (const long of names) {
      const name = within(picker).getByText(long, { exact: true });
      expect(name.getAttribute("title")).toBe(long);
      expect(name.textContent).toBe(long);
      // Wrapped, never cut with an ellipsis, and broken inside a word only when one part is wider than the column.
      expect(name.className.split(" ")).toContain("break-words");
      expect(name.className).not.toMatch(/truncate|break-all|text-ellipsis/);
      expect(name.nextElementSibling?.textContent).toBe("not checked yet");
    }
    // The selected source keeps its check mark on the name line.
    expect(within(picker).getByText("source-loki", { exact: true }).parentElement?.querySelector("svg")).toBeTruthy();
  });

  it("gives the picker one column per source type that has sources", async () => {
    mount({ ...settings, sources: settings.sources.filter((item) => item.type === "loki" || item.type === "elasticsearch") });
    fireEvent.click(await screen.findByRole("button", { name: "source-loki" }));
    const grid = screen.getByLabelText("Configured log sources").querySelector("section")!.parentElement!;
    expect(grid.className.split(" ")).toContain("sm:grid-cols-2");
    expect(grid.className).not.toMatch(/grid-cols-3/);
    cleanup();
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "source-loki" }));
    expect(screen.getByLabelText("Configured log sources").querySelector("section")!.parentElement!.className.split(" ")).toContain("sm:grid-cols-3");
  });

  it.each(types)("renders and saves the %s mapping keyed by type", async (type) => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    const test = vi.spyOn(api, "kubernetesTestLink").mockResolvedValue({ lines: 12, namespace: "shop", workload: "api", duration_ms: 4800, preview: JSON.stringify([{ type, scope: "configured", query: "actual bounded query", from: "2026-10-17T12:00:00Z", to: "2026-10-17T12:15:00Z", limit: 500 }]), truncated: false });
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "source-loki" }));
    const picker = screen.getByLabelText("Configured log sources");
    expect(within(picker).getAllByRole("region")).toHaveLength(6);
    expect(within(picker).getByText("not checked yet")).toBeTruthy();
    expect(within(picker).getAllByText("slow")).toHaveLength(3);
    fireEvent.click(within(picker).getByRole("button", { name: new RegExp(`^source-${type}`) }));
    const form = screen.getByRole("region", { name: / mapping$/ });
    expect(within(form).getAllByRole("textbox")).toHaveLength(type === "elasticsearch" ? 5 : type === "cloudwatchlogs" ? 4 : 3);
    if (type === "cloudwatchlogs") expect(within(form).getByText(/Versus searches the log group/)).toBeTruthy();
    fireEvent.click(within(form).getByRole("button", { name: "Test link" }));
    await within(form).findByText("Found 12 lines");
    expect(test).toHaveBeenCalledWith(`source-${type}`, settings.break_logs.fields[type]);
    expect(form.textContent).toContain("actual bounded query");
    expect(within(form).getByText("12:00 to 12:15 UTC")).toBeTruthy();
    fireEvent.change(within(form).getAllByRole("textbox")[0], { target: { value: "custom_namespace" } });
    await waitFor(() => expect(form.textContent).not.toContain("actual bounded query"));
    fireEvent.click(within(form).getByRole("button", { name: type === "loki" ? "Save" : "Use this source" }));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].break_logs!.linked_source).toBe(`source-${type}`);
    expect(save.mock.calls[0][0].break_logs!.fields[type].namespace).toBe("custom_namespace");
  });

  it.each([
    ["the server's sentence", { error: "timeout", code: "timeout", message: "The log source is slow today. Try again." }, "The log source is slow today. Try again."],
    ["our sentence for an older server's bare code", { error: "unauthorized" }, "The log source refused the read. Check the permissions of its credentials."],
    ["the code before the text", { error: "Reworded later.", code: "not_found" }, "The log source or the workload was not found. Check the source and the cluster."],
  ])("explains a failed link test with %s", async (_name, body, text) => {
    vi.spyOn(api, "kubernetesTestLink").mockRejectedValue(new ApiError(502, "private provider response", body));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Test link" }));
    expect((await screen.findByRole("alert")).textContent).toContain(text);
  });

  it("explains a refused link test by the reader's role, not by the source", async () => {
    const text = "Your role doesn't allow this. Ask an admin for access.";
    vi.spyOn(api, "kubernetesTestLink").mockRejectedValue(new ApiError(403, text, { error: text, code: "permission_required" }));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Test link" }));
    expect((await screen.findByRole("alert")).textContent).toContain(text);
  });

  it.each(["unauthorized", "not_found", "timeout", "invalid_mapping"])("renders a safe %s test-link result and Retry", async (code) => {
    vi.spyOn(api, "kubernetesTestLink").mockRejectedValue(new ApiError(502, "private provider response", { error: code }));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Test link" }));
    await screen.findByRole("alert");
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    expect(document.body.textContent).not.toContain("private provider response");
  });

  it("keeps zero lines neutral, lists a missing source behind the one warnings marker and saves unlinking from the card", async () => {
    const test = vi.spyOn(api, "kubernetesTestLink").mockResolvedValue({ lines: 0, namespace: "shop", workload: "api", duration_ms: 20, preview: "[]", truncated: false });
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockResolvedValue(settings);
    mount({ ...settings, linked_source_missing: true });
    fireEvent.click(await screen.findByRole("button", { name: "Test link" }));
    await screen.findByText("Found 0 lines. Check the field names.");
    expect(test).toHaveBeenCalledTimes(1);
    // The warning sits behind the marker next to the title, not in the page.
    expect(document.body.textContent).not.toContain("no longer available");
    fireEvent.focus(screen.getByRole("button", { name: "Warnings 1" }));
    expect((await screen.findByRole("list", { name: "Settings warnings" })).textContent).toContain("The saved source source-loki is no longer available");
    fireEvent.click(screen.getByRole("button", { name: "source-loki" }));
    fireEvent.click(screen.getByRole("button", { name: /None Kubernetes container logs only/ }));
    expect(screen.queryByRole("region", { name: / mapping$/ })).toBeNull();
    fireEvent.click(within(card()).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(save.mock.calls[0][0].break_logs?.linked_source).toBe(""));
    expect(save.mock.calls[0][0]).not.toHaveProperty("learning");
  });

  it("announces a saved unlink after its Save row is gone", async () => {
    vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "source-loki" }));
    fireEvent.click(screen.getByRole("button", { name: /None Kubernetes container logs only/ }));
    fireEvent.click(within(card()).getByRole("button", { name: "Save" }));
    // Once saved, None is the stored value and the card has no Save row.
    await waitFor(() => expect(within(card()).queryByRole("button", { name: "Save" })).toBeNull());
    expect((await screen.findByRole("status")).textContent).toBe("Log capture saved.");
  });

  it("drops an invalid delay entry when None hides the mapping, so Save is not blocked unseen", async () => {
    const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
    mount({ ...settings, break_logs: { ...settings.break_logs, ingest_delay: 30 } });
    await screen.findByRole("region", { name: "Loki mapping" });
    fireEvent.change(delayInput(), { target: { value: "-1" } });
    expect((screen.getByRole("button", { name: "Save" }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "source-loki" }));
    fireEvent.click(screen.getByRole("button", { name: /None Kubernetes container logs only/ }));
    expect(screen.queryByRole("region", { name: / mapping$/ })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
    const button = within(card()).getByRole("button", { name: "Save" }) as HTMLButtonElement;
    expect(button.disabled).toBe(false);
    fireEvent.click(button);
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
    expect(save.mock.calls[0][0].break_logs).toMatchObject({ linked_source: "", ingest_delay: 30 });
  });

  it("renders the no-source state with no Save", async () => {
    mount({ ...settings, sources: [], break_logs: { ...settings.break_logs, linked_source: "" } });
    await screen.findByText("Add a log data source");
    expect(screen.getByRole("button", { name: "None available" }).hasAttribute("disabled")).toBe(true);
    expect(screen.getByRole("link", { name: "Read the data sources guide" }).getAttribute("target")).toBe("_blank");
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("offers Retry when the settings cannot be read", async () => {
    vi.spyOn(api, "kubernetesAgentSettings").mockRejectedValue(new ApiError(500, "boom"));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={client}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter><KubernetesClusterSettings /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>);
    expect((await screen.findByRole("alert")).textContent).toContain("Could not load the settings.");
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
  });
});
