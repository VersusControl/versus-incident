// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, type KubernetesAgentSettings, type KubernetesLearningStatus, type KubernetesLogSourceType } from "@/lib/api";
import { KubernetesClusterContext, kubernetesKey } from "@/lib/useKubernetesCluster";
import { KubernetesAgentTab } from "./KubernetesAgentTab";

const types: KubernetesLogSourceType[] = ["loki", "elasticsearch", "cloudwatchlogs", "graylog", "splunk", "signoz"];
const fields = { namespace: "namespace", pod: "pod", container: "container" };
const settings: KubernetesAgentSettings = {
  learning: { logs: true, events: false, metrics: false, traces: false, scope: { include: [], exclude: [] } },
  break_logs: { linked_source: "", fields: Object.fromEntries(types.map((type) => [type, fields])) as KubernetesAgentSettings["break_logs"]["fields"] },
  sources: [],
  detected: { metrics_server: true, traces: null, workloads: 8, namespaces: 2 },
  can_write: true, linked_source_missing: false,
};

const needsEnterprise: KubernetesLearningStatus = { state: "needs_enterprise", reason: "Learning needs Versus Enterprise", workers: null, clusters: null, warnings: [], effective_settings: null, observed_at: null };

const running: KubernetesLearningStatus = {
  state: "running", reason: "", workers: 1, observed_at: "2026-12-16T10:00:00Z",
  clusters: [{ cluster: "east", owner: "worker-1", stale: false, updated_at: "2026-12-16T09:59:30Z", lanes: [
    { lane: "logs", state: "learning", reason: "", paused: false, learned: 212, target: 331 },
  ] }],
  warnings: [], effective_settings: {},
};

function mount(status: () => Promise<KubernetesLearningStatus>) {
  vi.spyOn(api, "kubernetesAgentSettings").mockResolvedValue(settings);
  vi.spyOn(api, "kubernetesLearningStatus").mockImplementation(status);
  const findingsRead = vi.spyOn(api, "kubernetesLearningFindings").mockResolvedValue({ items: [], next_cursor: null });
  const save = vi.spyOn(api, "kubernetesSaveAgentSettings").mockImplementation(async (input) => ({ ...settings, ...input }));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  render(<QueryClientProvider client={client}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter><KubernetesAgentTab /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>);
  return { findingsRead, save };
}

const learning = () => screen.getByRole("region", { name: "Agent learning" });
const switches = () => within(learning()).getAllByRole("switch") as HTMLInputElement[];
const scopeButton = () => within(learning()).getByRole("button", { name: "Edit scope" }) as HTMLButtonElement;
const saveBar = () => screen.queryByRole("region", { name: "Unsaved changes" });

function expectLocked() {
  expect(switches()).toHaveLength(4);
  expect(switches().every((control) => control.disabled)).toBe(true);
  expect(scopeButton().disabled).toBe(true);
  // A click on a locked switch neither flips it nor makes a change to save.
  const before = switches().map((control) => control.checked);
  for (const control of switches()) fireEvent.click(control);
  expect(switches().map((control) => control.checked)).toEqual(before);
  expect(saveBar()).toBeNull();
  fireEvent.click(scopeButton());
  expect(screen.queryByLabelText("Include namespaces")).toBeNull();
}

afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); });

describe("Kubernetes learning on a build without Enterprise", () => {
  it("keeps the toggles locked while the status loads and after it answers Needs Enterprise", async () => {
    let answer: (value: KubernetesLearningStatus) => void = () => {};
    const { findingsRead, save } = mount(() => new Promise((done) => { answer = done; }));
    await screen.findByText("Loading learning status...");
    expectLocked();
    answer(needsEnterprise);
    await within(learning()).findByText("Needs Enterprise");
    expectLocked();
    expect(save).not.toHaveBeenCalled();
    expect(findingsRead).not.toHaveBeenCalled();
    // The Findings card says so in one line, with no tabs and no lookup.
    const findings = screen.getByRole("region", { name: "Findings" });
    expect(within(findings).getByText("Needs Enterprise")).toBeTruthy();
    expect(within(findings).queryByRole("tab")).toBeNull();
    expect(screen.queryByRole("region", { name: "Workload lookup" })).toBeNull();
    expect(learning().textContent ?? "").not.toMatch(/[·•∙]| \. /);
  });
});

describe("Kubernetes learning status under clock skew", () => {
  it("trusts the server's stale flag, not the browser clock", async () => {
    // The browser clock is years ahead of the record: the record is still
    // live, because the server judged it fresh by the database clock.
    vi.useFakeTimers({ toFake: ["Date"], shouldAdvanceTime: true });
    vi.setSystemTime(new Date("2031-06-01T00:00:00Z"));
    mount(async () => running);
    await screen.findByText("Running");
    expect(screen.getByRole("table", { name: "What Versus learns from" }).textContent).toContain("212 of 331");
    expect(screen.queryByText("Status is out of date")).toBeNull();
    cleanup();
    vi.restoreAllMocks();

    // The browser clock is behind a record the server marked stale: it is
    // stale, even though by the browser it looks seconds old or newer.
    vi.setSystemTime(new Date("2026-12-16T09:59:31Z"));
    mount(async () => ({ ...running, clusters: [{ ...running.clusters![0], stale: true }] }));
    await screen.findByText("Status is out of date");
    expect(screen.queryByText("Running")).toBeNull();
    // The lane rows stay for their switches, but a stale record's lane state is withheld.
    expect(within(screen.getByRole("table", { name: "What Versus learns from" })).queryByText("Learning")).toBeNull();
    expect(screen.queryByText("212 of 331")).toBeNull();
    expect(learning().textContent ?? "").not.toMatch(/[·•∙]| \. /);
  });
});
