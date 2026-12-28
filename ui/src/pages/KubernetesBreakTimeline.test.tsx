// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, useLocation } from "react-router-dom";
import { useState } from "react";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, type KubernetesBreakLogPage, type KubernetesChangesPage, type KubernetesCrashEvent, type KubernetesCrashPage, type KubernetesIssue, type KubernetesIssuePage, type KubernetesTimelineEntry, type KubernetesTimelinePage } from "@/lib/api";
import { KubernetesClusterContext, kubernetesKey, useKubernetesCrashes } from "@/lib/useKubernetesCluster";
import { BreakRow, BreakTimelineLane, CrashJournal, ResourceTimelineChart, TimelineCard } from "./KubernetesBreakTimeline";
import { KubernetesExplorerTabContent } from "./KubernetesExplorerViews";
import { KubernetesWarnings } from "./KubernetesWarnings";
import { BreakLogActionsSpace, KubernetesBreakLogs, KubernetesBreakLogsProvider } from "./KubernetesBreakLogs";
import { ToastProvider } from "@/components/Toast";
import { breakLogWindow } from "@/lib/useKubernetesBreakLogs";
import { overviewCount } from "@/lib/kubernetesEvidence";
import { clockLabel, fullClock } from "@/lib/kubernetesClock";

const issue: KubernetesIssue = { root: { kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid" }, rule: "pod.crash_loop", severity: "critical", count: 7, of: 7, broken: true, broke_at: "2026-10-14T12:04:00Z", history: "complete", evidence: { terminations: [{ reason: "OOMKilled", exit_code: 137, count: 6, last: "2026-10-14T12:05:00Z" }], warning_events: 3, from: "2026-10-14T11:34:00Z", to: "2026-10-14T12:06:00Z" } };
const resource = { resource_id: "apps~v1~deployments", ...issue.root };
const change = { id: "image", cluster: "east", kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid", type: "image_changed" as const, fields: [{ path: "image", from: "v41", to: "v42" }], at: "2026-10-14T12:00:00Z", source: "reconstructed" as const };
function timelinePage(items: KubernetesTimelineEntry[] = [], overrides: Partial<KubernetesTimelinePage> = {}): KubernetesTimelinePage {
  const counts = { change: 0, crash: 0, break: 0 };
  for (const entry of items) counts[entry.type]++;
  return {
    items, counts, total: items.length, crash_count: counts.crash, gaps: [],
    sync: { state: "ready", age_s: 0, partial: false },
    since: "2026-10-14T11:06:00.000Z", until: "2026-10-14T12:06:00.000Z",
    ...overrides,
  };
}
const changeEntry = (value = change): KubernetesTimelineEntry => ({ type: "change", id: value.id, at: value.at, change: value });
function persistedRootPage(value = issue, sync: KubernetesIssuePage["sync"] = { state: "ready", age_s: 0, partial: false }): KubernetesIssuePage {
  return { items: [], totals: {}, truncated: false, sync, selected_occurrence: value, selection_status: "resolved", root_context: { root: value.root, occurrence: value, retained: true } };
}
function rootIssueResponses(page: KubernetesIssuePage) {
  return async (options: Parameters<typeof api.kubernetesIssues>[0]) => options?.context === "persisted" ? persistedRootPage(page.items[0] ?? issue, page.sync) : page;
}
/** The value cell next to a crash observation label. */
function crashFact(scope: HTMLElement, label: string): HTMLElement {
  const term = within(scope).getAllByRole("term").find((item) => item.textContent === label);
  if (!term?.nextElementSibling) throw new Error(`no crash fact labelled ${label}`);
  return term.nextElementSibling as HTMLElement;
}
function Location() { const location = useLocation(); return <output aria-label="Location">{location.pathname}{location.search}</output>; }
function ClickedBreak({ value }: { value: KubernetesIssue }) {
  const location = useLocation();
  return new URLSearchParams(location.search).get("view") === "timeline"
    ? <KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />
    : <BreakRow issue={value} resource={resource} onSelectResource={vi.fn()} />;
}
function mount(element: React.ReactNode, cluster = "east") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return { client, ...render(<QueryClientProvider client={client}><KubernetesClusterContext.Provider value={{ client: api, cluster, multiple: true, clusters: [], key: (...parts) => kubernetesKey(cluster, ...parts) }}><MemoryRouter initialEntries={[`${window.location.pathname}${window.location.search}`]}>{element}<Location /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>) };
}
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.useRealTimers(); window.history.replaceState(null, "", "/"); });
beforeEach(() => {
  vi.spyOn(api, "kubernetesNamespaces").mockResolvedValue({ items: ["shop", "other"], sync: { state: "ready", age_s: 0, partial: false } });
});

describe("Logs at break", () => {
  const page: KubernetesBreakLogPage = {
    window: { from: "2026-10-14T11:59:00Z", to: "2026-10-14T12:06:00Z" },
    pods: [{ name: "checkout-deleted", uid: "", short: "deleted", state: "unknown" }, { name: "checkout-live", uid: "pod-live", short: "live", state: "running" }],
    lines: [{ at: "2026-10-14T12:03:00Z", pod: "checkout-deleted", pod_uid: "", container: "api", init: false, slot: "previous", level: "error", text: "timeout <script>not markup</script>", source: "linked" }],
    markers: [{ at: issue.broke_at!, type: "break", label: "Deployment checkout unavailable" }, { at: "2026-10-14T12:05:00Z", type: "crash", label: "api Error exit 1" }],
    counts: { all: 3, errors: 2, warnings: 1 }, rate: [{ minute: "2026-10-14T12:03:00Z", total: 3, errors: 2 }],
    patterns: [{ template: "timeout <value>", level: "error", count: 2 }], sources: [{ kind: "linked", name: "loki-prod", type: "loki", at: "2026-10-14T12:06:00Z" }],
    coverage: { state: "partial", gaps: [{ from: "2026-10-14T11:59:00Z", to: "2026-10-14T12:01:00Z" }], reason: "restarted_since", tip: true }, next: "opaque-next",
  };
  const pendingPage: KubernetesBreakLogPage = { ...page, coverage: { state: "pending", tip: false, reason: "", gaps: [{ from: page.window.from, to: page.window.to, reason: "linked_pending", ready_at: "2026-10-14T12:07:00Z" }] } };
  function scenario(onSelect = vi.fn(), crashes: KubernetesCrashEvent[] = []) {
    return <KubernetesBreakLogsProvider issue={issue} onSelectResource={onSelect}><ResourceTimelineChart issue={issue} changes={[]} crashes={crashes} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} /><KubernetesBreakLogs /></KubernetesBreakLogsProvider>;
  }

  async function advance(milliseconds = 0) {
    let remaining = milliseconds;
    do {
      const step = Math.min(1_000, remaining);
      await act(async () => { await vi.advanceTimersByTimeAsync(step); });
      remaining -= step;
    } while (remaining > 0);
  }

  it("retries a pending window from page one with fresh cursors and retains loaded evidence", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    let revision = 0;
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(async (options) => {
      if (!options.cursor) revision++;
      return { ...pendingPage, lines: [{ ...page.lines[0], text: options.cursor ? `older page ${revision}` : `capture ${revision}` }], next: options.cursor ? undefined : `cursor-${revision}` };
    });
    const { client } = mount(scenario()); await advance();
    fireEvent.click(screen.getByRole("button", { name: "Load more logs" })); await advance();
    expect(lookup.mock.calls.at(-1)?.[0].cursor).toBe("cursor-1");
    expect(screen.getByText("older page 1")).toBeTruthy();
    await advance(15_000);
    expect(lookup.mock.calls.at(-1)?.[0].cursor).toBeUndefined();
    expect(client.getQueryCache().findAll().find((query) => query.queryKey.includes("kubernetes-break-logs"))?.state.data).toMatchObject({ pages: [{ next: "cursor-2" }], pageParams: [undefined] });
    await advance(1);
    expect(screen.getByText("older page 1")).toBeTruthy();
    expect(screen.getByText("capture 2")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Load more logs" })); await advance();
    expect(lookup.mock.calls.at(-1)?.[0].cursor).toBe("cursor-2");
    await advance(300_000);
    const settledCalls = lookup.mock.calls.length;
    expect(settledCalls).toBeGreaterThan(4);
    await advance(60_000);
    expect(lookup).toHaveBeenCalledTimes(settledCalls);
  });

  it("does not infer ingestion pending from an active break and a past end", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date("2026-10-14T12:05:10Z"));
    window.history.replaceState(null, "", "/?logs_from=2026-10-14T11:59:00Z&logs_to=2026-10-14T12:04:00Z");
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(page);
    mount(scenario()); await advance();
    await advance(10_000);
    expect(lookup).toHaveBeenCalledTimes(1);
    await advance(120_000);
    const settledCalls = lookup.mock.calls.length;
    await advance(60_000);
    expect(lookup).toHaveBeenCalledTimes(settledCalls);
  });

  it("keeps the first page and scroll position visible while refreshing from its original page parameter", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    let finishRefresh: (value: KubernetesBreakLogPage) => void = () => undefined;
    const lookup = vi.spyOn(api, "kubernetesBreakLogs")
      .mockResolvedValueOnce(pendingPage)
      .mockResolvedValueOnce({ ...page, lines: [{ ...page.lines[0], text: "older cursor line" }], next: undefined })
      .mockImplementationOnce(() => new Promise<KubernetesBreakLogPage>((resolve) => { finishRefresh = resolve; }))
      .mockResolvedValue({ ...page, next: undefined });
    const { client } = mount(scenario()); await advance();
    fireEvent.click(screen.getByRole("button", { name: "Load more logs" })); await advance();
    const viewer = screen.getByRole("log");
    viewer.scrollTop = 80;
    await advance(15_000);
    expect(lookup).toHaveBeenCalledTimes(3);
    expect(lookup.mock.calls[2][0].cursor).toBeUndefined();
    expect(client.getQueryCache().findAll().find((query) => query.queryKey.includes("kubernetes-break-logs"))?.state.data).toMatchObject({ pageParams: [undefined] });
    await advance(1);
    expect(screen.getByText("timeout <script>not markup</script>")).toBeTruthy();
    expect(screen.getByText("older cursor line")).toBeTruthy();
    expect(screen.getByRole("log")).toBe(viewer);
    expect(viewer.scrollTop).toBe(80);
    expect(client.getQueryCache().findAll().find((query) => query.queryKey.includes("kubernetes-break-logs"))?.state.data).toMatchObject({ pageParams: [undefined] });
    await act(async () => finishRefresh({ ...page, lines: [{ ...page.lines[0], text: "refreshed first page" }], next: "fresh-cursor" }));
    await advance();
    expect(screen.getByText("refreshed first page")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Load more logs" })); await advance();
    expect(lookup.mock.calls.at(-1)?.[0].cursor).toBe("fresh-cursor");
  });

  it("does not poll a historical settled window", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date("2026-10-14T13:00:00Z"));
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(page);
    mount(scenario()); await advance();
    await advance(180_000);
    expect(lookup).toHaveBeenCalledTimes(1);
  });

  it("appends late linked lines without moving markers or resetting filters, selection, bracket or scroll", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    let revision = 0;
    const read = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(async () => ({
      ...pendingPage, next: undefined, containers: [{ name: "api", main: true }], main_container: "api", container: "api",
      lines: revision++ < 4 ? page.lines : [...page.lines, { ...page.lines[0], at: page.window.from, text: "late earlier line" }],
    }));
    mount(scenario()); await advance();
    fireEvent.click(screen.getByRole("button", { name: /^checkout-deleted/ })); await advance();
    fireEvent.click(screen.getByRole("button", { name: /^Errors/ })); await advance();
    const search = screen.getByRole("textbox", { name: "Search in log window" }) as HTMLInputElement;
    fireEvent.change(search, { target: { value: "timeout" } }); await advance();
    search.focus(); search.setSelectionRange(1, 4);
    const viewer = screen.getByRole("log"), marker = within(viewer).getByText("Break"), message = within(viewer).getByText("timeout <script>not markup</script>");
    const bracket = screen.getByRole("slider", { name: "Log window start" });
    const windowCaption = bracket.getAttribute("aria-valuenow");
    viewer.scrollTop = 80;
    const selection = window.getSelection()!, range = document.createRange();
    range.selectNodeContents(message); selection.removeAllRanges(); selection.addRange(range);
    await advance(15_000); await advance(1);
    expect(within(viewer).getByText("late earlier line")).toBeTruthy();
    expect(within(viewer).getByText("Break")).toBe(marker);
    expect(within(viewer).getByText("timeout <script>not markup</script>")).toBe(message);
    expect(marker.compareDocumentPosition(within(viewer).getByText("late earlier line")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByRole("log")).toBe(viewer); expect(viewer.scrollTop).toBe(80);
    expect(document.activeElement).toBe(search); expect(search.value).toBe("timeout");
    expect(search.selectionStart).toBe(1); expect(search.selectionEnd).toBe(4);
    expect(selection.toString()).toBe("timeout <script>not markup</script>");
    expect(screen.getByRole("slider", { name: "Log window start" })).toBe(bracket);
    expect(bracket.getAttribute("aria-valuenow")).toBe(windowCaption);
    expect(read.mock.calls.at(-1)?.[0]).toMatchObject({ pods: ["checkout-deleted"], level: "error", q: "timeout" });
    expect(screen.getByText(/Waiting for loki-prod to receive the logs/)).toBeTruthy();
  });

  it("resumes a hidden historical initial load immediately without periodic polling", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date("2026-10-14T13:00:00Z"));
    const timers = vi.spyOn(globalThis, "setTimeout");
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible");
    let finishLoad: (value: KubernetesBreakLogPage) => void = () => undefined;
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(() => new Promise<KubernetesBreakLogPage>((resolve) => { finishLoad = resolve; }));
    mount(scenario()); await advance();
    await advance(30_000);
    expect(lookup).toHaveBeenCalledTimes(1);
    expect(timers).not.toHaveBeenCalledWith(expect.any(Function), 10_000);
    const initialSignal = lookup.mock.calls[0][1];
    visibility.mockReturnValue("hidden"); fireEvent(document, new Event("visibilitychange")); await advance();
    expect(initialSignal?.aborted).toBe(true);
    await advance(60_000);
    expect(lookup).toHaveBeenCalledTimes(1);
    visibility.mockReturnValue("visible"); fireEvent(document, new Event("visibilitychange")); await advance();
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(lookup.mock.calls[1][0].cursor).toBeUndefined();
    await advance(60_000);
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(timers).not.toHaveBeenCalledWith(expect.any(Function), 10_000);
    await act(async () => finishLoad(page)); await advance();
    expect(screen.getByText("timeout <script>not markup</script>")).toBeTruthy();
    await advance(60_000);
    expect(lookup).toHaveBeenCalledTimes(2);
  });

  it("does not postpone polling when the parent rerenders with the same query scope", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(pendingPage);
    function Parent() {
      const [, update] = useState(0);
      return <><button onClick={() => update((count) => count + 1)}>Refresh parent</button>{scenario()}</>;
    }
    mount(<Parent />); await advance(); await advance(14_000);
    fireEvent.click(screen.getByRole("button", { name: "Refresh parent" }));
    await advance(1_000);
    expect(lookup).toHaveBeenCalledTimes(2);
  });

  it("waits for paging before retrying page one and retains cursor evidence", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    let finishPage: (value: KubernetesBreakLogPage) => void = () => undefined;
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(async (options) => {
      if (options.cursor) return new Promise<KubernetesBreakLogPage>((resolve) => { finishPage = resolve; });
      return pendingPage;
    });
    mount(scenario()); await advance();
    fireEvent.click(screen.getByRole("button", { name: "Load more logs" })); await advance();
    const pagingCalls = lookup.mock.calls.length;
    await advance(15_000);
    expect(lookup).toHaveBeenCalledTimes(pagingCalls);
    lookup.mockResolvedValue({ ...page, next: undefined });
    await act(async () => finishPage({ ...pendingPage, lines: [{ ...page.lines[0], text: "old cursor page" }], next: undefined }));
    await advance(20_000);
    expect(lookup).toHaveBeenCalledTimes(pagingCalls + 1);
    expect(lookup.mock.calls.at(-1)?.[0].cursor).toBeUndefined();
    expect(screen.getByText("old cursor page")).toBeTruthy();
    await advance(30_000);
    expect(lookup).toHaveBeenCalledTimes(pagingCalls + 1);
  });

  it("pauses while hidden, cancels in-flight reads and settles on return without stale pages", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible");
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValueOnce(pendingPage).mockImplementation((_options, signal) => new Promise((resolve) => {
      signal?.addEventListener("abort", () => resolve({ ...page, lines: [{ ...page.lines[0], text: "stale cancelled result" }] }), { once: true });
    }));
    mount(scenario()); await advance();
    await advance(15_000);
    const signal = lookup.mock.calls.at(-1)?.[1];
    expect(signal?.aborted).toBe(false);
    expect(screen.getByText("timeout <script>not markup</script>")).toBeTruthy();
    visibility.mockReturnValue("hidden"); fireEvent(document, new Event("visibilitychange")); await advance();
    expect(signal?.aborted).toBe(true);
    expect(screen.getByText("timeout <script>not markup</script>")).toBeTruthy();
    await advance(60_000);
    expect(lookup).toHaveBeenCalledTimes(2);
    lookup.mockResolvedValue({ ...page, lines: [{ ...page.lines[0], text: "settled capture" }] });
    visibility.mockReturnValue("visible"); fireEvent(document, new Event("visibilitychange"));
    await advance(30_000);
    expect(lookup).toHaveBeenCalledTimes(3);
    await advance(1);
    expect(screen.getByText("settled capture")).toBeTruthy();
    expect(screen.queryByText("stale cancelled result")).toBeNull();
    await advance(60_000);
    expect(lookup).toHaveBeenCalledTimes(3);
  });

  it("cancels an in-flight refresh and its polling timer on unmount", async () => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValueOnce(pendingPage).mockImplementation((_options, signal) => new Promise((resolve) => {
      signal?.addEventListener("abort", () => resolve(page), { once: true });
    }));
    const { unmount } = mount(scenario()); await advance();     await advance(15_000);
    const signal = lookup.mock.calls.at(-1)?.[1];
    unmount(); await advance(60_000);
    expect(signal?.aborted).toBe(true);
    expect(lookup).toHaveBeenCalledTimes(2);
  });

  it.each([401, 403, 404])("stops polling and removes stale evidence after cursor HTTP %s", async (status) => {
    vi.useFakeTimers(); vi.setSystemTime(new Date(issue.broke_at!));
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(async (options) => {
      if (options.cursor) throw new ApiError(status, "private provider text");
      return page;
    });
    mount(scenario()); await advance();
    fireEvent.click(screen.getByRole("button", { name: "Load more logs" })); await advance();
    expect(screen.getByRole("alert")).toBeTruthy();
    expect(screen.queryByText("timeout <script>not markup</script>")).toBeNull();
    await advance(180_000);
    expect(lookup).toHaveBeenCalledTimes(2);
  });

  it.each(["", "logs_from=bad&logs_to=bad", "logs_from=2026-10-14T12:06:00Z&logs_to=2026-10-14T11:59:00Z", "logs_from=2026-10-14T08:00:00Z&logs_to=2026-10-14T12:00:00Z"])("falls back to the default bounded window for %s", (query) => {
    expect(breakLogWindow(new URLSearchParams(query), issue.broke_at!)).toEqual({ from: "2026-10-14T11:59:00.000Z", to: "2026-10-14T12:06:00.000Z" });
  });

  it.each([[1, "1 unique message"], [3, "3 unique messages"], [20, "20+ unique messages"]])("counts %i top messages in words, open-ended once the list is full", async (count, text) => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ ...page, patterns: Array.from({ length: count }, (_, index) => ({ template: `message ${index}`, level: "info", count: 1 })) });
    mount(scenario());
    expect(await within(await screen.findByRole("region", { name: "Top messages" })).findByText(text, { exact: true })).toBeTruthy();
  });

  it("captions the log window in words", async () => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(page);
    const { container } = mount(scenario());
    await screen.findByText("timeout <value>");
    expect(container.querySelector(".break-log-window-caption")!.textContent).toMatch(/^Logs from \d+ min before to \d+ min after the break$/);
  });

  it("moves the URL-backed window by keyboard and pointer without remounting handles", async () => {
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(page);
    const { container } = mount(scenario());
    await screen.findByText("timeout <value>");
    const handle = screen.getByRole("slider", { name: "Log window start" });
    handle.focus(); fireEvent.keyDown(handle, { key: "ArrowRight" });
    await waitFor(() => expect(screen.getByLabelText("Location").textContent).toContain("logs_from=2026-10-14T11%3A59%3A30.000Z"));
    expect(screen.getByRole("slider", { name: "Log window start" })).toBe(handle);
    expect(document.activeElement).toBe(handle);
    expect(lookup.mock.calls.at(-1)?.[0].since).toBe("2026-10-14T11:59:30.000Z");
    const plot = container.querySelector<HTMLElement>(".break-log-bracket-plot")!;
    vi.spyOn(plot, "getBoundingClientRect").mockReturnValue({ left: 0, width: 600, right: 600, top: 0, bottom: 100, height: 100, x: 0, y: 0, toJSON: () => ({}) });
    const original = window.PointerEvent;
    window.PointerEvent = MouseEvent as typeof PointerEvent;
    fireEvent.pointerDown(handle, { pointerId: 1, clientX: 295 });
    fireEvent.pointerMove(handle, { pointerId: 1, clientX: 300 });
    fireEvent.pointerUp(handle, { pointerId: 1 });
    window.PointerEvent = original;
    await waitFor(() => expect(lookup.mock.calls.at(-1)?.[0].since).toBe("2026-10-14T12:00:00.000Z"));
  });

  it("renders literal lines, dividers, rates and patterns and preserves original filters while paging", async () => {
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(async (options) => ({ ...page, lines: options.cursor ? [{ ...page.lines[0], text: "later page line" }] : page.lines, next: options.cursor ? undefined : page.next }));
    const { container } = mount(scenario());
    await screen.findByText("timeout <script>not markup</script>");
    expect(container.querySelector("script")).toBeNull();
    expect(screen.getByRole("log").textContent).toContain("Deployment checkout unavailable");
    expect(screen.getByRole("log").textContent).toContain("api Error exit 1");
    expect(screen.getByRole("img", { name: "Log lines per minute, errors stacked in red" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /checkout-deleted/ }));
    await waitFor(() => expect(lookup.mock.calls.at(-1)?.[0].pods).toEqual(["checkout-deleted"]));
    fireEvent.click(screen.getByRole("button", { name: "Previous container" }));
    fireEvent.click(await screen.findByRole("button", { name: "Errors 2" }));
    fireEvent.change(screen.getByRole("textbox", { name: "Search in log window" }), { target: { value: "timeout + retry" } });
    await waitFor(() => expect(lookup.mock.calls.at(-1)?.[0]).toMatchObject({ mode: "previous", level: "error", q: "timeout + retry", cursor: undefined }));
    fireEvent.click(await screen.findByRole("button", { name: "Load more logs" }));
    await screen.findByText("later page line");
    expect(lookup.mock.calls.at(-1)?.[0]).toMatchObject({ pods: ["checkout-deleted"], mode: "previous", level: "error", q: "timeout + retry", cursor: "opaque-next" });
    fireEvent.click(screen.getByRole("button", { name: "Current" }));
    await waitFor(() => expect(lookup.mock.calls.at(-1)?.[0]).toMatchObject({ mode: "current", cursor: undefined }));
    expect(screen.queryByText("later page line")).toBeNull();
  });

  it.each([{ state: "complete" as const, tip: true, visible: false }, { state: "partial" as const, tip: false, visible: false }, { state: "none" as const, tip: true, visible: true }])("honors coverage $state with backend tip=$tip", async ({ state, tip, visible }) => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ ...page, coverage: { ...page.coverage, state, tip } });
    mount(scenario()); await screen.findByText("timeout <value>");
    expect(Boolean(screen.queryByRole("button", { name: "Why some logs are missing" }))).toBe(visible);
    if (visible) {
      fireEvent.click(screen.getByRole("button", { name: "Why some logs are missing" }));
      expect(screen.getByText(/The container restarted more than once/)).toBeTruthy();
      expect(screen.getByRole("link", { name: "Link a source in cluster settings" }).getAttribute("href")).toBe("/agent/kubernetes?view=settings&cluster=east");
    }
  });

  it.each([false, true])("shows the restart gap tip with linked_cannot_fill=%s", async (linkedCannotFill) => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ ...page, coverage: { ...page.coverage, state: "partial", tip: true, reason: "restarted_since", linked_cannot_fill: linkedCannotFill, gaps: page.coverage.gaps.map((gap) => ({ ...gap, reason: "restarted_since", linked_cannot_fill: linkedCannotFill })) } });
    mount(scenario()); await screen.findByText("timeout <value>");
    fireEvent.click(screen.getByRole("button", { name: "Why some logs are missing" }));
    const tip = screen.getByRole("region", { name: "Why some logs are missing" });
    expect(Boolean(within(tip).queryByText(/The container restarted more than once/))).toBe(!linkedCannotFill);
    expect(Boolean(within(tip).queryByText("The container restarted in this gap without Kubernetes reporting it, so a linked log source can't fill it."))).toBe(linkedCannotFill);
    expect(Boolean(within(tip).queryByRole("link", { name: "Link a source in cluster settings" }))).toBe(!linkedCannotFill);
  });

  it("lists each log gap once in Sources, merging equal, overlapping and touching gaps", async () => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ ...page, coverage: { ...page.coverage, gaps: [
      { from: "2026-10-14T12:01:00Z", to: "2026-10-14T12:03:00Z" },
      { from: "2026-10-14T12:01:00Z", to: "2026-10-14T12:03:00Z" },
      { from: "2026-10-14T12:01:00Z", to: "2026-10-14T12:02:30Z" },
      { from: "2026-10-14T12:03:00Z", to: "2026-10-14T12:03:30Z" },
      { from: "2026-10-14T12:05:00Z", to: "2026-10-14T12:05:30Z" },
    ] } });
    mount(scenario()); await screen.findByText("timeout <value>");
    const sources = screen.getByRole("region", { name: "Sources" });
    const rows = [...sources.querySelectorAll("p")].map((row) => row.textContent ?? "").filter((text) => text.startsWith("Gap "));
    const clock = (at: string) => clockLabel(at, fullClock);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain(clock("2026-10-14T12:01:00Z"));
    expect(rows[0]).toContain(clock("2026-10-14T12:03:30Z"));
  });

  it("sizes the messages and sources summary to its content instead of the log pane height", async () => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(page);
    mount(scenario()); await screen.findByText("timeout <value>");
    const side = screen.getByRole("complementary", { name: "Log window summary" });
    const tokens = side.className.split(/\s+/);
    expect(tokens).toEqual(expect.arrayContaining(["max-h-80", "self-start", "overflow-y-auto"]));
    expect(tokens).not.toContain("h-80");
    expect(within(side).getByRole("region", { name: "Sources" }).textContent).toContain("loki-prod");
  });

  it("selects previous Pod logs ending at the crash and opens the real Pod/workload", async () => {
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(page);
    const select = vi.fn();
    const crash: KubernetesCrashEvent = { id: "crash", sequence: 1, cluster: "east", namespace: "shop", pod: "checkout-old", pod_uid: "old-uid", root_uid: "checkout-uid", root_kind: "Deployment", root_name: "checkout", container: "api", type: "termination", termination_slot: "previous", reason: "OOMKilled", exit_code: 137, restart_count: 2, at: "2026-10-14T12:05:00Z", time_source: "finished_at", observed_at: "2026-10-14T12:05:05Z" };
    const { container } = mount(scenario(select, [crash]));
    await screen.findByText("timeout <value>");
    fireEvent.click(container.querySelector('[data-event-id="crash"]')!);
    fireEvent.click(screen.getByRole("button", { name: "Open pod" }));
    expect(select).toHaveBeenLastCalledWith(expect.objectContaining({ name: "checkout-old", uid: "old-uid", kind: "Pod" }), undefined);
    fireEvent.click(screen.getByRole("button", { name: "Logs before crash" }));
    await waitFor(() => expect(lookup.mock.calls.at(-1)?.[0]).toMatchObject({ pods: ["old-uid"], mode: "previous", since: "2026-10-14T12:00:00.000Z", until: "2026-10-14T12:05:00Z" }));
    fireEvent.click(screen.getAllByRole("button", { name: "Open live logs" })[0]);
    expect(select).toHaveBeenLastCalledWith(expect.objectContaining({ name: "checkout", resource_id: "apps~v1~deployments" }), "logs");
    fireEvent.click(screen.getAllByRole("button", { name: "Ask chat" })[0]);
    expect(screen.getByLabelText("Location").textContent).toContain("/agent/chat?");
    expect(screen.getByLabelText("Location").textContent).toContain("logs_to=2026-10-14T12%3A05%3A00Z");
  });

  it.each([400, 403])("handles cursor HTTP %s without exposing provider text", async (status) => {
    const lookup = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(async (options) => {
      if (options.cursor) throw new ApiError(status, "private provider text");
      return page;
    });
    mount(scenario()); await screen.findByText("timeout <value>");
    fireEvent.click(screen.getByRole("button", { name: "Load more logs" }));
    await screen.findByRole("alert");
    expect(document.body.textContent).not.toContain("private provider text");
    if (status === 403) expect(screen.queryByText("timeout <script>not markup</script>")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Reload logs" }));
    await waitFor(() => expect(lookup.mock.calls.at(-1)?.[0].cursor).toBeUndefined());
  });

  it("opens another root's crash with that root, namespace and actual Pod identity", async () => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(page);
    const crash: KubernetesCrashEvent = { id: "other-crash", sequence: 1, cluster: "east", namespace: "payments", pod: "ledger-old", pod_uid: "ledger-pod", root_uid: "ledger-root", root_kind: "Deployment", root_name: "ledger", container: "api", type: "termination", termination_slot: "previous", reason: "Error", exit_code: 1, restart_count: 1, at: "2026-10-14T12:05:00Z", time_source: "finished_at", observed_at: "2026-10-14T12:05:05Z" };
    const { container } = mount(scenario(vi.fn(), [crash]));
    await screen.findByText("timeout <value>");
    fireEvent.click(container.querySelector('[data-event-id="other-crash"]')!);
    fireEvent.click(screen.getByRole("button", { name: "Logs before crash" }));
    const location = screen.getByLabelText("Location").textContent!;
    expect(location).toContain("root_uid=ledger-root");
    expect(location).toContain("namespace=payments");
    expect(location).toContain("logs_pod=ledger-pod");
    expect(location).toContain("logs_mode=previous");
  });
});

describe("Break timeline", () => {
  const observation: KubernetesCrashEvent = { id: "journal-event", sequence: 1, cluster: "east", namespace: "shop", pod: "checkout-old", pod_uid: "old-pod-uid", root_uid: "checkout-uid", root_kind: "Deployment", root_name: "checkout", container: "api", type: "termination", termination_slot: "previous", reason: "Error", exit_code: 137, restart_count: 41, at: "2026-10-14T12:05:00Z", time_source: "finished_at", observed_at: "2026-10-14T12:06:00Z" };
  const journalPage: KubernetesCrashPage = { items: [observation], since: "2026-10-14T11:30:00Z", until: "2026-10-14T12:30:00Z", retention_from: "2026-10-13T12:30:00Z", retention_basis: "observed_at", started_at: "2026-10-14T11:45:00Z", gaps: [{ from: "2026-10-14T11:30:00Z", to: "2026-10-14T11:45:00Z" }], capture_gaps: [{ from: "2026-10-14T12:00:00Z", to: "2026-10-14T12:01:00Z" }], coverage: {}, limitations: ["journal_not_started_for_full_window"], capture: { mode: "continuous", behind: true }, sync: { state: "ready", age_s: 0, partial: true } };

  function JournalScenario() {
    const [namespace, setNamespace] = useState("shop");
    const journal = useKubernetesCrashes({ namespace, root_uid: "checkout-uid", since: journalPage.since, until: journalPage.until }, true, true, true);
    return <><button onClick={() => setNamespace("other")}>Other namespace</button><ResourceTimelineChart issues={[{ ...issue, evidence: { ...issue.evidence!, partial: true } }]} changes={[]} crashes={journal.isError ? [] : journal.data?.items ?? []} since={journalPage.since} until={journalPage.until} onSelectChange={vi.fn()} /><CrashJournal journal={journal} /></>;
  }

  const baselineLimitations = [
    "polling_observations_only",
    "restart_counts_are_lifetime_not_occurrences",
    "summary_caps_do_not_limit_journal",
    "ancestry_is_capture_time_uid_scoped",
    "unknown_finished_at_uses_observation_time",
    "duplicate_status_states_are_coalesced",
    "unknown_termination_identity_is_ambiguous",
  ];
  const coveredJournalPage: KubernetesCrashPage = {
    ...journalPage,
    started_at: journalPage.since,
    gaps: [],
    capture_gaps: [],
    coverage: { Pod: { from: journalPage.since, to: journalPage.until } },
    limitations: baselineLimitations,
    capture: { mode: "continuous", behind: false },
    sync: { state: "ready", age_s: 0, partial: false },
  };
  const emptyLogs: KubernetesBreakLogPage = {
    window: { from: journalPage.since, to: journalPage.until },
    pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 },
    rate: [], patterns: [], sources: [],
    coverage: { state: "complete", gaps: [], reason: "", tip: false },
  };

  it("shows a capped window as the capped total the Overview card shows, with no split by kind, across continuation pages", async () => {
    vi.spyOn(api, "kubernetesTimeline")
      .mockResolvedValueOnce(timelinePage([changeEntry()], { total: 1001, crash_count: 17, counts: { change: 900, crash: 17, break: 84 }, count_capped: true, next: "saved-chain" }))
      .mockResolvedValueOnce(timelinePage([changeEntry({ ...change, id: "older", name: "older-workload" })], { total: 0, crash_count: 0, counts: { change: 0, crash: 0, break: 0 } }));
    const { container } = mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    const header = () => container.querySelector("[data-timeline-count]")?.textContent;
    await waitFor(() => expect(header()).toBe("1,000+ events"));
    expect(header()).toBe(overviewCount(1001, true) + " events");
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await screen.findByText("older-workload");
    expect(header()).toBe("1,000+ events");
    expect(screen.queryByText(/900\+ changes|17\+ crashes|84\+ breaks/)).toBeNull();
  });

  it("does not claim healthy recovery from a sampled zero or replace last-good tile values on refresh failure", async () => {
    const lookup = vi.spyOn(api, "kubernetesIssues").mockResolvedValue({
      items: [], totals: {}, broken: { total: 0, by_severity: {} }, count_capped: true,
      truncated: false, sync: coveredJournalPage.sync,
    });
    const { client } = mount(<TimelineCard changes={{ items: [], total: 1001, count_capped: true, sync: coveredJournalPage.sync }} windowEnd={Date.now()} clusterId="east" onSelectView={vi.fn()} onSelectResource={vi.fn()} resourceFor={() => null} />);
    await screen.findByText("1,000+");
    // The change count is given; the broken count waits for its own answer.
    expect(await screen.findAllByText("0+")).toHaveLength(2);
    expect(screen.queryByText("No broken workloads")).toBeNull();
    lookup.mockRejectedValue(new ApiError(503, "store unavailable"));
    await act(async () => { await client.invalidateQueries({ queryKey: kubernetesKey("east", "kubernetes-issues") }); });
    expect(screen.getByText("1,000+")).toBeTruthy();
    expect(screen.getAllByText("0+")).toHaveLength(2);
    expect(screen.queryByText("Unknown")).toBeNull();
    expect(await screen.findByText(/Couldn't refresh — showing data as of/)).toBeTruthy();
  });

  it.each([401, 403, 502])("opens seeded detail during a hung confirmation, preserves timeout, then clears on authority failure %s", async status => {
    let rejectContext!: (error: Error) => void;
    const contextFailure: { current?: Error } = {};
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(options => {
      if (options?.context === "persisted") {
        if (contextFailure.current) return Promise.reject(contextFailure.current);
        return new Promise<KubernetesIssuePage>((_resolve, reject) => { rejectContext = reject; });
      }
      return Promise.resolve({ items: [issue], totals: {}, truncated: false, sync: coveredJournalPage.sync });
    });
    const changes = vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], sync: coveredJournalPage.sync });
    const crashes = vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    const logs = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(emptyLogs);
    const { client } = mount(<ClickedBreak value={issue} />);
    fireEvent.click(screen.getByRole("button", { name: "Timeline for checkout" }));
    expect(screen.queryByLabelText("Loading related changes")).toBeNull();
    expect(screen.getByRole("region", { name: "Resource timeline chart" })).toBeTruthy();
    await waitFor(() => expect(logs).toHaveBeenCalled());
    expect(changes).toHaveBeenCalled();
    expect(crashes).toHaveBeenCalled();
    await act(async () => rejectContext(new ApiError(503, "stored lookup timed out", { code: "history_store_timeout" })));
    await screen.findByText(/Couldn't refresh — showing the saved break/);
    expect(screen.queryByText("Could not load the saved history of this resource.")).toBeNull();
    expect(screen.getByRole("button", { name: "Retry history" })).toBeTruthy();
    expect(screen.getByRole("region", { name: "Resource timeline chart" })).toBeTruthy();
    contextFailure.current = new ApiError(status, "authority failed", { code: status === 502 ? "root_context_mismatch" : "forbidden" });
    await act(async () => { await client.invalidateQueries({ queryKey: kubernetesKey("east", "kubernetes-issues", "timeline-root-context") }); });
    await waitFor(() => expect(screen.queryByRole("region", { name: "Resource timeline chart" })).toBeNull());
    expect(client.getQueriesData({ queryKey: kubernetesKey("east", "break-seed") })).toHaveLength(0);
    expect(lookup).toHaveBeenCalled();
  });

  it("starts unseeded deep-link window reads before the retained root lookup completes", async () => {
    window.history.replaceState(null, "", "/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&occurrence_id=saved");
    let finish!: (value: KubernetesIssuePage) => void;
    vi.spyOn(api, "kubernetesIssues").mockImplementation(options => options?.context === "persisted"
      ? new Promise<KubernetesIssuePage>(resolve => { finish = resolve; })
      : Promise.resolve({ items: [issue], totals: {}, truncated: false, sync: coveredJournalPage.sync }));
    const changes = vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], sync: coveredJournalPage.sync });
    const crashes = vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(emptyLogs);
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await waitFor(() => expect(changes).toHaveBeenCalled());
    expect(crashes).toHaveBeenCalled();
    expect(screen.queryByRole("region", { name: "Resource timeline chart" })).toBeNull();
    await act(async () => finish(persistedRootPage({ ...issue, occurrence_id: "saved" })));
    expect(await screen.findByRole("region", { name: "Resource timeline chart" })).toBeTruthy();
  });

  it("seeds a Timeline row immediately and retains stable history keys across failed clock refreshes", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-10-14T12:06:00Z"));
    const read = vi.spyOn(api, "kubernetesTimeline").mockResolvedValueOnce(timelinePage([
      { type: "break", id: "saved-break", at: "2026-10-14T12:06:00Z", issue },
    ])).mockRejectedValue(new ApiError(503, "store unavailable"));
    vi.spyOn(api, "kubernetesIssues").mockImplementation(options => options?.context === "persisted"
      ? new Promise<KubernetesIssuePage>(() => undefined)
      : Promise.resolve({ items: [issue], totals: {}, truncated: false, sync: coveredJournalPage.sync }));
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [], sync: coveredJournalPage.sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(emptyLogs);
    const { client } = mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await act(async () => { await vi.advanceTimersByTimeAsync(1); });
    const list = screen.getByRole("list", { name: "Breaks and changes" });
    const keys = client.getQueryCache().findAll({ queryKey: kubernetesKey("east", "kubernetes-timeline") }).map(query => query.queryHash);
    await act(async () => { await vi.advanceTimersByTimeAsync(60000); });
    expect(read).toHaveBeenCalledTimes(3);
    expect(screen.getByRole("list", { name: "Breaks and changes" })).toBe(list);
    expect(client.getQueryCache().findAll({ queryKey: kubernetesKey("east", "kubernetes-timeline") }).map(query => query.queryHash)).toEqual(keys);
    fireEvent.click(screen.getByRole("link", { name: "Open break details" }));
    await act(async () => { await vi.advanceTimersByTimeAsync(1); });
    expect(screen.getByRole("region", { name: "Resource timeline chart" })).toBeTruthy();
    expect(screen.queryByLabelText("Loading related changes")).toBeNull();
    const location = screen.getByLabelText("Location").textContent!;
    expect(new URLSearchParams(location.slice(location.indexOf("?"))).get("center")).toBe(issue.broke_at);
    const ranges = screen.getByRole("group", { name: "Timeline window" });
    expect(ranges.classList.contains("flex-wrap")).toBe(true);
    expect(ranges.classList.contains("max-w-full")).toBe(true);
    expect(within(ranges).getByRole("button", { name: "All saved" })).toBeTruthy();
  });

  it("keeps complete crash coverage neutral and capture details limited to the window and start", async () => {
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    await within(journal).findByText("1 crash");
    const summary = journal.querySelector("header > span")!;
    expect(summary.className).not.toContain("text-sev-warning");
    expect(summary.textContent).not.toContain("Partial history");
    const disclosure = within(journal).getByText("Time range").closest("details")!;
    expect(disclosure.open).toBe(false);
    expect(within(journal).queryByRole("button", { name: "Incomplete data" })).toBeNull();
    const lines = disclosure.querySelectorAll("p");
    expect(lines).toHaveLength(2);
    expect(lines[0].textContent).toMatch(/^Window:/);
    expect(lines[1].textContent).toMatch(/^Recording since:/);
    for (const caveat of baselineLimitations) expect(disclosure.textContent).not.toContain(caveat.replaceAll("_", " "));
  });

  it.each(["journal_not_started_for_full_window", "outside_retention", "journal_commit_failed"])("discloses window-specific crash limitation %s through one neutral coverage marker", async (limitation) => {
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...coveredJournalPage, limitations: [...baselineLimitations, limitation] });
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    await within(journal).findByText("1 crash");
    const marker = within(journal).getByRole("button", { name: "Incomplete data" });
    expect(within(journal).getAllByRole("button", { name: "Incomplete data" })).toHaveLength(1);
    expect(marker.className).toContain("text-ink-300");
    expect(marker.className).not.toContain("text-sev-warning");
    expect(screen.queryByText("Crashes are missing for part of this time range")).toBeNull();
    fireEvent.click(marker);
    expect(screen.getByRole("region", { name: "Resource coverage details" }).textContent).toContain("Crashes are missing for part of this time range");
    expect(within(journal).getByText("Time range").closest("details")?.open).toBe(false);
  });

  it.each([
    { ...observation, time_source: "observed_at" as const },
    { ...observation, ancestry_partial: true },
  ])("keeps actual ambiguous crash evidence visible despite otherwise complete coverage ($time_source, ancestry=$ancestry_partial)", async (event) => {
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...coveredJournalPage, items: [event] });
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    await within(journal).findByText("1 crash");
    fireEvent.click(within(journal).getByRole("button", { name: "Incomplete data" }));
    expect(screen.getByText("Crashes are missing for part of this time range")).toBeTruthy();
  });

  it("keeps incomplete coverage in a closed portal and excludes invalid capture timestamps", async () => {
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...journalPage, items: [], started_at: "0001-01-01T00:00:00Z", retention_from: "0001-01-01T00:00:00Z" });
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    await within(journal).findByText("No crashes in this range.");
    const header = journal.querySelector("header")!;
    expect(header.textContent).toContain("0 crashes");
    const marker = within(header).getByRole("button", { name: "Incomplete data" });
    expect(marker.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("region", { name: "Resource coverage details" })).toBeNull();
    const disclosure = within(journal).getByText("Time range").closest("details")!;
    expect(disclosure.open).toBe(false);
    expect(disclosure.querySelector("details")).toBeNull();
    expect(disclosure.querySelectorAll("p")).toHaveLength(2);
    expect(journal.textContent).not.toContain("0001-");
    expect(within(journal).getAllByRole("status")).toHaveLength(1);
    fireEvent.click(within(journal).getByText("Time range"));
    expect(disclosure.open).toBe(true);
    fireEvent.click(marker);
    expect(screen.getByText("Crashes are missing for part of this time range")).toBeTruthy();
  });

  it("counts server termination totals rather than status rows and preserves safe time and signal provenance", async () => {
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...journalPage, crash_count: 73, items: [observation, { ...observation, id: "status", type: "status", waiting_reason: "CrashLoopBackOff", time_source: "observed_at", ancestry_partial: true }] });
    const { container } = mount(<JournalScenario />);
    await screen.findByText("CrashLoopBackOff", { exact: true, selector: "summary [data-crash-summary-row] > span" });
    const journal = screen.getByRole("region", { name: "Crashes" });
    expect(container.querySelectorAll('[data-marker="crash"]')).toHaveLength(1);
    expect(journal.textContent).toContain("often means it ran out of memory");
    expect(journal.textContent).not.toContain(", signal 9");
    expect(journal.textContent).toContain("when Versus saw it");
    expect(journal.textContent).toContain("not fully known");
    expect(within(journal).getByText("73 crashes")).toBeTruthy();
    expect(within(journal).queryByText("2 crashes")).toBeNull();
    fireEvent.click(within(journal).getByRole("button", { name: "Incomplete data" }));
    expect(screen.getByText("Crashes are missing for part of this time range")).toBeTruthy();
  });

  it.each([0, 1])("counts only %s termination rows when the server total is absent", async (terminations) => {
    const status: KubernetesCrashEvent = { ...observation, id: "status", type: "status", waiting_reason: "CrashLoopBackOff", time_source: "observed_at" };
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...coveredJournalPage, items: [...(terminations ? [observation] : []), status] });
    const { container } = mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    await within(journal).findByText(`${terminations} ${terminations === 1 ? "crash" : "crashes"}`);
    expect(within(within(journal).getByRole("list", { name: "Crash list" })).getAllByRole("listitem")).toHaveLength(terminations + 1);
    expect(container.querySelectorAll('[data-marker="crash"]')).toHaveLength(terminations);
  });

  it("draws an observation's Pod path as one cut-off run with an ellipsis and the whole path in its title", async () => {
    const long = { ...observation, id: "long", namespace: "break-visual", pod: "nightly-db-maintenance-debug-shell-with-a-very-long-generated-name-7f9c2" };
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...journalPage, items: [long] });
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    const path = await waitFor(() => {
      const el = within(journal).getByRole("list", { name: "Crash list" }).querySelector("summary [title^='break-visual/']") as HTMLElement | null;
      expect(el).toBeTruthy();
      return el as HTMLElement;
    });
    const whole = `break-visual/${long.pod}`;
    expect(path.getAttribute("title")).toBe(whole);
    // One text node in a block box: the browser paints "…" only at the end of a single run.
    expect(path.childNodes).toHaveLength(1);
    expect(path.textContent).toBe(whole);
    expect(path.className.split(" ")).toEqual(expect.arrayContaining(["block", "truncate", "min-w-0"]));
    // Every box from the summary down lets the path shrink: a clipping grid cell, a grid row of its own, and a summary that is a plain block, not the grid container.
    const clip = path.parentElement as HTMLElement;
    expect(clip.className.split(" ")).toEqual(expect.arrayContaining(["min-w-0", "max-w-full", "overflow-hidden"]));
    const row = clip.parentElement as HTMLElement;
    expect(row.tagName).toBe("SPAN");
    expect(row.className.split(" ")).toEqual(expect.arrayContaining(["grid", "min-w-0"]));
    const summary = row.parentElement as HTMLElement;
    expect(summary.tagName).toBe("SUMMARY");
    expect(summary.className.split(" ")).toEqual(expect.arrayContaining(["block", "min-w-0"]));
    expect(summary.className.split(" ")).not.toContain("flex");
    expect(summary.className.split(" ")).not.toContain("grid");
  });

  it("lays every observation summary out in the same columns, with the observed time in its own one-line cell", async () => {
    const status: KubernetesCrashEvent = { ...observation, id: "status", type: "status", waiting_reason: undefined, time_source: "observed_at", pod: "checkout-with-a-much-longer-generated-pod-name-7f9c2", observed_at: "2026-10-14T12:07:00Z" };
    const init: KubernetesCrashEvent = { ...observation, id: "init", init: true, container: "setup", reason: "CrashLoopBackOff", observed_at: "2026-10-14T12:08:00Z" };
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...journalPage, items: [observation, status, init] });
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    await waitFor(() => expect(within(within(journal).getByRole("list", { name: "Crash list" })).getAllByRole("listitem")).toHaveLength(3));
    const rows = Array.from(journal.querySelectorAll<HTMLElement>("summary [data-crash-summary-row]"));
    expect(rows).toHaveLength(3);
    // One column template for every row, so the reason, pod, container and time line up down the list.
    const templates = new Set(rows.map((row) => row.className));
    expect(templates.size).toBe(1);
    expect(rows[0].className).toContain("sm:grid-cols-[0.75rem_11rem_minmax(0,3fr)_minmax(0,2fr)_14rem]");
    for (const row of rows) {
      const cells = Array.from(row.querySelectorAll<HTMLElement>(":scope > [data-crash-cell]")).map((cell) => cell.dataset.crashCell);
      expect(cells).toEqual(["reason", "pod", "container", "observed"]);
      const reason = row.querySelector<HTMLElement>(':scope > [data-crash-cell="reason"]')!;
      expect(reason.className.split(" ")).toEqual(expect.arrayContaining(["truncate", "col-start-2", "row-start-1"]));
      expect(reason.title).toBe(reason.textContent);
      const pod = row.querySelector<HTMLElement>("[data-crash-pod]")!;
      expect(pod.title).toBe(pod.textContent);
      const container = row.querySelector<HTMLElement>(':scope > [data-crash-cell="container"]')!;
      expect(container.className).toContain("truncate");
      const time = row.querySelector<HTMLElement>(':scope > [data-crash-cell="observed"]')!;
      expect(time.className.split(" ")).toEqual(expect.arrayContaining(["whitespace-nowrap", "tabular-nums", "text-right", "sm:col-start-5"]));
      expect(time.querySelectorAll("time")).toHaveLength(1);
      expect(time.textContent).toMatch(/^Seen /);
    }
    expect(rows.map((row) => row.querySelector('[data-crash-cell="reason"]')!.textContent)).toEqual(["CrashLoopBackOff", "Status change", "Error"]);
    expect(rows[0].querySelector('[data-crash-cell="container"]')!.getAttribute("title")).toBe("Init container setup");
  });

  it("lists observations in the order the crash hook gives them, without re-sorting", () => {
    // The hook owns the order (newest observed first, server order for ties); the list must not reorder it.
    const at = (id: string, observed_at: string): KubernetesCrashEvent => ({ ...observation, id, pod: `pod-${id}`, observed_at });
    const items = [at("a", "2026-10-14T12:03:00Z"), at("b", "2026-10-14T12:14:00Z"), at("c", "2026-10-14T12:05:00Z")];
    const journal = { data: { ...coveredJournalPage, items }, isPending: false, isError: false, refetch: vi.fn() } as unknown as ReturnType<typeof useKubernetesCrashes>;
    mount(<CrashJournal journal={journal} />);
    const list = screen.getByRole("list", { name: "Crash list" });
    expect(Array.from(list.querySelectorAll("summary [data-crash-pod]")).map((cell) => cell.textContent)).toEqual(["shop/pod-a", "shop/pod-b", "shop/pod-c"]);
  });

  it("keeps newly observed terminations with finishes 48 hours earlier visible without implying a chart marker", async () => {
    const oldTermination = { ...observation, id: "old-finish", pod: "old-finish-pod", at: "2026-10-12T12:06:00Z" };
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...journalPage, items: [oldTermination, observation] });
    const { container } = mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    await waitFor(() => expect(within(within(journal).getByRole("list", { name: "Crash list" })).getAllByRole("listitem")).toHaveLength(2));
    expect(within(journal).getByText(/^Window:/)).toBeTruthy();
    const summary = within(journal).getByText("It stopped outside this time range").closest("summary")!;
    expect(summary.textContent).toContain("shop/old-finish-pod");
    expect(summary.textContent).toContain("Seen ");
    expect(summary.querySelector("time")?.dateTime).toBe(oldTermination.observed_at);
    expect(container.querySelectorAll('[data-marker="crash"]')).toHaveLength(1);
    expect(container.querySelector('[data-event-id="old-finish"]')).toBeNull();
    expect(container.querySelector('[data-event-id="journal-event"]')?.getAttribute("data-at")).toBe(observation.at);
    fireEvent.click(summary);
    const details = summary.closest("details")!;
    expect(crashFact(details, "Event time").querySelector("time")?.dateTime).toBe(oldTermination.at);
    expect(crashFact(details, "Event time").textContent).toContain("when it stopped");
    expect(crashFact(details, "Seen by Versus").querySelector("time")?.dateTime).toBe(oldTermination.observed_at);
  });

  it("lists every crash observation fact as a label and value, with both warnings", async () => {
    const outside: KubernetesCrashEvent = { ...observation, id: "outside-window", pod: "checkout-7d9f", init: true, container: "migrate", signal: 15, ancestry_partial: true, at: "2026-10-14T11:00:00Z" };
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...coveredJournalPage, items: [outside] });
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    const summary = (await within(journal).findByText("It stopped outside this time range")).closest("summary")!;
    expect(summary.textContent).toContain("shop/checkout-7d9f");
    expect(summary.textContent).toContain("Init migrate");
    expect(within(summary).getByText("shop/checkout-7d9f").title).toBe("shop/checkout-7d9f");
    expect(within(summary).getByText("Init migrate").title).toBe("Init container migrate");
    fireEvent.click(summary);
    const details = summary.closest("details")!;
    expect(within(details).getByText("The workload that owns this Pod is not fully known.")).toBeTruthy();
    const facts = details.querySelector("dl")!;
    expect(within(facts).getAllByRole("term").map((term) => term.textContent)).toEqual(["Cluster", "Namespace", "Deployment", "Pod", "Init container", "Reason", "Restarts since the Pod was created", "Event time", "Seen by Versus", "Workload UID", "Pod UID", "Record ID"]);
    const values: Record<string, string> = { Cluster: "east", Namespace: "shop", Deployment: "checkout", Pod: "checkout-7d9f", "Init container": "migrate", "Workload UID": "checkout-uid", "Pod UID": "old-pod-uid", "Record ID": "outside-window" };
    for (const [label, value] of Object.entries(values)) {
      expect(crashFact(facts, label).textContent).toBe(value);
      expect(crashFact(facts, label).title).toBe(value);
    }
    expect(crashFact(facts, "Reason").textContent).toBe("Error, exit 137, signal 15, which often means it ran out of memory");
    expect(crashFact(facts, "Restarts since the Pod was created").textContent).toBe("41");
    expect(crashFact(facts, "Event time").querySelector("time")?.dateTime).toBe(outside.at);
    expect(crashFact(facts, "Event time").textContent).toContain("when it stopped");
    expect(crashFact(facts, "Seen by Versus").querySelector("time")?.dateTime).toBe(outside.observed_at);
  });

  it.each([
    ["a Pod with no owner", { root_kind: "Pod", root_name: "standalone", root_uid: "standalone-uid", pod: "standalone", pod_uid: "standalone-uid" }, ["Cluster", "Namespace", "Pod", "Container"], false],
    ["a partial ancestry rooted at a ReplicaSet", { root_kind: "ReplicaSet", root_name: "checkout-7d9f", root_uid: "rs-uid", ancestry_partial: true }, ["Cluster", "Namespace", "ReplicaSet", "Pod", "Container"], true],
  ] as const)("names the workload path once for %s", async (_name, fields, path, partial) => {
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...coveredJournalPage, items: [{ ...observation, ...fields }] });
    mount(<JournalScenario />);
    const journal = screen.getByRole("region", { name: "Crashes" });
    const summary = (await within(journal).findByText(`shop/${fields.pod ?? observation.pod}`)).closest("summary")!;
    fireEvent.click(summary);
    const details = summary.closest("details")!;
    const terms = within(details.querySelector("dl")!).getAllByRole("term").map((term) => term.textContent);
    expect(terms.slice(0, path.length)).toEqual([...path]);
    expect(terms.filter((term) => term === "Pod")).toHaveLength(1);
    expect(within(details).queryByText("The workload that owns this Pod is not fully known.") !== null).toBe(partial);
    if (fields.root_kind === "ReplicaSet") expect(crashFact(details, "ReplicaSet").textContent).toBe("checkout-7d9f");
  });

  it("offers retry without aggregate fallback or stale journal rows on failure", async () => {
    const lookup = vi.spyOn(api, "kubernetesCrashes").mockRejectedValueOnce(new ApiError(403, "private upstream body")).mockResolvedValue(journalPage);
    const { container } = mount(<JournalScenario />);
    await screen.findByRole("alert");
    expect(container.querySelectorAll('[data-marker="crash"]')).toHaveLength(0);
    expect(screen.queryByText(/private upstream body/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(screen.getByRole("region", { name: "Crashes" }).textContent).toContain("shop/checkout-old"));
    expect(lookup).toHaveBeenCalledTimes(2);
  });

  it("shows a restart count of one in a crash observation", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&center=${issue.broke_at}&root_uid=checkout-uid&namespace=shop`);
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...journalPage, items: [{ ...observation, restart_count: 1 }] });
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [], totals: {}, truncated: false, sync: journalPage.sync }));
    vi.spyOn(api, "kubernetesChanges").mockRejectedValue(new Error("Unavailable"));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: journalPage.sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await waitFor(() => expect(screen.getByRole("region", { name: "Crashes" }).textContent).toContain("checkout-old"));
    const journal = screen.getByRole("region", { name: "Crashes" });
    fireEvent.click(within(journal).getByRole("list", { name: "Crash list" }).querySelector("summary")!);
    expect(crashFact(journal, "Restarts since the Pod was created").textContent).toBe("1");
  });

  it("shows retained journal evidence without current issue or change data for a selected root", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&center=${issue.broke_at}&root_uid=checkout-uid&namespace=shop`);
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(journalPage);
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [], totals: {}, truncated: false, sync: journalPage.sync }));
    vi.spyOn(api, "kubernetesChanges").mockRejectedValue(new Error("Unavailable"));
    const graph = vi.spyOn(api, "kubernetesGraph");
    const related = vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: journalPage.sync });
    const { container } = mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await waitFor(() => expect(screen.getByRole("region", { name: "Crashes" }).textContent).toContain("checkout-old"));
    expect(container.querySelectorAll('[data-marker="crash"]')).toHaveLength(1);
    expect(graph).not.toHaveBeenCalled();
    expect(related).not.toHaveBeenCalled();
  });

  it("keeps room under the crash journal for the phone action bar so the last row stays reachable", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&center=${issue.broke_at}&root_uid=checkout-uid&namespace=shop`);
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(journalPage);
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync: journalPage.sync }));
    vi.spyOn(api, "kubernetesTimeline").mockResolvedValue(timelinePage());
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ window: { from: "2026-10-14T11:59:00Z", to: "2026-10-14T12:06:00Z" }, pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 }, rate: [], patterns: [], sources: [], coverage: { state: "complete", gaps: [], reason: "", tip: false } });
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: journalPage.sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    const bar = await screen.findByRole("toolbar", { name: "Break log actions" });
    await waitFor(() => expect(screen.getByRole("region", { name: "Crashes" }).textContent).toContain("checkout-old"));
    const journal = screen.getByRole("region", { name: "Crashes" });
    const space = document.querySelector<HTMLElement>("[data-break-log-actions-space]")!;
    expect(space).toBeTruthy();
    expect(journal.compareDocumentPosition(space) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(journal.contains(space)).toBe(false);
    // Same height as the bar: 1px border, 8px top padding, a 30px button row
    // and the bar's own bottom padding; only below sm, where the bar shows.
    expect(bar.className.split(/\s+/)).toEqual(expect.arrayContaining(["pt-2", "pb-[max(0.5rem,env(safe-area-inset-bottom))]", "sm:hidden"]));
    expect(space.className.split(/\s+/)).toEqual(expect.arrayContaining(["h-[calc(2.4375rem_+_max(0.5rem,env(safe-area-inset-bottom)))]", "sm:hidden"]));
    expect(space.getAttribute("aria-hidden")).toBe("true");
  });

  it("shows the room under the page only while the phone action bar is shown", async () => {
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ window: { from: "2026-10-14T11:59:00Z", to: "2026-10-14T12:06:00Z" }, pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 }, rate: [], patterns: [], sources: [], coverage: { state: "complete", gaps: [], reason: "", tip: false } });
    const view = (value?: KubernetesIssue) => <KubernetesBreakLogsProvider issue={value} onSelectResource={vi.fn()}><KubernetesBreakLogs mounted /><BreakLogActionsSpace /></KubernetesBreakLogsProvider>;
    const { rerender } = mount(view());
    expect(screen.queryByRole("toolbar", { name: "Break log actions" })).toBeNull();
    expect(document.querySelector("[data-break-log-actions-space]")).toBeNull();
    rerender(<QueryClientProvider client={new QueryClient()}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter>{view(issue)}</MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>);
    await screen.findByRole("toolbar", { name: "Break log actions" });
    expect(document.querySelector("[data-break-log-actions-space]")).toBeTruthy();
  });

  it("clamps centered journal requests to now without changing the change-chart window", async () => {
    const now = Date.parse("2026-10-16T12:00:00Z");
    vi.spyOn(Date, "now").mockReturnValue(now);
    const center = "2026-10-16T11:55:00Z";
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&center=${center}`);
    const lookup = vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ ...journalPage, items: [] });
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [{ ...issue, broke_at: center }], totals: {}, truncated: false, sync: journalPage.sync }));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: journalPage.sync });
    const changes = vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [], sync: journalPage.sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await waitFor(() => expect(changes).toHaveBeenCalled());
    expect(lookup.mock.calls[0][0]?.until).toBe(new Date(now).toISOString());
    expect(changes.mock.calls[0][0]?.until).toBe("2026-10-16T12:25:00.000Z");
    expect((await screen.findByRole("region", { name: "Resource timeline chart" })).getAttribute("data-until")).toBe("2026-10-16T12:25:00.000Z");
  });

  it.each(["resolved", "not_found"] as const)("preserves a seeded nanosecond break center while confirming server selection: %s", async (status) => {
    const precise = { ...issue, broke_at: "2026-10-14T12:04:00.123456789Z" };
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(async options => {
      if (options?.context !== "persisted") return { items: [precise], totals: {}, truncated: false, sync: journalPage.sync };
      const resolved = options.center === precise.broke_at && status === "resolved";
      return { ...persistedRootPage(issue), selection_status: resolved ? "resolved" : "not_found", selected_occurrence: resolved ? precise : undefined };
    });

    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [], sync: journalPage.sync });
    const logs = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ window: { from: "2026-10-14T11:59:00Z", to: "2026-10-14T12:09:00Z" }, pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 }, rate: [], patterns: [], sources: [], coverage: { state: "complete", gaps: [] } });
    mount(<ClickedBreak value={precise} />);
    fireEvent.click(screen.getByRole("button", { name: "Timeline for checkout" }));
    await waitFor(() => expect(lookup.mock.calls.find(([options]) => options?.context === "persisted")?.[0]).toMatchObject({ center: precise.broke_at, occurrence_id: undefined }));
    const location = screen.getByLabelText("Location").textContent!;
    expect(new URLSearchParams(location.slice(location.indexOf("?"))).get("center")).toBe(precise.broke_at);
    await waitFor(() => expect(logs).toHaveBeenCalled());
    expect(logs.mock.calls[0][0]).toMatchObject({ center: precise.broke_at, since: "2026-10-14T11:59:00.123456789Z", until: "2026-10-14T12:06:00.123456789Z" });
    expect(screen.queryByText("Log time range is unavailable.")).toBeNull();
  });

  it.each(["2026-10-14T12:04:00.123456789+00:00", "2026-10-14T14:04:00.123456789+02:00"])("accepts an equivalent nanosecond fallback instant while preserving the clicked raw center: %s", async retainedAt => {
    const precise = { ...issue, broke_at: "2026-10-14T12:04:00.123456789Z" };
    const retained = { ...precise, broke_at: retainedAt };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(async options =>
      options?.context === "persisted" ? persistedRootPage(retained) : { items: [precise], totals: {}, truncated: false, sync: journalPage.sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [], sync: journalPage.sync });
    const logs = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({
      window: { from: "2026-10-14T11:59:00.123456789Z", to: "2026-10-14T12:06:00.123456789Z" },
      pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 }, rate: [], patterns: [], sources: [], coverage: { state: "complete", gaps: [] },
    });
    mount(<ClickedBreak value={precise} />);
    fireEvent.click(screen.getByRole("button", { name: "Timeline for checkout" }));
    await waitFor(() => expect(logs).toHaveBeenCalledTimes(1));
    expect(logs.mock.calls[0][0]).toMatchObject({ center: precise.broke_at, since: "2026-10-14T11:59:00.123456789Z", until: "2026-10-14T12:06:00.123456789Z" });
    expect(await screen.findByRole("log", { name: "Break log lines" })).toBeTruthy();
  });

  it("rejects a resolved fallback occurrence whose break center differs by one nanosecond", async () => {
    const precise = { ...issue, broke_at: "2026-10-14T12:04:00.123456789Z" };
    const wrong = { ...precise, broke_at: "2026-10-14T12:04:00.123456788Z" };
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(async options =>
      options?.context === "persisted" ? persistedRootPage(wrong) : { items: [precise], totals: {}, truncated: false, sync: journalPage.sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [], sync: journalPage.sync });
    const logs = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({
      window: { from: "2026-10-14T11:59:00.123456788Z", to: "2026-10-14T12:06:00.123456788Z" },
      pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 }, rate: [], patterns: [], sources: [], coverage: { state: "complete", gaps: [] },
    });
    const { client } = mount(<ClickedBreak value={precise} />);
    fireEvent.click(screen.getByRole("button", { name: "Timeline for checkout" }));
    await waitFor(() => expect(lookup.mock.calls.find(([options]) => options?.context === "persisted")?.[0]?.center).toBe(precise.broke_at));
    await waitFor(() => expect(client.getQueryCache().findAll().find(query => query.queryKey.includes("timeline-root-context"))?.state.fetchStatus).toBe("idle"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(logs).toHaveBeenCalledTimes(1);
    expect(client.getQueriesData({ queryKey: kubernetesKey("east", "break-seed") })).toHaveLength(0);
    expect(screen.queryByRole("log", { name: "Break log lines" })).toBeNull();
  });

  it.each([["workload.rollout_stalled", "Rollout is stuck"], ["event.warning", "Warning events"], ["pod.config_error", "Container config error"], ["pod.evicted", "Evicted"], ["pod.unschedulable", "Unschedulable"]])("names rule %s and singular affected Pods", (rule, label) => {
    mount(<BreakRow issue={{ ...issue, rule, count: 1, of: 1, evidence: undefined }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.getByText(label, { exact: true })).toBeTruthy();
    expect(screen.getByText("1 of 1 pod affected")).toBeTruthy();
    expect(screen.queryByLabelText("Crashes")).toBeNull();
  });

  it.each([
    ["event.warning", "Deployment", 1, "1 event"], ["event.warning", "Deployment", 4, "4 events"],
    ["workload.unavailable", "Deployment", 2, "2 pods affected"], ["pod.failed", "Job", 1, "1 pod affected"],
    ["node.pressure", "Node", 1, "1 node affected"], ["workload.rollout_stalled", "Deployment", 1, "1 workload affected"],
  ])("says what an issue that is not a break counts: %s on a %s, %i", (rule, kind, count, text) => {
    mount(<BreakRow issue={{ ...issue, root: { ...issue.root, kind }, rule, count, of: undefined, broken: false, evidence: undefined }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.getByText(text, { exact: true })).toBeTruthy();
  });

  it("never reads as more Pods affected than the total, as when a rollout's surge Pod is counted against one replica", () => {
    mount(<BreakRow issue={{ ...issue, broken: true, count: 2, of: 1 }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.getByText("2 pods affected")).toBeTruthy();
    expect(screen.queryByText(/2 of 1/)).toBeNull();
  });

  it.each([false, true])("reveals mobile evidence with keyboard and expands the existing row, collapsed=%s", async (collapsed) => {
    const user = userEvent.setup();
    const enriched: KubernetesIssue = { ...issue, evidence: { ...issue.evidence!, restarts: 44, partial: true,
      terminations: [{ ...issue.evidence!.terminations![0], restarts: 41 }],
      waiting: [{ reason: "CreateContainerConfigError", count: 1, init: true }],
      pod_reasons: [{ reason: "Evicted", count: 2 }], conditions: [{ type: "Failed", reason: "BackoffLimitExceeded" }],
      nodes: [{ reason: "MemoryPressure", count: 3 }], warning_events: 12,
      warning_reasons: [{ reason: "FailedScheduling", count: 8 }, { reason: "Other", count: 4 }],
    } };
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [enriched], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } }));
    const { container } = mount(<BreakRow issue={enriched} resource={resource} onSelectResource={vi.fn()} collapsed={collapsed} />);
    const toggle = screen.getByRole("button", { name: "+2 more details for checkout" });
    const extra = document.getElementById(toggle.getAttribute("aria-controls")!)!;
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(extra.className).toBe("hidden sm:contents");
    expect(screen.getByText("OOMKilled on 6 pods")).toBeTruthy();
    expect(screen.getByText("Init CreateContainerConfigError on 1 pod")).toBeTruthy();
    expect(screen.getByText("Evicted on 2 pods")).toBeTruthy();
    expect(screen.queryByText("Some crash details are missing")).toBeNull();
    if (collapsed) expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
    else {
      const marker = screen.getByRole("button", { name: "Incomplete data" });
      fireEvent.click(marker);
      expect(screen.getByText("Some crash details could not be saved")).toBeTruthy();
      fireEvent.keyDown(marker, { key: "Escape" });
    }
    expect(screen.getByText("44 restarts since the Pods were created")).toBeTruthy();
    expect(screen.getByText("12 warning events: FailedScheduling 8, Other 4")).toBeTruthy();
    expect(lookup).not.toHaveBeenCalled();
    toggle.focus();
    await user.keyboard("{Enter}");
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(extra.className).toBe("contents");
    expect(extra.textContent).toContain("BackoffLimitExceeded");
    expect(extra.textContent).toContain("Node MemoryPressure on 3 pods");
    expect(document.activeElement).toBe(toggle);
    if (collapsed) {
      expect(screen.getByRole("button", { name: "Collapse checkout" }).getAttribute("aria-expanded")).toBe("true");
      await waitFor(() => expect(lookup).toHaveBeenCalledOnce());
    }
    await user.keyboard("{Enter}");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(extra.className).toBe("hidden sm:contents");
    expect(container.textContent).not.toContain("·");
  });

  it("shows incomplete coverage as a labelled control on the row line", () => {
    const gapped = { ...issue, history: "reconstructed" as const, gaps: [{ from: "2026-10-14T11:50:00Z", to: "2026-10-14T11:51:00Z" }], untracked: ["Secret"] };
    mount(<BreakRow issue={gapped} resource={resource} onSelectResource={vi.fn()} collapsed />);
    const marker = screen.getByRole("button", { name: "Incomplete data" });
    // The visible words are the whole name, so speech and sight agree.
    expect(marker.textContent).toBe("Incomplete data");
    expect(marker.closest("[data-issue-row]")).not.toBeNull();
    expect(screen.queryByRole("region", { name: "Resource coverage details" })).toBeNull();
    fireEvent.click(marker);
    const reasons = screen.getByRole("region", { name: "Resource coverage details" });
    expect(within(reasons).getByText("Changes are missing for part of this time range")).toBeTruthy();
    expect(within(reasons).getByText("Secret history is not tracked")).toBeTruthy();
  });

  it("resets evidence disclosure when scope changes and does not restore a previous scope", () => {
    const enriched = { ...issue, evidence: { ...issue.evidence!, waiting: ["CreateContainerConfigError", "CrashLoopBackOff", "ImagePullBackOff"].map((reason) => ({ reason, count: 1 })) } };
    function Scenario() {
      const [scope, setScope] = useState("east");
      return <><button onClick={() => setScope(scope === "east" ? "west" : "east")}>Change evidence scope</button><BreakRow issue={enriched} resource={resource} onSelectResource={vi.fn()} warningScope={scope} /></>;
    }
    mount(<Scenario />);
    fireEvent.click(screen.getByRole("button", { name: "+1 more details for checkout" }));
    expect(screen.getByRole("button", { name: "Show fewer details for checkout" }).getAttribute("aria-expanded")).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: "Change evidence scope" }));
    expect(screen.getByRole("button", { name: "+1 more details for checkout" }).getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(screen.getByRole("button", { name: "Change evidence scope" }));
    expect(screen.getByRole("button", { name: "+1 more details for checkout" }).getAttribute("aria-expanded")).toBe("false");
  });

  it("keeps marker buckets and roots distinct with actual timestamps and keyboard details", async () => {
    const user = userEvent.setup();
    const termination = { reason: "Error", exit_code: 137, count: 1, last: "2026-10-14T12:05:00Z" };
    const enriched = { ...issue, evidence: { ...issue.evidence!, partial: true, terminations: [termination, { ...termination, init: true }, { ...termination, signal: "SIGKILL", restarts: 1 }, { ...termination, exit_hint: "SIGKILL" }] } };
    const second = { ...issue, root: { ...issue.root, name: "other", uid: "other" }, evidence: { ...issue.evidence!, terminations: [termination] } };
    const { container } = mount(<ResourceTimelineChart issues={[enriched, second]} changes={[]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} />);
    const markers = [...container.querySelectorAll<HTMLElement>('[data-marker="crash"]')];
    expect(markers).toHaveLength(5);
    expect(new Set(markers.map((marker) => marker.dataset.eventId)).size).toBe(5);
    expect(markers.every((marker) => marker.dataset.at === termination.last)).toBe(true);
    expect(screen.getByText("Some crash details are missing")).toBeTruthy();
    const opener = screen.getByRole("button", { name: /^Error 1 pod, Error 1 pod, Error 1 pod, Init Error 1 pod, 4 events: / });
    opener.focus();
    await user.keyboard("{Enter}");
    const details = screen.getByRole("region", { name: "Timeline event details" });
    expect(details.textContent).toContain("signal SIGKILL on 1 pod, 1 restart since the Pod was created (last occurrence)");
    expect(details.textContent).toContain("(SIGKILL)");
    expect(details.textContent).toContain("Init Error exit 137 on 1 pod");
    expect(details.textContent).not.toContain("·");
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("region", { name: "Timeline event details" })).toBeNull();
    expect(document.activeElement).toBe(opener);
  });

  it("omits unknown restarts while keeping singular warning events", () => {
    mount(<BreakRow issue={{ ...issue, evidence: { ...issue.evidence!, warning_events: 1 } }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.getByText("1 warning event")).toBeTruthy();
    expect(screen.queryByText(/restarts? since/)).toBeNull();
    expect(screen.queryByText("Some crash details are missing")).toBeNull();
  });

  it("collapses deduplicated warnings without hiding primary break evidence and resets scope", () => {
    const warnings = [{ id: "history:gap", content: "History incomplete." }, { id: "history:gap", content: "History incomplete." }, { id: "untracked:Secret", content: "Secrets are not tracked." }];
    const { rerender } = render(<><strong>CrashLoopBackOff 7 of 7</strong><KubernetesWarnings warnings={warnings} scope="east:checkout" /></>);
    const toggle = screen.getByRole("button", { name: "Incomplete data" });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(toggle.hasAttribute("aria-controls")).toBe(false);
    expect(screen.queryByText("History incomplete.")).toBeNull();
    expect(screen.queryByRole("region", { name: "Resource coverage details" })).toBeNull();
    expect(screen.getByText("CrashLoopBackOff 7 of 7")).toBeTruthy();
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    const panel = screen.getByRole("region", { name: "Resource coverage details" });
    expect(panel.parentElement).toBe(document.body);
    expect(panel.id).toBe(toggle.getAttribute("aria-controls"));
    expect(screen.getByRole("list").textContent).toContain("History incomplete.");
    expect(screen.getAllByText("History incomplete.")).toHaveLength(1);
    expect(within(screen.getByRole("region", { name: "Resource coverage details" })).getAllByRole("listitem")).toHaveLength(2);
    rerender(<KubernetesWarnings warnings={warnings} scope="west:checkout" />);
    expect(screen.getByRole("button").getAttribute("aria-expanded")).toBe("false");
    rerender(<KubernetesWarnings warnings={warnings} scope="east:checkout" />);
    expect(screen.getByRole("button").getAttribute("aria-expanded")).toBe("false");
    rerender(<KubernetesWarnings warnings={warnings} scope="west:checkout" />);
    fireEvent.click(screen.getByRole("button"));
    screen.getByRole("button").focus();
    const focused = document.activeElement;
    rerender(<KubernetesWarnings warnings={[...warnings, { id: "stale", content: "Snapshot stale." }]} scope="west:checkout" />);
    expect(screen.getByRole("button", { name: "Incomplete data" }).getAttribute("aria-expanded")).toBe("true");
    expect(within(screen.getByRole("region", { name: "Resource coverage details" })).getAllByRole("listitem")).toHaveLength(3);
    expect(document.activeElement).toBe(focused);
  });

  it("opens root-filtered server pages from more changes without scanning a generic graph", async () => {
    const linked = Array.from({ length: 24 }, (_, index) => ({ ...change, id: `linked-${index}`, kind: "ConfigMap", name: `settings-${index}`, uid: `config-${index}`, type: "config_changed" as const }));
    const detail = { ...issue, changes: linked.slice(0, 3).map((item) => ({ change: item, relation: "used_by", lead_seconds: 240 })), more_changes: 21 };
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [detail], totals: {}, truncated: false, sync }));
    const graph = vi.spyOn(api, "kubernetesGraph");
    const related = vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(emptyLogs);
    const lookup = vi.spyOn(api, "kubernetesChanges").mockImplementation(async (options) => {
      const cursor = options?.cursor;
      return { items: cursor ? linked.slice(20) : linked.slice(0, 20), next: cursor ? undefined : "opaque+/=next", sync };
    });
    function Scenario() {
      const location = useLocation();
      return new URLSearchParams(location.search).get("view") === "timeline" ? <KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} /> : <BreakRow issue={detail} resource={resource} onSelectResource={vi.fn()} />;
    }
    mount(<Scenario />);
    fireEvent.click(screen.getAllByRole("button", { name: /more changes/ })[0]);
    expect(await screen.findByRole("button", { name: /ConfigMap settings-19:.* at / })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /unrelated-0:/ })).toBeNull();
    expect(graph).not.toHaveBeenCalled();
    expect(related).not.toHaveBeenCalled();
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(lookup.mock.calls[0][0]).toMatchObject({ namespace: "shop", root_uid: "checkout-uid", limit: 100, cursor: undefined });
    expect(await screen.findByRole("button", { name: /ConfigMap settings-23:.* at / })).toBeTruthy();
    expect(lookup.mock.calls[1][0]).toMatchObject({ root_uid: "checkout-uid", cursor: "opaque+/=next" });
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("button", { name: "Next page" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Prev page" })).toBeNull();
    expect(await screen.findByRole("button", { name: /ConfigMap settings-0:.* at / })).toBeTruthy();
    const query = new URLSearchParams(screen.getByLabelText("Location").textContent!.split("?")[1]);
    expect(query.get("root_uid")).toBe(issue.root.uid);
    expect(query.get("namespace")).toBe("shop");
    expect(query.get("center")).toBe(issue.broke_at);
  });

  it("bounds internal root continuation to five pages with loaded markers and explicit incomplete coverage", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    const cursors = [undefined, "a+/=", "b+/=", "c+/=", "d+/=", "e+/=", "f+/="];
    const lookup = vi.spyOn(api, "kubernetesChanges").mockImplementation(async (options) => {
      const index = cursors.indexOf(options?.cursor);
      return { items: [{ ...change, id: `record-${index}`, uid: `server-linked-${index}`, name: `linked-${index}` }], next: cursors[index + 1], sync };
    });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByRole("button", { name: /Deployment linked-0:.* at / });
    expect(lookup).toHaveBeenCalledTimes(5);
    for (let index = 1; index < 5; index++) expect(screen.getByRole("button", { name: new RegExp(`Deployment linked-${index}:.* at `) })).toBeTruthy();
    expect(lookup.mock.calls.map(([options]) => options?.cursor)).toEqual(cursors.slice(0, 5));
    expect(lookup.mock.calls.every(([options]) => options?.root_uid === "checkout-uid" && options.namespace === "shop" && options.limit === 100)).toBe(true);
    expect(screen.queryByRole("button", { name: "Next page" })).toBeNull();
    expect(screen.getByText(/Not every change in this range is shown/)).toBeTruthy();
  });

  it("delegates root and URL kind filtering to the server and hides namespace and kind selectors in break detail", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&kind=Deployment&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    const lookup = vi.spyOn(api, "kubernetesChanges").mockImplementation(async (options) => ({ items: [{ ...change, id: options?.cursor ? "older" : "newer", name: options?.cursor ? "older-checkout" : "checkout" }], next: options?.cursor ? undefined : "older", sync }));
    const { client } = mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    expect(await screen.findByRole("button", { name: /Deployment checkout:.* at / })).toBeTruthy();
    expect(lookup.mock.calls.at(-1)?.[0]).toMatchObject({ root_uid: "checkout-uid", namespace: "shop", kind: "Deployment", limit: 100 });
    await screen.findByRole("button", { name: /Deployment older-checkout:.* at / });
    expect(client.getQueryCache().findAll().filter((query) => query.queryKey.includes("kubernetes-changes")).every((query) => query.queryKey[0] === "kubernetes" && query.queryKey[1] === "east")).toBe(true);
    expect(screen.queryByRole("combobox", { name: "Timeline kind" })).toBeNull();
    expect(screen.queryByRole("combobox", { name: "Timeline namespace" })).toBeNull();
    expect(screen.getByRole("link", { name: "Clear root filter" })).toBeTruthy();
    expect(screen.getByText(/^Around /)).toBeTruthy();
    expect(screen.getByRole("group", { name: "Timeline window" })).toBeTruthy();
  });

  it("keeps namespace and kind controls functional in the default virtualized list", async () => {
    window.history.replaceState(null, "", "/agent/kubernetes?view=timeline&namespace=shop");
    const issues = vi.spyOn(api, "kubernetesIssues");
    const crashes = vi.spyOn(api, "kubernetesCrashes");
    const changes = vi.spyOn(api, "kubernetesChanges");
    const lookup = vi.spyOn(api, "kubernetesTimeline").mockResolvedValue(timelinePage([changeEntry()]));
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByRole("button", { name: "Open change details" });
    expect(screen.getByRole("list", { name: "Breaks and changes" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Resource timeline chart" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Crashes" })).toBeNull();
    expect(screen.queryByRole("log")).toBeNull();
    fireEvent.change(screen.getByRole("combobox", { name: "Timeline kind" }), { target: { value: "Deployment" } });
    await waitFor(() => expect(lookup).toHaveBeenLastCalledWith(expect.objectContaining({ namespace: "shop", kind: "Deployment" }), expect.any(AbortSignal)));
    expect((screen.getByRole("combobox", { name: "Timeline kind" }) as HTMLSelectElement).value).toBe("Deployment");
    fireEvent.click(screen.getByRole("combobox", { name: "Timeline namespace" }));
    fireEvent.click(await screen.findByRole("option", { name: "other" }));
    await waitFor(() => expect(lookup).toHaveBeenLastCalledWith(expect.objectContaining({ namespace: "other", kind: "Deployment", cursor: undefined }), expect.any(AbortSignal)));
    expect(vi.mocked(api.kubernetesNamespaces).mock.calls.map(([namespace]) => namespace)).toEqual(["shop", "other"]);
    expect(issues).not.toHaveBeenCalled();
    expect(crashes).not.toHaveBeenCalled();
    expect(changes).not.toHaveBeenCalled();
  });

  it("virtualizes a full server page and exposes later rows by scrolling without mounting a chart or logs", async () => {
    vi.spyOn(Date, "now").mockReturnValue(Date.parse("2026-10-14T12:06:00Z"));
    const changes = Array.from({ length: 100 }, (_, index) => ({ ...change, id: `change-${index}`, name: `workload-${index}`, uid: `uid-${index}`, at: new Date(Date.parse(change.at) - index * 1_000).toISOString() }));
    const lookup = vi.spyOn(api, "kubernetesTimeline").mockResolvedValue(timelinePage(changes.map(changeEntry)));
    const logs = vi.spyOn(api, "kubernetesBreakLogs");
    const select = vi.fn();
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={select} />);
    await screen.findByText("workload-0", { exact: false });
    const list = screen.getByRole("list", { name: "Breaks and changes" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(20);
    expect(within(list).queryByText("workload-99", { exact: false })).toBeNull();
    fireEvent.scroll(list, { target: { scrollTop: 5_800 } });
    const last = within(list).getByText("workload-99", { exact: false }).closest("article")!;
    expect(within(list).getAllByRole("listitem")).toHaveLength(20);
    expect(within(list).queryByText("workload-0", { exact: false })).toBeNull();
    fireEvent.click(within(last).getByRole("button", { name: "Open change details" }));
    expect(select).toHaveBeenCalledWith(expect.objectContaining({ uid: "uid-99", name: "workload-99" }), "timeline");
    expect(lookup).toHaveBeenCalledOnce();
    expect(screen.queryByRole("region", { name: "Resource timeline chart" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Crashes" })).toBeNull();
    expect(logs).not.toHaveBeenCalled();
  });

  it("pages one globally ordered mixed-source snapshot without changing cursor filters or merging live updates", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-10-14T12:06:00Z"));
    window.history.replaceState(null, "", "/agent/kubernetes?view=timeline&namespace=shop&kind=Deployment");
    const at = (minute: number) => `2026-10-14T12:0${minute}:00.000Z`;
    const first: KubernetesTimelineEntry[] = [
      changeEntry({ ...change, id: "new-change", at: at(5) }),
      { type: "crash", id: "middle-crash", at: at(4), crash: { ...observation, id: "middle-crash", at: at(4) } },
      { type: "break", id: "middle-break", at: at(3), issue: { ...issue, broke_at: at(3) } },
    ];
    const second: KubernetesTimelineEntry[] = [
      { type: "crash", id: "older-crash", at: at(2), crash: { ...observation, id: "older-crash", at: at(2) } },
      changeEntry({ ...change, id: "older-change", at: at(1) }),
      { type: "break", id: "older-break", at: at(0), issue: { ...issue, broke_at: at(0) } },
    ];
    const totals = { total: 6, crash_count: 2, counts: { change: 2, crash: 2, break: 2 } };
    const cursor = "immutable+/=snapshot-page-2";
    const lookup = vi.spyOn(api, "kubernetesTimeline").mockImplementation(async (options) => timelinePage(options.cursor ? second : first, { ...totals, next: options.cursor ? undefined : cursor }));
    const changes = vi.spyOn(api, "kubernetesChanges");
    const crashes = vi.spyOn(api, "kubernetesCrashes");
    const issues = vi.spyOn(api, "kubernetesIssues");
    const related = vi.spyOn(api, "kubernetesRelated");
    const logs = vi.spyOn(api, "kubernetesBreakLogs");
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await act(async () => { await vi.advanceTimersByTimeAsync(1); });
    const times = () => [...screen.getByRole("list", { name: "Breaks and changes" }).querySelectorAll("time")].map((time) => time.dateTime);
    expect(times()).toEqual(first.map((entry) => entry.at));
    expect(screen.getByText("2 changes, 2 crashes and 2 breaks")).toBeTruthy();
    expect(screen.getAllByRole("navigation", { name: "Timeline pages" })).toHaveLength(1);
    expect(screen.getAllByRole("button", { name: "Next page" })).toHaveLength(1);
    expect(lookup).toHaveBeenCalledExactlyOnceWith({
      since: "2026-10-14T11:06:00.000Z", until: at(6), namespace: "shop", kind: "Deployment", limit: 100, cursor: undefined,
    }, expect.any(AbortSignal));
    const firstFilters = lookup.mock.calls[0][0];
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await act(async () => { await vi.advanceTimersByTimeAsync(1); });
    expect(times()).toEqual(second.map((entry) => entry.at));
    expect([...first, ...second].map((entry) => entry.at)).toEqual([5, 4, 3, 2, 1, 0].map(at));
    expect(lookup.mock.calls[1][0]).toEqual({ ...firstFilters, cursor });
    expect(lookup.mock.calls[1][1]).toBeInstanceOf(AbortSignal);
    expect(screen.getByRole("button", { name: "Next page" }).hasAttribute("disabled")).toBe(true);
    expect(screen.getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(false);
    lookup.mockResolvedValue(timelinePage([changeEntry({ ...change, id: "arrived-after-snapshot", at: at(6) })]));
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(times()).toEqual(second.map((entry) => entry.at));
    expect(screen.getByText("2 changes, 2 crashes and 2 breaks")).toBeTruthy();
    for (const legacy of [changes, crashes, issues, related, logs]) expect(legacy).not.toHaveBeenCalled();
  });

  it("retains first-page rows and focused actions while a fresh thirty-second snapshot is pending", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-10-14T12:06:00Z"));
    let resolveRefresh: (page: KubernetesTimelinePage) => void = () => { throw new Error("refresh not started"); };
    const lookup = vi.spyOn(api, "kubernetesTimeline")
      .mockResolvedValueOnce(timelinePage([changeEntry()]))
      .mockImplementationOnce(() => new Promise<KubernetesTimelinePage>((resolve) => { resolveRefresh = resolve; }));
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await act(async () => { await vi.advanceTimersByTimeAsync(1); });
    const list = screen.getByRole("list", { name: "Breaks and changes" });
    const action = screen.getByRole("button", { name: "Open change details" });
    action.focus();
    await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(lookup.mock.calls[1][0]).toMatchObject({
      cursor: undefined, since: "2026-10-14T11:06:30.000Z", until: "2026-10-14T12:06:30.000Z",
    });
    expect(screen.getByRole("list", { name: "Breaks and changes" })).toBe(list);
    expect(screen.getByRole("button", { name: "Open change details" })).toBe(action);
    expect(document.activeElement).toBe(action);
    await act(async () => { resolveRefresh(timelinePage([changeEntry()], { until: "2026-10-14T12:06:30.000Z" })); await vi.advanceTimersByTimeAsync(1); });
    expect(screen.getByRole("button", { name: "Open change details" })).toBe(action);
    expect(document.activeElement).toBe(action);
  });

  it("offers an explicit snapshot restart for an expired cursor instead of retrying it or merging stale rows", async () => {
    vi.spyOn(Date, "now").mockReturnValue(Date.parse("2026-10-14T12:06:00Z"));
    const lookup = vi.spyOn(api, "kubernetesTimeline")
      .mockResolvedValueOnce(timelinePage([changeEntry()], { next: "expired-snapshot" }))
      .mockRejectedValueOnce(new ApiError(400, "Timeline snapshot expired"))
      .mockResolvedValueOnce(timelinePage([changeEntry({ ...change, id: "replacement", name: "replacement-workload" })]));
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByRole("button", { name: "Open change details" });
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    const restart = await screen.findByRole("button", { name: "Back to the first page" });
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("button", { name: "Open change details" })).toBeNull();
    fireEvent.click(restart);
    await screen.findByText("replacement-workload", { exact: false });
    expect(lookup).toHaveBeenCalledTimes(3);
    expect(lookup.mock.calls[2][0]).toEqual({ ...lookup.mock.calls[0][0], cursor: undefined });
    expect(screen.queryByRole("button", { name: "Back to the first page" })).toBeNull();
    // A single page renders no pager at all, so nothing invites a first-page move.
    expect(screen.queryByRole("button", { name: "Prev page" })).toBeNull();
  });

  it.each([401, 403])("does not expose cached Timeline rows or source fallbacks after a cursor read is denied with %s", async (status) => {
    const lookup = vi.spyOn(api, "kubernetesTimeline")
      .mockResolvedValueOnce(timelinePage([changeEntry()], { next: "protected-snapshot" }))
      .mockRejectedValueOnce(new ApiError(status, "Access denied"));
    const changes = vi.spyOn(api, "kubernetesChanges");
    const crashes = vi.spyOn(api, "kubernetesCrashes");
    const issues = vi.spyOn(api, "kubernetesIssues");
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByRole("button", { name: "Open change details" });
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await screen.findByRole("button", { name: "Retry Timeline" });
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("button", { name: "Open change details" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Back to the first page" })).toBeNull();
    for (const legacy of [changes, crashes, issues]) expect(legacy).not.toHaveBeenCalled();
  });

  it.each(["syncing", "ready"])("distinguishes a %s empty Timeline from incomplete or unhealthy history", async (state) => {
    vi.spyOn(api, "kubernetesTimeline").mockResolvedValue(timelinePage([], { sync: { state, age_s: 0, partial: false } }));
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    if (state === "syncing") {
      await screen.findByRole("region", { name: "Preparing your cluster" });
      expect(screen.queryByText("0 changes")).toBeNull();
      expect(screen.queryByText("No changes or crashes in this range.")).toBeNull();
    } else {
      await screen.findByText("0 changes");
      await screen.findByText("No changes or crashes in this range.");
      expect(screen.queryByRole("region", { name: "Preparing your cluster" })).toBeNull();
    }
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
    expect(screen.queryByText(/partial history/i)).toBeNull();
    // One page of nothing is still one page: no pager to offer.
    expect(screen.queryByRole("button", { name: "Next page" })).toBeNull();
  });

  it("preserves namespace, kind and cluster from the URL when clearing only the root filter", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&kind=Deployment&cluster=east&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByRole("region", { name: "Resource timeline chart" });
    const query = new URLSearchParams(screen.getByRole("link", { name: "Clear root filter" }).getAttribute("href")!.split("?")[1]);
    expect(Object.fromEntries(query)).toEqual({ view: "timeline", cluster: "east", namespace: "shop", kind: "Deployment" });
  });

  it("discloses partial/gap history without making name-only graph reads for retained roots", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: true };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [{ ...issue, changes: [{ change, relation: "same_object", lead_seconds: 240 }] }], totals: {}, truncated: false, sync }));
    vi.spyOn(api, "kubernetesRelated").mockRejectedValue(new ApiError(403, "Forbidden"));
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], truncated: true, sync, gaps: [{ from: change.at, to: issue.broke_at! }], partial_failures: [{ resource_id: "ConfigMap", class: "forbidden" }] });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    expect(await screen.findByRole("button", { name: /Deployment checkout:.* at / })).toBeTruthy();
    expect(screen.queryByText(/Related-resource graph unavailable/)).toBeNull();
    const marker = screen.getByRole("button", { name: "Incomplete data" });
    expect(marker.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(marker);
    expect(screen.queryByText(/Related-resource graph unavailable/)).toBeNull();
    expect(api.kubernetesRelated).not.toHaveBeenCalled();
    expect(screen.getByText("ConfigMap is not readable with this connector's permissions.")).toBeTruthy();
    expect(screen.getByText("Changes are missing for part of this time range")).toBeTruthy();
  });

  it("stops repeated internal root cursors and reports incomplete evidence without a pager", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    const lookup = vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [], next: "repeat", sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByText(/Not every change in this range is shown/);
    expect(screen.queryByRole("button", { name: "Next page" })).toBeNull();
    expect(lookup).toHaveBeenCalledTimes(2);
    expect(screen.queryByText("Could not load the related changes.")).toBeNull();
  });

  it("keeps a retained cluster-scoped root independent of name-only related-resource lookups", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [{ ...issue, root: { ...issue.root, namespace: undefined } }], totals: {}, truncated: false, sync }));
    const graph = vi.spyOn(api, "kubernetesGraph");
    const related = vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [{ id: "checkout-uid", kind: "Deployment", name: "checkout", group: "cluster" }], edges: [], omitted: {}, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    expect(await screen.findByRole("button", { name: /Deployment checkout:.* at / })).toBeTruthy();
    expect(graph).not.toHaveBeenCalled();
    expect(related).not.toHaveBeenCalled();
    expect(screen.queryByText("Could not load the related changes.")).toBeNull();
  });

  it("retries a failed persisted context read without any live graph fallback", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    let failed = false;
    const issues = vi.spyOn(api, "kubernetesIssues").mockImplementation(async (options) => {
      if (options?.context === "persisted") {
        if (!failed) { failed = true; throw new ApiError(503, "storage unavailable"); }
        return persistedRootPage(issue, sync);
      }
      return { items: [issue], totals: {}, truncated: false, sync };
    });
    const graph = vi.spyOn(api, "kubernetesGraph");
    const related = vi.spyOn(api, "kubernetesRelated");
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    fireEvent.click(await screen.findByRole("button", { name: "Retry history" }));
    expect(await screen.findByRole("button", { name: /Deployment checkout:.* at / })).toBeTruthy();
    expect(issues.mock.calls.filter(([options]) => options?.context === "persisted")).toHaveLength(2);
    expect(graph).not.toHaveBeenCalled();
    expect(related).not.toHaveBeenCalled();
  });

  it.each(["changes", "context"] as const)("does not start continuation reads when an in-flight %s request finishes after unmount", async (stage) => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    let finishChanges!: (page: KubernetesChangesPage) => void;
    let finishContext!: (page: KubernetesIssuePage) => void;
    const pendingChanges = new Promise<KubernetesChangesPage>((resolve) => { finishChanges = resolve; });
    const pendingContext = new Promise<KubernetesIssuePage>((resolve) => { finishContext = resolve; });
    const issues = vi.spyOn(api, "kubernetesIssues").mockImplementation(async (options) => options?.context === "persisted"
      ? stage === "context" ? pendingContext : persistedRootPage(issue, sync)
      : { items: [issue], totals: {}, truncated: false, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    const changes = vi.spyOn(api, "kubernetesChanges").mockImplementation(() => pendingChanges);
    const { client, unmount } = mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    const lookup = stage === "context" ? issues : changes;
    const calls = () => lookup.mock.calls.filter(([options]) => stage !== "context" || options && "context" in options && options.context === "persisted");
    await waitFor(() => expect(calls()).toHaveLength(1));
    const query = client.getQueryCache().find({ queryKey: kubernetesKey("east", stage === "context" ? "kubernetes-issues" : "kubernetes-changes", stage === "context" ? "timeline-root-context" : "timeline-root"), exact: false })!;
    unmount();
    await act(async () => {
      if (stage === "context") finishContext(persistedRootPage(issue, sync));
      else finishChanges({ items: [change], next: "next", sync });
      await (stage === "context" ? pendingContext : pendingChanges);
    });
    expect(calls()).toHaveLength(1);
    expect(query.state.data).toBeUndefined();
    expect(calls()[0][1]?.aborted).toBe(true);
    expect(query.state.fetchStatus).toBe("idle");
    expect(query.state.error).toBeNull();
  });

  it("does not invent graph-based missing-link warnings for server-filtered empty history", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [{ ...issue, more_changes: 4 }], totals: {}, truncated: false, sync }));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [{ id: "checkout-uid", kind: "Deployment", namespace: "shop", name: "checkout", group: "shop" }], edges: [], omitted: {}, sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [], sync });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    expect(await screen.findByText("Break: CrashLoopBackOff")).toBeTruthy();
    expect(screen.queryByText(/Related-resource evidence is incomplete/)).toBeNull();
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
  });

  it.each(["gap", "reconstructed", undefined] as const)("never claims no changes for %s history", (history) => {
    mount(<BreakRow issue={{ ...issue, history, rebuilt: history === "reconstructed" ? ["image"] : undefined }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.getByText("No recorded change")).toBeTruthy();
    expect(screen.queryByText(/No change on it/)).toBeNull();
  });

  it("names untracked dependencies and bounded evidence without provenance pills", () => {
    mount(<BreakRow issue={{ ...issue, untracked: ["Secret"] }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.queryByText("Secret history is not tracked")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
    expect(screen.getByText("Secret history is not tracked")).toBeTruthy();
    expect(screen.getByText("OOMKilled on 6 pods")).toBeTruthy();
    expect(screen.queryByText("complete")).toBeNull();
  });

  it("does not claim config coverage when ConfigMaps cannot be read", () => {
    mount(<BreakRow issue={{ ...issue, untracked: ["ConfigMap", "Secret"] }} resource={resource} onSelectResource={vi.fn()} sourceSync={{ state: "ready", age_s: 0, partial: false }} />);
    expect(screen.getByText("No recorded change in tracked resources.")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
    expect(screen.getByText("ConfigMap history is not tracked")).toBeTruthy();
    expect(screen.getByText("Secret history is not tracked")).toBeTruthy();
    expect(screen.queryByText(/No change on it, its config/)).toBeNull();
  });

  it("preserves generic untracked kinds without claiming temporal coverage for them", () => {
    mount(<BreakRow issue={{ ...issue, untracked: ["PersistentVolumeClaim", "ServiceAccount"] }} resource={resource} onSelectResource={vi.fn()} sourceSync={{ state: "ready", age_s: 0, partial: false }} />);
    expect(screen.getByText("No recorded change in tracked resources.")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
    expect(screen.getByText("PersistentVolumeClaim history is not tracked")).toBeTruthy();
    expect(screen.getByText("ServiceAccount history is not tracked")).toBeTruthy();
    expect(screen.queryByText("History incomplete.")).toBeNull();
  });

  it("qualifies partial correlation instead of declaring complete no-change evidence", () => {
    mount(<BreakRow issue={{ ...issue, partial: true }} resource={resource} onSelectResource={vi.fn()} sourceSync={{ state: "ready", age_s: 0, partial: false }} />);
    expect(screen.getByText("No recorded change")).toBeTruthy();
    expect(screen.queryByText(/No change on it/)).toBeNull();
  });

  it("does not claim no changes when complete history still reports a gap", () => {
    mount(<BreakRow issue={{ ...issue, gaps: [{ from: change.at, to: issue.broke_at! }] }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.queryByText(/No change on it/)).toBeNull();
    const toggle = screen.getByRole("button", { name: "Incomplete data" });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(toggle);
    expect(screen.getByText("Changes are missing for part of this time range")).toBeTruthy();
    expect(screen.getByText("OOMKilled on 6 pods")).toBeTruthy();
  });

  it("assigns unique controls to repeated root disclosures", () => {
    const gaps = [{ from: change.at, to: issue.broke_at! }];
    mount(<><BreakRow issue={{ ...issue, gaps }} resource={resource} onSelectResource={vi.fn()} /><BreakRow issue={{ ...issue, gaps }} resource={resource} onSelectResource={vi.fn()} /></>);
    const toggles = screen.getAllByRole("button", { name: "Incomplete data" });
    fireEvent.click(toggles[0]);
    expect(toggles[1].getAttribute("aria-expanded")).toBe("false");
    const firstID = toggles[0].getAttribute("aria-controls");
    fireEvent.click(toggles[1]);
    expect(toggles[1].getAttribute("aria-controls")).not.toBe(firstID);
  });

  it("renders from/to, lead, timestamp and root-focused navigation", () => {
    mount(<BreakRow issue={{ ...issue, changes: [{ change, relation: "same_object", lead_seconds: 240 }] }} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.getByText("v41 → v42")).toBeTruthy();
    expect(screen.getByText("4 m before")).toBeTruthy();
    expect(screen.queryByText("same_object")).toBeNull();
    expect(screen.queryByText("reconstructed")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Timeline for checkout" }));
    const query = new URLSearchParams(screen.getByLabelText("Location").textContent!.split("?")[1]);
    expect(query.get("root_uid")).toBe("checkout-uid");
    expect(query.get("namespace")).toBe("shop");
    expect(query.get("center")).toBe(issue.broke_at);
  });

  it("requests server-computed investigation context using identity only", () => {
    mount(<BreakRow issue={issue} resource={resource} onSelectResource={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: "Investigate checkout" }));
    const query = new URLSearchParams(screen.getByLabelText("Location").textContent!.split("?")[1]);
    expect(query.get("uid")).toBe("checkout-uid");
    expect(query.get("include_changes")).toBe("true");
    expect(query.get("cluster")).toBe("east");
    expect(query.has("changes")).toBe(false);
  });

  it("expands one scoped root only and reuses its cached lookup", async () => {
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, broken: { total: 1, by_severity: { critical: 1 } }, truncated: false, sync: { state: "ready", age_s: 0, partial: false } }));
    const { client } = mount(<BreakRow issue={issue} resource={resource} onSelectResource={vi.fn()} collapsed />);
    expect(lookup).not.toHaveBeenCalled();
    expect(screen.getByText("OOMKilled on 6 pods")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Expand checkout" }));
    await waitFor(() => expect(client.getQueryData(kubernetesKey("east", "kubernetes-issues", "root", "shop", "checkout-uid"))).toBeTruthy());
    expect(screen.getByText("OOMKilled on 6 pods")).toBeTruthy();
    expect(lookup).toHaveBeenCalledWith({ root_uid: "checkout-uid", include: "changes", namespace: "shop" });
    expect(client.getQueryData(kubernetesKey("east", "kubernetes-issues", "root", "shop", "checkout-uid"))).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Collapse checkout" }));
    fireEvent.click(screen.getByRole("button", { name: "Expand checkout" }));
    expect(lookup).toHaveBeenCalledTimes(1);
  });

  it.each([undefined, "reconstructed", "complete"] as const)("keeps collapsed %s history free of per-row coverage markers and eager root reads", async (history) => {
    const detail = { ...issue, history: "reconstructed" as const, rebuilt: ["image"], partial: true };
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [detail], totals: {}, truncated: false, sync: { state: "ready", age_s: 1, partial: false } }));
    mount(<BreakRow issue={{ ...issue, history, evidence: undefined }} resource={resource} onSelectResource={vi.fn()} collapsed />);
    expect(lookup).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
    expect(screen.getByRole("button", { name: "Expand checkout" }).getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(screen.getByRole("button", { name: "Expand checkout" }));
    expect(await screen.findByText("OOMKilled on 6 pods")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
    expect(screen.getByText("No recorded change")).toBeTruthy();
    expect(screen.queryByText("No change on it, its config or its nodes")).toBeNull();
    expect(lookup).toHaveBeenCalledOnce();
  });

  it("retains open aggregate warnings and focus when sync age and change timestamps refresh", async () => {
    const sync = { state: "stale", age_s: 4, partial: false };
    const page = { items: [issue], totals: {}, truncated: false, sync };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses(page));
    const { client } = mount(<TimelineCard changes={{ items: [change], sync }} windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    const toggle = await screen.findByRole("button", { name: "Incomplete data" });
    fireEvent.click(toggle);
    toggle.focus();
    await act(async () => { client.setQueryData(kubernetesKey("east", "kubernetes-issues", "broken", "east"), { ...page, sync: { ...sync, age_s: 34 } }); });
    expect(screen.getByRole("button", { name: "Incomplete data" })).toBe(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(document.activeElement).toBe(toggle);
  });

  it("aggregates child issue coverage into one Timeline footer marker without hiding primary evidence", async () => {
    const sync = { state: "ready", age_s: 0, partial: false };
    const enriched = { ...issue, untracked: ["Secret"], gaps: [{ from: "2026-10-14T11:50:00Z", to: "2026-10-14T11:51:00Z" }], evidence: { ...issue.evidence!, partial: true } };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [enriched], totals: {}, truncated: false, sync }));
    mount(<TimelineCard changes={{ items: [], sync }} windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    await screen.findByText("OOMKilled on 6 pods");
    const card = screen.getByRole("region", { name: "Break timeline" });
    expect(within(card).getAllByRole("button", { name: "Incomplete data" })).toHaveLength(1);
    const marker = within(card).getByRole("button", { name: "Incomplete data" });
    expect(marker.closest("article")).toBeNull();
    fireEvent.click(marker);
    const reasons = screen.getByRole("region", { name: "Resource coverage details" });
    for (const text of ["Secret history is not tracked", "Changes are missing for part of this time range", "Some crash details could not be saved"]) {
      expect(within(reasons).getAllByText(text)).toHaveLength(1);
    }
    expect(screen.getByText("CrashLoopBackOff")).toBeTruthy();
  });

  it("draws the activity bars from the server's interval counts and marks an interval it did not count in full", async () => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } }));
    // The page's own rows would put everything in the newest interval; the
    // server's counts say otherwise, and two intervals were not counted in full.
    const at = new Date(Date.now() - 30_000).toISOString();
    const buckets = [0, 3, null, 0, 0, 6, 0, 0, null, 0, 1, 2];
    mount(<TimelineCard changes={{ items: [{ ...change, id: "recent", at }], total: 1001, count_capped: true, buckets, buckets_since: new Date(Date.now() - 3_600_000).toISOString(), bucket_seconds: 300, buckets_capped: true, sync: { state: "ready", age_s: 0, partial: false } }} windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    const bars = await screen.findByRole("img", { name: "Change activity in twelve five-minute intervals; 2 intervals not counted in full" });
    const drawn = [...bars.children].map((bar) => bar.getAttribute("data-bucket"));
    expect(drawn).toEqual(["0", "3", "not-counted", "0", "0", "6", "0", "0", "not-counted", "0", "1", "2"]);
    const notCounted = bars.querySelectorAll<HTMLElement>('[data-bucket="not-counted"]');
    for (const bar of notCounted) {
      // A distinct, full-height dashed bar with its own words, never an empty one.
      expect(bar.className.split(/\s+/)).toEqual(expect.arrayContaining(["h-full", "border-dashed"]));
      expect(bar.getAttribute("title")).toBe("Not counted in full");
    }
    const tallest = bars.querySelector<HTMLElement>('[data-bucket="6"]')!;
    expect(tallest.style.height).toBe("100%");
    expect(bars.querySelector<HTMLElement>('[data-bucket="3"]')!.style.height).toBe("50%");
  });

  it("says under the bars, in a line kept from the first paint, when older intervals were not counted in full", async () => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } }));
    const sync = { state: "ready", age_s: 0, partial: false };
    const props = { windowEnd: Date.now(), clusterId: "east", resourceFor: () => resource, onSelectView: vi.fn(), onSelectResource: vi.fn() };
    const view = mount(<TimelineCard {...props} changesLoading />);
    const tile = await screen.findByRole("button", { name: /Changes in 60 min/ });
    const line = () => tile.querySelector<HTMLElement>("[data-bucket-caption]");
    // While the count loads, and when nothing is capped, the line is there and empty.
    expect(line()?.textContent).toBe("");
    const reserved = line()!.className;
    expect(reserved.split(/\s+/)).toEqual(expect.arrayContaining(["min-h-[1.75rem]", "sm:min-h-[0.875rem]", "text-2xs"]));
    view.rerender(<QueryClientProvider client={view.client}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter><TimelineCard {...props} changes={{ items: [], total: 4, buckets: [0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 2], buckets_capped: false, sync }} /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>);
    expect(line()?.textContent).toBe("");
    view.rerender(<QueryClientProvider client={view.client}><KubernetesClusterContext.Provider value={{ client: api, cluster: "east", multiple: true, clusters: [], key: (...parts) => kubernetesKey("east", ...parts) }}><MemoryRouter><TimelineCard {...props} changes={{ items: [], total: 1001, count_capped: true, buckets: [null, null, null, 9, 0, 0, 0, 0, 0, 1, 1, 2], buckets_capped: true, sync }} /></MemoryRouter></KubernetesClusterContext.Provider></QueryClientProvider>);
    expect(line()?.textContent).toBe("Older intervals not counted in full");
    // Same line, same room: the tile does not grow when the caption appears.
    expect(line()!.className).toBe(reserved);
    expect(tile.textContent).toContain("Older intervals not counted in full");
  });

  it("falls back to the page's rows for the bars when the server sends no interval counts", async () => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } }));
    const at = new Date(Date.now() - 30_000).toISOString();
    mount(<TimelineCard changes={{ items: [{ ...change, id: "a", at }, { ...change, id: "b", at }], total: 2, sync: { state: "ready", age_s: 0, partial: false } }} windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    const bars = await screen.findByRole("img", { name: "Change activity in twelve five-minute intervals" });
    expect([...bars.children].map((bar) => bar.getAttribute("data-bucket"))).toEqual(["0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "0", "2"]);
  });

  it("counts only changes on the 60-minute tile and still marks capture gaps", async () => {
    // Coverage gaps arrive beside the items, not as items, and the total
    // counts the listed changes only.
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    const at = new Date(Date.now() - 60_000).toISOString();
    const changes = [{ ...change, id: "change-a", at }, { ...change, id: "change-b", at }];
    mount(<TimelineCard changes={{ items: changes, total: 2, limit: 50, gaps: [{ from: at, to: new Date().toISOString() }], sync }} windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    const card = await screen.findByRole("region", { name: "Break timeline" });
    const tile = await within(card).findByRole("button", { name: /Changes in 60 min/ });
    expect(tile.querySelector("strong")?.textContent).toBe("2");
    fireEvent.click(within(card).getByRole("button", { name: "Incomplete data" }));
    expect(within(screen.getByRole("region", { name: "Resource coverage details" })).getByText("Changes are missing for part of this time range")).toBeTruthy();
  });

  it("delegates Timeline coverage entirely to its parent when warnings are parent-owned", async () => {
    const sync = { state: "ready", age_s: 0, partial: true };
    vi.spyOn(api, "kubernetesIssues").mockResolvedValue({
      items: [{ ...issue, untracked: ["Secret"], evidence: { ...issue.evidence!, partial: true } }],
      totals: {}, truncated: false, sync, partial_failures: [{ resource_id: "ConfigMap", class: "forbidden" }],
    });
    mount(<TimelineCard warningsOwned changes={{ items: [], sync }} windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    await screen.findByText("OOMKilled on 6 pods");
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
    expect(screen.queryByText("Secret history is not tracked")).toBeNull();
    expect(screen.getByText("CrashLoopBackOff")).toBeTruthy();
  });

  it("keeps rebuilt provenance out of coverage while preserving unreadable resources and one change-gap reason", async () => {
    window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&root_uid=checkout-uid&namespace=shop&center=${issue.broke_at}`);
    const sync = { state: "ready", age_s: 0, partial: false };
    const gaps = [{ from: "2026-10-14T11:50:00Z", to: "2026-10-14T11:51:00Z" }, { from: "2026-10-14T11:52:00Z", to: "2026-10-14T11:53:00Z" }];
    const page = { items: [{ ...issue, history: "reconstructed" as const, rebuilt: ["image"], untracked: ["Secret"], gaps }], totals: {}, truncated: false, sync };
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses(page));
    vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [{ id: "checkout-uid", kind: "Deployment", namespace: "shop", name: "checkout", group: "shop" }], edges: [], omitted: {}, partial_failures: [{ resource_id: "ConfigMap", class: "forbidden" }], sync });
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], gaps: [...gaps, gaps[0]], partial_failures: [{ resource_id: "ConfigMap", class: "forbidden" }], sync });
    const { client } = mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    expect(await screen.findByRole("button", { name: /Deployment checkout:.* at / })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
    expect(screen.queryByText(/Image history rebuilt from ReplicaSets/)).toBeNull();
    expect(screen.getByText("Secret history is not tracked")).toBeTruthy();
    expect(screen.getByText("ConfigMap is not readable with this connector's permissions.")).toBeTruthy();
    expect(screen.getAllByText("Changes are missing for part of this time range")).toHaveLength(1);
    const toggle = screen.getByRole("button", { name: "Incomplete data" });
    toggle.focus();
    await act(async () => { client.setQueryData(kubernetesKey("east", "kubernetes-issues", "timeline-root", "checkout-uid", "shop"), { ...page, sync: { ...sync, age_s: 30 } }); });
    expect(screen.getByRole("button", { name: "Incomplete data" })).toBe(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(document.activeElement).toBe(toggle);
    lookup.mockRejectedValue(new ApiError(403, "Forbidden"));
    await act(async () => { await client.invalidateQueries({ queryKey: kubernetesKey("east", "kubernetes-issues", "timeline-root", "checkout-uid", "shop") }); });
    expect(await screen.findByText("Break history unavailable.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Resource coverage details" })).toBeNull();
  });

  it.each([401, 403, 404])("keeps denied %s root history out of collapsed rows and isolates cached history across clusters", async (status) => {
    const cached = { ...issue, history: "reconstructed" as const, rebuilt: ["private"], untracked: ["CachedKind"], changes: [{ change: { ...change, name: "cached-east-config" }, relation: "same_object", lead_seconds: 240 }] };
    const page = { items: [cached], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } };
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses(page));
    function Scenario() {
      const [cluster, setCluster] = useState("east");
      return <KubernetesClusterContext.Provider value={{ client: api, cluster, multiple: true, clusters: [], key: (...parts) => kubernetesKey(cluster, ...parts) }}><button onClick={() => setCluster("west")}>Switch cluster</button><BreakRow issue={{ ...issue, history: undefined, evidence: undefined, partial: true, untracked: ["Secret"] }} resource={resource} onSelectResource={vi.fn()} collapsed /></KubernetesClusterContext.Provider>;
    }
    const { client } = mount(<Scenario />);
    expect(lookup).not.toHaveBeenCalled();
    // Only the row's own page-level caveats survive a denied root read; the
    // denied reason itself is stated in the expanded body, not the marker.
    const coverageReasons = () => {
      const marker = screen.queryByRole("button", { name: "Incomplete data" });
      if (!marker) return [];
      fireEvent.click(marker);
      const reasons = within(screen.getByRole("region", { name: "Resource coverage details" })).getAllByRole("listitem").map((item) => item.textContent);
      fireEvent.keyDown(marker, { key: "Escape" });
      return reasons;
    };
    fireEvent.click(screen.getByRole("button", { name: "Expand checkout" }));
    expect(await screen.findByText("OOMKilled on 6 pods")).toBeTruthy();
    expect(screen.getByText(/cached-east-config/)).toBeTruthy();
    lookup.mockRejectedValue(new ApiError(status, "Denied"));
    await act(async () => { await client.invalidateQueries({ queryKey: kubernetesKey("east", "kubernetes-issues", "root", "shop", "checkout-uid") }); });
    expect(await screen.findByText("Break history unavailable.")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Collapse checkout" }));
    expect(coverageReasons()).toEqual(["Secret history is not tracked"]);
    expect(screen.queryByText(/cached-east-config|Private history|CachedKind/)).toBeNull();
    expect(screen.queryByText("OOMKilled on 6 pods")).toBeNull();
    expect(screen.getByText("CrashLoopBackOff")).toBeTruthy();
    expect(lookup).toHaveBeenCalledTimes(2);
    await act(async () => { client.setQueryData(kubernetesKey("west", "kubernetes-issues", "root", "shop", "checkout-uid"), { ...page, items: [{ ...cached, changes: [{ ...cached.changes[0], change: { ...change, cluster: "west", name: "cached-west-config" } }] }] }, { updatedAt: 1 }); });
    fireEvent.click(screen.getByRole("button", { name: "Switch cluster" }));
    expect(coverageReasons()).toEqual(["Secret history is not tracked"]);
    expect(lookup).toHaveBeenCalledTimes(2);
    fireEvent.click(screen.getByRole("button", { name: "Expand checkout" }));
    expect(await screen.findByText("Break history unavailable.")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Collapse checkout" }));
    expect(coverageReasons()).toEqual(["Secret history is not tracked"]);
    expect(screen.queryByText(/cached-east-config|cached-west-config|Private history|CachedKind|OOMKilled/)).toBeNull();
    expect(lookup).toHaveBeenCalledTimes(3);
  });

  it.each([
    { state: "ready", age_s: 0, partial: false },
    { state: "stale", age_s: 90, partial: false },
    { state: "ready", age_s: 0, partial: true },
    { state: "unknown", age_s: 0, partial: false },
  ])("qualifies empty root history using enrichment sync $state partial=$partial", async (sync) => {
    const ready = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    mount(<BreakRow issue={issue} resource={resource} onSelectResource={vi.fn()} sourceSync={ready} collapsed />);
    fireEvent.click(screen.getByRole("button", { name: "Expand checkout" }));
    await waitFor(() => expect(screen.queryByText("Loading root history…")).toBeNull());
    expect(screen.getByText("OOMKilled on 6 pods")).toBeTruthy();
    const complete = sync.state === "ready" && !sync.partial;
    expect(screen.getByText(complete ? "No change on it, its config or its nodes" : "No recorded change")).toBeTruthy();
    if (!complete) expect(screen.queryByText("No change on it, its config or its nodes")).toBeNull();
  });

  it("does not infer complete history when enrichment has no matching root", async () => {
    const ready = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [], totals: {}, truncated: false, sync: ready }));
    mount(<BreakRow issue={issue} resource={resource} onSelectResource={vi.fn()} sourceSync={ready} collapsed />);
    fireEvent.click(screen.getByRole("button", { name: "Expand checkout" }));
    await waitFor(() => expect(screen.queryByText("Loading root history…")).toBeNull());
    expect(screen.queryByText("No change on it, its config or its nodes")).toBeNull();
  });

  it.each([
    { state: "ready", age_s: 0, partial: false },
    { state: "stale", age_s: 90, partial: false },
    { state: "ready", age_s: 0, partial: true },
    { state: "unknown", age_s: 0, partial: false },
  ])("qualifies overview row history using parent sync $state partial=$partial", async (sync) => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    mount(<TimelineCard windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    const row = await screen.findByRole("article", { name: "Deployment checkout" });
    const complete = sync.state === "ready" && !sync.partial;
    expect(within(row).getByText(complete ? "No change on it, its config or its nodes" : "No recorded change")).toBeTruthy();
    if (!complete) expect(within(row).queryByText("No change on it, its config or its nodes")).toBeNull();
  });

  it("qualifies complete detail without source sync", () => {
    mount(<BreakRow issue={issue} resource={resource} onSelectResource={vi.fn()} />);
    expect(screen.getByText("No recorded change")).toBeTruthy();
    expect(screen.queryByText("No change on it, its config or its nodes")).toBeNull();
  });

  it("aligns resource lanes on one proportional time axis and retains actual crash Last", () => {
    const select = vi.fn();
    const { container } = mount(<BreakTimelineLane issue={issue} changes={[change, { ...change, id: "config", kind: "ConfigMap", name: "cfg", uid: "cfg" }, { ...change, id: "scale", kind: "HorizontalPodAutoscaler", name: "checkout", uid: "hpa", at: "2026-10-14T12:01:00Z" }]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={select} />);
    expect(container.querySelectorAll("[data-resource]")).toHaveLength(3);
    const markers = [...container.querySelectorAll<HTMLElement>('[data-marker="change"]')];
    expect(markers.map((marker) => Number(marker.dataset.x))).toEqual([50, 50, 51.66666666666667]);
    const crashes = container.querySelectorAll('[data-marker="crash"]');
    expect(crashes).toHaveLength(1);
    expect(crashes[0].getAttribute("data-at")).toBe(issue.evidence!.terminations![0].last);
    fireEvent.click(screen.getByRole("button", { name: /Crash: OOMKilled exit 137 on 6 pods.*last occurrence.*at/ }));
    expect(screen.getByRole("region", { name: "Timeline event details" }).textContent).toContain("last occurrence");
    fireEvent.click(screen.getByRole("button", { name: /Deployment checkout: v41.*at/ }));
    fireEvent.click(screen.getByRole("button", { name: "Open resource" }));
    expect(select).toHaveBeenCalledWith(change);
  });

  it("does not claim zero broken or recovery from a successful warming empty response", async () => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [], totals: {}, broken: { total: 0, by_severity: {} }, truncated: false, sync: { state: "syncing", age_s: 0, partial: false } }));
    const { client } = mount(<TimelineCard windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    await waitFor(() => expect(client.isFetching()).toBe(0));
    // An answer still on its sync with nothing counted is still loading: it
    // claims neither zero nor that the timeline is unavailable.
    expect(screen.getByRole("status", { name: "Loading break timeline" })).toBeTruthy();
    expect(screen.getByRole("button", { name: /^Broken/ }).getAttribute("data-broken-count")).toBe("loading");
    expect(screen.queryByText("No broken workloads")).toBeNull();
    expect(screen.queryByText("0")).toBeNull();
  });

  it("reads retained Issues with their pinned window without using historical totals as current counts", async () => {
    window.history.replaceState(null, "", "/agent/kubernetes?view=issues&since=2020-01-01T00:00:00Z&until=2026-10-28T00:00:00Z");
    const lookup = vi.spyOn(api, "kubernetesIssues").mockImplementation(async (options) => ({
      items: options?.since ? [{ ...issue, state: "resolved", occurrence_id: "old-occurrence", closed_at: "2026-10-15T00:00:00Z" }] : [],
      totals: { critical: options?.since ? 90000 : 2 }, broken: { total: options?.since ? 90000 : 2, by_severity: {} },
      truncated: false, next: options?.since && !options.cursor ? "opaque-position" : undefined, sync: { state: "ready", age_s: 0, partial: false },
    }));
    vi.spyOn(api, "kubernetesIssueAlerts").mockResolvedValue({ enabled: false, level: "critical", available: false, can_write: false, reason: "read_only", links_ready: false, channels_enabled: false });
    mount(<ToastProvider><KubernetesExplorerTabContent tab="issues" onSelectResource={vi.fn()} /></ToastProvider>);
    expect(await screen.findByLabelText("critical count")).toHaveProperty("textContent", "2");
    expect(screen.queryByText("90000")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Next page" }));
    await waitFor(() => expect(lookup.mock.calls.some(([options]) => options?.cursor === "opaque-position" && options.since === "2020-01-01T00:00:00Z" && options.until === "2026-10-28T00:00:00Z")).toBe(true));
  });

  it("keeps zero broken workloads distinct from missing totals", async () => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [], totals: {}, broken: { total: 0, by_severity: {} }, truncated: false, sync: { state: "ready", age_s: 0, partial: false } }));
    mount(<TimelineCard windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    expect(await screen.findByText("No broken workloads")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("article")).toBeNull());
  });

  it.each([["invalid", "invalid"], [change.at, change.at]])("handles unavailable and zero-length chart windows without invalid coordinates", (since, until) => {
    const { container } = render(<ResourceTimelineChart changes={[change]} since={since} until={until} onSelectChange={vi.fn()} />);
    expect(screen.getByRole("status").textContent).toBe("Time range unknown.");
    expect(container.querySelector("[data-x]")).toBeNull();
  });

  it("excludes invalid and out-of-window markers and clips the shaded time before the break", () => {
    const { container } = render(<ResourceTimelineChart issue={issue} changes={[change, { ...change, id: "bad", at: "invalid" }, { ...change, id: "old", at: "2026-10-14T10:00:00Z" }]} since="2026-10-14T12:00:00Z" until="2026-10-14T12:10:00Z" now={Date.parse("2026-10-14T12:20:00Z")} onSelectChange={vi.fn()} />);
    expect(container.querySelectorAll('[data-marker="change"]')).toHaveLength(1);
    expect(container.querySelector<HTMLElement>(".resource-timeline-window")?.style.left).toBe("0%");
    expect(container.querySelector<HTMLElement>(".resource-timeline-window")?.style.width).toBe("60%");
    expect(container.querySelector(".resource-timeline-now-line")).toBeNull();
    expect(container.querySelector(".resource-timeline-window")?.textContent).toBe("Look here for the cause");
    expect(container.querySelector(".resource-timeline-legend")?.textContent).toContain("30 minutes before to 2 minutes after the break");
  });

  it("keeps asynchronously loaded changes in the default list and opens only a selected root's chart", async () => {
    const snapshot = Date.parse("2026-10-14T12:06:00Z");
    vi.spyOn(Date, "now").mockReturnValue(snapshot);
    const sync = { state: "ready", age_s: 0, partial: false };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, truncated: false, sync }));
    vi.spyOn(api, "kubernetesCrashes").mockResolvedValue(coveredJournalPage);
    const related = vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync });
    const logs = vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue(emptyLogs);
    vi.spyOn(api, "kubernetesChanges").mockResolvedValue({ items: [change], sync });
    vi.spyOn(api, "kubernetesTimeline").mockImplementation(async () => {
      await Promise.resolve();
      vi.mocked(Date.now).mockReturnValue(snapshot + 1_250);
      return timelinePage([
        { type: "break", id: "break-checkout", at: issue.broke_at!, issue },
        changeEntry(),
      ]);
    });
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByRole("button", { name: "Open change details" });
    expect(screen.queryByRole("region", { name: "Resource timeline chart" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Crashes" })).toBeNull();
    expect(related).not.toHaveBeenCalled();
    expect(logs).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("link", { name: "Open break details" }));
    const chart = await screen.findByRole("region", { name: "Resource timeline chart" });
    expect(chart.getAttribute("data-since")).toBe("2026-10-14T11:34:00.000Z");
    expect(chart.getAttribute("data-until")).toBe("2026-10-14T12:34:00.000Z");
    expect(screen.getByRole("region", { name: "Crashes" })).toBeTruthy();
    await waitFor(() => expect(logs).toHaveBeenCalled());
    expect(related).not.toHaveBeenCalled();
  });

  it("renders now only at its real coordinate when inside the shared axis", () => {
    const { container } = render(<ResourceTimelineChart changes={[]} since="2026-10-14T12:00:00Z" until="2026-10-14T13:00:00Z" now={Date.parse("2026-10-14T12:15:00Z")} onSelectChange={vi.fn()} />);
    expect(container.querySelector<HTMLElement>(".resource-timeline-now-line")?.style.left).toBe("25%");
    expect(screen.getByText("No changes, breaks or crashes in this time range.")).toBeTruthy();
  });

  it("preserves focused markers, selected IDs and pan across moving windows, then resets explicit filters", () => {
    const props = { changes: [change], since: "2026-10-14T11:30:00Z", until: "2026-10-14T12:30:00Z", onSelectChange: vi.fn(), scope: "east:all" };
    const { rerender } = render(<ResourceTimelineChart {...props} />);
    const marker = screen.getByRole("button", { name: /Deployment checkout:.* at / });
    const plot = screen.getByRole("region", { name: "Resource timeline chart" });
    plot.scrollLeft = 140;
    marker.focus();
    rerender(<ResourceTimelineChart {...props} since="2026-10-14T11:30:30Z" until="2026-10-14T12:30:30Z" />);
    expect(document.activeElement).toBe(marker);
    expect(plot.scrollLeft).toBe(140);
    fireEvent.click(marker);
    const heading = screen.getByRole("heading", { name: "Timeline event details" });
    expect(document.activeElement).toBe(heading);
    rerender(<ResourceTimelineChart {...props} changes={[{ ...change, fields: [{ path: "image", from: "v42", to: "v43" }] }]} since="2026-10-14T11:31:00Z" until="2026-10-14T12:31:00Z" />);
    expect(screen.getByRole("region", { name: "Timeline event details" }).textContent).toContain("v43");
    expect(document.activeElement).toBe(heading);
    fireEvent.keyDown(heading, { key: "Escape" });
    expect(document.activeElement).toBe(marker);
    fireEvent.click(marker);
    fireEvent.click(screen.getByRole("button", { name: "Close event details" }));
    expect(document.activeElement).toBe(marker);
    fireEvent.click(marker);
    rerender(<ResourceTimelineChart {...props} changes={[]} />);
    expect(screen.queryByRole("region", { name: "Timeline event details" })).toBeNull();
    expect(document.activeElement).toBe(plot);
    rerender(<ResourceTimelineChart {...props} />);
    fireEvent.click(screen.getByRole("button", { name: /Deployment checkout:.* at / }));
    rerender(<ResourceTimelineChart {...props} scope="east:Deployment" />);
    expect(screen.queryByRole("region", { name: "Timeline event details" })).toBeNull();
    expect(document.activeElement).not.toBe(document.body);
  });

  it("retains list identity and focused change actions through the live thirty second poll", async () => {
    const snapshot = Date.parse("2026-10-14T12:06:00Z");
    vi.spyOn(Date, "now").mockReturnValue(snapshot);
    const reads = vi.spyOn(api, "kubernetesTimeline").mockResolvedValue(timelinePage([changeEntry()]));
    let poll: TimerHandler | undefined;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((handler, delay) => {
      if (String(handler).includes("setWindowEnd")) { poll = handler; return 42; }
      return originalInterval(handler, delay);
    });
    const select = vi.fn();
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={select} />);
    const marker = await screen.findByRole("button", { name: "Open change details" });
    const list = screen.getByRole("list", { name: "Breaks and changes" });
    marker.focus();
    vi.mocked(Date.now).mockReturnValue(snapshot + 30_000);
    await act(async () => { if (typeof poll === "function") poll(); });
    await waitFor(() => expect(reads).toHaveBeenCalledTimes(2));
    expect(screen.getByRole("list", { name: "Breaks and changes" })).toBe(list);
    expect(document.activeElement).toBe(marker);
    fireEvent.click(marker);
    expect(select).toHaveBeenCalledWith(expect.objectContaining({ resource_id: resource.resource_id, uid: "checkout-uid" }), "timeline");
    vi.mocked(Date.now).mockReturnValue(snapshot + 60_000);
    await act(async () => { if (typeof poll === "function") poll(); });
    await waitFor(() => expect(reads).toHaveBeenCalledTimes(3));
    expect(document.activeElement).toBe(marker);
    const kind = screen.getByRole("combobox", { name: "Timeline kind" });
    kind.focus();
    expect(document.activeElement).toBe(kind);
    fireEvent.change(kind, { target: { value: "Deployment" } });
    await waitFor(() => expect(reads).toHaveBeenLastCalledWith(expect.objectContaining({ kind: "Deployment" }), expect.any(AbortSignal)));
    expect(document.activeElement).not.toBe(document.body);
    expect(document.activeElement).toBe(kind);
  });

  it("retains namespace search focus without issuing per-keystroke reads and commits the selected option", async () => {
    const user = userEvent.setup();
    vi.spyOn(Date, "now").mockReturnValue(Date.parse("2026-10-14T12:06:00Z"));
    const reads = vi.spyOn(api, "kubernetesTimeline").mockImplementation(async (options) => timelinePage(options.namespace && options.namespace !== "shop" ? [] : [changeEntry()]));
    mount(<KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} />);
    await screen.findByRole("button", { name: "Open change details" });
    const namespace = screen.getByRole("combobox", { name: "Timeline namespace" });
    await user.click(namespace);
    for (const letter of "other") {
      await user.keyboard(letter);
      expect(document.activeElement).toBe(namespace);
    }
    expect(reads).toHaveBeenCalledOnce();
    expect(screen.getByRole("option", { name: "other" })).toBeTruthy();
    await user.keyboard("{Enter}");
    await waitFor(() => expect(reads).toHaveBeenLastCalledWith(expect.objectContaining({ namespace: "other" }), expect.any(AbortSignal)));
    expect((namespace as HTMLInputElement).value).toBe("other");
    expect(screen.queryByRole("button", { name: "Open change details" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Timeline event details" })).toBeNull();
    expect(document.activeElement).toBe(namespace);
  });

  it("retains external control focus when a thirty second poll removes a change row", async () => {
    const snapshot = Date.parse("2026-10-14T12:06:00Z");
    vi.spyOn(Date, "now").mockReturnValue(snapshot);
    const reads = vi.spyOn(api, "kubernetesTimeline").mockResolvedValue(timelinePage([changeEntry()]));
    let poll: TimerHandler | undefined;
    const originalInterval = window.setInterval.bind(window);
    vi.spyOn(window, "setInterval").mockImplementation((handler, delay) => {
      if (String(handler).includes("setWindowEnd")) { poll = handler; return 42; }
      return originalInterval(handler, delay);
    });
    mount(<><button type="button">Outside timeline</button><KubernetesExplorerTabContent tab="timeline" onSelectResource={vi.fn()} /></>);
    const list = screen.getByRole("list", { name: "Breaks and changes" });
    await screen.findByRole("button", { name: "Open change details" });
    const outside = screen.getByRole("button", { name: "Outside timeline" });
    outside.focus();
    reads.mockResolvedValue(timelinePage());
    expect(typeof poll).toBe("function");
    vi.mocked(Date.now).mockReturnValue(snapshot + 30_000);
    await act(async () => { if (typeof poll === "function") poll(); });
    await waitFor(() => expect(screen.queryByRole("button", { name: "Open change details" })).toBeNull());
    expect(screen.getByRole("list", { name: "Breaks and changes" })).toBe(list);
    expect(screen.queryByRole("region", { name: "Timeline event details" })).toBeNull();
    expect(reads).toHaveBeenCalledTimes(2);
    expect(document.activeElement).toBe(outside);
  });

  it("shares crash and rollback label space and fits three hit targets inside a compact row", () => {
    const events = [0, 1, 2].map((index) => ({ ...change, id: `stack-${index}` }));
    const rollback = { ...change, id: "rollback", at: "2026-10-14T12:06:00Z", fields: [{ path: "image", from: "v42", to: "v41" }] };
    const { container } = render(<ResourceTimelineChart issue={issue} changes={[...events, rollback]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} />);
    expect([...container.querySelectorAll<HTMLElement>('[data-event-id^="stack-"]')].map((marker) => Number.parseFloat(marker.style.top))).toEqual([0, 9, 18]);
    const crashLabel = container.querySelector<HTMLElement>(".resource-timeline-crash-label")!;
    const rollbackLabel = screen.getByRole("button", { name: /Show event details: image v42/ });
    expect(crashLabel.style.maxWidth).toContain("0.83333");
    expect(rollbackLabel.style.maxWidth).toContain("0.83333");
    expect(crashLabel.title).toContain("on 6 pods (last occurrence)");
    expect(crashLabel.getAttribute("aria-label")).toContain(crashLabel.textContent!);
    expect(container.querySelector('[data-marker="crash"]')?.getAttribute("data-at")).toBe(issue.evidence!.terminations![0].last);
  });

  it("names a grouped crash label by the crash reasons it shows, then the events behind it", () => {
    const terminations = [
      { reason: "OOMKilled", exit_code: 137, count: 6, last: "2026-10-14T12:05:00Z" },
      { reason: "Error", exit_code: 1, count: 2, last: "2026-10-14T12:05:30Z" },
    ];
    const { container } = render(<ResourceTimelineChart issue={{ ...issue, evidence: { ...issue.evidence!, terminations } }} changes={[]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} />);
    const crashLabel = container.querySelector<HTMLElement>(".resource-timeline-crash-label")!;
    expect(crashLabel.textContent).toBe("OOMKilled 6 pods, Error 2 pods");
    expect(crashLabel.getAttribute("aria-label")).toMatch(/^OOMKilled 6 pods, Error 2 pods, 2 events: /);
  });

  it("deduplicates IDs and retains a hundred crowded events in bounded details with long names", () => {
    const events = Array.from({ length: 100 }, (_, index) => ({ ...change, id: `crowded-${index}`, name: "long-resource-name-".repeat(30) }));
    const { container } = render(<ResourceTimelineChart changes={[...events, events[0]]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} />);
    expect(container.querySelectorAll("[data-resource]")).toHaveLength(1);
    expect(container.querySelectorAll("[data-marker]")).toHaveLength(100);
    const crowded = screen.getByRole("button", { name: /, 100 events:/ });
    expect(crowded.getAttribute("aria-label")!.startsWith(crowded.textContent!)).toBe(true);
    fireEvent.click(crowded);
    expect(within(screen.getByRole("region", { name: "Timeline event details" })).getAllByRole("button", { name: "Open resource" })).toHaveLength(100);
    fireEvent.keyDown(screen.getByRole("region", { name: "Timeline event details" }), { key: "Escape" });
    expect(screen.queryByRole("region", { name: "Timeline event details" })).toBeNull();
  });

  it("uses a single unfocused chart with independent resource lanes and unique detail IDs", () => {
    const { container } = render(<><ResourceTimelineChart changes={[change]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} /><ResourceTimelineChart changes={[change]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} /></>);
    for (const marker of screen.getAllByRole("button", { name: /Deployment checkout:.* at / })) fireEvent.click(marker);
    expect(new Set([...container.querySelectorAll("[aria-controls]")].map((element) => element.getAttribute("aria-controls"))).size).toBe(2);
  });

  it("does not duplicate break or termination markers when issue rules share a root", () => {
    const { container } = render(<ResourceTimelineChart issues={[issue, { ...issue, rule: "workload.unavailable" }]} changes={[change]} since="2026-10-14T11:30:00Z" until="2026-10-14T12:30:00Z" onSelectChange={vi.fn()} />);
    expect(container.querySelectorAll("[data-resource]")).toHaveLength(1);
    expect(container.querySelectorAll('[data-marker="crash"]')).toHaveLength(1);
    expect(container.querySelectorAll(".resource-timeline-break-line")).toHaveLength(1);
  });

  it("does not interpret a stale zero as confirmed recovery", async () => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [], totals: {}, broken: { total: 0, by_severity: {} }, truncated: false, sync: { state: "stale", age_s: 90, partial: false } }));
    mount(<TimelineCard windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    expect(await screen.findByRole("button", { name: /^Broken Unknown/ })).toBeTruthy();
    expect(screen.queryByText(/No broken workloads/)).toBeNull();
  });

  it("does not interpret missing totals as zero", async () => {
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } }));
    mount(<TimelineCard windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    await waitFor(() => expect(screen.getByRole("button", { name: /Broken Unknown/ })).toBeTruthy());
    expect(screen.queryByText("No broken workloads")).toBeNull();
  });

  it("deduplicates aggregate failures and discloses stale changes while retaining the capped count and broken evidence", async () => {
    const failures = [{ resource_id: "ConfigMap", class: "forbidden" }, { resource_id: "ConfigMap", class: "forbidden" }];
    const sync = { state: "ready", age_s: 4, partial: true };
    vi.spyOn(api, "kubernetesIssues").mockImplementation(rootIssueResponses({ items: [issue], totals: {}, broken: { total: 1, by_severity: { critical: 1 } }, truncated: false, sync, partial_failures: failures }));
    mount(<TimelineCard changes={{ items: [], sync: { ...sync, state: "stale" }, truncated: true, partial_failures: failures }} windowEnd={Date.now()} clusterId="east" resourceFor={() => resource} onSelectView={vi.fn()} onSelectResource={vi.fn()} />);
    const toggle = await screen.findByRole("button", { name: "Incomplete data" });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(screen.getByText("CrashLoopBackOff")).toBeTruthy();
    expect(screen.getByText("OOMKilled on 6 pods")).toBeTruthy();
    fireEvent.click(toggle);
    expect(screen.getAllByText("ConfigMap is not readable with this connector's permissions.")).toHaveLength(1);
    expect(screen.getByText("Change activity is stale.")).toBeTruthy();
    expect(screen.getByRole("button", { name: /Changes in 60 min/ }).textContent).toContain("0+");
    expect(screen.queryByText("Break evidence is partial.")).toBeNull();
  });
});
// Times on the Overview Timeline card are read in the reader's zone, and a
// refresh failure says what failed.
describe("Overview Timeline card times and refresh failures", () => {
  const zone = process.env.TZ;
  beforeAll(() => { process.env.TZ = "Asia/Ho_Chi_Minh"; });
  afterAll(() => { process.env.TZ = zone; });
  const now = Date.parse("2026-11-24T19:45:00Z"); // 02:45 on Nov 25 for the reader
  const sync = { state: "ready" as const, age_s: 0, partial: false };
  async function step(milliseconds: number) {
    for (let elapsed = 0; elapsed < milliseconds; elapsed += 100) await act(async () => { await vi.advanceTimersByTimeAsync(100); });
  }

  it("dates a break from an earlier day on its card", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(now);
    const brokeAt = "2026-11-21T08:36:45Z";
    vi.spyOn(api, "kubernetesIssues").mockResolvedValue({ items: [], totals: {}, truncated: false, sync });
    mount(<BreakRow issue={{ ...issue, broke_at: brokeAt }} resource={resource} onSelectResource={vi.fn()} />);
    await step(500);
    const time = document.querySelector(`time[datetime="${brokeAt}"]`);
    expect(time?.textContent).toBe(`${new Date(brokeAt).toLocaleDateString([], { month: "short", day: "numeric" })}, ${new Date(brokeAt).toLocaleTimeString([], { hourCycle: "h23" })}`);
  });

  it.each([
    ["history_store_timeout", 503, "The history database is not responding — showing data as of "],
    ["server_timeout", 504, "The server timed out — try again in 30s; showing data as of "],
  ])("names a %s refresh failure and dates the data still shown", async (code, status, lead) => {
    vi.useFakeTimers();
    vi.setSystemTime(now);
    vi.spyOn(api, "kubernetesIssues").mockResolvedValue({ items: [], totals: {}, broken: { total: 0, by_severity: {} }, truncated: false, sync });
    const retry = vi.fn();
    // The changes were last read at 23:59 on Nov 24, before the reader's midnight.
    const asOf = Date.parse("2026-11-24T16:59:00Z");
    mount(<TimelineCard changes={{ items: [], sync }} changesAsOf={asOf} changesError={new ApiError(status, "failed", { code })} onRetryChanges={retry} windowEnd={now} clusterId="east" onSelectView={vi.fn()} onSelectResource={vi.fn()} resourceFor={() => null} />);
    await step(500);
    const notice = document.querySelector<HTMLElement>("[data-refresh-failure]")!;
    expect(notice.textContent).toBe(`${lead}${new Date(asOf).toLocaleDateString([], { month: "short", day: "numeric" })}, ${new Date(asOf).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" })} Try again`);
    expect(notice.textContent).not.toMatch(/Couldn't refresh/);
    fireEvent.click(within(notice).getByRole("button", { name: "Try again" }));
    expect(retry).toHaveBeenCalledTimes(1);
  });
});

describe("Overview break card header at phone width", () => {
  it("gives the severity, kind and name their own wrapping line so nothing runs under the reason", async () => {
    vi.spyOn(api, "kubernetesIssues").mockResolvedValue({ items: [], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
    const node: KubernetesIssue = { ...issue, rule: "node.not_ready", root: { kind: "Node", name: "harness-evidence-node", uid: "node-uid" } };
    mount(<BreakRow issue={node} resource={resource} onSelectResource={vi.fn()} />);
    const card = await screen.findByRole("article", { name: "Node harness-evidence-node" });
    const head = card.querySelector<HTMLElement>("[data-issue-head]")!;
    const classes = head.className.split(/\s+/);
    // A full line below lg, so the group is never narrower than its pills.
    expect(classes).toEqual(expect.arrayContaining(["basis-full", "flex-wrap", "min-w-0", "lg:flex-1", "lg:basis-0"]));
    expect(classes).not.toContain("flex-1");
    for (const pill of head.querySelectorAll(".pill")) expect(pill.className.split(/\s+/)).toContain("shrink-0");
    const name = card.querySelector<HTMLElement>("[data-issue-subject]")!;
    expect(name.className.split(/\s+/)).toEqual(expect.arrayContaining(["truncate", "min-w-0", "max-w-full"]));
    expect(name.getAttribute("title")).toBe("harness-evidence-node");
    // The reason follows the head group, not beside it on the same flex line.
    expect(head.nextElementSibling?.textContent).toContain("Node not ready");
  });
});
