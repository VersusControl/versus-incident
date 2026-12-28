// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { notifyManager, QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import { BrowserRouter, useLocation } from "react-router-dom";
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, type KubernetesIssue, type KubernetesIssuePage } from "@/lib/api";
import * as apiModule from "@/lib/api";
import { KubernetesPage } from "./KubernetesPage";
import { commitRefreshIntervalMs } from "@/lib/useKubernetesCluster";
import { syncDuration } from "@/lib/kubernetesSyncHealth";
import { ToastProvider } from "@/components/Toast";

vi.mock("@/components/TopBar", () => ({ TopBar: ({ title, actions }: { title: string; actions?: React.ReactNode }) => <header><span>{title}</span>{actions}</header> }));
vi.mock("@/lib/api", async (importActual) => { const actual = await importActual<typeof import("@/lib/api")>(); return { ...actual, api: { ...actual.api, listAgentToolsets: vi.fn(), kubernetesOverview: vi.fn(), kubernetesSyncHealth: vi.fn(), kubernetesClusterSyncHealth: vi.fn(), kubernetesOverviewGraph: vi.fn(), kubernetesIssues: vi.fn(), kubernetesChanges: vi.fn(), kubernetesGraph: vi.fn(), kubernetesNamespaces: vi.fn(), kubernetesNeighborhood: vi.fn(), kubernetesCommitStream: vi.fn(), kubernetesTop: vi.fn(), kubernetesReleases: vi.fn(), kubernetesGitOpsApps: vi.fn(), kubernetesRollout: vi.fn(), kubernetesRollouts: vi.fn(), kubernetesTraffic: vi.fn(), kubernetesDiagnose: vi.fn(), kubernetesWorkloadLogs: vi.fn(), kubernetesPodLogs: vi.fn(), kubernetesUsage: vi.fn(), kubernetesWorkloads: vi.fn(), kubernetesWorkload: vi.fn(), kubernetesNodes: vi.fn(), kubernetesNodePods: vi.fn(), kubernetesSearch: vi.fn(), kubernetesEvents: vi.fn(), kubernetesDescribe: vi.fn() } }; });
// A row's subject button is named with the text it shows: the namespace (when
// there is one) and the name.
const openResource = (name: string) => new RegExp(`^Open resource (?:[^/ ]+/)?${name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}$`);

// The status as shown on a wide screen: without its screen-reader-only words
// and without the short phone label.
const shownText = (element: Element | null | undefined) => {
	if (!element) return undefined;
	const copy = element.cloneNode(true) as Element;
	copy.querySelectorAll(".sr-only, [data-sync-label-short]").forEach((node) => node.remove());
	return copy.textContent;
};
function LocationProbe() { const location = useLocation(); return <output aria-label="Current location">{location.pathname}{location.search}</output>; }
function renderPage(client = new QueryClient({ defaultOptions: { queries: { retry: false } } }), seedCatalog = true) {
	if (seedCatalog && !client.getQueryData(["kubernetes-clusters"])) client.setQueryData(["kubernetes-clusters"], { multiple: false, clusters: [] });
	// The browser router keeps window.location and the router in step, as in the app.
	window.history.replaceState(null, "", `/agent/kubernetes${window.location.search}`);
	return render(<QueryClientProvider client={client}><ToastProvider><BrowserRouter><KubernetesPage /><LocationProbe /></BrowserRouter></ToastProvider></QueryClientProvider>);
}
function renderWorkloads(client?: QueryClient) {
	const query = new URLSearchParams(window.location.search);
	query.set("view", "resources");
	window.history.replaceState(null, "", `/agent/kubernetes?${query}`);
	return renderPage(client);
}

// A deployment that has never had a connector fails both reads that could name
// it: the overview says nothing is configured, and the health report — the one
// answer a configured cluster always gives, whatever its credential is doing —
// says it too. That agreement is what the setup card is owed to.
function mockNeverConfigured() {
	const message = "Kubernetes connector is not configured";
	vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(503, message, { error: message }));
	vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(503, message, { error: message }));
}

function capacityCell(panelName: string, label: string) {
	const panel = screen.getByRole("heading", { name: panelName }).closest("section")!;
	return within(panel).getByText(label).closest("div")!;
}


// Clicks the way a browser does: outside act, so the urgent click render and
// React Router's startTransition navigation commit separately, in order.
async function browserClick(element: HTMLElement) {
	const scope = globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean };
	const previous = scope.IS_REACT_ACT_ENVIRONMENT;
	scope.IS_REACT_ACT_ENVIRONMENT = false;
	try {
		element.click();
		await new Promise((resolve) => setTimeout(resolve, 60));
	} finally {
		scope.IS_REACT_ACT_ENVIRONMENT = previous;
	}
}
// The top-bar sync status opens its details on hover, the way a reader reaches it.
async function openSyncDetails() {
	fireEvent.mouseEnter(await screen.findByRole("button", { name: /^Sync (failed|incomplete)/ }));
	return screen.getByRole("region", { name: "Sync status details" });
}

async function settle() {
	const scope = globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean };
	const previous = scope.IS_REACT_ACT_ENVIRONMENT;
	scope.IS_REACT_ACT_ENVIRONMENT = false;
	try { await new Promise((resolve) => setTimeout(resolve, 150)); } finally { scope.IS_REACT_ACT_ENVIRONMENT = previous; }
}

beforeEach(() => {
	vi.spyOn(api, "kubernetesTimeline").mockResolvedValue({ items: [], total: 0, crash_count: 0, counts: { change: 0, crash: 0, break: 0 }, since: "2026-10-23T07:00:00Z", until: "2026-10-23T08:00:00Z", gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
	vi.spyOn(api, "kubernetesRelated").mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: { state: "ready", age_s: 0, partial: false } });
	vi.spyOn(api, "kubernetesUsageHistory").mockResolvedValue({ observed_at: new Date().toISOString(), source: "capture", availability: "unavailable", samples: [], retention_seconds: 21600 });
	vi.spyOn(api, "kubernetesCrashes").mockResolvedValue({ items: [], since: "", until: "", started_at: "", retention_from: "", retention_basis: "capture", gaps: [], capture_gaps: [], coverage: {}, limitations: [], capture: { mode: "continuous", behind: false }, sync: { state: "ready", age_s: 0, partial: false } });
	vi.spyOn(api, "kubernetesWorkloadLogStream").mockImplementation(async (_kind, _namespace, _name, _uid, _options, emit) => emit({ event: "end", text: "", container: "" }));
	vi.spyOn(api, "kubernetesIssueAlerts").mockResolvedValue({ enabled: false, level: "critical", can_write: true, available: true, reason: "", links_ready: true, channels_enabled: true });
	vi.spyOn(apiModule, "createKubernetesApi").mockReturnValue(api);
	vi.spyOn(api, "kubernetesClusters").mockResolvedValue({ multiple: false, clusters: [] });
	vi.spyOn(api, "kubernetesPodLogStream").mockImplementation(async (_namespace, _pod, _options, emit) => {
		emit({ event: "end", text: "", container: "app" });
	});
	vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 2, pods: 18, running_pods: 16, namespaces: 5, active_namespaces: 5, workloads: 7, warnings: 2, usage_source: "unavailable", metrics_status: "unavailable", metrics_fresh: false, truncated: false, partial_failures: [{ resource_id: "core~v1~nodes", class: "forbidden" }] });
	// The cluster-wide sync report is the authoritative source for every view, so
	// the default fixture is a healthy one; the gate tests block it themselves.
	vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ state: "ready", partial: false, age_s: 0, kinds: { Pod: { state: "ready", observed_at: "2026-08-30T12:00:00Z", records: 18, partial: false } }, total_kinds: 1, ready_kinds: 1, failing_kinds: 0, pending_kinds: 0, truncated: false });
	vi.mocked(api.listAgentToolsets).mockResolvedValue([]);
	vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [], totals: {}, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [], gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesGraph).mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: { state: "ready", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesOverviewGraph).mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: { state: "ready", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesNamespaces).mockResolvedValue({ items: ["shop", "payments"], sync: { state: "ready", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesNeighborhood).mockResolvedValue({ nodes: [], edges: [], omitted: {}, sync: { state: "ready", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesCommitStream).mockImplementation((_onEvent, signal) => new Promise<void>((resolve) => {
		if (signal?.aborted) resolve();
		else signal?.addEventListener("abort", () => resolve(), { once: true });
	}));
	vi.mocked(api.kubernetesTop).mockResolvedValue({ items: [], total: 0, truncated: false, availability: "unavailable", fresh: false, sync: { state: "direct", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesReleases).mockResolvedValue({ items: [], truncated: false });
	vi.mocked(api.kubernetesGitOpsApps).mockResolvedValue({ items: [], available: false, reason: "GitOps APIs are not discovered", truncated: false });
	vi.mocked(api.kubernetesRollout).mockResolvedValue({ namespace: "payments", name: "checkout", phase: "Progressing", strategy: "canary", step: 2, total_steps: 5, stable_rs: "checkout-stable", canary_rs: "checkout-canary", weight: 20, message: "Waiting for analysis" });
	vi.mocked(api.kubernetesRollouts).mockResolvedValue({ items: [], available: false, reason: "Argo Rollouts API is not discovered", truncated: false });
	vi.mocked(api.kubernetesTraffic).mockResolvedValue({ available: false, reason: "No flow source connected", window: "15m", unmapped: 0, truncated: false });
	vi.mocked(api.kubernetesDiagnose).mockResolvedValue({ workload: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "api", truncated: false }, warning_events: [], changes: [], neighborhood: { nodes: [], edges: [], omitted: {}, sync: { state: "ready", age_s: 0, partial: false } }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
	vi.mocked(api.kubernetesWorkloadLogs).mockResolvedValue({ pods: [], lines: [], truncated: false });
	vi.mocked(api.kubernetesPodLogs).mockResolvedValue({ cluster_id: "production", namespace: "default", pod: "api", container: "api", previous: false, since_seconds: 0, tail_lines: 200, text: "", truncated: false });
	vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:00:00Z", availability: "unavailable", fresh: false, truncated: false });
	vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [], counts: {}, truncated: false });
	vi.mocked(api.kubernetesWorkload).mockResolvedValue({ resource_id: "core~v1~pods", kind: "Pod", namespace: "default", name: "api", truncated: false });
	vi.mocked(api.kubernetesNodes).mockResolvedValue({ items: [{ resource_id: "core~v1~nodes", kind: "Node", name: "node-a", conditions: [{ type: "Ready", status: "True" }], summary: { allocatable_cpu: "4", allocatable_memory: "8Gi" } }], truncated: false });
	vi.mocked(api.kubernetesNodePods).mockResolvedValue({ items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "default", name: "api", summary: { phase: "Running", restart_count: 1, node: "node-a" } }], truncated: false });
	vi.mocked(api.kubernetesSearch).mockResolvedValue({ items: [], truncated: false });
	vi.mocked(api.kubernetesEvents).mockResolvedValue({ items: [], truncated: false });
	vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "core~v1~pods", kind: "Pod", namespace: "default", name: "api" } });
});
afterEach(() => { cleanup(); vi.clearAllMocks(); vi.useRealTimers(); window.history.replaceState(null, "", "/"); });

describe("KubernetesPage", () => {
	it.each(["Overview", "Issues", "Timeline"])("opens the pinned occurrence from %s without a cross-component render update", async (entrypoint) => {
		const errors = vi.spyOn(console, "error");
		const sync = { state: "ready", age_s: 0, partial: false };
		const center = new Date(Date.now() - 300_000).toISOString().replace(/\.\d{3}Z$/, ".123456789Z");
		const selected: KubernetesIssue = {
			root: { kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid" },
			occurrence_id: "pinned-old", rule: "pod.crash_loop", severity: "critical", count: 1, broken: false, broke_at: center,
		};
		const newer = { ...selected, occurrence_id: "newer", broke_at: new Date().toISOString() };
		vi.mocked(api.kubernetesIssues).mockImplementation(async (options) => ({
			items: [options?.context === "persisted" ? newer : selected], totals: { critical: 1 }, broken: { total: 1 }, sync,
			...(options?.context === "persisted" ? { selected_occurrence: selected, selection_status: "resolved" as const, root_context: { root: selected.root, occurrence: newer, retained: true } } : {}),
		}));
		vi.mocked(api.kubernetesTimeline).mockResolvedValue({
			items: [{ type: "break", id: selected.occurrence_id!, at: center, issue: selected }],
			total: 1, crash_count: 0, counts: { change: 0, crash: 0, break: 1 }, since: center, until: new Date().toISOString(), gaps: [], sync,
		});
		const logs = vi.spyOn(api, "kubernetesBreakLogs").mockImplementation(async (options) => ({
			window: { from: options.since, to: options.until }, pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 },
			rate: [], patterns: [], sources: [], coverage: { state: "complete", gaps: [], reason: "", tip: false },
		}));
		try {
			renderPage();
			await screen.findByRole("button", { name: "Timeline for checkout" });
			if (entrypoint !== "Overview") {
				await browserClick(screen.getByRole("tab", { name: entrypoint, exact: true }));
			}
			await browserClick(entrypoint === "Timeline"
				? await screen.findByRole("link", { name: "Open break details", exact: true })
				: await screen.findByRole("button", { name: "Timeline for checkout" }));
			await screen.findByRole("region", { name: "Timeline lane checkout" });
			await screen.findByRole("region", { name: "Logs at break", exact: true });
			const query = new URLSearchParams(window.location.search);
			expect(query.get("center")).toBe(center);
			expect(query.get("occurrence_id")).toBe("pinned-old");
			expect(api.kubernetesIssues).toHaveBeenCalledWith(expect.objectContaining({ context: "persisted", center, occurrence_id: "pinned-old" }), expect.anything());
			expect(screen.getByRole("slider", { name: "Log window start" })).toBeTruthy();
			await settle();
			expect(errors.mock.calls.filter(args => args.some(value => String(value).includes("Cannot update a component")))).toEqual([]);
		} finally {
			logs.mockRestore();
			errors.mockRestore();
		}
	});

	it("defers cache snapshot notifications and retires queued callbacks on unsubscribe", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const batches = vi.spyOn(notifyManager, "batchCalls");
		const reads = vi.spyOn(client, "getQueryData");
		const { unmount } = renderPage(client);
		await screen.findByRole("region", { name: "Cluster health" });
		await settle();
		vi.useFakeTimers();
		try {
			const snapshotReads = () => reads.mock.calls.filter(([key]) => key.includes("kubernetes-changes") && key.includes("overview")).length;
			const before = snapshotReads();
			// Even unrelated cache events reach this subscriber; never notify
			// React synchronously while another component constructs its query.
			client.setQueryData(["unrelated-notification"], 1);
			expect(snapshotReads()).toBe(before);
			expect(batches).toHaveBeenCalled();
			await act(async () => { await vi.advanceTimersByTimeAsync(1); });
			expect(snapshotReads()).toBeGreaterThan(before);
			const queued = batches.mock.calls.at(-1)![0];
			client.setQueryData(["unrelated-notification"], 2);
			unmount();
			reads.mockClear();
			// Exercise both an already queued notification and a stale retained
			// callback: unsubscription must make the callback itself inert.
			queued();
			await act(async () => { await vi.advanceTimersByTimeAsync(1); });
			expect(snapshotReads()).toBe(0);
		} finally {
			unmount();
			reads.mockRestore();
			batches.mockRestore();
			vi.useRealTimers();
		}
	});

	it("keeps mixed workload actions and the header in the same scrollbar width context", async () => {
		const kinds = ["Deployment", "CronJob", "Pod", "ConfigMap"];
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: kinds.map(kind => ({
			resource_id: kind === "ConfigMap" ? "core~v1~configmaps" : kind === "Pod" ? "core~v1~pods" : kind === "CronJob" ? "batch~v1~cronjobs" : "apps~v1~deployments",
			kind, namespace: "shop", name: `${kind}-${"long-name-".repeat(20)}`,
		})), counts: { Deployment: 1, CronJob: 1, Pod: 1, ConfigMap: 1 }, truncated: false });
		renderWorkloads();
		const inventory = await screen.findByRole("region", { name: "Workloads" });
		const rows = await within(inventory).findAllByRole("listitem");
		expect(rows).toHaveLength(4);
		const header = inventory.querySelector(".kubernetes-workload-head")!;
		expect(header.parentElement).toBe(rows[0].parentElement);
		expect(header.classList.contains("kubernetes-workload-shell")).toBe(true);
		for (const row of rows) {
			expect(row.classList.contains("kubernetes-workload-shell")).toBe(true);
			expect(row.children).toHaveLength(2);
			expect(row.children[0].tagName).toBe("BUTTON");
			expect(row.children[0].querySelector("button")).toBeNull();
			expect(row.children[1].className).toBe(rows[0].children[1].className);
		}
		expect(within(rows[3]).queryByRole("button", { name: /Logs/ })).toBeNull();
		expect(within(rows[1]).queryByRole("button", { name: /Logs/ })).toBeNull();
		for (const row of [rows[0], rows[2]]) expect(within(row).getByRole("button", { name: /Logs/ }).parentElement).toBe(row.children[1]);
	});

	it("does not manufacture numeric kind badges without a scoped publication or borrow rows for a new filter", async () => {
		let finish!: (value: Awaited<ReturnType<typeof api.kubernetesWorkloads>>) => void;
		vi.mocked(api.kubernetesWorkloads).mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
		renderWorkloads();
		const inventory = await screen.findByRole("region", { name: "Workloads" });
		expect(within(inventory).getByText("Loading resources")).toBeTruthy();
		const tabs = within(inventory).getByRole("tablist", { name: "Workload kind" });
		expect(tabs.querySelectorAll(".tabular-nums")).toHaveLength(0);
		await act(async () => { finish({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "committed-row" }], counts: { Deployment: 1 }, truncated: false }); });
		await within(inventory).findByText("committed-row");
		vi.mocked(api.kubernetesWorkloads).mockReturnValueOnce(new Promise(() => {}));
		fireEvent.click(within(tabs).getByRole("tab", { name: "CronJob" }));
		expect(within(inventory).queryByText("committed-row")).toBeNull();
		expect(tabs.querySelectorAll(".tabular-nums")).toHaveLength(0);
	});
	it("does not present denied workload counts as zero or an aggregate total", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "authorized-deployment" }],
			counts: { Deployment: 1, Pod: 0 }, truncated: false, partial_failures: [{ resource_id: "core~v1~pods", class: "forbidden" }] });
		renderWorkloads();
		await screen.findByText("authorized-deployment");
		const inventory = screen.getByRole("region", { name: "Workloads" });
		const tabs = within(inventory).getByRole("tablist", { name: "Workload kind" });
		expect(within(tabs).getByRole("tab", { name: "Pod" }).querySelector(".tabular-nums")).toBeNull();
		expect(within(tabs).getByRole("tab", { name: "All" }).querySelector(".tabular-nums")).toBeNull();
		expect(within(tabs).getByRole("tab", { name: "Deployment" }).textContent).toContain("1");
		expect(within(inventory).getByText("Count unavailable")).toBeTruthy();
	});
	it("shows committed first-time timeout rows with omitted counts unknown and observed zero known", async () => {
		const observed = "2026-08-30T12:00:00Z";
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ state: "error", partial: true, age_s: 18,
			first_ready_at: observed, total_kinds: 6, ready_kinds: 5, failing_kinds: 1, pending_kinds: 0, truncated: false,
			kinds: { CronJob: { state: "error", records: 0, partial: true, error: "timeout" } }, unreadable: [] });
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "committed-timeout-row" }],
			counts: { Deployment: 1, StatefulSet: 0, DaemonSet: 0, Job: 0, Pod: 0 }, truncated: false,
			sync: { state: "error", partial: true, age_s: 18, pending: null, pending_kinds: 0 },
			partial_failures: [{ resource_id: "batch~v1~cronjobs", class: "timeout" }] });
		renderWorkloads();
		await screen.findByText("committed-timeout-row");
		const inventory = screen.getByRole("region", { name: "Workloads" });
		const tabs = within(inventory).getByRole("tablist", { name: "Workload kind" });
		for (const kind of ["CronJob", "All"]) expect(within(tabs).getByRole("tab", { name: kind }).querySelector(".tabular-nums")).toBeNull();
		expect(within(tabs).getByRole("tab", { name: "Deployment" }).querySelector(".tabular-nums")?.textContent).toBe("1");
		expect(within(tabs).getByRole("tab", { name: "Job" }).querySelector(".tabular-nums")?.textContent).toBe("0");
		expect(within(inventory).getByText("Count unavailable")).toBeTruthy();
		expect(within(inventory).queryByText(/^\d+ total$/)).toBeNull();
	});
	it("recovers a typed expired inventory cursor explicitly without showing first-page rows under the later page", async () => {
		let replacement = false;
		vi.mocked(api.kubernetesWorkloads).mockImplementation(async options => {
			if (options?.cursor) throw new ApiError(400, "Invalid query");
			return { items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: replacement ? "replacement-page-one" : "old-page-one" }],
				counts: { Deployment: 21 }, next: "expired-cursor", truncated: true };
		});
		renderWorkloads();
		await screen.findByText("old-page-one");
		const inventory = screen.getByRole("region", { name: "Workloads" });
		fireEvent.click(within(inventory).getByRole("button", { name: "Next page" }));
		const restart = await within(inventory).findByRole("button", { name: "Back to the first page" });
		expect(within(inventory).queryByText("old-page-one")).toBeNull();
		expect(within(inventory).queryByText("No workloads in this scope.")).toBeNull();
		expect(within(inventory).queryByText("0 total")).toBeNull();
		replacement = true;
		fireEvent.click(restart);
		await within(inventory).findByText("replacement-page-one");
		expect(within(inventory).getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(true);
		expect(vi.mocked(api.kubernetesWorkloads).mock.calls.at(-1)?.[0].cursor).toBeUndefined();
	});
	describe("a page link the server refuses as expired", () => {
		const expired = () => new ApiError(400, "Inventory generation changed", { code: "cursor_expired", error: "Inventory generation changed" });
		const node = (name: string) => ({ resource_id: "core~v1~nodes", kind: "Node", name, conditions: [{ type: "Ready", status: "True" }] });
		// Opens page 2 of a list whose page 2 link the server refuses, and checks
		// the list is back on a fresh page 1 with no error and no repeated read.
		async function pageForwardAndBack(list: { region: () => HTMLElement; row: (name: string) => Promise<HTMLElement>; fault: RegExp; cursorCalls: () => number }, firstRow: string, replacementRow: string, flip: () => void) {
			await list.row(firstRow);
			flip();
			fireEvent.click(within(list.region()).getByRole("button", { name: "Next page" }));
			await list.row(replacementRow);
			// Page 1 sends no cursor, so the list settles there instead of asking again.
			await new Promise(resolve => setTimeout(resolve, 50));
			expect(list.cursorCalls()).toBe(1);
			expect(within(list.region()).getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(true);
			expect(within(list.region()).queryByText(list.fault)).toBeNull();
		}
		const byText = (name: string) => screen.findByText(name, undefined, { timeout: 3000 });

		it("returns Workloads to page 1 without an error or a restart prompt", async () => {
			let replacement = false;
			vi.mocked(api.kubernetesWorkloads).mockImplementation(async options => {
				if (options?.cursor) throw expired();
				return { items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: replacement ? "replacement-page-one" : "old-page-one" }],
					counts: { Deployment: 21 }, next: "20", total: 21, limit: 20, truncated: true };
			});
			renderWorkloads();
			await pageForwardAndBack({ region: () => screen.getByRole("region", { name: "Workloads" }), row: byText, fault: /refresh is unavailable|expired|Restart/,
				cursorCalls: () => vi.mocked(api.kubernetesWorkloads).mock.calls.filter(([options]) => options?.cursor).length }, "old-page-one", "replacement-page-one", () => { replacement = true; });
		});

		it("keeps Workloads rows on screen with a notice when a background refresh finds the list changed", async () => {
			const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
			let mode: "ok" | "expired" | "refreshed" = "ok";
			vi.mocked(api.kubernetesWorkloads).mockImplementation(async options => {
				const row = (name: string) => ({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name });
				if (!options?.cursor) return { items: [row("page-one")], counts: { Deployment: 40 }, next: "20", total: 40, limit: 20, truncated: false };
				if (mode === "expired") throw expired();
				return { items: [row(mode === "refreshed" ? "page-two-refreshed" : "page-two")], counts: { Deployment: 40 }, total: 40, limit: 20, truncated: false };
			});
			renderWorkloads(client);
			await screen.findByText("page-one");
			const inventory = screen.getByRole("region", { name: "Workloads" });
			fireEvent.click(within(inventory).getByRole("button", { name: "Next page" }));
			await within(inventory).findByText("page-two");
			const cursorCalls = () => vi.mocked(api.kubernetesWorkloads).mock.calls.filter(([options]) => options?.cursor).length;
			const before = cursorCalls();

			mode = "expired";
			await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-workloads"] }); });
			const notice = await within(inventory).findByText("This list changed since this page loaded.");
			expect(notice.getAttribute("role")).toBe("status");
			expect(notice.className).not.toMatch(/sev-/);
			expect(within(inventory).getByText("page-two")).toBeTruthy();
			expect(within(inventory).getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(false);
			expect(within(inventory).queryByText(/refresh is unavailable|expired|Restart/)).toBeNull();
			await new Promise(resolve => setTimeout(resolve, 50));
			expect(cursorCalls()).toBe(before + 1);

			// The next successful load clears the notice.
			mode = "refreshed";
			await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-workloads"] }); });
			await within(inventory).findByText("page-two-refreshed");
			expect(within(inventory).queryByText("This list changed since this page loaded.")).toBeNull();

			// The notice's action goes back to page 1.
			mode = "expired";
			await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-workloads"] }); });
			fireEvent.click(await within(inventory).findByRole("button", { name: "Back to page 1" }));
			await within(inventory).findByText("page-one");
			expect(within(inventory).getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(true);
			expect(within(inventory).queryByText("This list changed since this page loaded.")).toBeNull();

			// Returning to a page is a new request, so a refusal then resets.
			fireEvent.click(within(inventory).getByRole("button", { name: "Next page" }));
			await waitFor(() => expect(within(inventory).getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(true));
			await new Promise(resolve => setTimeout(resolve, 50));
			expect(within(inventory).getByText("page-one")).toBeTruthy();
			expect(within(inventory).queryByText("This list changed since this page loaded.")).toBeNull();
		});

		it("keeps Issues rows on screen with a notice when a background refresh finds the list changed", async () => {
			window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
			const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
			let mode: "ok" | "expired" | "refreshed" = "ok";
			vi.mocked(api.kubernetesIssues).mockImplementation(async options => {
				const page = (name: string, next?: string) => ({ items: [{ root: { kind: "Deployment", name, namespace: "shop", uid: name }, rule: "pod.crash_loop", severity: "critical", count: 1, broken: true, broke_at: "2026-10-17T12:00:00Z" }],
					totals: { critical: 40 }, total: 40, limit: 20, next, truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
				if (!options?.cursor) return page("issue-page-one", "20");
				if (mode === "expired") throw expired();
				return page(mode === "refreshed" ? "issue-page-two-refreshed" : "issue-page-two");
			});
			renderPage(client);
			await screen.findByRole("button", { name: openResource("issue-page-one") }, { timeout: 3000 });
			const issues = screen.getByRole("region", { name: "Kubernetes issues" });
			fireEvent.click(within(issues).getByRole("button", { name: "Next page" }));
			await within(issues).findByRole("button", { name: openResource("issue-page-two") });

			mode = "expired";
			await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-issues"] }); });
			await within(issues).findByText("This list changed since this page loaded.");
			expect(within(issues).getByRole("button", { name: openResource("issue-page-two") })).toBeTruthy();
			expect(within(issues).queryByText("Could not load the issues.")).toBeNull();
			expect(within(issues).getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(false);

			mode = "refreshed";
			await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-issues"] }); });
			await within(issues).findByRole("button", { name: openResource("issue-page-two-refreshed") });
			expect(within(issues).queryByText("This list changed since this page loaded.")).toBeNull();
		});

		it("keeps the notice, and shows no error, while a later background refresh is in flight", async () => {
			window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
			const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
			let mode: "ok" | "expired" | "held" = "ok";
			let release: (() => void) | undefined;
			const page = (name: string, next?: string) => ({ items: [{ root: { kind: "Deployment", name, namespace: "shop", uid: name }, rule: "pod.crash_loop", severity: "critical", count: 1, broken: true, broke_at: "2026-10-17T12:00:00Z" }],
				totals: { critical: 40 }, total: 40, limit: 20, next, truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
			vi.mocked(api.kubernetesIssues).mockImplementation(async options => {
				if (!options?.cursor) return page("issue-page-one", "20");
				if (mode === "expired") throw expired();
				if (mode === "held") {
					await new Promise<void>(resolve => { release = resolve; });
					return page("issue-page-two-refreshed");
				}
				return page("issue-page-two");
			});
			renderPage(client);
			await screen.findByRole("button", { name: openResource("issue-page-one") }, { timeout: 3000 });
			const issues = screen.getByRole("region", { name: "Kubernetes issues" });
			fireEvent.click(within(issues).getByRole("button", { name: "Next page" }));
			await within(issues).findByRole("button", { name: openResource("issue-page-two") });
			mode = "expired";
			await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-issues"] }); });
			await within(issues).findByText("This list changed since this page loaded.");

			// The second background refresh is held open.
			mode = "held";
			await act(async () => { void client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-issues"] }); });
			await waitFor(() => expect(release).toBeDefined());
			await waitFor(() => expect(client.isFetching({ queryKey: ["kubernetes", "_", "kubernetes-issues"] })).toBeGreaterThan(0));
			expect(within(issues).getByText("This list changed since this page loaded.")).toBeTruthy();
			expect(within(issues).getByRole("button", { name: openResource("issue-page-two") })).toBeTruthy();
			expect(within(issues).queryByText("Could not load the issues.")).toBeNull();
			expect(within(issues).queryByText("unavailable")).toBeNull();
			expect(within(issues).getByRole("button", { name: "Prev page" }).hasAttribute("disabled")).toBe(false);

			await act(async () => { release?.(); });
			await within(issues).findByRole("button", { name: openResource("issue-page-two-refreshed") });
			expect(within(issues).queryByText("This list changed since this page loaded.")).toBeNull();
		});

		it("keeps the Workloads notice without a restart prompt while a later background refresh is in flight", async () => {
			const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
			let mode: "ok" | "expired" | "held" = "ok";
			let release: (() => void) | undefined;
			const row = (name: string) => ({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name });
			vi.mocked(api.kubernetesWorkloads).mockImplementation(async options => {
				if (!options?.cursor) return { items: [row("page-one")], counts: { Deployment: 40 }, next: "20", total: 40, limit: 20, truncated: false };
				if (mode === "expired") throw expired();
				if (mode === "held") await new Promise<void>(resolve => { release = resolve; });
				return { items: [row(mode === "held" ? "page-two-refreshed" : "page-two")], counts: { Deployment: 40 }, total: 40, limit: 20, truncated: false };
			});
			renderWorkloads(client);
			await screen.findByText("page-one");
			const inventory = screen.getByRole("region", { name: "Workloads" });
			fireEvent.click(within(inventory).getByRole("button", { name: "Next page" }));
			await within(inventory).findByText("page-two");
			mode = "expired";
			await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-workloads"] }); });
			await within(inventory).findByText("This list changed since this page loaded.");

			mode = "held";
			await act(async () => { void client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-workloads"] }); });
			await waitFor(() => expect(release).toBeDefined());
			expect(within(inventory).getByText("This list changed since this page loaded.")).toBeTruthy();
			expect(within(inventory).getByText("page-two")).toBeTruthy();
			expect(within(inventory).queryByText(/This list changed since you opened it|Back to the first page|Could not load the resources/)).toBeNull();

			await act(async () => { release?.(); });
			await within(inventory).findByText("page-two-refreshed");
			expect(within(inventory).queryByText("This list changed since this page loaded.")).toBeNull();
		});

		it("keeps the restart prompt for a refused page that is not an expired link", async () => {
			vi.mocked(api.kubernetesWorkloads).mockImplementation(async options => {
				if (options?.cursor) throw new ApiError(400, "Invalid query", { code: "invalid_arguments", error: "Invalid query" });
				return { items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "old-page-one" }],
					counts: { Deployment: 21 }, next: "20", truncated: true };
			});
			renderWorkloads();
			await screen.findByText("old-page-one");
			const inventory = screen.getByRole("region", { name: "Workloads" });
			fireEvent.click(within(inventory).getByRole("button", { name: "Next page" }));
			expect(await within(inventory).findByRole("button", { name: "Back to the first page" })).toBeTruthy();
		});

		it("returns Issues to page 1 without an error", async () => {
			window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
			let replacement = false;
			vi.mocked(api.kubernetesIssues).mockImplementation(async options => {
				if (options?.cursor) throw expired();
				const name = replacement ? "replacement-issue" : "old-issue";
				return { items: [{ root: { kind: "Deployment", name, namespace: "shop", uid: name }, rule: "pod.crash_loop", severity: "critical", count: 1, broken: true, broke_at: "2026-10-17T12:00:00Z" }],
					totals: { critical: 21 }, total: 21, limit: 20, next: "20", truncated: false, sync: { state: "ready", age_s: 0, partial: false } };
			});
			renderPage();
			await pageForwardAndBack({ region: () => screen.getByRole("region", { name: "Kubernetes issues" }), row: name => screen.findByRole("button", { name: openResource(name) }, { timeout: 3000 }), fault: /Could not load the issues/,
				cursorCalls: () => vi.mocked(api.kubernetesIssues).mock.calls.filter(([options]) => options?.cursor).length }, "old-issue", "replacement-issue", () => { replacement = true; });
		});

		it("returns Nodes to page 1 without an error", async () => {
			window.history.replaceState(null, "", "/agent/kubernetes?view=nodes");
			let replacement = false;
			vi.mocked(api.kubernetesNodes).mockImplementation(async cursor => {
				if (cursor) throw expired();
				return { items: [node(replacement ? "node-new" : "node-old")], continue: "1", total: 2, limit: 1, truncated: false };
			});
			renderPage();
			await pageForwardAndBack({ region: () => document.body, row: byText, fault: /Could not load the Nodes/,
				cursorCalls: () => vi.mocked(api.kubernetesNodes).mock.calls.filter(([cursor]) => cursor).length }, "node-old", "node-new", () => { replacement = true; });
		});

		it("returns Helm releases to page 1 without an error", async () => {
			window.history.replaceState(null, "", "/agent/kubernetes?view=releases");
			let replacement = false;
			vi.mocked(api.kubernetesReleases).mockImplementation(async options => {
				if (options?.cursor) throw expired();
				return { items: [{ namespace: "shop", name: replacement ? "new-release" : "old-release", current: { revision: 1, status: "deployed" }, history: [], health: "Healthy" }], next: "20", total: 21, limit: 20, truncated: false };
			});
			renderPage();
			await pageForwardAndBack({ region: () => screen.getByRole("region", { name: "Helm releases" }), row: byText, fault: /Could not load the releases/,
				cursorCalls: () => vi.mocked(api.kubernetesReleases).mock.calls.filter(([options]) => options?.cursor).length }, "old-release", "new-release", () => { replacement = true; });
		});

		it("returns GitOps applications to page 1 without an error", async () => {
			window.history.replaceState(null, "", "/agent/kubernetes?view=gitops");
			let replacement = false;
			vi.mocked(api.kubernetesGitOpsApps).mockImplementation(async options => {
				if (options?.cursor) throw expired();
				return { items: [{ tool: "argocd", kind: "Application", namespace: "argocd", name: replacement ? "new-app" : "old-app", sync: "Synced", health: "Healthy", revision: "abc" }], available: true, next: "20", total: 21, limit: 20, truncated: false };
			});
			renderPage();
			await pageForwardAndBack({ region: () => screen.getByRole("region", { name: "GitOps applications" }), row: byText, fault: /Could not load the GitOps applications/,
				cursorCalls: () => vi.mocked(api.kubernetesGitOpsApps).mock.calls.filter(([options]) => options?.cursor).length }, "old-app", "new-app", () => { replacement = true; });
			expect(within(screen.getByRole("region", { name: "GitOps applications" })).getByText("Argo CD")).toBeTruthy();
		});
	});
	it("follows the coverage tip router link into the cluster settings without reloading", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=timeline&root_uid=root&namespace=shop");
		const retained: KubernetesIssue = { root: { kind: "Deployment", name: "checkout", namespace: "shop", uid: "root" }, rule: "pod.crash_loop", severity: "critical", count: 1, broken: true, broke_at: "2026-10-17T12:00:00Z" };
		vi.mocked(api.kubernetesIssues).mockImplementation(async options => ({ items: options?.context === "persisted" ? [] : [retained], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false }, ...(options?.context === "persisted" ? { selected_occurrence: retained, selection_status: "resolved" as const, root_context: { root: retained.root, occurrence: retained, retained: true as const } } : {}) }));
		vi.spyOn(api, "kubernetesBreakLogs").mockResolvedValue({ window: { from: "2026-10-17T11:55:00Z", to: "2026-10-17T12:02:00Z" }, pods: [], lines: [], markers: [], counts: { all: 0, errors: 0, warnings: 0 }, rate: [], patterns: [], sources: [], coverage: { state: "none", tip: true, reason: "pod_deleted", gaps: [] } });
		const fields = { namespace: "namespace", pod: "pod", container: "container" };
		vi.spyOn(api, "kubernetesAgentSettings").mockResolvedValue({ learning: { logs: false, metrics: false, traces: false, scope: { include: [], exclude: [] } }, break_logs: { linked_source: "", fields: { loki: fields, elasticsearch: fields, cloudwatchlogs: fields, graylog: fields, splunk: fields, signoz: fields } }, can_write: false, linked_source_missing: false, sources: [], detected: { workloads: 1, namespaces: 1, metrics_server: false, traces: null } });
		renderPage();
		// Overview, the break and its logs load in sequence; allow for a busy worker.
		await screen.findByRole("region", { name: "Logs at break" }, { timeout: 5000 });
		fireEvent.click(await screen.findByRole("button", { name: "Why some logs are missing" }, { timeout: 5000 }));
		fireEvent.click(screen.getByRole("link", { name: "Link a source in cluster settings" }));
		await screen.findByRole("region", { name: "Log capture at break" });
		expect(screen.getByRole("tab", { name: "Cluster settings" }).getAttribute("aria-selected")).toBe("true");
	});
	it("aggregates Overview inventory, history and issue reasons into one top-bar marker", async () => {
		vi.mocked(api.kubernetesIssues).mockResolvedValue({
			items: [{ root: { kind: "Deployment", namespace: "shop", name: "checkout", uid: "root" }, rule: "pod.crash_loop", severity: "critical", count: 1, broken: true,
				gaps: [{ from: "2026-10-23T07:00:00Z", to: "2026-10-23T07:01:00Z" }], untracked: ["Secret", "ConfigMap"],
				evidence: { partial: true, warning_events: 0, from: "2026-10-23T07:00:00Z", to: "2026-10-23T08:00:00Z" } }],
			totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false },
		});
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [], gaps: [{ from: "2026-10-23T07:00:00Z", to: "2026-10-23T07:01:00Z" }], sync: { state: "stale", age_s: 400, partial: true } });
		renderPage();
		await screen.findByRole("region", { name: "Break timeline" });
		await waitFor(() => expect(api.kubernetesChanges).toHaveBeenCalled());
		expect(screen.getAllByRole("button", { name: "Incomplete data" })).toHaveLength(1);
		fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
		const details = screen.getByRole("region", { name: "Resource coverage details" });
		for (const reason of ["Node is not readable with this connector's permissions.", "Changes are missing for part of this time range", "Secret history is not tracked", "ConfigMap history is not tracked", "Some crash details could not be saved", "Change activity is stale."]) expect(details.textContent).toContain(reason);
		expect(within(details).getAllByRole("listitem").length).toBeGreaterThan(3);
	});
	it("opens aggregate workload logs directly in the resource drawer without a coverage header", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=timeline&r=apps~v1~deployments/shop/checkout&tab=logs");
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid" } });
		vi.mocked(api.kubernetesWorkloadLogStream).mockImplementation(async (_kind, _namespace, _name, _uid, _options, emit) => {
			emit({ event: "line", text: "workload log line", container: "api", pod: "api-old", pod_uid: "pod-uid", source_id: "source", cursor: "cursor" });
			emit({ event: "end", text: "", container: "" });
		});
		renderPage();
		await screen.findByText("workload log line");
		expect(api.kubernetesWorkloadLogStream).toHaveBeenCalledWith("Deployment", "shop", "checkout", "checkout-uid", expect.objectContaining({ previous: false, tail_lines: 200 }), expect.any(Function), expect.any(AbortSignal));
		expect(screen.queryByText(/Some data is missing|Omitted pods|Snapshot read/)).toBeNull();
		expect(api.kubernetesWorkloadLogs).not.toHaveBeenCalled();
		fireEvent.click(screen.getByLabelText("Previous logs"));
		await waitFor(() => expect(api.kubernetesWorkloadLogStream).toHaveBeenLastCalledWith("Deployment", "shop", "checkout", "checkout-uid", expect.objectContaining({ previous: true }), expect.any(Function), expect.any(AbortSignal)));
	});
	it("opens the Logs tab from a row before the describe call answers and only for log-capable kinds", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [
			{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" },
			{ resource_id: "v1~configmaps", kind: "ConfigMap", namespace: "default", name: "settings" },
		], truncated: false });
		// Describe never answers, so nothing can come from it.
		vi.mocked(api.kubernetesDescribe).mockImplementation(() => new Promise(() => undefined));
		vi.mocked(api.kubernetesWorkloadLogStream).mockImplementation(async () => undefined);
		renderWorkloads();
		const logs = await screen.findByRole("button", { name: "Logs for checkout" });
		expect(screen.queryByRole("button", { name: "Logs for settings" })).toBeNull();
		fireEvent.click(logs);
		const output = await screen.findByLabelText("Workload log output");
		expect(output.textContent).toBe("Waiting for the first log line…");
		expect(within(screen.getByRole("tablist", { name: "Resource detail views" })).getByRole("tab", { name: "Logs" }).getAttribute("aria-selected")).toBe("true");
		// The row's own tab never opened, and the stream waits for the list-row identity.
		expect(api.kubernetesWorkloadLogStream).toHaveBeenCalledWith("Deployment", "default", "checkout", "checkout-uid", expect.objectContaining({ tail_lines: 200 }), expect.any(Function), expect.any(AbortSignal));
	});

	it("serves the container selector of a Pod opened from a row from the described resource", async () => {
		const longContainer = "payments-checkout-orchestrator-primary-runtime-container-v2026x";
		// The list projection carries the phase and node but no container summary,
		// which is why the row path used to open the Logs tab with no containers.
		vi.mocked(api.kubernetesNodePods).mockResolvedValue({ items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "payments", name: "long-container-pod", summary: { phase: "Running", restart_count: 0, node: "node-a" } }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "core~v1~pods", kind: "Pod", namespace: "payments", name: "long-container-pod", uid: "long-container-uid", summary: { phase: "Running", log_containers: [{ name: longContainer, type: "regular" }], main_container: longContainer } } });
		vi.mocked(api.kubernetesPodLogStream).mockImplementation(async () => undefined);
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		const nodes = await screen.findByRole("region", { name: "Nodes" });
		fireEvent.click(await within(nodes).findByRole("button", { name: "View pods on node-a" }));
		const row = (await screen.findByText("long-container-pod")).closest('[role="listitem"]') as HTMLElement;
		fireEvent.click(within(row).getByRole("button", { name: "Logs for long-container-pod" }));
		const select = (await screen.findByLabelText("Log container")) as HTMLSelectElement;
		await waitFor(() => expect([...select.options].map((option) => option.value)).toEqual([longContainer]));
		// The read opens on the described main container, so that is the selection.
		await waitFor(() => expect(select.value).toBe(longContainer));
		expect(api.kubernetesPodLogStream).toHaveBeenCalledWith("payments", "long-container-pod", expect.objectContaining({ container: longContainer }), expect.any(Function), expect.any(AbortSignal));
	});

	it("marks the open drawer without narrowing the list it covers", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false });
		// Describe never answers: the drawer opens from the row identity alone.
		vi.mocked(api.kubernetesDescribe).mockImplementation(() => new Promise(() => undefined));
		vi.mocked(api.kubernetesWorkloadLogStream).mockImplementation(async () => undefined);
		renderWorkloads();
		const pane = (await screen.findByRole("region", { name: "Workloads" })).closest(".kubernetes-explorer-content") as HTMLElement;
		// Nothing covers the list yet, so the pane keeps the whole width.
		expect(pane.getAttribute("data-drawer")).toBeNull();
		fireEvent.click(await screen.findByRole("button", { name: "Logs for checkout" }));
		await screen.findByLabelText("Workload log output");
		// The drawer is a fixed overlay: the list keeps the width it was laid out
		// for, and the marker records that something covers it. No width is
		// reserved, so no column or scrollbar moves.
		expect(pane.getAttribute("data-drawer")).toBe("open");
		expect(pane.getAttribute("style")).toBeNull();
		expect(pane.className).not.toContain("pr-");
		fireEvent.click(screen.getByRole("button", { name: "Close panel" }));
		await waitFor(() => expect(pane.getAttribute("data-drawer")).toBeNull());
	});

	it("keeps the row's Pod instance when the same name comes back with a new uid", async () => {
		vi.mocked(api.kubernetesNodePods).mockResolvedValue({ items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "payments", name: "checkout-7d9", uid: "deleted-instance", summary: { phase: "Running", restart_count: 0, node: "node-a" } }], truncated: false });
		// The row still holds the instance that was deleted; describe answers for
		// the Pod that took the same name after it.
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "core~v1~pods", kind: "Pod", namespace: "payments", name: "checkout-7d9", uid: "replacement-instance", summary: { phase: "Running", log_containers: [{ name: "replacement", type: "regular" }], main_container: "replacement" } } });
		vi.mocked(api.kubernetesPodLogStream).mockImplementation(async () => undefined);
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		const nodes = await screen.findByRole("region", { name: "Nodes" });
		fireEvent.click(await within(nodes).findByRole("button", { name: "View pods on node-a" }));
		const row = (await screen.findByText("checkout-7d9")).closest('[role="listitem"]') as HTMLElement;
		fireEvent.click(within(row).getByRole("button", { name: "Logs for checkout-7d9" }));
		await screen.findByLabelText("Pod logs");
		await waitFor(() => expect(api.kubernetesDescribe).toHaveBeenCalled());
		await settle();
		// The replacement's container is not evidence about the row's instance.
		expect(vi.mocked(api.kubernetesPodLogStream).mock.calls.every((call) => call[2].container === "")).toBe(true);
		expect(screen.queryByRole("button", { name: "replacement" })).toBeNull();
	});

	it("names a workload row by the cells it shows and keeps the header and selected count readable", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [
			{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid", conditions: [{ type: "Ready", status: "False", reason: "MinimumReplicasUnavailable" }] },
			{ resource_id: "rbac.authorization.k8s.io~v1~clusterroles", kind: "ClusterRole", namespace: "", name: "viewer", uid: "viewer-uid" },
		], counts: { Deployment: 1, ClusterRole: 1 }, truncated: false });
		renderWorkloads();
		const workloads = await screen.findByRole("region", { name: "Workloads" });
		const row = (await within(workloads).findByText("checkout")).closest("button") as HTMLElement;
		expect(row.getAttribute("aria-label")).toBe("checkout, default, Deployment, MinimumReplicasUnavailable");
		const scoped = within(workloads).getByText("viewer").closest("button") as HTMLElement;
		expect(scoped.getAttribute("aria-label")).toMatch(/^viewer, cluster scope, ClusterRole, /);
		// The faint ink tone is under 4.5:1 on the raised header and on the selected tab fill.
		expect((workloads.querySelector(".kubernetes-workload-head") as HTMLElement).className).toContain("text-ink-300");
		const kinds = screen.getByRole("tablist", { name: "Workload kind" });
		fireEvent.click(within(kinds).getByRole("tab", { name: /^Deployment/ }));
		await waitFor(() => expect(within(kinds).getByRole("tab", { selected: true }).querySelector("span[aria-hidden]")?.textContent).toBe("1"));
		expect(within(kinds).getByRole("tab", { selected: true }).querySelector("span[aria-hidden]")?.className).toContain("text-ink-300");
	});

	it("measures list rows against the card so the open drawer cannot hide their columns", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false });
		vi.mocked(api.kubernetesNodes).mockResolvedValue({ items: [{ resource_id: "core~v1~nodes", kind: "Node", name: "node-a", conditions: [{ type: "Ready", status: "True" }] }], truncated: false });
		renderWorkloads();
		const workloads = await screen.findByRole("region", { name: "Workloads" });
		// The card is the container the rows re-flow against.
		expect(workloads.className).toContain("kubernetes-list-surface");
		const row = (await within(workloads).findByText("checkout")).closest(".kubernetes-list-row--workload") as HTMLElement;
		expect(row.className).toContain("kubernetes-list-row--workload");
		// A viewport breakpoint would keep all five columns while the drawer narrows the card.
		expect(row.className).not.toContain("sm:grid-cols-");
		expect(row.querySelector(".kubernetes-list-namespace")).toBeTruthy();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		const nodes = await screen.findByRole("region", { name: "Nodes" });
		expect(nodes.className).toContain("kubernetes-list-surface");
		const node = within(nodes).getByRole("button", { name: "View pods on node-a" });
		expect(node.className).toContain("kubernetes-list-row--nodes");
		const pod = await (async () => {
			vi.mocked(api.kubernetesNodePods).mockResolvedValue({ items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "payments", name: "bulk-app-0", summary: { phase: "Running", restart_count: 0 } }], truncated: false });
			fireEvent.click(node);
			return (await screen.findByText("bulk-app-0")).closest(".kubernetes-list-row--pods");
		})();
		expect(pod).toBeTruthy();
	});

	it("prepares the drawer with the row identity instead of a bare skeleton", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockImplementation(() => new Promise(() => undefined));
		vi.mocked(api.kubernetesWorkload).mockImplementation(() => new Promise(() => undefined));
		renderWorkloads();
		const logs = await screen.findByRole("button", { name: "Logs for checkout" });
		vi.useFakeTimers();
		fireEvent.click(logs);
		// Nothing flashes before 300ms.
		expect(document.querySelector("[data-resource-preparing]")).toBeNull();
		await act(async () => { await vi.advanceTimersByTimeAsync(300); });
		const panel = document.querySelector("[data-resource-preparing]")!;
		expect(panel.getAttribute("aria-label")).toBe("Preparing Deployment checkout");
		expect(panel.textContent).toContain("checkout");
		expect(panel.textContent).toContain("Deployment in default");
		expect(panel.textContent).toContain("Reading resource");
		await act(async () => { await vi.advanceTimersByTimeAsync(2000); });
		expect(panel.textContent).toContain("2s");
		expect(panel.textContent).not.toMatch(/[·•]/);
	});

	const goneText = "This Deployment no longer exists in the cluster. It may have been deleted or replaced.";
	const unavailableText = "This Deployment could not be read. It may have been deleted, or the connector may not read this resource type.";
	const deniedText = "This Deployment can't be read with the current access to this cluster.";
	it.each([
		["the describe read answers a plain 404", () => vi.mocked(api.kubernetesDescribe).mockRejectedValue(new ApiError(404, "not found")), goneText],
		["the describe answer carries no resource", () => vi.mocked(api.kubernetesDescribe).mockResolvedValue({} as Awaited<ReturnType<typeof api.kubernetesDescribe>>), goneText],
		["the server answers 404 resource_unavailable", () => vi.mocked(api.kubernetesDescribe).mockRejectedValue(new ApiError(404, "The Kubernetes resource or optional API is unavailable.", { error: "The Kubernetes resource or optional API is unavailable.", code: "resource_unavailable" })), unavailableText],
		["the server answers 404 cluster_not_found", () => vi.mocked(api.kubernetesDescribe).mockRejectedValue(new ApiError(404, "The Kubernetes cluster is unavailable.", { error: "The Kubernetes cluster is unavailable.", code: "cluster_not_found" })), deniedText],
		["the server answers 403", () => vi.mocked(api.kubernetesDescribe).mockRejectedValue(new ApiError(403, "Kubernetes denied access to this resource.", { error: "Kubernetes denied access to this resource.", code: "cluster_permission_denied" })), deniedText],
	])("shows a missing-resource state when %s, with no live logs or Investigate", async (_case, answer, expected) => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false });
		answer();
		vi.mocked(api.kubernetesWorkload).mockImplementation(() => new Promise(() => undefined));
		renderWorkloads();
		fireEvent.click(await screen.findByRole("button", { name: "Logs for checkout" }));
		const dialog = await screen.findByRole("dialog");
		expect(await within(dialog).findByText(expected)).toBeTruthy();
		for (const other of [goneText, unavailableText, deniedText].filter((text) => text !== expected)) expect(within(dialog).queryByText(other)).toBeNull();
		expect(within(dialog).queryByText("Couldn't load resource detail")).toBeNull();
		expect(within(dialog).queryByRole("button", { name: "Investigate" })).toBeNull();
		expect(dialog.querySelector(".resource-log-slot")).toBeNull();
		expect(screen.queryByTestId("error-boundary")).toBeNull();
	});

	it("keeps a retryable error for a describe fault that is not a missing resource", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockRejectedValue(new ApiError(503, "The cluster did not respond.", { error: "The cluster did not respond.", code: "connector_unreachable" }));
		vi.mocked(api.kubernetesWorkload).mockImplementation(() => new Promise(() => undefined));
		renderWorkloads();
		fireEvent.click(await screen.findByRole("button", { name: "Logs for checkout" }));
		const dialog = await screen.findByRole("dialog");
		expect(await within(dialog).findByText("Couldn't load resource detail")).toBeTruthy();
		expect(within(dialog).getByRole("button", { name: "Investigate" })).toBeTruthy();
	});

	it("preserves inventory alongside unrelated failures and keeps coverage focus on snapshot refresh", async () => {
		const overview = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-10-14T12:00:00Z", nodes: 3, ready_nodes: 2, pods: 18, running_pods: 16, namespaces: 5, active_namespaces: 5, workloads: 7, warnings: 2, truncated: true, partial_failures: [{ resource_id: "ConfigMap", class: "forbidden" }] };
		vi.mocked(api.kubernetesOverview).mockResolvedValue(overview);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		renderPage(client);
		await screen.findByRole("region", { name: "Cluster health", exact: true });
		const toggle = screen.getByRole("button", { name: "Incomplete data" });
		fireEvent.click(toggle);
		toggle.focus();
		expect(screen.getByText("ConfigMap is not readable with this connector's permissions.")).toBeTruthy();
		expect(screen.queryByText(/Overview inventory is bounded/)).toBeNull();
		await act(async () => { client.setQueryData(["kubernetes", "_", "kubernetes-overview"], { ...overview, observed_at: "2026-10-14T12:00:30Z" }); });
		expect(screen.getByRole("button", { name: "Incomplete data" })).toBe(toggle);
		expect(toggle.getAttribute("aria-expanded")).toBe("true");
		expect(document.activeElement).toBe(toggle);
	});
	it.each([401, 403])("preserves the overview access-denied presentation for catalog HTTP %s without dashboard reads", async (status) => {
		vi.mocked(api.kubernetesClusters).mockRejectedValue(new ApiError(status, "Access denied", { action: "Check RBAC" }));
		renderPage(new QueryClient({ defaultOptions: { queries: { retry: false } } }), false);
		const alert = await screen.findByRole("alert");
		expect(within(alert).getByText("Couldn't load Kubernetes overview")).toBeTruthy();
		expect(within(alert).getByText("Access denied")).toBeTruthy();
		expect(within(alert).getByText("Check RBAC")).toBeTruthy();
		expect(screen.queryByText("Couldn't load clusters")).toBeNull();
		expect(api.kubernetesOverview).not.toHaveBeenCalled();
		expect(api.kubernetesCommitStream).not.toHaveBeenCalled();
		vi.mocked(api.kubernetesClusters).mockResolvedValue({ multiple: false, clusters: [] });
		fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
	});

	it.each([false, true])("polls the catalog only in multi mode: multiple=%s", async (multiple) => {
		const catalog = { multiple, clusters: [] };
		vi.mocked(api.kubernetesClusters).mockResolvedValue(catalog);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
		client.setQueryData(["kubernetes-clusters"], catalog);
		vi.useFakeTimers();
		await act(async () => { renderPage(client); });
		expect(api.kubernetesClusters).not.toHaveBeenCalled();
		await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
		expect(api.kubernetesClusters).toHaveBeenCalledTimes(multiple ? 1 : 0);
		cleanup();
		client.clear();
	});

	it("refreshes the catalog every four seconds while a cluster prepares, then every thirty", async () => {
		const entry = { id: "one", provider: "generic", nodes: 2, ready_nodes: 2, pods: 4, running_pods: 4, warnings: 0, observed_at: "2026-10-09T12:00:00Z" };
		const preparing = { ...entry, health: "syncing" as const, sync: { state: "syncing", age_s: 0, partial: false } };
		const settled = { ...entry, health: "healthy" as const, sync: { state: "live", age_s: 0, partial: false } };
		vi.mocked(api.kubernetesClusters).mockResolvedValue({ multiple: true, clusters: [settled] });
		// Each fleet row reads its cluster's own report; answer it so the row
		// query never resolves to undefined.
		vi.mocked(api.kubernetesClusterSyncHealth).mockResolvedValue({ state: "ready", partial: false, age_s: 0, kinds: {}, total_kinds: 20, ready_kinds: 20, failing_kinds: 0, pending_kinds: 0, truncated: false });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
		client.setQueryData(["kubernetes-clusters"], { multiple: true, clusters: [preparing] });
		vi.useFakeTimers();
		try {
			await act(async () => { renderPage(client); });
			expect(api.kubernetesClusters).not.toHaveBeenCalled();
			await act(async () => { await vi.advanceTimersByTimeAsync(3_900); });
			expect(api.kubernetesClusters).not.toHaveBeenCalled();
			await act(async () => { await vi.advanceTimersByTimeAsync(100); });
			expect(api.kubernetesClusters).toHaveBeenCalledTimes(1);
			// The fresh payload has settled, so the next poll waits for the slow interval.
			await act(async () => { await vi.advanceTimersByTimeAsync(29_000); });
			expect(api.kubernetesClusters).toHaveBeenCalledTimes(1);
			await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
			expect(api.kubernetesClusters).toHaveBeenCalledTimes(2);
		} finally {
			cleanup();
			vi.useRealTimers();
			client.clear();
		}
	});

	it("does not poll the catalog while the tab is hidden", async () => {
		const preparing = { id: "one", health: "syncing" as const, provider: "generic", nodes: 0, ready_nodes: 0, pods: 0, running_pods: 0, warnings: 0, sync: { state: "syncing", age_s: 0, partial: false }, observed_at: "2026-10-25T08:00:00Z" };
		vi.mocked(api.kubernetesClusters).mockResolvedValue({ multiple: true, clusters: [preparing] });
		vi.mocked(api.kubernetesClusterSyncHealth).mockResolvedValue({ state: "syncing", partial: false, age_s: 0, kinds: {}, total_kinds: 20, ready_kinds: 0, failing_kinds: 0, pending_kinds: 20, truncated: false });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
		client.setQueryData(["kubernetes-clusters"], { multiple: true, clusters: [preparing] });
		const hidden = (value: DocumentVisibilityState) => Object.defineProperty(document, "visibilityState", { configurable: true, get: () => value });
		const original = Object.getOwnPropertyDescriptor(document, "visibilityState");
		vi.useFakeTimers();
		try {
			hidden("hidden");
			await act(async () => { renderPage(client); });
			await act(async () => { await vi.advanceTimersByTimeAsync(12_000); });
			expect(api.kubernetesClusters).not.toHaveBeenCalled();
			hidden("visible");
			await act(async () => { await vi.advanceTimersByTimeAsync(4_000); });
			expect(api.kubernetesClusters).toHaveBeenCalledTimes(1);
		} finally {
			if (original) Object.defineProperty(document, "visibilityState", original);
			else Reflect.deleteProperty(document, "visibilityState");
			cleanup();
			vi.useRealTimers();
			client.clear();
		}
	});

	it("uses fleet mode with one configured cluster and never starts dashboard streams", async () => {
		const catalog = { multiple: true, clusters: [{ id: "one", health: "healthy" as const, provider: "generic", nodes: 1, ready_nodes: 1, pods: 1, running_pods: 1, warnings: 0, sync: { state: "live", age_s: 0, partial: false }, observed_at: "2026-10-09T12:00:00Z" }] };
		vi.mocked(api.kubernetesClusters).mockResolvedValue(catalog);
		vi.mocked(api.kubernetesClusterSyncHealth).mockResolvedValue({ state: "ready", partial: false, age_s: 0, kinds: {}, total_kinds: 20, ready_kinds: 20, failing_kinds: 0, pending_kinds: 0, truncated: false });
		const client = new QueryClient();
		client.setQueryData(["kubernetes-clusters"], catalog);
		renderPage(client);
		expect(await screen.findByRole("article", { name: "Cluster one" })).toBeTruthy();
		expect(api.kubernetesOverview).not.toHaveBeenCalled();
		expect(api.kubernetesCommitStream).not.toHaveBeenCalled();
	});

	it("opens a cluster that is still preparing its first data", async () => {
		const syncing = { id: "one", health: "syncing" as const, provider: "generic", nodes: 0, ready_nodes: 0, pods: 0, running_pods: 0, warnings: 0, sync: { state: "syncing", age_s: 0, partial: false }, observed_at: "2026-10-25T08:00:00Z" };
		const catalog = { multiple: true, clusters: [syncing] };
		vi.mocked(api.kubernetesClusters).mockResolvedValue(catalog);
		vi.mocked(api.kubernetesClusterSyncHealth).mockResolvedValue({ state: "syncing", partial: false, age_s: 0, kinds: {}, total_kinds: 20, ready_kinds: 0, failing_kinds: 0, pending_kinds: 20, truncated: false });
		const client = new QueryClient();
		client.setQueryData(["kubernetes-clusters"], catalog);
		renderPage(client);
		const row = await screen.findByRole("article", { name: "Cluster one" });
		// The row's state waits for the cluster's own report.
		await settle();
		expect(within(row).getByText("Preparing", { selector: ".pill" })).toBeTruthy();
		await browserClick(within(row).getByRole("link", { name: /^Open cluster one/ }));
		await waitFor(() => expect(screen.getByLabelText("Current location").textContent).toBe("/agent/kubernetes?cluster=one"));
		await waitFor(() => expect(api.kubernetesOverview).toHaveBeenCalled());
	});

	it("switches cluster caches and aborts the old dashboard stream while retaining the view", async () => {
		const entry = { health: "healthy" as const, provider: "generic", nodes: 1, ready_nodes: 1, pods: 1, running_pods: 1, warnings: 0, sync: { state: "live", age_s: 0, partial: false }, observed_at: "2026-10-09T12:00:00Z" };
		const catalog = { multiple: true, clusters: [{ ...entry, id: "one" }, { ...entry, id: "two" }] };
		vi.mocked(api.kubernetesClusters).mockResolvedValue(catalog);
		const client = new QueryClient();
		client.setQueryData(["kubernetes-clusters"], catalog);
		window.history.replaceState(null, "", "/agent/kubernetes?cluster=one&view=nodes");
		renderPage(client);
		await waitFor(() => expect(api.kubernetesCommitStream).toHaveBeenCalledOnce());
		const signal = vi.mocked(api.kubernetesCommitStream).mock.calls[0][1];
		fireEvent.change(screen.getByRole("combobox", { name: "Cluster", exact: true }), { target: { value: "two" } });
		await waitFor(() => expect(apiModule.createKubernetesApi).toHaveBeenCalledWith("two"));
		expect(signal?.aborted).toBe(true);
		expect(screen.getByLabelText("Current location").textContent).toBe("/agent/kubernetes?cluster=two&view=nodes");
		await waitFor(() => expect(client.getQueryData(["kubernetes", "two", "kubernetes-overview"])).toBeTruthy());
		expect(client.getQueryData(["kubernetes", "one", "kubernetes-overview"])).toBeTruthy();
	});

	it("returns unknown cluster deep links to the fleet with a notice", async () => {
		const catalog = { multiple: true, clusters: [] };
		vi.mocked(api.kubernetesClusters).mockResolvedValue(catalog);
		const client = new QueryClient();
		client.setQueryData(["kubernetes-clusters"], catalog);
		window.history.replaceState(null, "", "/agent/kubernetes?cluster=hidden");
		renderPage(client);
		expect(await screen.findByText("This cluster is no longer available.")).toBeTruthy();
		expect(api.kubernetesOverview).not.toHaveBeenCalled();
		expect(api.kubernetesCommitStream).not.toHaveBeenCalled();
	});

	it("moves workload and node inventories out of Overview into their own tabs", async () => {
		renderPage();
		await screen.findByRole("region", { name: "Overview topology" });
		expect(screen.queryByRole("region", { name: "Workloads" })).toBeNull();
		expect(screen.queryByRole("region", { name: "Nodes" })).toBeNull();
		expect(screen.queryByRole("tab", { name: "Resources" })).toBeNull();
		fireEvent.click(screen.getByRole("tab", { name: "Workloads" }));
		expect(await screen.findByRole("region", { name: "Workloads" })).toBeTruthy();
		expect(screen.queryByRole("region", { name: "Nodes" })).toBeNull();
		expect(new URLSearchParams(window.location.search).get("view")).toBe("resources");
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		const nodes = await screen.findByRole("region", { name: "Nodes" });
		expect(await within(nodes).findByText("node-a")).toBeTruthy();
		expect(screen.queryByRole("region", { name: "Workloads" })).toBeNull();
		expect(new URLSearchParams(window.location.search).get("view")).toBe("nodes");
	});

	it.each(["resources", "nodes"])("loads the %s inventory tab from its URL", async (view) => {
		window.history.replaceState(null, "", `/agent/kubernetes?view=${view}`);
		renderPage();
		const name = view === "nodes" ? "Nodes" : "Workloads";
		expect(screen.getByRole("tab", { name }).getAttribute("aria-selected")).toBe("true");
		expect(await screen.findByRole("region", { name })).toBeTruthy();
		expect(screen.queryByRole("region", { name: "Overview topology" })).toBeNull();
	});

	it.each([
		"/agent/kubernetes",
		"/agent/kubernetes?view=topology&r=core~v1~pods/default/api&tab=logs",
		"/agent/kubernetes?view=issues&r=apps~v1~deployments/default/api&tab=diagnosis",
		"/agent/kubernetes?view=timeline&r=apps~v1~deployments/default/api&tab=timeline",
	])("shows connector setup without cluster reads for missing configuration at %s", async (location) => {
		window.history.replaceState(null, "", location);
		mockNeverConfigured();
		renderPage();
		const card = await screen.findByRole("article", { name: "Kubernetes connector" });
		expect(within(card).getByText("Connection needed")).toBeTruthy();
		expect(card.querySelector(".tool-brand-kubernetes")).toBeTruthy();
		const docs = within(card).getByRole("link", { name: "Documentation" });
		expect(docs.getAttribute("href")).toBe("https://docs.versusincident.com/#/agent/connectors/kubernetes");
		expect(docs.getAttribute("target")).toBe("_blank");
		expect(docs.getAttribute("rel")).toBe("noopener noreferrer");
		expect(screen.queryByRole("tablist")).toBeNull();
		expect(screen.queryByRole("alert")).toBeNull();
		for (const query of [api.kubernetesUsage, api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesCommitStream, api.kubernetesOverviewGraph, api.kubernetesNamespaces, api.kubernetesIssues, api.kubernetesChanges, api.kubernetesDescribe, api.kubernetesWorkload, api.kubernetesDiagnose, api.kubernetesPodLogStream, api.listAgentToolsets]) expect(query).not.toHaveBeenCalled();
	});

	it.each([
		new ApiError(401, "Kubernetes connector is not configured"),
		new ApiError(403, "Kubernetes connector is not configured"),
		new ApiError(503, "Kubernetes authentication failed"),
		new ApiError(503, "Kubernetes is temporarily unavailable"),
		new ApiError(500, "Kubernetes connector is not configured"),
		new Error("Network unavailable"),
		new Error("Kubernetes connector is not configured"),
	])("preserves retryable overview errors without inferring missing configuration: %s", async (error) => {
		vi.mocked(api.kubernetesOverview).mockRejectedValue(error);
		renderPage();
		const alert = await screen.findByRole("alert");
		expect(within(alert).getByText(error.message)).toBeTruthy();
		expect(within(alert).getByRole("button", { name: "Retry", exact: true })).toBeTruthy();
		expect(screen.queryByRole("article", { name: "Kubernetes connector" })).toBeNull();
	});

	it("keeps loading distinct from missing setup and recovers after checking the connection", async () => {
		let rejectOverview!: (error: Error) => void;
		// Nothing is configured at first, so the report route says so too. Once a
		// connector exists it answers again, and the page must follow it.
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValueOnce(new ApiError(503, "Kubernetes connector is not configured", { error: "Kubernetes connector is not configured" }));
		vi.mocked(api.kubernetesOverview).mockImplementationOnce(() => new Promise((_resolve, reject) => { rejectOverview = reject; }));
		renderPage();
		expect(screen.getByLabelText("Loading Kubernetes overview")).toBeTruthy();
		expect(screen.queryByRole("article", { name: "Kubernetes connector" })).toBeNull();
		expect(api.kubernetesWorkloads).not.toHaveBeenCalled();
		await act(async () => rejectOverview(new ApiError(503, "Kubernetes connector is not configured")));
		await screen.findByRole("article", { name: "Kubernetes connector" });
		fireEvent.click(screen.getByRole("button", { name: "Check connection" }));
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		await waitFor(() => expect(api.kubernetesWorkloads).toHaveBeenCalledOnce());
		expect(screen.queryByRole("article", { name: "Kubernetes connector" })).toBeNull();
	});

	it("hides cached cluster evidence and stops dependent reads when a refresh confirms missing setup", async () => {
		renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		await waitFor(() => expect(api.kubernetesCommitStream).toHaveBeenCalledOnce());
		const signal = vi.mocked(api.kubernetesCommitStream).mock.calls[0][1];
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(503, "Kubernetes connector is not configured", { error: "Kubernetes connector is not configured" }));
		vi.mocked(api.kubernetesOverview).mockRejectedValueOnce(new ApiError(503, "Kubernetes connector is not configured"));
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await screen.findByRole("article", { name: "Kubernetes connector" });
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(signal?.aborted).toBe(true);
		const calls = vi.mocked(api.kubernetesWorkloads).mock.calls.length;
		vi.mocked(api.kubernetesOverview).mockRejectedValueOnce(new ApiError(503, "Kubernetes connector is not configured"));
		fireEvent.click(screen.getByRole("button", { name: "Check connection" }));
		await waitFor(() => expect(api.kubernetesOverview).toHaveBeenCalledTimes(3));
		expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(calls);
	});

	it("uses actual overview totals in a Topology card without requesting any graph", async () => {
		renderPage();
		const topology = await screen.findByRole("region", { name: "Overview topology" });
		const count = (kind: string) => within(topology).queryByText(kind, { exact: true })?.closest("dt")?.parentElement?.querySelector("dd")?.textContent;
		expect(count("Pod")).toBe("18");
		expect(count("Namespace")).toBe("5");
		expect(count("Node")).toBeUndefined();
		expect(count("Deployment")).toBeUndefined();
		expect(count("All workloads")).toBe("7");
		expect(within(topology).queryByRole("img", { name: "Kubernetes relationship schematic" })).toBeNull();
		// Namespace, then Pod, then the kinds outside the fixed order; few enough
		// kinds that no "more" line is needed, and nothing caps, scrolls or clips the list.
		const shown = within(topology).getByLabelText("Reported resource counts");
		expect([...shown.querySelectorAll("dt")].map((term) => term.textContent)).toEqual(["Namespace", "Pod", "All workloads"]);
		expect(topology.querySelector("[data-more-kinds]")).toBeNull();
		const list = within(topology).getByLabelText("Cluster resource counts");
		const card = topology.querySelector<HTMLElement>("article.card")!;
		for (let node: HTMLElement | null = list; node && node !== card; node = node.parentElement) {
			expect(node.className).not.toMatch(/(^|\s)(max-h-|h-\[|overflow-(hidden|auto|y-auto|y-scroll))/);
		}
		expect(within(topology).queryByRole("region", { name: "Topology resource counts" })).toBeNull();
		expect(topology.querySelector("article.card")).toBeTruthy();
		expect(within(topology).getByText(/\+\d+ kinds? not reported/)).toBeTruthy();
		expect(api.kubernetesOverviewGraph).not.toHaveBeenCalled();
		expect(api.kubernetesGraph).not.toHaveBeenCalled();
		expect(api.kubernetesNamespaces).not.toHaveBeenCalled();
		// The name is the visible words, so a voice user who says "Full topology" reaches it.
		const full = within(topology).getByRole("button", { name: "Full topology" });
		expect(full.hasAttribute("aria-label")).toBe(false);
		fireEvent.click(full);
		expect(screen.getByRole("tab", { name: "Topology" }).getAttribute("aria-selected")).toBe("true");
	});

	it("keeps keyboard focus on Refresh through a refresh and ignores a second press while it runs", async () => {
		renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		const refresh = screen.getByRole("button", { name: "Refresh Kubernetes data" });
		const settled = await api.kubernetesOverview();
		let answer!: (value: typeof settled) => void;
		vi.mocked(api.kubernetesOverview).mockImplementationOnce(() => new Promise((resolve) => { answer = resolve; }));
		const before = vi.mocked(api.kubernetesOverview).mock.calls.length;
		refresh.focus();
		fireEvent.click(refresh);
		await waitFor(() => expect(refresh.getAttribute("aria-disabled")).toBe("true"));
		// Busy, not disabled: a disabled button would drop focus to the page.
		expect(refresh.hasAttribute("disabled")).toBe(false);
		expect(document.activeElement).toBe(refresh);
		expect(refresh.querySelector("svg")?.getAttribute("class")).toContain("animate-spin");
		fireEvent.click(refresh);
		expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBe(before + 1);
		await act(async () => { answer(settled); });
		await waitFor(() => expect(refresh.hasAttribute("aria-disabled")).toBe(false));
		expect(document.activeElement).toBe(refresh);
		expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBe(before + 1);
	});

	it("stretches every Triage card to the row height and keeps the footer at the card's bottom edge", async () => {
		renderPage();
		const grid = await screen.findByRole("region", { name: "Triage summary" });
		await within(grid).findByRole("region", { name: "Overview topology" });
		const gridClasses = grid.className.split(/\s+/);
		// Grid items stretch by default; any other cross-axis alignment lets cards end at their own height.
		expect(gridClasses).toContain("grid");
		for (const token of gridClasses) expect(token).not.toMatch(/^(\w+:)?(items|self|place-items)-(start|end|center|baseline)$/);
		const cards = [...grid.querySelectorAll<HTMLElement>("article.card")];
		const titles = ["Top pod usage", "Helm releases", "Topology"];
		for (const title of titles) {
			const card = cards.find((item) => within(item).queryByRole("heading", { name: title }));
			expect(card, title).toBeTruthy();
			const cardClasses = card!.className.split(/\s+/);
			expect(cardClasses).toEqual(expect.arrayContaining(["h-full", "flex", "flex-col"]));
			// The card, or the section that wraps it, is the grid item and must not opt out of stretching.
			const item = card!.parentElement === grid ? card! : card!.parentElement!;
			expect(item.parentElement).toBe(grid);
			for (const token of item.className.split(/\s+/)) expect(token).not.toMatch(/^(\w+:)?self-(start|end|center|baseline)$/);
			// The body takes the free height, so anything after it sits at the bottom.
			const body = card!.querySelector<HTMLElement>(":scope > header + div")!;
			expect(body.className.split(/\s+/)).toContain("flex-1");
		}
		const helm = cards.find((card) => within(card).queryByRole("heading", { name: "Helm releases" }))!;
		const footer = within(helm).getByRole("button", { name: "View all releases" });
		expect(footer.parentElement).toBe(helm);
		expect(footer.nextElementSibling).toBeNull();
		expect(footer.previousElementSibling?.className.split(/\s+/)).toContain("flex-1");
	});

	it("lists six kinds in the Topology card and links the rest to the full topology", async () => {
		const records: Record<string, number> = { Namespace: 3, Node: 12, Event: 900, Pod: 400, ReplicaSet: 300, ConfigMap: 200, Ingress: 2, Gateway: 1, HTTPRoute: 3, Service: 9, Deployment: 40, StatefulSet: 4, DaemonSet: 5, Job: 6, CronJob: 7, HorizontalPodAutoscaler: 8, Secret: 50, PersistentVolumeClaim: 10, NetworkPolicy: 11, ServiceAccount: 60 };
		const kinds = Object.fromEntries(Object.entries(records).map(([kind, count]) => [kind, { state: "ready" as const, observed_at: "2026-10-26T09:12:00Z", records: count, partial: false }]));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ state: "ready", partial: false, age_s: 0, kinds, total_kinds: 20, ready_kinds: 20, failing_kinds: 0, pending_kinds: 0, truncated: false });
		renderPage();
		const topology = await screen.findByRole("region", { name: "Overview topology" });
		const more = await within(topology).findByRole("button", { name: "+14 more kinds" });
		const shown = within(topology).getByLabelText("Reported resource counts");
		// The fixed order, not the largest counts: Event, Pod and ReplicaSet
		// outnumber every kind shown here and still wait behind the "more" line.
		expect([...shown.querySelectorAll("dt")].map((term) => term.textContent)).toEqual(["Namespace", "Node", "Deployment", "StatefulSet", "DaemonSet", "Service"]);
		// A thumb-sized target on a phone, the compact one from the small breakpoint up.
		expect(more.className.split(/\s+/)).toEqual(expect.arrayContaining(["min-h-11", "sm:min-h-6", "px-1.5", "inline-flex"]));
		expect(within(topology).queryByText(/kinds? not reported/)).toBeNull();
		fireEvent.click(more);
		expect(screen.getByRole("tab", { name: "Topology" }).getAttribute("aria-selected")).toBe("true");
	});

	it("refreshes overview counts across stream invalidations without fetching topology", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const invalidate = vi.spyOn(client, "invalidateQueries");
		renderPage(client);
		// Issues is read once per refresh: the broken-issue answer carries the
		// counts Cluster health shows, so there is no separate count read.
		const queries = [api.kubernetesOverview, api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesTop, api.kubernetesChanges, api.kubernetesIssues];
		await waitFor(() => {
			expect(api.kubernetesOverviewGraph).not.toHaveBeenCalled();
			expect(client.isFetching()).toBe(0);
			queries.forEach((query) => expect(query).toHaveBeenCalledTimes(1));
		});
		const onEvent = vi.mocked(api.kubernetesCommitStream).mock.calls[0][0];
		vi.useFakeTimers();
		for (const index of [0, 1]) {
			// Commit refreshes are at least the refresh interval apart.
			if (index) await act(async () => { await vi.advanceTimersByTimeAsync(commitRefreshIntervalMs); });
			invalidate.mockClear();
			act(() => onEvent({ event: "committed", id: String(index), data: JSON.stringify({ revision: index, kinds: ["Pod"], cluster_id: "east" }) }));
			await act(async () => { await vi.advanceTimersByTimeAsync(99); });
			expect(invalidate).not.toHaveBeenCalled();
			await act(async () => { await vi.advanceTimersByTimeAsync(1); });
			expect(invalidate.mock.calls.map(([options]) => options?.queryKey)).toEqual([
				["kubernetes", "_"],
			]);
			queries.forEach((query) => expect(query).toHaveBeenCalledTimes(index + 2));
			expect(api.kubernetesOverviewGraph).not.toHaveBeenCalled();
		}
		vi.useRealTimers();
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => expect(api.kubernetesOverview).toHaveBeenCalledTimes(4));
		expect(api.kubernetesOverviewGraph).not.toHaveBeenCalled();
		expect(api.kubernetesGraph).not.toHaveBeenCalled();
	});

	it("uses per-kind index records without inventing absent counts or materializing resources", async () => {
		renderPage();
		const topology = await screen.findByRole("region", { name: "Overview topology" });
		await waitFor(() => expect(api.kubernetesCommitStream).toHaveBeenCalledOnce());
		const kinds = {
			Pod: { state: "ready", records: 50000, partial: false },
			Service: { state: "ready", records: 0, partial: false },
			Deployment: { state: "partial", records: 12, partial: true },
			ConfigMap: { state: "stale", records: 9, partial: false },
			Secret: { state: "error", records: 0, partial: true, error: "forbidden" },
			CustomResource: { state: "ready", records: 23, partial: false },
		};
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...(await api.kubernetesSyncHealth()), kinds, state: "partial", partial: true,
			first_ready_at: "2026-08-30T12:00:00Z", unreadable: [{ kind: "Secret", class: "forbidden" }] });
		act(() => vi.mocked(api.kubernetesCommitStream).mock.calls[0][0]({ event: "sync", data: JSON.stringify({ state: "partial", age: 0, cluster_id: "east" }) }));
		await waitFor(() => expect(within(topology).queryByText("CustomResource", { exact: true })).not.toBeNull());
		const count = (kind: string) => within(topology).queryByText(kind, { exact: true })?.closest("dt")?.parentElement?.querySelector("dd")?.textContent;
		expect(count("Pod")).toBe((50000).toLocaleString());
		// A zero count is still reported, and Service is listed with it. The
		// aggregate is the seventh reported kind, so it sits behind the "more" line.
		expect(count("Service")).toBe("0");
		expect(within(topology).getByRole("button", { name: "+1 more kind" })).toBeTruthy();
		expect(count("Deployment")).toBe("12");
		expect(count("ConfigMap")).toBe("9");
		expect(count("Secret")).toBeUndefined();
		expect(count("Ingress")).toBeUndefined();
		expect(count("CustomResource")).toBe("23");
		expect(count("All workloads")).toBeUndefined();
		expect(within(topology).queryByRole("img", { name: "Kubernetes relationship schematic" })).toBeNull();
		expect(within(topology).getByText(/\+\d+ kinds? not reported/)).toBeTruthy();
		expect(api.kubernetesOverviewGraph).not.toHaveBeenCalled();
		expect(api.kubernetesGraph).not.toHaveBeenCalled();
		expect(api.kubernetesNamespaces).not.toHaveBeenCalled();
		expect(api.kubernetesWorkloads).toHaveBeenCalledOnce();
		expect(api.kubernetesWorkloads).toHaveBeenCalledWith(expect.objectContaining({ limit: 20 }), expect.any(AbortSignal));
	});

	it("keeps workloads full width and the sampled timestamp naturally left aligned", async () => {
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 3, cpu: "2", observed_at: "2026-08-30T12:01:00Z" }, truncated: false });
		renderPage();
		const sampled = await screen.findByText(/^Sampled /);
		expect(sampled.classList.contains("ml-auto")).toBe(false);
		expect(sampled.parentElement?.classList.contains("flex-wrap")).toBe(true);
		fireEvent.click(screen.getByRole("tab", { name: "Workloads" }));
		expect(screen.getByRole("region", { name: "Workloads" }).parentElement?.className).toBe("min-w-0 w-full");
	});

	it("hides cached overview counts when a refresh loses access", async () => {
		renderPage();
		await screen.findByRole("region", { name: "Overview topology" });
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(403, "forbidden"));
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await screen.findByRole("alert");
		expect(screen.queryByRole("region", { name: "Overview topology" })).toBeNull();
		expect(screen.queryByLabelText("Reported resource counts")).toBeNull();
		expect(api.kubernetesOverviewGraph).not.toHaveBeenCalled();
	});

	it.each([401, 403])("hides cached workload totals, kind counts, and disclosures after HTTP %s", async (status) => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "private-api" }], counts: { Deployment: 137 }, truncated: true, partial_failures: [{ resource_id: "apps~v1~statefulsets", class: "forbidden" }] });
		renderWorkloads(client);
		const inventory = await screen.findByRole("region", { name: "Workloads" });
		await waitFor(() => expect(client.isFetching()).toBe(0));
		expect(within(inventory).getByText("Count unavailable")).toBeTruthy();
		expect(within(inventory).getByRole("tab", { name: "Deployment" }).textContent).toContain("137");
		vi.mocked(api.kubernetesWorkloads).mockRejectedValueOnce(new ApiError(status, "Access denied"));
		await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-workloads"] }); });
		expect(await within(inventory).findByText("Resources unavailable")).toBeTruthy();
		expect(within(inventory).queryByText("Count unavailable")).toBeNull();
		expect(within(inventory).queryByText("137", { exact: true })).toBeNull();
		expect(within(inventory).queryByText("private-api")).toBeNull();
		expect(within(inventory).queryByText(/Some evidence could not be collected/)).toBeNull();
	});

	 it.each([401, 403])("hides the cached change tile count after HTTP %s", async (status) => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [{ id: "private-change", cluster: "production", kind: "Deployment", namespace: "shop", name: "private-api", uid: "private-api", type: "created", at: new Date().toISOString() }], gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
		renderPage(client);
		const card = await screen.findByRole("region", { name: "Break timeline" });
		await waitFor(() => expect(client.isFetching()).toBe(0));
		const tile = within(card).getByRole("button", { name: /Changes in 60 min/ });
		expect(tile.textContent).toContain("1");
		vi.mocked(api.kubernetesChanges).mockRejectedValueOnce(new ApiError(status, "Access denied"));
		await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-changes"] }); });
		await waitFor(() => expect(tile.textContent).toContain("Unknown"));
		expect(tile.textContent).not.toContain("1");
	});

	it("opens the Timeline from the change count on the window it counted, with that number in the header", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const item = { id: "c1", cluster: "production", kind: "Deployment", namespace: "shop", name: "api", uid: "api", type: "image_changed" as const, at: new Date().toISOString() };
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [item], total: 7, gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
		// The Timeline counts 7 changes in the card's window, and others in any other window.
		vi.mocked(api.kubernetesTimeline).mockImplementation(async (options) => {
			const asked = vi.mocked(api.kubernetesChanges).mock.calls[0]?.[0];
			const same = options.since === asked?.since && options.until === asked?.until;
			const counts = same ? { change: 7, crash: 34, break: 15 } : { change: 72, crash: 34, break: 0 };
			return { items: [{ type: "change", id: item.id, at: item.at, change: item }], total: counts.change + counts.crash + counts.break, crash_count: counts.crash, counts, since: options.since, until: options.until, gaps: [], sync: { state: "ready", age_s: 0, partial: false } } as never;
		});
		renderPage(client);
		const card = await screen.findByRole("region", { name: "Break timeline" });
		const tile = within(card).getByRole("button", { name: /Changes in 60 min/ });
		await waitFor(() => expect(tile.getAttribute("data-change-count")).toBe("known"));
		expect(tile.textContent).toContain("7");
		fireEvent.click(tile);
		const timeline = await screen.findByRole("region", { name: "Kubernetes change timeline" });
		await waitFor(() => expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe("7 changes, 34 crashes and 15 breaks"));
		const asked = vi.mocked(api.kubernetesChanges).mock.calls[0][0]!;
		const opened = new URLSearchParams(screen.getByRole("status", { name: "Current location" }).textContent!.split("?")[1]);
		expect(opened.get("view")).toBe("timeline");
		expect(opened.get("since")).toBe(asked.since);
		expect(opened.get("until")).toBe(asked.until);
		// A range the reader picks replaces the card's window.
		fireEvent.click(within(within(timeline).getByRole("group", { name: "Timeline window" })).getByRole("button", { name: "6h" }));
		await waitFor(() => expect(screen.getByRole("status", { name: "Current location" }).textContent).not.toContain("since="));
		await waitFor(() => expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe("72 changes and 34 crashes"));
	});

	it.each([
		{ name: "states the card's change count beside a capped event total", card: { total: 400 }, header: "400 changes, 1,000+ events in this time range" },
		{ name: "states a capped change count as the card does, beside a capped event total", card: { total: 1000, count_capped: true }, header: "1,000+ changes, 1,000+ events in this time range" },
	])("$name when opened from the change card, never splitting the capped sample", async ({ card, header }) => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const item = { id: "c1", cluster: "production", kind: "Deployment", namespace: "shop", name: "api", uid: "api", type: "image_changed" as const, at: new Date().toISOString() };
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [item], ...card, next: "more", gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
		// 400 changes and 700 crashes: the event read stops at its cap, and its sample's split by kind matches nothing.
		vi.mocked(api.kubernetesTimeline).mockImplementation(async (options) => ({ items: [{ type: "change", id: item.id, at: item.at, change: item }], total: 1000, count_capped: true, crash_count: 640, counts: { change: 360, crash: 640, break: 0 }, since: options.since, until: options.until, gaps: [], sync: { state: "ready", age_s: 0, partial: false } }) as never);
		renderPage(client);
		const tile = within(await screen.findByRole("region", { name: "Break timeline" })).getByRole("button", { name: /Changes in 60 min/ });
		await waitFor(() => expect(tile.getAttribute("data-change-count")).toBe("known"));
		expect(tile.textContent).toContain(header.split(" ")[0]);
		fireEvent.click(tile);
		const timeline = await screen.findByRole("region", { name: "Kubernetes change timeline" });
		await waitFor(() => expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe(header));
		expect(timeline.textContent).not.toMatch(/360|640/);
		// The card's own answer for this window is reused: one change read in all.
		expect(vi.mocked(api.kubernetesChanges)).toHaveBeenCalledTimes(1);
	});

	it("reads the change count of a window the address fixes, from the change card's endpoint", async () => {
		const since = "2026-10-14T11:00:00.000Z";
		const until = "2026-10-14T12:00:00.000Z";
		window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&since=${since}&until=${until}`);
		const item = { id: "c1", cluster: "production", kind: "Deployment", namespace: "shop", name: "api", uid: "api", type: "image_changed" as const, at: "2026-10-14T11:30:00Z" };
		vi.mocked(api.kubernetesChanges).mockImplementation(async (options) => ({ items: [item], total: options?.since === since && options.until === until ? 412 : 9, next: "more", gaps: [], sync: { state: "ready", age_s: 0, partial: false } }));
		vi.mocked(api.kubernetesTimeline).mockImplementation(async (options) => ({ items: [{ type: "change", id: item.id, at: item.at, change: item }], total: 1000, count_capped: true, crash_count: 500, counts: { change: 500, crash: 500, break: 0 }, since: options.since, until: options.until, gaps: [], sync: { state: "ready", age_s: 0, partial: false } }) as never);
		renderPage();
		const timeline = await screen.findByRole("region", { name: "Kubernetes change timeline" });
		await waitFor(() => expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe("412 changes, 1,000+ events in this time range"));
		expect(vi.mocked(api.kubernetesChanges).mock.calls.some(([options]) => options?.since === since && options.until === until)).toBe(true);
	});

	it("states no cluster-wide change count beside a capped event total a namespace filter narrows", async () => {
		const since = "2026-10-14T11:00:00.000Z";
		const until = "2026-10-14T12:00:00.000Z";
		window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&since=${since}&until=${until}&namespace=shop`);
		const item = { id: "c1", cluster: "production", kind: "Deployment", namespace: "shop", name: "api", uid: "api", type: "image_changed" as const, at: "2026-10-14T11:30:00Z" };
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [item], total: 412, next: "more", gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesTimeline).mockImplementation(async (options) => ({ items: [{ type: "change", id: item.id, at: item.at, change: item }], total: 1000, count_capped: true, crash_count: 500, counts: { change: 500, crash: 500, break: 0 }, since: options.since, until: options.until, gaps: [], sync: { state: "ready", age_s: 0, partial: false } }) as never);
		renderPage();
		const timeline = await screen.findByRole("region", { name: "Kubernetes change timeline" });
		await waitFor(() => expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe("1,000+ events"));
		expect(timeline.textContent).not.toContain("412");
		expect(vi.mocked(api.kubernetesChanges).mock.calls.some(([options]) => options?.since === since && options.until === until)).toBe(false);
	});

	it("states the change card's own answer for its window over an older read of the same window", async () => {
		const since = "2026-10-14T11:00:00.000Z";
		const until = "2026-10-14T12:00:00.000Z";
		window.history.replaceState(null, "", `/agent/kubernetes?view=timeline&since=${since}&until=${until}`);
		const item = { id: "c1", cluster: "production", kind: "Deployment", namespace: "shop", name: "api", uid: "api", type: "image_changed" as const, at: "2026-10-14T11:30:00Z" };
		const page = (total: number) => ({ items: [item], total, next: "more", gaps: [], sync: { state: "ready" as const, age_s: 0, partial: false } });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		// An earlier visit read the window as 400; the card has since counted the same window as 450.
		client.setQueryData(["kubernetes", "_", "kubernetes-changes", "window", `${since}/${until}`], page(400));
		client.setQueryData(["kubernetes", "_", "kubernetes-changes", "overview"], { ...page(450), requested_window: { since, until } });
		vi.mocked(api.kubernetesChanges).mockResolvedValue(page(999));
		vi.mocked(api.kubernetesTimeline).mockImplementation(async (options) => ({ items: [{ type: "change", id: item.id, at: item.at, change: item }], total: 1000, count_capped: true, crash_count: 500, counts: { change: 500, crash: 500, break: 0 }, since: options.since, until: options.until, gaps: [], sync: { state: "ready", age_s: 0, partial: false } }) as never);
		renderPage(client);
		const timeline = await screen.findByRole("region", { name: "Kubernetes change timeline" });
		await waitFor(() => expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe("450 changes, 1,000+ events in this time range"));
	});

	it("opens the change count's Timeline without filters left from an earlier visit", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const item = { id: "c1", cluster: "production", kind: "Deployment", namespace: "shop", name: "api", uid: "api", type: "image_changed" as const, at: new Date().toISOString() };
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [item], total: 7, gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesTimeline).mockImplementation(async (options) => {
			const counts = options.breaks ? { change: 0, crash: 0, break: 4 } : options.namespace || options.kind ? { change: 1, crash: 0, break: 0 } : { change: 7, crash: 2, break: 4 };
			return { items: [{ type: "change", id: item.id, at: item.at, change: item }], total: counts.change + counts.crash + counts.break, crash_count: counts.crash, counts, breaks_only: Boolean(options.breaks), since: options.since, until: options.until, gaps: [], sync: { state: "ready", age_s: 0, partial: false } } as never;
		});
		// Left over from an earlier Timeline visit: Breaks only, a namespace, a kind and a focused break.
		window.history.replaceState(null, "", "/agent/kubernetes?breaks=1&namespace=shop&kind=Pod&center=2026-10-14T12%3A00%3A00Z&root_uid=r1&occurrence_id=o1&crash_id=k1");
		renderPage(client);
		const card = await screen.findByRole("region", { name: "Break timeline" });
		const tile = within(card).getByRole("button", { name: /Changes in 60 min/ });
		await waitFor(() => expect(tile.getAttribute("data-change-count")).toBe("known"));
		fireEvent.click(tile);
		const timeline = await screen.findByRole("region", { name: "Kubernetes change timeline" });
		await waitFor(() => expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe("7 changes, 2 crashes and 4 breaks"));
		const opened = new URLSearchParams(screen.getByRole("status", { name: "Current location" }).textContent!.split("?")[1]);
		for (const field of ["breaks", "namespace", "kind", "center", "root_uid", "occurrence_id", "crash_id"]) expect(opened.has(field), field).toBe(false);
		const asked = vi.mocked(api.kubernetesTimeline).mock.calls.at(-1)![0];
		expect(asked.breaks).toBeUndefined();
		expect(asked.namespace || undefined).toBeUndefined();
		expect(asked.kind || undefined).toBeUndefined();
	});

	it("refreshes all overview summaries with the cluster snapshot", async () => {
		renderPage();
		await screen.findByRole("img", { name: /Change activity in twelve/ });
		const queries = [api.kubernetesIssues, api.kubernetesTop, api.kubernetesReleases, api.kubernetesTraffic, api.kubernetesChanges];
		const initialCalls = queries.map((query) => vi.mocked(query).mock.calls.length);
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => queries.forEach((query, index) => expect(vi.mocked(query).mock.calls.length).toBeGreaterThan(initialCalls[index])));
	});

	 it("places Timeline before capacity without paired heights and retains rolling counts", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const intervals = vi.spyOn(window, "setInterval");
		const previous = { items: [{ id: "recent", cluster: "production", kind: "Pod", namespace: "shop", name: "recent-api", uid: "recent-api", type: "created" as const, at: new Date().toISOString() }], gaps: [], sync: { state: "ready", age_s: 0, partial: false } };
		vi.mocked(api.kubernetesChanges).mockResolvedValueOnce(previous);
		renderPage(client);
		await screen.findByRole("region", { name: "Break timeline" });
		await waitFor(() => expect(client.isFetching()).toBe(0));
		const card = screen.getByRole("region", { name: "Break timeline" });
		const topologyCard = screen.getByRole("region", { name: "Overview topology" }).querySelector("article")!;
		expect(card.className).not.toContain("h-[26rem]");
		expect(topologyCard.className).not.toContain("h-[26rem]");
		expect(card.compareDocumentPosition(screen.getByRole("heading", { name: "CPU capacity" })) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
		let completeRefresh!: (page: Awaited<ReturnType<typeof api.kubernetesChanges>>) => void;
		vi.mocked(api.kubernetesChanges).mockImplementationOnce(() => new Promise((resolve) => { completeRefresh = resolve; }));
		const refreshWindow = intervals.mock.calls.find(([callback, delay]) => delay === 30_000 && String(callback).includes("refetchChanges"))?.[0];
		intervals.mockRestore();
		if (typeof refreshWindow !== "function") throw new Error("Change activity must register a 30-second refresh interval");
		await act(async () => { refreshWindow(); });
		await waitFor(() => expect(api.kubernetesChanges).toHaveBeenCalledTimes(2));
		const options = vi.mocked(api.kubernetesChanges).mock.calls[1][0]!;
		// The window is the last hour in whole minutes: the start rounded down,
		// the end rounded up, so polls within a minute ask the same window.
		expect(Date.parse(options.since!) % 60_000).toBe(0);
		expect(Date.parse(options.until!) % 60_000).toBe(0);
		expect(Date.parse(options.until!) - Date.parse(options.since!)).toBeGreaterThanOrEqual(60 * 60_000);
		expect(Date.parse(options.until!) - Date.parse(options.since!)).toBeLessThanOrEqual(61 * 60_000);
		expect(vi.mocked(api.kubernetesChanges).mock.calls[1][2]).toBe("single");
		expect(within(card).getByRole("button", { name: /Changes in 60 min/ }).textContent).toContain("1");
		expect(within(card).queryByRole("status", { name: "Loading change history" })).toBeNull();
		expect(client.getQueriesData({ queryKey: ["kubernetes", "_", "kubernetes-changes", "overview"] })).toHaveLength(1);
		await act(async () => {
			completeRefresh({ ...previous, items: [previous.items[0], { ...previous.items[0], id: "updated", name: "updated-api" }] });
		});
		await waitFor(() => expect(within(card).getByRole("button", { name: /Changes in 60 min/ }).textContent).toContain("2"));
	});

	it("keeps loaded Overview sections visible throughout a manual refresh", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		renderPage(client);
		await screen.findByRole("region", { name: "Cluster health" });
		await waitFor(() => expect(client.isFetching()).toBe(0));
		const topology = screen.getByRole("region", { name: "Overview topology" });
		const history = screen.getByRole("region", { name: "Break timeline" });
		const queries = [api.kubernetesOverview, api.kubernetesUsage, api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesIssues, api.kubernetesTop, api.kubernetesChanges, api.kubernetesReleases, api.kubernetesTraffic];
		for (const query of queries) vi.mocked(query).mockImplementationOnce(() => new Promise(() => {}));
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => expect(client.isFetching()).toBeGreaterThan(0));
		expect(screen.getByRole("region", { name: "Overview topology" })).toBe(topology);
		expect(screen.getByRole("region", { name: "Break timeline" })).toBe(history);
		expect(screen.queryByRole("region", { name: "Nodes" })).toBeNull();
		expect(screen.queryByLabelText("Loading Kubernetes overview")).toBeNull();
		for (const label of ["Loading change history", "Loading issue summary", "Loading usage ranking", "Loading release summary", "Loading traffic summary"]) expect(screen.queryByRole("status", { name: label })).toBeNull();
	});

	it("retains loaded Overview evidence after transient refresh failures", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "cached-api" }], counts: { Deployment: 1 }, truncated: false });
		renderPage(client);
		await screen.findByRole("region", { name: "Cluster health" });
		await waitFor(() => expect(client.isFetching()).toBe(0));
		const queries = [api.kubernetesOverview, api.kubernetesUsage, api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesIssues, api.kubernetesTop, api.kubernetesChanges, api.kubernetesReleases, api.kubernetesTraffic];
		for (const query of queries) vi.mocked(query).mockRejectedValueOnce(new ApiError(503, "Temporarily unavailable"));
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => expect(client.isFetching()).toBe(0));
		expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
		fireEvent.click(screen.getByRole("tab", { name: "Workloads" }));
		expect(within(screen.getByRole("region", { name: "Workloads" })).getByText("cached-api")).toBeTruthy();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		expect(within(screen.getByRole("region", { name: "Nodes" })).getByText("node-a")).toBeTruthy();
		expect(screen.queryByRole("alert")).toBeNull();
		expect(screen.queryByLabelText("Loading Kubernetes overview")).toBeNull();
		expect(screen.queryByText("Could not load recent changes.")).toBeNull();
	});

	it.each([0, 3])("does not infer cluster health from %s ready nodes and no warnings", async (nodes) => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes, ready_nodes: nodes, pods: 4, running_pods: 2, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, metrics_fresh: false, truncated: false });
		renderPage();
		const health = await screen.findByRole("region", { name: "Cluster health" });
		expect(within(health).queryByText("Healthy")).toBeNull();
		expect(within(health).getByText(/^Updated \d+ s ago$/)).toBeTruthy();
		expect(within(health).queryByText("Sync unknown")).toBeNull();
	});

	it("names a pod in the usage ranking without the bare length of its sample or its owner's kind", async () => {
		vi.mocked(api.kubernetesTop).mockResolvedValue({ items: [{ kind: "Pod", namespace: "kube-system", name: "etcd-control-plane", cpu: "250m", memory: "64Mi", window: "15s", owner: { kind: "Node", name: "control-plane" } }], items_available: true, total: 1, truncated: false, availability: "available", fresh: true, sync: { state: "ready", age_s: 0, partial: false } });
		renderPage();
		const name = await screen.findByText("kube-system/etcd-control-plane");
		expect(name.parentElement!.textContent).toBe("kube-system/etcd-control-plane");
	});

	it("titles the Helm releases without saying where Versus reads them", async () => {
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Helm" }));
		const releases = await screen.findByRole("region", { name: "Helm releases" });
		expect(releases.querySelector("header")!.textContent).toBe("Helm releases");
	});

	it("does not present partial ranking metadata as an overview warning", async () => {
		vi.mocked(api.kubernetesTop).mockResolvedValue({ items: [], items_available: true, total: 0, truncated: false, availability: "available", fresh: true, sync: { state: "ready", age_s: 0, partial: true } });
		renderPage();
		await screen.findByText("Top pod usage");
		expect(screen.queryByText("Usage ranking is partial.")).toBeNull();
	});
	it("shows accurate capacity meters and keeps unavailable metrics distinct from zero", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, requested_cpu: "6", allocatable_cpu: "4", usage_cpu: "0", requested_memory: "2Gi", allocatable_memory: "8Gi", metrics_fresh: false, truncated: true });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 3, cpu: "0", observed_at: "2026-08-30T12:01:00Z" }, pod_metrics: { availability: "unavailable", fresh: false, complete: false, total: 0 }, pods: [], nodes: [], truncated: false });
		renderPage();
		const cpu = await screen.findByRole("meter", { name: "CPU in use" });
		expect(cpu.getAttribute("aria-valuenow")).toBe("0");
		const reserved = screen.getByRole("meter", { name: "CPU reserved by requests" });
		expect(reserved.getAttribute("aria-valuenow")).toBe("100");
		expect(reserved.getAttribute("aria-valuetext")).toBe("150% of allocatable");
		expect(screen.getByRole("meter", { name: "Memory reserved by requests" }).getAttribute("aria-valuenow")).toBe("25");
		expect(screen.queryByRole("meter", { name: "Memory in use" })).toBeNull();
		const health = within(screen.getByRole("region", { name: "Cluster health" }));
		expect(health.queryByText("Partial visibility")).toBeNull();
		expect(screen.queryByRole("button", { name: "Incomplete data" })).toBeNull();
	});

	it("uses fresh usage aggregates when overview inventory metrics are unavailable", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 0, ready_nodes: 0, pods: 0, running_pods: 0, namespaces: 0, active_namespaces: 0, workloads: 0, warnings: 0, usage_source: "unavailable", metrics_status: "unavailable", metrics_fresh: false, truncated: true, partial_failures: [{ resource_id: "core~v1~pods", class: "forbidden" }] });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 3, cpu: "2", memory: "4Gi", observed_at: "2026-08-30T12:01:00Z" }, pod_metrics: { availability: "unavailable", fresh: false, complete: false, total: 0 }, pods: [], nodes: [], truncated: false });
		renderPage();

		expect(await screen.findByText("Metrics available")).toBeTruthy();
		expect(screen.getByText("From Node metrics")).toBeTruthy();
		expect(screen.getByText("CPU in use: 2 cores, memory in use: 4 GiB")).toBeTruthy();
		expect(screen.getByText(/Usage up to date/)).toBeTruthy();
	});

	it("prefers one fresh aggregate usage snapshot over stale overview metrics", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T11:00:00Z", nodes: 3, ready_nodes: 3, pods: 20, running_pods: 20, namespaces: 2, active_namespaces: 2, workloads: 4, warnings: 0, usage_cpu: "99", usage_memory: "999Gi", usage_source: "pod_metrics", metrics_status: "stale", metrics_observed_at: "2026-08-30T11:00:00Z", metrics_fresh: false, truncated: false });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:00:00Z", availability: "available", fresh: true, node_metrics: { availability: "stale", fresh: false, complete: true, total: 5, cpu: "500m", memory: "512Mi", observed_at: "2026-08-30T11:59:00Z" }, pod_metrics: { availability: "available", fresh: true, complete: true, total: 13, cpu: "750m", memory: "2Gi", observed_at: "2026-08-30T12:00:00Z" }, pods: [{ kind: "Pod", namespace: "shop", name: "sample-only", cpu: "1", memory: "4Gi" }], nodes: [], truncated: true });
		renderPage();
		expect(await screen.findByText("Metrics available")).toBeTruthy();
		expect(screen.getByText("From Pod metrics")).toBeTruthy();
		expect(screen.getByText("CPU in use: 0.75 cores, memory in use: 2 GiB")).toBeTruthy();
		expect(screen.getByText("Usage up to date; read from 13 Pods and 5 Nodes; some values are missing")).toBeTruthy();
		expect(within(capacityCell("CPU capacity", "Usage")).getByText("0.75 CPU cores")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Usage")).getByText("2 GiB")).toBeTruthy();
		// The small uppercase labels use the secondary text tone (5.9:1 on the light theme's white), not the faint one (3.2:1).
		const usageLabel = within(capacityCell("CPU capacity", "Usage")).getByText("Usage");
		expect(usageLabel.className).toContain("text-ink-300");
		expect(usageLabel.className).not.toContain("text-ink-400");
		expect(screen.queryByText("99 CPU cores")).toBeNull();
		expect(screen.queryByText("999 GiB")).toBeNull();
	});

	it("keeps a fresh complete node aggregate fresh when pod metrics are stale and partial", async () => {
		vi.mocked(api.kubernetesTop).mockResolvedValue({ items: [], items_available: true, total: 0, truncated: false, availability: "stale", fresh: false, sync: { state: "ready", age_s: 0, partial: true } });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: false, node_metrics: { availability: "available", fresh: true, complete: true, total: 3, cpu: "2", memory: "4Gi", observed_at: "2026-08-30T12:01:00Z" }, pod_metrics: { availability: "stale", fresh: false, complete: false, total: 13 }, pods: [], nodes: [], truncated: false });
		renderPage();
		expect(await screen.findByText("Metrics available")).toBeTruthy();
		expect(screen.getByText("From Node metrics")).toBeTruthy();
		expect(screen.getByText("CPU in use: 2 cores, memory in use: 4 GiB")).toBeTruthy();
		expect(screen.getByText("Usage up to date; read from an unknown number of Pods and 3 Nodes")).toBeTruthy();
		expect(within(capacityCell("CPU capacity", "Usage")).getByText("2 CPU cores")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Usage")).getByText("4 GiB")).toBeTruthy();
	});

	it("rejects fresh but incomplete metrics aggregates", async () => {
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: false, total: 8, cpu: "500m", memory: "512Mi" }, pod_metrics: { availability: "available", fresh: true, complete: false, total: 97, cpu: "2", memory: "4Gi" }, truncated: true });
		renderPage();
		expect(await screen.findByText("CPU in use: Unavailable, memory in use: Unavailable")).toBeTruthy();
		expect(screen.getByText(/so there is no total/)).toBeTruthy();
		expect(screen.getByText(/read from an unknown number of Pods and an unknown number of Nodes/)).toBeTruthy();
		expect(screen.queryByText("0.5 CPU cores")).toBeNull();
		expect(screen.queryByText("2 CPU cores")).toBeNull();
	});

	it("falls back as one snapshot to trustworthy overview metrics when usage is incomplete", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, usage_cpu: "600m", usage_memory: "1Gi", usage_source: "node_metrics", metrics_status: "stale", metrics_observed_at: "2026-08-30T11:59:00Z", metrics_fresh: false, truncated: false });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: false, total: 3, cpu: "99", memory: "99Gi" }, truncated: false });
		renderPage();
		expect(await screen.findByText("Metrics stale")).toBeTruthy();
		expect(screen.getByText("CPU in use: 0.6 cores, memory in use: 1 GiB")).toBeTruthy();
		expect(screen.getByText(/so the last saved figures are shown/)).toBeTruthy();
		expect(screen.queryByText("99 CPU cores")).toBeNull();
	});

	it("uses one trustworthy overview snapshot when the usage read fails", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, usage_cpu: "700m", usage_memory: "1Gi", usage_source: "node_metrics", metrics_status: "available", metrics_observed_at: "2026-08-30T12:00:00Z", metrics_fresh: true, truncated: false });
		vi.mocked(api.kubernetesUsage).mockRejectedValueOnce(new Error("usage endpoint unavailable"));
		renderPage();
		expect(await screen.findByText("Metrics available")).toBeTruthy();
		expect(screen.getByText("CPU in use: 0.7 cores, memory in use: 1 GiB")).toBeTruthy();
		expect(await screen.findByText("CPU and memory usage could not be read; showing the last saved figures")).toBeTruthy();
	});

	it("starts the Topology read with the cluster reads and says once that it is checking access", async () => {
		const asked: string[] = [];
		vi.stubGlobal("fetch", vi.fn(async (input: string) => {
			const url = new URL(input, "http://versus.test");
			asked.push(url.pathname);
			return new Response(JSON.stringify({ error: "warming", code: "inventory_not_ready", retryable: true }), { status: 503, headers: { "Content-Type": "application/json" } });
		}));
		try {
			// The overview has not answered and does not: the tab must not wait for it.
			vi.mocked(api.kubernetesOverview).mockImplementation(() => new Promise(() => {}));
			window.history.replaceState(null, "", "/agent/kubernetes?view=topology");
			renderPage();
			expect(await screen.findByText("Checking access to stored data…")).toBeTruthy();
			expect(asked).toContain("/api/admin/kubernetes/topology");
			expect(screen.getAllByText("Checking access to stored data…")).toHaveLength(1);
			expect(screen.queryByLabelText("Loading Kubernetes overview")).toBeNull();
		} finally {
			vi.unstubAllGlobals();
		}
	});

	it("opens the Topology tab from the Overview's small map", async () => {
		renderPage();
		const topology = await screen.findByRole("region", { name: "Overview topology" });
		const map = topology.querySelector("[data-mini-map]") as HTMLElement;
		expect(map.style.height).toBe("176px");
		fireEvent.click(await within(topology).findByRole("button", { name: "Open the map" }));
		expect(screen.getByRole("tab", { name: "Topology" }).getAttribute("aria-selected")).toBe("true");
	});

	it("opens overview card destinations without bounded-activity warnings", async () => {
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [], next: "next-page", sync: { state: "ready", age_s: 0, partial: true } });
		renderPage();
		await screen.findByRole("img", { name: /Change activity in twelve/ });
		expect(screen.queryByText("Change activity reflects bounded history; view the timeline for more.")).toBeNull();
		expect(screen.queryByText("The issue summary is bounded; view all issues for more results.")).toBeNull();
		expect(screen.queryByText("Relationship summary is bounded or partially synchronized; view all relationships for details.")).toBeNull();
		fireEvent.click(screen.getByRole("button", { name: "Full topology", exact: true }));
		expect(screen.getByRole("tab", { name: "Topology" }).getAttribute("aria-selected")).toBe("true");
		fireEvent.click(screen.getByRole("tab", { name: "Overview" }));
		fireEvent.click(await screen.findByRole("button", { name: "View all releases", exact: true }));
		expect(screen.getByRole("tab", { name: "Helm" }).getAttribute("aria-selected")).toBe("true");
	});
	it("automatically lists Rollouts and shows the backend unavailable reason", async () => {
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "GitOps" }));
		expect(await screen.findByText("Argo Rollouts API is not discovered")).toBeTruthy();
		expect(api.kubernetesRollouts).toHaveBeenCalledWith({ limit: 20, cursor: undefined });
		expect(screen.queryByRole("textbox", { name: "Rollout namespace" })).toBeNull();
		expect(screen.queryByRole("textbox", { name: "Rollout name" })).toBeNull();
	});

	it("pages Issues with the returned cursor and does not label next-page evidence partial", async () => {
		const issue = (name: string) => ({ root: { kind: "Deployment", namespace: "payments", name, api_version: "apps/v1" }, rule: "workload.unavailable", severity: "warning" as const, count: 1 });
		vi.mocked(api.kubernetesIssues).mockImplementation(async (options = {}) => options.cursor
			? { items: [issue("checkout-b")], totals: { warning: 1 }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } }
			: { items: [issue("checkout-a")], totals: { warning: 1 }, next: "issues-next", truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
		const view = renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
		expect(await screen.findByRole("button", { name: openResource("checkout-a") })).toBeTruthy();
		expect(screen.queryByText("Issue evidence is partial; the server returned bounded results.")).toBeNull();
		fireEvent.click(screen.getByRole("button", { name: "Next page" }));
		expect(await screen.findByRole("button", { name: openResource("checkout-b") })).toBeTruthy();
		expect(api.kubernetesIssues).toHaveBeenCalledWith(expect.objectContaining({ namespace: "", severity: "", limit: 20, cursor: "issues-next" }), expect.any(AbortSignal));
		expect(view.container.textContent).not.toContain("·");
	});

	it("shows one severity count for the selected filter and never Unknown for it", async () => {
		const issue = { root: { kind: "Deployment", namespace: "payments", name: "checkout", api_version: "apps/v1" }, rule: "workload.unavailable", severity: "critical" as const, count: 1 };
		vi.mocked(api.kubernetesIssues).mockImplementation(async (options = {}) => options.severity
			? { items: [issue], totals: { critical: 1 }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } }
			: { items: [issue], totals: { critical: 1, warning: 2, info: 3 }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
		const issues = await screen.findByRole("region", { name: "Kubernetes issues" });
		await within(issues).findByLabelText("critical count");
		expect(within(issues).getByLabelText("critical count").textContent).toBe("1");
		expect(within(issues).getByLabelText("warning count").textContent).toBe("2");
		expect(within(issues).getByLabelText("info count").textContent).toBe("3");
		fireEvent.change(screen.getByLabelText("Issue severity"), { target: { value: "critical" } });
		await waitFor(() => expect(within(issues).getByLabelText("critical count").textContent).toBe("1"));
		expect(within(issues).queryByLabelText("warning count")).toBeNull();
		expect(within(issues).queryByLabelText("info count")).toBeNull();
		expect(within(issues).queryByText("Unknown")).toBeNull();
	});

	it("still shows Unknown for an incomplete snapshot", async () => {
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [], totals: { critical: 1 }, truncated: false, sync: { state: "ready", age_s: 0, partial: true } });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
		const issues = await screen.findByRole("region", { name: "Kubernetes issues" });
		await waitFor(() => expect(within(issues).getAllByText("Unknown")).toHaveLength(3));
	});

	it("shows only the selected severity as Unknown when its snapshot is incomplete", async () => {
		const issue = { root: { kind: "Deployment", namespace: "payments", name: "checkout", api_version: "apps/v1" }, rule: "workload.unavailable", severity: "critical" as const, count: 1 };
		vi.mocked(api.kubernetesIssues).mockImplementation(async (options = {}): Promise<KubernetesIssuePage> => options.severity
			? { items: [], totals: { warning: 4 }, truncated: false, sync: { state: "ready", age_s: 0, partial: true } }
			: { items: [issue], totals: { critical: 1, warning: 2, info: 3 }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
		const issues = await screen.findByRole("region", { name: "Kubernetes issues" });
		await within(issues).findByLabelText("warning count");
		fireEvent.change(screen.getByLabelText("Issue severity"), { target: { value: "warning" } });
		await waitFor(() => expect(within(issues).getByLabelText("warning count").textContent).toBe("Unknown"));
		expect(within(issues).getAllByText("Unknown")).toHaveLength(1);
		expect(within(issues).queryByLabelText("critical count")).toBeNull();
		expect(within(issues).queryByLabelText("info count")).toBeNull();
	});

	it("counts zero, not Unknown, for a selected severity with no matches in a complete snapshot", async () => {
		const issue = { root: { kind: "Deployment", namespace: "payments", name: "checkout", api_version: "apps/v1" }, rule: "workload.unavailable", severity: "critical" as const, count: 1 };
		// The server counts only the severities it matched, so an empty filtered page has no key for the selection.
		vi.mocked(api.kubernetesIssues).mockImplementation(async (options = {}): Promise<KubernetesIssuePage> => options.severity
			? { items: [], totals: {}, truncated: false, sync: { state: "direct", age_s: 0, partial: false } }
			: { items: [issue], totals: { critical: 1 }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
		const issues = await screen.findByRole("region", { name: "Kubernetes issues" });
		await within(issues).findByLabelText("critical count");
		fireEvent.change(screen.getByLabelText("Issue severity"), { target: { value: "info" } });
		await screen.findByText("No issues match these filters.");
		expect(within(issues).queryByLabelText("critical count")).toBeNull();
		expect(within(issues).getByLabelText("info count").textContent).toBe("0");
		expect(within(issues).queryByText("Unknown")).toBeNull();
	});

	it("shows an accessible skeleton while an Issues filter request is pending", async () => {
		vi.mocked(api.kubernetesIssues).mockImplementation((options = {}) => options.severity
			? new Promise(() => {})
			: Promise.resolve({ items: [], totals: {}, truncated: false, sync: { state: "direct", age_s: 0, partial: false } }));
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
		await screen.findByText("No issues match these filters.");
		fireEvent.change(screen.getByLabelText("Issue severity"), { target: { value: "warning" } });
		expect(await screen.findByRole("status", { name: "Loading grouped issues" })).toBeTruthy();
	});

	it("lists unreadable workload kinds in a quiet coverage disclosure", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [], counts: {}, truncated: true, partial_failures: [{ resource_id: "batch~v1~cronjobs", class: "forbidden" }] });
		renderWorkloads();
		const workloads = await screen.findByRole("region", { name: "Workloads" });
		const disclosure = await within(workloads).findByRole("button", { name: "Incomplete data" });
		expect(disclosure.getAttribute("aria-expanded")).toBe("false");
		fireEvent.click(disclosure);
		expect(screen.getByText("CronJob is not readable with this connector's permissions.")).toBeTruthy();
	});

	it("formats rational pod CPU for the top usage summary, without the bare length of its sample", async () => {
		vi.mocked(api.kubernetesTop).mockResolvedValue({ items: [{ kind: "Pod", namespace: "payments", name: "checkout", cpu: "150920827/250000000", memory: "1048576", window: "19.082s" }], items_available: true, total: 1, truncated: false, availability: "available", fresh: true, sync: { state: "ready", age_s: 0, partial: false } });
		renderPage();
		expect(await screen.findByText("0.6 CPU cores")).toBeTruthy();
		expect(document.body.textContent).not.toMatch(/CPU [\d.]+ CPU/);
		expect(screen.getByText("Memory 1 MiB")).toBeTruthy();
		expect(screen.queryByText(/^\S*19(?:\.\d+)? ?s$/)).toBeNull();
	});

	it("explains previous-container unavailability without crashing the log drawer", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "default", name: "api" }], counts: { Pod: 1 }, truncated: false });
		vi.mocked(api.kubernetesPodLogStream).mockImplementation(async (_namespace, _pod, options, emit) => {
			emit({ event: options.previous ? "error" : "end", code: "previous_unavailable", text: "", container: "app" });
		});
		renderWorkloads();
		fireEvent.click(await screen.findByRole("button", { name: /^api, default, Pod, / }));
		fireEvent.click(screen.getByRole("tab", { name: "Logs" }));
		fireEvent.click(await screen.findByLabelText("Previous container logs"));
		expect(await screen.findByText(/The container has not restarted, so it has no earlier logs\./)).toBeTruthy();
		expect(screen.queryByText("Couldn't render this page")).toBeNull();
	});

	it("opens grouped issue roots in the shared resource drawer", async () => {
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [{ root: { kind: "Deployment", namespace: "payments", name: "checkout", api_version: "apps/v1" }, rule: "workload.unavailable", severity: "critical", count: 2, examples: [{ kind: "Pod", namespace: "payments", name: "checkout-a" }] }], totals: { critical: 1 }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Issues" }));
		fireEvent.click(await screen.findByRole("button", { name: openResource("checkout") }));
		const drawer = await screen.findByRole("dialog", { name: "Details panel" });
		expect(within(drawer).getByRole("heading", { name: "Deployment payments/checkout" })).toBeTruthy();
		expect(new URLSearchParams(window.location.search).get("r")).toBe("apps~v1~deployments/payments/checkout");
	});

	it("puts the saved-history warning of a live Issues page in the top bar, not the Issues card", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [{ root: { kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid" }, rule: "pod.crash_loop", severity: "critical", count: 2, broken: true, partial: true }], totals: { critical: 1 }, truncated: false, sync: { state: "ready", age_s: 0, partial: true }, partial_failures: [{ resource_id: "kubernetes.history", class: "historical_evidence_unavailable" }] });
		renderPage();
		const section = await screen.findByRole("region", { name: "Kubernetes issues" });
		await within(section).findByRole("button", { name: openResource("checkout") });
		const sentence = "Saved break history could not be read, so break times are hidden. Versus tries again on the next refresh.";
		expect(within(section).queryByText(sentence)).toBeNull();
		const markers = screen.getAllByRole("button", { name: "Incomplete data" }).filter((button) => !section.contains(button));
		expect(markers).toHaveLength(1);
		fireEvent.click(markers[0]);
		expect(within(await screen.findByRole("region", { name: "Resource coverage details" })).getByText(sentence)).toBeTruthy();
	});

	it.each([401, 403])("hides cached Issues roots and counts after HTTP %s", async (status) => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [{ root: { kind: "Deployment", namespace: "shop", name: "private-root", uid: "private-uid" }, rule: "workload.unavailable", severity: "critical", count: 2 }], totals: { critical: 8 }, truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
		renderPage(client);
		expect(await screen.findByRole("button", { name: openResource("private-root") })).toBeTruthy();
		await waitFor(() => expect(client.isFetching()).toBe(0));
		vi.mocked(api.kubernetesIssues).mockRejectedValueOnce(new ApiError(status, "Access denied"));
		await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-issues"] }); });
		expect(await screen.findByText("Could not load the issues.")).toBeTruthy();
		expect(screen.queryByRole("button", { name: openResource("private-root") })).toBeNull();
		expect(screen.queryByLabelText("critical count")).toBeNull();
	});

	it.each(["Issues", "Overview"] as const)("keeps long issue details on a full-width mobile track in %s", async (view) => {
		const name = "checkout-api-with-a-long-unbroken-resource-name-for-mobile-triage";
		const example = `${name}-replica-pod`;
		const lastSeen = "2026-10-06T07:06:30Z";
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [{ root: { kind: "Deployment", namespace: "payments", name, api_version: "apps/v1" }, rule: "workload.unavailable", severity: "critical", count: 2, last_seen: lastSeen, examples: [{ kind: "Pod", namespace: "payments", name: example }] }], totals: { critical: 1 }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: view }));
		const title = await screen.findByRole("button", { name: openResource(name) });
		const row = title.closest("article")!;
		// A long subject stays on one line and ellipsizes instead of breaking
		// between letters; the full name stays available as a tooltip.
		expect(title.className).toContain("truncate");
		expect(title.className).not.toContain("break-all");
		expect(title.getAttribute("title")).toBe(`payments/${name}`);
		expect(row.className).toContain("min-w-0");
		expect(within(row).getByText("Pods unavailable")).toBeTruthy();
		expect(within(row).getByText("2 pods affected")).toBeTruthy();
		if (view === "Issues") {
		 expect(within(row).getByRole("button", { name: `Expand ${name}` }).getAttribute("aria-expanded")).toBe("false");
		 expect(within(row).queryByText(`Examples: ${example}`)).toBeNull();
		} else {
		 expect(row.tagName).toBe("ARTICLE");
		}
	});

	it("uses bounded resource search and opens the URL-addressable drawer", async () => {
		vi.mocked(api.kubernetesSearch).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "payments", name: "checkout-api" }], truncated: false });
		renderPage();
		fireEvent.keyDown(window, { key: "k", metaKey: true });
		const palette = await screen.findByRole("dialog", { name: "Kubernetes command palette" });
		fireEvent.change(within(palette).getByRole("combobox"), { target: { value: "checkout" } });
		await waitFor(() => expect(api.kubernetesSearch).toHaveBeenCalledWith("", "checkout", 20), { timeout: 1000 });
		fireEvent.click(await within(palette).findByRole("option", { name: /checkout-api/ }));
		expect(await screen.findByRole("heading", { name: "Deployment payments/checkout-api" })).toBeTruthy();
		expect(new URLSearchParams(window.location.search).get("r")).toBe("apps~v1~deployments/payments/checkout-api");
	});

	it("offers six resource views and safe projected YAML without a diagnosis tab", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", summary: { ready: 2, data: "secret-canary", nested: { token: "secret-canary", safe: "projected" } } } });
		vi.mocked(api.kubernetesDiagnose).mockResolvedValue({ workload: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", ready: 2, desired: 3, truncated: false }, warning_events: [], changes: [{ id: "change-diagnosis", cluster: "production", kind: "Deployment", namespace: "default", name: "checkout", uid: "uid-checkout", type: "image_changed", at: "2026-10-05T12:00:00Z" }], neighborhood: { nodes: [{ id: "uid-checkout", kind: "Deployment", namespace: "default", name: "checkout", group: "default" }, { id: "uid-service", kind: "Service", namespace: "default", name: "checkout", group: "default" }], edges: [{ from: "uid-service", to: "uid-checkout", type: "exposes" }], omitted: {}, sync: { state: "ready", age_s: 0, partial: false } }, truncated: false, sync: { state: "direct", age_s: 0, partial: false } });
		renderWorkloads();
		fireEvent.click(await screen.findByRole("button", { name: /^checkout, default, Deployment, / }));
		expect(screen.getByRole("tab", { name: "Logs" })).toBeTruthy();
		expect(screen.queryByRole("tab", { name: "Actions" })).toBeNull();
		expect(api.kubernetesWorkloadLogs).not.toHaveBeenCalled();
		fireEvent.click(screen.getByRole("tab", { name: "YAML" }));
		const yamlRegion = await screen.findByRole("region", { name: "YAML" });
		fireEvent.click(screen.getByRole("button", { name: "Unfold all" }));
		const yaml = yamlRegion.textContent!;
		expect(yaml).toContain("name: checkout");
		expect(yaml).toContain("safe: projected");
		expect(yaml).not.toContain("secret-canary");
		const tabs = screen.getByRole("tablist", { name: "Resource detail views" });
		expect(within(tabs).getAllByRole("tab").map((tab) => tab.textContent)).toEqual(["Overview", "Logs", "Events", "YAML", "Related", "Timeline"]);
		expect(within(tabs).queryByRole("tab", { name: "Diagnosis" })).toBeNull();
		expect(api.kubernetesDiagnose).not.toHaveBeenCalled();
	});

	it("renders projected timeline changes and gaps", async () => {
		const change = { id: "change-1", cluster: "production", kind: "Deployment", namespace: "payments", name: "checkout", uid: "uid-1", type: "image_changed" as const, fields: [{ path: "containers.images", from: "checkout:v1", to: "checkout:v2" }], at: new Date(Date.now() - 60_000).toISOString() };
		vi.mocked(api.kubernetesTimeline).mockResolvedValue({ items: [{ type: "change", id: change.id, at: change.at, change }], total: 1, crash_count: 0, counts: { change: 1, crash: 0, break: 0 }, since: "2026-10-05T11:00:00Z", until: change.at, gaps: [{ from: "2026-10-05T11:00:00Z", to: "2026-10-05T11:05:00Z" }], sync: { state: "ready", age_s: 0, partial: false } });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Timeline" }));
		const marker = await screen.findByRole("button", { name: "Open change details" });
		fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
		expect(screen.getByText("History is missing for part of this time range")).toBeTruthy();
		fireEvent.click(marker);
		const drawer = await screen.findByRole("dialog", { name: "Details panel" });
		expect(within(drawer).getByRole("tab", { name: "Timeline" }).getAttribute("aria-selected")).toBe("true");
		expect(await within(drawer).findByRole("region", { name: "Resource change history" })).toBeTruthy();
	});

	it("renders observed traffic edges with source and freshness", async () => {
		vi.mocked(api.kubernetesTraffic).mockResolvedValue({ available: true, source: "otel", window: "15m", observed_at: new Date(Date.now() - 60_000).toISOString(), edges: [{ from: { namespace: "shop", kind: "Deployment", name: "web" }, to: { namespace: "shop", kind: "Deployment", name: "api" }, rate_per_sec: 12.5, error_rate: 0.025, p95_ms: 84, bytes_per_sec: 2048 }], unmapped: 2, external: ["payments.example"], truncated: false });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Traffic" }));
		const traffic = await screen.findByRole("region", { name: "Kubernetes traffic flows" });
		expect(await within(traffic).findByText("Deployment shop/web")).toBeTruthy();
		expect(within(traffic).getByText("Deployment shop/api")).toBeTruthy();
		expect(within(traffic).getByText("12.5 req/s")).toBeTruthy();
		expect(within(traffic).getByText("2.5%")).toBeTruthy();
		expect(within(traffic).getByText("Source: OpenTelemetry")).toBeTruthy();
		expect(within(traffic).getByText("Up to date")).toBeTruthy();
		expect(within(traffic).getByText("2 connections from unknown workloads")).toBeTruthy();
		expect(within(traffic).getByText("External destinations: payments.example")).toBeTruthy();
		expect(within(traffic).getByRole("columnheader", { name: "Data rate" })).toBeTruthy();
		expect(within(traffic).getByText("2,048 B/s")).toBeTruthy();
		expect(api.kubernetesTraffic).toHaveBeenCalledWith({ namespace: undefined, window: "15m" });
	});

	it("shows stale and license-unavailable traffic states without synthetic edges", async () => {
		vi.mocked(api.kubernetesTraffic).mockResolvedValue({ available: true, source: "otel", window: "5m", observed_at: new Date(Date.now() - 10 * 60_000).toISOString(), edges: [], unmapped: 0, truncated: false });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Traffic" }));
		const traffic = await screen.findByRole("region", { name: "Kubernetes traffic flows" });
		expect(await within(traffic).findByText("Out of date")).toBeTruthy();

		vi.mocked(api.kubernetesTraffic).mockResolvedValue({ available: false, reason: "Telemetry license is required", window: "15m", unmapped: 0, truncated: false });
		fireEvent.change(within(traffic).getByRole("combobox", { name: "Traffic window" }), { target: { value: "1h" } });
		expect(await within(traffic).findByText("License required")).toBeTruthy();
		expect(within(traffic).getByText("Telemetry license is required")).toBeTruthy();
		expect(within(traffic).queryByText(/req\/s/)).toBeNull();
	});

	it("leaves a traffic value its source does not report empty, and counts unknown workloads only when there are some", async () => {
		vi.mocked(api.kubernetesTraffic).mockResolvedValue({ available: true, source: "otel", window: "5m", observed_at: new Date(Date.now() - 30_000).toISOString(), edges: [{ from: { namespace: "shop", kind: "Deployment", name: "web" }, to: { namespace: "shop", kind: "Deployment", name: "api" }, rate_per_sec: null, error_rate: null, p95_ms: null, bytes_per_sec: null }], unmapped: 0, truncated: false });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Traffic" }));
		const traffic = await screen.findByRole("region", { name: "Kubernetes traffic flows" });
		expect(await within(traffic).findByText("Up to date")).toBeTruthy();
		expect(within(traffic).getByText("Last 5m")).toBeTruthy();
		expect(within(within(traffic).getAllByRole("row")[1]).getAllByRole("cell").map((cell) => cell.textContent)).toEqual(["Deployment shop/api", "", "", "", ""]);
		expect(within(traffic).queryByText("Unavailable")).toBeNull();
		expect(traffic.textContent).not.toContain("unknown workloads");
		expect(traffic.querySelector("footer")).toBeNull();
	});

	it("keeps the six drawer tabs on one accessible rail with keyboard access to Timeline", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?r=core~v1~pods/default/api");
		renderPage();
		const tabs = await screen.findByRole("tablist", { name: "Resource detail views" });
		expect(tabs.classList.contains("grid-cols-3")).toBe(false);
		expect(tabs.classList.contains("overflow-x-auto")).toBe(true);
		expect(within(tabs).getAllByRole("tab").map((tab) => tab.textContent)).toEqual(["Overview", "Logs", "Events", "YAML", "Related", "Timeline"]);
		fireEvent.keyDown(within(tabs).getByRole("tab", { name: "Overview" }), { key: "End" });
		expect(within(tabs).getByRole("tab", { name: "Timeline", exact: true }).getAttribute("aria-selected")).toBe("true");
	});
	it("offers keyboard-operable secondary workload views and restores focus", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?r=apps~v1~deployments/default/checkout");
		renderPage();
		const summary = await screen.findByLabelText("More resource tabs");
		fireEvent.click(summary);
		const items = screen.getAllByRole("menuitem");
		items[0].focus();
		fireEvent.keyDown(items[0], { key: "End" });
		expect(document.activeElement).toBe(items[2]);
		fireEvent.keyDown(items[2], { key: "Escape" });
		expect(summary.closest("details")?.open).toBe(false);
		expect(document.activeElement).toBe(summary);
		expect(screen.getByRole("dialog", { name: "Details panel" })).toBeTruthy();
		fireEvent.click(summary);
		fireEvent.click(screen.getByRole("menuitem", { name: "Timeline" }));
		expect(within(screen.getByRole("tablist", { name: "Resource detail views" })).getByRole("tab", { name: "Timeline", exact: true }).getAttribute("aria-selected")).toBe("true");
		expect(summary.closest("details")?.open).toBe(false);
		expect(document.activeElement).toBe(summary);
	});
	it.each(["actions", "metrics", "diagnosis"])("normalizes obsolete non-Pod %s deep links and popstate", async (tab) => {
		window.history.replaceState(null, "", `/agent/kubernetes?r=apps~v1~deployments/default/checkout&tab=${tab}`);
		renderPage();
		const tabs = await screen.findByRole("tablist", { name: "Resource detail views" });
		expect(within(tabs).getByRole("tab", { name: "Overview" }).getAttribute("aria-selected")).toBe("true");
		expect(within(tabs).getByRole("tab", { name: "Logs" })).toBeTruthy();
		expect(within(tabs).queryByRole("tab", { name: "Actions" })).toBeNull();
		await waitFor(() => expect(new URLSearchParams(window.location.search).has("tab")).toBe(false));
		fireEvent.keyDown(within(tabs).getByRole("tab", { name: "Overview" }), { key: "ArrowRight" });
		expect(within(tabs).getByRole("tab", { name: "Logs" }).getAttribute("aria-selected")).toBe("true");
		act(() => { window.history.pushState(null, "", `/agent/kubernetes?r=apps~v1~deployments/default/checkout&tab=${tab}`); window.dispatchEvent(new PopStateEvent("popstate")); });
		expect(within(tabs).getByRole("tab", { name: "Overview" }).getAttribute("aria-selected")).toBe("true");
		expect(new URLSearchParams(window.location.search).has("tab")).toBe(false);
		expect(api.kubernetesWorkloadLogs).not.toHaveBeenCalled();
	});

	it("shares Pod log sessions across Overview and Logs and aborts on drawer close", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?r=core~v1~pods/default/api&tab=logs");
		vi.mocked(api.kubernetesPodLogStream).mockImplementation((_namespace, _pod, _options, emit, signal) => {
			emit({ event: "line", text: "password=[REDACTED]", container: "app", cursor: "one" });
			return new Promise<void>((resolve) => signal.addEventListener("abort", () => resolve(), { once: true }));
		});
		renderPage();
		const output = await screen.findByLabelText("Pod log output");
		await waitFor(() => expect(output.textContent).toContain("password=[REDACTED]"));
		expect(screen.queryByRole("tab", { name: "Actions" })).toBeNull();
		const first = vi.mocked(api.kubernetesPodLogStream).mock.calls[0][4];
		fireEvent.click(within(screen.getByRole("tablist", { name: "Resource detail views" })).getByRole("tab", { name: "Overview" }));
		expect(first.aborted).toBe(false);
		fireEvent.click(screen.getByRole("tab", { name: "Logs" }));
		expect(vi.mocked(api.kubernetesPodLogStream)).toHaveBeenCalledTimes(1);
		fireEvent.click(screen.getByRole("button", { name: "Close panel" }));
		expect(first.aborted).toBe(true);
		expect(api.kubernetesPodLogs).not.toHaveBeenCalled();
	});

	it("opens shared chat with the selected Kubernetes resource attached", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false });
		renderWorkloads();
		fireEvent.click(await screen.findByRole("button", { name: /^checkout, default, Deployment, / }));
		fireEvent.click(screen.getByRole("button", { name: "Investigate" }));
		const location = await screen.findByLabelText("Current location");
		const search = new URLSearchParams(location.textContent?.split("?")[1]);
		expect(location.textContent).toContain("/agent/chat?");
		expect(search.get("provider")).toBe("kubernetes");
		expect(search.get("cluster")).toBe("production");
		expect(search.get("resource_id")).toBe("apps~v1~deployments");
		expect(search.get("name")).toBe("checkout");
		expect(search.get("uid")).toBe("checkout-uid");
		expect(search.get("include_changes")).toBe("true");
	});

	it("requests a bounded server page for the Workloads inventory", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: Array.from({ length: 20 }, (_, index) => ({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: `service-${index + 1}` })), truncated: false });
		renderWorkloads();
		const inventory = await screen.findByRole("region", { name: "Workloads" });
		expect(await within(inventory).findAllByRole("button", { name: /, Deployment, / })).toHaveLength(20);
		expect(api.kubernetesWorkloads).toHaveBeenCalledWith(expect.objectContaining({ limit: 20 }), expect.any(AbortSignal));
	});

	it("renders health, partial visibility, and cluster-scoped nodes", async () => {
		const view = renderPage();
		expect(screen.getByLabelText("Loading Kubernetes overview")).toBeTruthy();
		await screen.findByText(/an unknown source/);
		expect(screen.queryByText("Warnings", { exact: true })).toBeNull();
		expect(screen.queryByText("Nodes count unavailable")).toBeNull();
		expect(screen.getByRole("region", { name: "Cluster health" }).querySelector("article")).toBeNull();
		const warningButton = screen.getByRole("button", { name: "Incomplete data" });
		fireEvent.click(warningButton);
		expect(screen.getByRole("region", { name: "Resource coverage details" }).textContent).toContain("Node is not readable with this connector's permissions.");
		expect(view.container.querySelector("main")?.className).toContain("overflow-x-hidden");
		expect(screen.queryByText(/kubernetes - production/i)).toBeNull();
		expect(screen.queryByLabelText("Namespace")).toBeNull();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		const nodes = await screen.findByRole("region", { name: "Nodes" });
		expect(within(nodes).getByText("node-a")).toBeTruthy();
		expect(within(nodes).getByText("Ready")).toBeTruthy();
		expect(within(nodes).getByText("4 CPU cores")).toBeTruthy();
		expect(within(nodes).getByText("8 GiB")).toBeTruthy();
		expect(screen.getByRole("tab", { name: "Topology" })).toBeTruthy();
		expect(api.kubernetesNodes).toHaveBeenCalledTimes(1);
	});

	it("sends workload name and namespace filters to the paged endpoint", async () => {
		const checkout = { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "payments", name: "checkout-api" };
		const nightly = { resource_id: "batch~v1~jobs", kind: "Job", namespace: "platform", name: "nightly-cleanup" };
		vi.mocked(api.kubernetesWorkloads).mockImplementation(async (options = {}) => {
			if (options.namespace === "payments") return { items: [], counts: {}, truncated: false };
			if (options.q === "nightly") return { items: [nightly], counts: { Job: 1 }, truncated: false };
			return { items: [checkout, nightly], counts: { Deployment: 1, Job: 1 }, truncated: false };
		});
		renderWorkloads();
		await screen.findByText("checkout-api");
		fireEvent.change(screen.getByLabelText("Resource name"), { target: { value: "nightly" } });
		expect(await screen.findByText("nightly-cleanup")).toBeTruthy();
		expect(screen.queryByText("checkout-api")).toBeNull();
		await waitFor(() => expect(api.kubernetesWorkloads).toHaveBeenCalledWith(expect.objectContaining({ q: "nightly", limit: 20 }), expect.any(AbortSignal)));
		fireEvent.focus(screen.getByLabelText("Workload namespace"));
		fireEvent.click(await screen.findByRole("option", { name: "payments" }));
		expect(await screen.findByText("No matching workloads.")).toBeTruthy();
		expect(api.kubernetesWorkloads).toHaveBeenLastCalledWith(expect.objectContaining({ namespace: "payments", q: "nightly", limit: 20 }), expect.any(AbortSignal));
		expect(api.kubernetesSearch).not.toHaveBeenCalled();
	});

	it("always renders All and all six workload kinds with server counts", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [], counts: { Deployment: 3, StatefulSet: 2, DaemonSet: 1, Job: 4, CronJob: 5, Pod: 6 }, truncated: false });
		renderWorkloads();
		const tabs = await screen.findByRole("tablist", { name: "Workload kind" });
		await within(tabs).findByText("3", { exact: true });
		for (const kind of ["All", "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob", "Pod"]) {
			expect(within(tabs).getByRole("tab", { name: kind, exact: true })).toBeTruthy();
		}
		expect(within(tabs).getByText("21", { exact: true })).toBeTruthy();
	});

	it("shows replica readiness from indexed snake_case and string summaries", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [
			{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "web", summary: { ready_replicas: "1", desired_replicas: "3" } },
			{ resource_id: "apps~v1~statefulsets", kind: "StatefulSet", namespace: "shop", name: "db", summary: { readyReplicas: 2, replicas: 2 } },
		], counts: { Deployment: 1, StatefulSet: 1 }, truncated: false });
		renderWorkloads();
		const workloads = await screen.findByRole("region", { name: "Workloads" });
		expect(await within(workloads).findByText("1/3 ready")).toBeTruthy();
		expect(within(workloads).getByText("2/2 ready")).toBeTruthy();
		expect(within(workloads).queryByText("Unknown")).toBeNull();
	});

	it("renders aggregate-source totals instead of capped sample counts", async () => {
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:00:00Z", availability: "stale", fresh: false, pod_metrics: { availability: "stale", fresh: false, complete: true, total: 97, cpu: "2", memory: "4Gi" }, node_metrics: { availability: "stale", fresh: false, complete: true, total: 8, cpu: "1", memory: "2Gi" }, pods: [{ kind: "Pod", namespace: "default", name: "api" }], nodes: [{ kind: "Node", name: "node-a" }], truncated: true });
		renderPage();
		expect(await screen.findByText("Usage out of date; read from 97 Pods and 8 Nodes; some values are missing")).toBeTruthy();
	});

	it("formats CPU and memory capacity with explicit human units", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, requested_cpu: "1/2", limited_cpu: "2", allocatable_cpu: "250m", usage_cpu: "1.0004", requested_memory: "1024", limited_memory: "1048576", allocatable_memory: "1Gi", usage_source: "unavailable", metrics_status: "unavailable", metrics_fresh: false, truncated: false });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 3, cpu: "1.0004", memory: "1024", observed_at: "2026-08-30T12:01:00Z" }, pod_metrics: { availability: "unavailable", fresh: false, complete: false, total: 0 }, truncated: false });
		renderPage();
		await screen.findByText("0.25 CPU cores");
		expect(screen.getAllByText("0.5 CPU cores").length).toBeGreaterThan(0);
		expect(screen.getByText("2 CPU cores")).toBeTruthy();
		expect(screen.getByText("1 CPU core")).toBeTruthy();
		expect(screen.getByText("0.25 CPU cores")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Usage")).getByText("1 KiB")).toBeTruthy();
		expect(screen.getByText("1 MiB")).toBeTruthy();
		expect(screen.getByText("1 GiB")).toBeTruthy();
	});

	it("shows pod count and running ratio as unavailable when pod collection is partial", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 0, running_pods: 0, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, requested_cpu: "1", limited_cpu: "2", allocatable_cpu: "4", usage_cpu: "500m", requested_memory: "1Gi", limited_memory: "2Gi", allocatable_memory: "8Gi", usage_memory: "512Mi", usage_source: "metrics_api", metrics_status: "available", metrics_fresh: true, truncated: true, omitted_categories: ["core~v1~pods"], partial_failures: [{ resource_id: "core~v1~pods", class: "response_too_large" }] });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 3, cpu: "500m", memory: "512Mi" }, pod_metrics: { availability: "unavailable", fresh: false, complete: false, total: 0 }, truncated: false });
		renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		expect(screen.queryByText("Pods count unavailable")).toBeNull();
		expect(screen.queryByText("Pods running 0/0")).toBeNull();
		expect(within(capacityCell("CPU capacity", "Requested")).getByText("Unavailable")).toBeTruthy();
		expect(within(capacityCell("CPU capacity", "Limited")).getByText("Unavailable")).toBeTruthy();
		expect(within(capacityCell("CPU capacity", "Allocatable")).getByText("4 CPU cores")).toBeTruthy();
		expect(within(capacityCell("CPU capacity", "Usage")).getByText("0.5 CPU cores")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Requested")).getByText("Unavailable")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Limited")).getByText("Unavailable")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Allocatable")).getByText("8 GiB")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Usage")).getByText("512 MiB")).toBeTruthy();
	});

	it("masks node-owned capacity when node collection fails", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 1, ready_nodes: 1, pods: 2, running_pods: 2, namespaces: 1, active_namespaces: 1, workloads: 1, warnings: 0, requested_cpu: "1", limited_cpu: "2", allocatable_cpu: "4", usage_cpu: "500m", requested_memory: "1Gi", limited_memory: "2Gi", allocatable_memory: "8Gi", usage_memory: "512Mi", usage_source: "metrics_api", metrics_status: "available", metrics_fresh: true, truncated: false, partial_failures: [{ resource_id: "core~v1~nodes", class: "forbidden" }] });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 1, cpu: "500m", memory: "512Mi" }, pod_metrics: { availability: "unavailable", fresh: false, complete: false, total: 0 }, truncated: false });
		renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		expect(screen.queryByText("Nodes count unavailable")).toBeNull();
		expect(within(capacityCell("CPU capacity", "Requested")).getByText("1 CPU core")).toBeTruthy();
		expect(within(capacityCell("CPU capacity", "Allocatable")).getByText("Needs node read access (list nodes)")).toBeTruthy();
		expect(within(capacityCell("CPU capacity", "Usage")).getByText("0.5 CPU cores")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Requested")).getByText("1 GiB")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Allocatable")).getByText("Needs node read access (list nodes)")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Usage")).getByText("512 MiB")).toBeTruthy();
	});

	it("shows the workload count as unavailable when any workload category is omitted", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 6, warnings: 0, usage_source: "unavailable", metrics_status: "unavailable", metrics_fresh: false, truncated: true, omitted_categories: ["batch~v1~cronjobs"] });
		renderPage();
		await screen.findByRole("region", { name: "Overview topology" });
		expect(screen.getByText(/\+\d+ kinds? not reported/)).toBeTruthy();
		expect(screen.queryByText("resources")).toBeNull();
	});

	it("uses workload cursors and resets to the first page when kind changes", async () => {
		const deployments = Array.from({ length: 20 }, (_, index) => ({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: `deployment-${index + 1}` }));
		const nightly = { resource_id: "batch~v1~jobs", kind: "Job", namespace: "default", name: "nightly" };
		vi.mocked(api.kubernetesWorkloads).mockImplementation(async (options = {}) => {
			if (options.kind === "Job") return { items: [nightly], counts: { Job: 1 }, truncated: false };
			if (options.cursor === "workload-next") return { items: [nightly], counts: { Deployment: 21, Job: 1 }, truncated: false };
			return { items: deployments, counts: { Deployment: 21, Job: 1 }, next: "workload-next", truncated: false };
		});
		renderWorkloads();
		await screen.findByText("deployment-1");
		const workloads = screen.getByRole("region", { name: "Workloads" });
		fireEvent.click(within(workloads).getByRole("button", { name: "Next page" }));
		expect(await within(workloads).findByText("nightly")).toBeTruthy();
		fireEvent.click(within(workloads).getByRole("tab", { name: "Deployment" }));
		expect(await within(workloads).findByText("deployment-1")).toBeTruthy();
		fireEvent.click(within(workloads).getByRole("tab", { name: "Job" }));
		expect(await within(workloads).findByText("nightly")).toBeTruthy();
		// One page has nowhere to go, so the pager is gone rather than disabled.
		expect(within(workloads).queryByRole("button", { name: "Next page" })).toBeNull();
		expect(within(workloads).queryByRole("navigation", { name: "Page navigation" })).toBeNull();
		expect(api.kubernetesWorkloads).toHaveBeenCalledWith(expect.objectContaining({ cursor: "workload-next", limit: 20 }), expect.any(AbortSignal));
		expect(api.kubernetesWorkloads).toHaveBeenLastCalledWith(expect.objectContaining({ kind: "Job", cursor: undefined, limit: 20 }), expect.any(AbortSignal));
	});

	it("fetches only the current server page for workloads and nodes without querying warning events", async () => {
		const workloadItems = Array.from({ length: 20 }, (_, index) => ({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: `workload-${index + 1}`, summary: { readyReplicas: 1, replicas: 1 } }));
		const nodeItems = Array.from({ length: 20 }, (_, index) => ({ resource_id: "core~v1~nodes", kind: "Node", name: `node-${String(index + 1).padStart(2, "0")}`, conditions: [{ type: "Ready", status: "True" }] }));
		vi.mocked(api.kubernetesWorkloads).mockImplementation(async (options = {}) => options.cursor ? { items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "workload-21" }], counts: { Deployment: 21 }, truncated: false } : { items: workloadItems, counts: { Deployment: 21 }, next: "workload-next", truncated: false });
		vi.mocked(api.kubernetesNodes).mockImplementation(async (cursor) => cursor ? { items: [{ resource_id: "core~v1~nodes", kind: "Node", name: "node-21" }], truncated: false } : { items: nodeItems, continue: "nodes-next", truncated: true });
		renderWorkloads();
		await screen.findByText("workload-20");
		const workloads = screen.getByRole("region", { name: "Workloads" });
		expect(within(workloads).getByText("workload-20")).toBeTruthy();
		expect(within(workloads).queryByText("workload-21")).toBeNull();
		fireEvent.click(within(workloads).getByRole("button", { name: "Next page" }));
		expect(await within(workloads).findByText("workload-21")).toBeTruthy();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		const nodes = screen.getByRole("region", { name: "Nodes" });
		expect(within(nodes).getByRole("button", { name: "View pods on node-20" })).toBeTruthy();
		expect(within(nodes).queryByRole("button", { name: "View pods on node-21" })).toBeNull();
		fireEvent.click(within(nodes).getByRole("button", { name: "Next page" }));
		expect(await within(nodes).findByRole("button", { name: "View pods on node-21" })).toBeTruthy();
		expect(api.kubernetesEvents).not.toHaveBeenCalled();
	});

	it("shows and cursor-pages all namespaces of pods for a selected node", async () => {
		const firstPods = Array.from({ length: 20 }, (_, index) => ({ resource_id: "core~v1~pods", kind: "Pod", namespace: index % 2 ? "payments" : "platform", name: `pod-${index + 1}`, summary: { phase: index === 0 ? "Pending" : "Running", restart_count: index } }));
		vi.mocked(api.kubernetesNodePods).mockImplementation(async (_node, cursor) => cursor ? { items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "payments", name: "pod-21", summary: { phase: "Running", restart_count: 20 } }], truncated: false } : { items: firstPods, continue: "pods-next", truncated: true, partial_failures: [{ class: "response_too_large" }] });
		renderPage();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		const nodes = await screen.findByRole("region", { name: "Nodes" });
		fireEvent.click(await within(nodes).findByRole("button", { name: "View pods on node-a" }));
		await waitFor(() => expect(api.kubernetesNodePods).toHaveBeenCalledWith("node-a", undefined));
		expect((await within(nodes).findAllByText("platform")).length).toBeGreaterThan(0);
		expect(within(nodes).getAllByText("payments").length).toBeGreaterThan(0);
		expect(within(nodes).queryByText("pod-21")).toBeNull();
		expect(within(nodes).queryByText(/Scheduled pod inventory is partial/)).toBeNull();
		fireEvent.click(within(nodes).getByRole("button", { name: "Next page" }));
		expect(await within(nodes).findByText("pod-21")).toBeTruthy();
		fireEvent.click(within(nodes).getByRole("button", { name: "All nodes" }));
		expect(within(nodes).getByRole("button", { name: "View pods on node-a" })).toBeTruthy();
		fireEvent.click(screen.getByRole("tab", { name: "Workloads" }));
		fireEvent.focus(screen.getByLabelText("Workload namespace"));
		fireEvent.click(await screen.findByRole("option", { name: "All namespaces" }));
		expect(api.kubernetesUsage).toHaveBeenCalledTimes(1);
		expect(api.kubernetesNodes).toHaveBeenCalledTimes(1);
	});

	it("keeps object-scoped event details available in the resource drawer", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "payments", name: "checkout" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "payments", name: "checkout" }, events: [{ resource_id: "core~v1~events", kind: "Event", namespace: "payments", name: "mount-warning", summary: { reason: "FailedMount", message: "Unable to attach the projected volume.", count: 4, lastTimestamp: "2026-08-30T12:00:00Z" } }] });
		renderWorkloads();
		fireEvent.click(await screen.findByRole("button", { name: /^checkout, payments, Deployment, / }));
		const drawer = await screen.findByRole("dialog", { name: "Details panel" });
		fireEvent.click(within(drawer).getByRole("tab", { name: "Events" }));
		expect(await within(drawer).findByRole("region", { name: "Events of this resource" })).toBeTruthy();
		expect(await screen.findByText("Unable to attach the projected volume.")).toBeTruthy();
		expect(within(drawer).getByText("×4", { selector: ".pill" })).toBeTruthy();
		expect(api.kubernetesEvents).not.toHaveBeenCalled();
	});

	it("shows normalized current workload metric tiles with aggregate configured limits", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", conditions: [{ type: "Ready", status: "True" }] }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", summary: { desired: 1, ready: 1, updateStrategy: "RollingUpdate", serviceType: "ClusterIP" } } });
		vi.mocked(api.kubernetesWorkload).mockResolvedValue({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", desired: 1, ready: 1, update_strategy: "RollingUpdate", containers: [{ name: "app", limits: { cpu: "750m", memory: "768Mi" } }, { name: "sidecar", limits: { cpu: "250m", memory: "256Mi" } }], usage: [{ kind: "Pod", namespace: "default", name: "checkout-abc", cpu: "1/2", memory: "1073741824", timestamp: "2026-08-30T12:00:00Z" }], pods: [{ name: "checkout-abc", phase: "Running", node: "node-a", restart_count: 2 }], truncated: false });
		renderWorkloads();
		await screen.findByText("checkout");
		fireEvent.click(screen.getByRole("button", { name: /^checkout, default, Deployment, / }));
		const metrics = await screen.findByRole("region", { name: "Live workload metrics" });
		expect(await within(metrics).findByLabelText("0.5 CPU cores")).toBeTruthy();
		expect(within(metrics).getByText("1.00 GiB", { selector: "p" })).toBeTruthy();
		expect(within(metrics).getByText("50%")).toBeTruthy();
		expect(within(metrics).getByText("100%")).toBeTruthy();
		expect(within(metrics).getByText("1.00 GiB", { selector: "p" }).className).toContain("text-sev-critical");
		expect(within(metrics).getByLabelText("Restarts metric tile").querySelector("p")?.textContent).toMatch(/^2/);
	});

	it("does not invent a limit or percent when container allocations are incomplete", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 1, ready_nodes: 1, pods: 1, running_pods: 1, namespaces: 1, active_namespaces: 1, workloads: 1, warnings: 0, usage_source: "metrics_api", metrics_status: "available", metrics_fresh: true, truncated: false });
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" } });
		vi.mocked(api.kubernetesWorkload).mockResolvedValue({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", containers: [{ name: "app", limits: { cpu: "1" } }, { name: "sidecar" }], usage: [{ kind: "Pod", namespace: "default", name: "checkout-abc", cpu: "250m", memory: "256Mi" }], truncated: false });
		renderWorkloads();
		await screen.findByText("checkout");
		fireEvent.click(screen.getByRole("button", { name: /^checkout, default, Deployment, / }));
		const metrics = await screen.findByRole("region", { name: "Live workload metrics" });
		expect(await within(metrics).findByLabelText("0.25 CPU cores")).toBeTruthy();
		// A Deployment's containers are its Pod template; admission may still add a limit, so it stays unknown.
		expect(within(metrics).getAllByText("of Unavailable")).toHaveLength(2);
		expect(within(metrics).queryByText("no limit")).toBeNull();
		expect(within(metrics).queryByText(/%/)).toBeNull();
	});

	it("shows an explicit metrics unavailable state for a selected workload without samples", async () => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" } });
		vi.mocked(api.kubernetesWorkload).mockResolvedValue({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", truncated: false });
		renderWorkloads();
		await screen.findByText("checkout");
		fireEvent.click(screen.getByRole("button", { name: /^checkout, default, Deployment, / }));
		expect(await screen.findByText("Waiting for the first reading.")).toBeTruthy();
	});

	it("uses receive time for an actual-span chart, breaks paths across polling gaps, and retains history", async () => {
		vi.useFakeTimers();
		vi.setSystemTime("2026-08-30T12:00:00Z");
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" } });
		vi.mocked(api.kubernetesWorkload).mockResolvedValue({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", pods: [{ name: "checkout-abc", restart_count: 0 }], truncated: false });
		vi.mocked(api.kubernetesUsage)
			.mockResolvedValueOnce({ observed_at: "2026-08-30T09:00:00Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "checkout-abc", cpu: "100m", memory: "128Mi" }], truncated: false })
			.mockResolvedValueOnce({ observed_at: "2026-08-30T14:00:00Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "checkout-abc", cpu: "250m", memory: "256Mi" }], truncated: false })
			.mockResolvedValueOnce({ observed_at: "2026-08-30T12:00:05Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "checkout-abc", cpu: "500m", memory: "512Mi" }], truncated: false })
			.mockRejectedValueOnce(new Error("temporary metrics failure"))
			.mockRejectedValueOnce(new Error("temporary metrics failure"))
			.mockResolvedValue({ observed_at: "2026-08-30T12:01:15Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "checkout-abc", cpu: "750m", memory: "768Mi" }], truncated: false });
		renderWorkloads();
		await vi.waitFor(() => expect(screen.getByText("checkout")).toBeTruthy());
		fireEvent.click(screen.getByRole("button", { name: /^checkout, default, Deployment, / }));
		await vi.waitFor(() => expect(api.kubernetesWorkload).toHaveBeenCalledTimes(1));
		await vi.waitFor(() => expect(screen.getByText("since opened")).toBeTruthy());
		expect(screen.queryByText(/polling every 15 seconds/)).toBeNull();
		await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
		await vi.waitFor(() => expect(api.kubernetesUsage).toHaveBeenCalledTimes(2));
		await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
		await vi.waitFor(() => expect(api.kubernetesUsage).toHaveBeenCalledTimes(3));
		expect(api.kubernetesWorkload).toHaveBeenCalledTimes(1);
		const cpuChart = screen.getByRole("img", { name: /Workload CPU and memory collected since/ });
		fireEvent.click(screen.getByRole("button", { name: "Inspect CPU history" }));
		const memoryChart = cpuChart;
		expect(cpuChart.querySelector('[data-series="cpu"]')?.getAttribute("d")).toContain("L");
		expect(memoryChart.querySelector('[data-series="memory"]')?.getAttribute("d")).toContain("L");
		expect(cpuChart.parentElement?.getAttribute("tabindex")).toBe("0");
		expect(memoryChart.parentElement?.getAttribute("tabindex")).toBe("0");
		fireEvent.pointerMove(cpuChart, { clientX: 0 });
		expect(within(cpuChart).getByTestId("cpu-tooltip").textContent).toContain("0.1 CPU cores");
		fireEvent.pointerLeave(cpuChart);
		expect(within(cpuChart).queryByTestId("cpu-tooltip")).toBeNull();
		fireEvent.focus(cpuChart.parentElement!);
		fireEvent.keyDown(cpuChart.parentElement!, { key: "End" });
		expect(cpuChart.parentElement?.querySelector("#live-cpu-metric-value")?.textContent).toContain("0.5 CPU cores");
		expect(screen.queryByText(/15m ago/)).toBeNull();
		expect(screen.queryByText("CPU, separate scale")).toBeNull();
		expect(screen.queryByText("Memory, separate scale")).toBeNull();
		expect(screen.queryByText("15-minute range")).toBeNull();
		await act(async () => { await vi.advanceTimersByTimeAsync(45_000); });
		await vi.waitFor(() => expect(api.kubernetesUsage).toHaveBeenCalledTimes(6));
		const gappedPath = cpuChart.querySelector('[data-series="cpu"]')?.getAttribute("d") ?? "";
		expect(gappedPath).toMatch(/L .*M /);
		fireEvent.click(screen.getByRole("button", { name: "Close panel" }));
		fireEvent.click(screen.getByRole("button", { name: /^checkout, default, Deployment, / }));
		expect(screen.getByRole("img", { name: /Workload CPU and memory collected since/ })).toBeTruthy();
	});

	it("omits historical snapshots missing a current workload pod", async () => {
		vi.useFakeTimers();
		vi.setSystemTime("2026-08-30T12:00:00Z");
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" }], truncated: false });
		vi.mocked(api.kubernetesDescribe).mockResolvedValue({ resource: { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout" } });
		vi.mocked(api.kubernetesWorkload).mockResolvedValue({ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", pods: [{ name: "checkout-a", restart_count: 0 }, { name: "checkout-b", restart_count: 0 }], truncated: false });
		vi.mocked(api.kubernetesUsage)
			.mockResolvedValueOnce({ observed_at: "2026-08-30T12:00:00Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "checkout-a", cpu: "100m", memory: "128Mi" }], nodes: [{ kind: "Node", name: "node-a", cpu: "8", memory: "64Gi", extra: "not retained" } as never], truncated: false })
			.mockResolvedValue({ observed_at: "2026-08-30T12:00:15Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "checkout-a", cpu: "200m", memory: "256Mi" }, { kind: "Pod", namespace: "default", name: "checkout-b", cpu: "300m", memory: "384Mi" }], truncated: false });
		renderWorkloads();
		await vi.waitFor(() => expect(screen.getByText("checkout")).toBeTruthy());
		fireEvent.click(screen.getByRole("button", { name: /^checkout, default, Deployment, / }));
		await vi.waitFor(() => expect(screen.getByText("since opened")).toBeTruthy());
		await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
		await vi.waitFor(() => expect(api.kubernetesUsage).toHaveBeenCalledTimes(2));
		expect(screen.getByRole("img", { name: /Workload CPU and memory collected/ }).querySelector('[data-series="cpu"]')?.getAttribute("d")).not.toContain("L");
		expect(screen.getAllByText("Usage samples (1)")).toHaveLength(2);
	});

	it("renders finite metric paths for samples received in the same millisecond", async () => {
		vi.useFakeTimers();
		vi.setSystemTime("2026-08-30T12:00:00Z");
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "core~v1~pods", kind: "Pod", namespace: "default", name: "api" }], truncated: false });
		vi.mocked(api.kubernetesUsage)
			.mockResolvedValueOnce({ observed_at: "2026-08-30T12:00:00Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "api", cpu: "100m", memory: "128Mi" }], truncated: false })
			.mockResolvedValue({ observed_at: "2026-08-30T12:00:01Z", availability: "available", fresh: true, pods: [{ kind: "Pod", namespace: "default", name: "api", cpu: "200m", memory: "256Mi" }], truncated: false });
		renderWorkloads();
		await vi.waitFor(() => expect(screen.getByText("api")).toBeTruthy());
		fireEvent.click(screen.getByRole("button", { name: /^api, default, Pod, / }));
		await vi.waitFor(() => expect(screen.getByText("since opened")).toBeTruthy());
		await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
		await vi.waitFor(() => expect(screen.getByRole("img", { name: /Workload CPU and memory collected since/ })).toBeTruthy());
		const chart = screen.getByRole("img", { name: /Workload CPU and memory collected since/ });
		const path = chart.querySelector('[data-series="cpu"]')?.getAttribute("d") ?? "";
		expect(path).toContain("L");
		expect(path).not.toMatch(/NaN|Infinity/);
	});

	it("renders raw limited-RBAC nullable responses without crashing", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "limited", observed_at: "2026-08-30T12:00:00Z", nodes: 1, ready_nodes: 1, pods: 1, running_pods: 1, namespaces: 0, active_namespaces: 0, workloads: 1, warnings: 0, usage_source: null, metrics_status: null, metrics_fresh: false, truncated: true, omitted_categories: null, partial_failures: [{ resource_id: "core~v1~events", class: "forbidden" }] });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:00:00Z", availability: "unavailable", fresh: false, pod_metrics: null as never, node_metrics: null as never, pods: null, nodes: null, truncated: true, omitted_categories: null, partial_failures: [{ class: "forbidden" }] });
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [], counts: {}, truncated: true, omitted_categories: null, partial_failures: [{ class: "forbidden" }] });
		vi.mocked(api.kubernetesNodes).mockResolvedValue({ items: null, truncated: true, omitted_categories: ["core~v1~nodes"], partial_failures: [{ class: "forbidden" }] });
		renderPage();
		expect(await screen.findByRole("button", { name: "Incomplete data" })).toBeTruthy();
		fireEvent.click(screen.getByRole("tab", { name: "Workloads" }));
		expect(screen.getByText("No workloads in this scope.")).toBeTruthy();
		expect(screen.queryByRole("region", { name: "Recent warnings" })).toBeNull();
		fireEvent.click(screen.getByRole("tab", { name: "Nodes" }));
		expect(screen.getByText("No nodes in this cluster.")).toBeTruthy();
		fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
		expect(screen.getByText("A Kubernetes resource is not readable with this connector's permissions.")).toBeTruthy();
		expect(api.kubernetesEvents).not.toHaveBeenCalled();
		expect(screen.queryByText("Couldn't render this page")).toBeNull();
	});

	it("keeps every explorer tab renderable when the top-usage list is unavailable", async () => {
		vi.mocked(api.kubernetesTop).mockResolvedValue({ items: [], items_available: false, total: 0, truncated: false, availability: "unavailable", fresh: false, sync: { state: "direct", age_s: 0, partial: true } });
		renderPage();
		expect(await screen.findByText("Could not load the usage ranking.")).toBeTruthy();

		for (const label of ["Overview", "Issues", "Workloads", "Nodes", "Timeline", "Topology", "Helm", "GitOps", "Traffic"]) {
			const tab = screen.getByRole("tab", { name: label });
			fireEvent.click(tab);
			expect(tab.getAttribute("aria-selected")).toBe("true");
			expect(screen.queryByRole("heading", { name: "Couldn't render this page" })).toBeNull();
		}
	});

	it("shows actionable connector diagnostics", async () => {
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(502, "Kubernetes credentials are unavailable.", {
			error: "Kubernetes credentials are unavailable.",
			code: "credential_unavailable",
			action: "Configure a credential source for connectors.kubernetes.auth.mode and restart Versus.",
			retryable: false,
		}));
		renderPage();
		expect(await screen.findByText("Kubernetes credentials are unavailable.")).toBeTruthy();
		expect(screen.getByText("Set how Versus signs in to the cluster in connectors.yaml, then restart Versus.")).toBeTruthy();
	});

	it.each(["overview", "timeline", "issues"])("shows the Preparing panel instead of a skeleton on the %s tab during the first sync", async (view) => {
		window.history.replaceState(null, "", `/agent/kubernetes?view=${view}`);
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ sync: { state: "syncing", age_s: 0, partial: false, progress: { step: "listing", step_index: 2, step_total: 4, steps_done: ["connected"], counts: { Pod: 3214, Deployment: 412, Namespace: 27 }, kinds_done: 3, kinds_total: 8, cluster_version: "v1.30.2", node_count: 12, started_at: "2026-10-23T10:00:00Z", updated_at: "2026-10-23T10:00:04Z" } }, connector: "kubernetes", cluster_id: "production", observed_at: "", nodes: 0, ready_nodes: 0, pods: 0, running_pods: 0, namespaces: 0, active_namespaces: 0, workloads: 0, warnings: 0 });
		// The cluster-wide report has no published generation yet, so every kind
		// is still to be listed.
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ state: "syncing", partial: false, age_s: 0, kinds: {}, total_kinds: 0, ready_kinds: 0, failing_kinds: 0, pending_kinds: 0, truncated: false, progress: (await api.kubernetesOverview()).sync?.progress });
		renderPage();
		const panel = await screen.findByRole("region", { name: "Preparing your cluster" });
		const countsLine = panel.querySelector<HTMLElement>("[data-first-sync-counts]")!;
		expect([...countsLine.querySelectorAll("[data-first-sync-count]")].map((chip) => chip.textContent)).toEqual(["Pods 3,214", "Deployments 412", "Namespaces 27"]);
		expect(countsLine.textContent).toBe("Pods 3,214Deployments 412Namespaces 27");
		expect(countsLine.textContent).not.toMatch(/[.·•]/);
		expect(screen.queryByLabelText("Loading Kubernetes overview")).toBeNull();
		expect(screen.getByText("Preparing")).toBeTruthy();
		expect(screen.queryByText("Syncing cluster")).toBeNull();
		expect(screen.queryByText("Connecting")).toBeNull();
		expect(api.kubernetesTimeline).not.toHaveBeenCalled();
		expect(api.kubernetesIssues).not.toHaveBeenCalled();
	});

	it("drops the Preparing panel once the first generation is ready", async () => {
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		const progress = { step: "listing" as const, step_index: 2, step_total: 4, steps_done: ["connected"], counts: { Pod: 4 }, kinds_done: 1, kinds_total: 4, started_at: "2026-10-23T10:00:00Z", updated_at: "2026-10-23T10:00:04Z" };
		vi.mocked(api.kubernetesOverview).mockResolvedValueOnce({ ...ready, sync: { state: "syncing", age_s: 0, partial: false, progress } }).mockResolvedValue({ ...ready, sync: { state: "ready", age_s: 1, partial: false } });
		vi.mocked(api.kubernetesSyncHealth)
			.mockResolvedValueOnce({ state: "syncing", partial: false, age_s: 0, kinds: {}, total_kinds: 0, ready_kinds: 0, failing_kinds: 0, pending_kinds: 0, truncated: false })
			.mockResolvedValue({ state: "ready", partial: false, age_s: 1, kinds: { Pod: { state: "ready", observed_at: "2026-08-30T12:00:00Z", records: 4, partial: false } }, total_kinds: 1, ready_kinds: 1, failing_kinds: 0, pending_kinds: 0, truncated: false });
		renderPage();
		expect(await screen.findByRole("region", { name: "Preparing your cluster" })).toBeTruthy();
		await waitFor(() => expect(screen.queryByRole("region", { name: "Preparing your cluster" })).toBeNull(), { timeout: 3000 });
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
	});

	it.each(["9181/1000", "9181m", "9181000u", "9181000000n"])("preserves over-capacity percentages with CPU usage %s and rational server quantities", async (cpuUsage) => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 1, ready_nodes: 1, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, requested_cpu: "18669/200", allocatable_cpu: "196/25", requested_memory: `${31393 * 1024 ** 3}/100`, allocatable_memory: "28.73Gi", truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 1, cpu: cpuUsage, memory: `${20055 * 1024 ** 3}/100`, observed_at: "2026-08-30T12:01:00Z" }, pod_metrics: { availability: "unavailable", fresh: false, complete: false, total: 0 }, pods: [], nodes: [], truncated: false });
		renderPage();
		await screen.findByRole("meter", { name: "CPU in use" });
		for (const [name, percent] of [["CPU in use", 117], ["CPU reserved by requests", 1191], ["Memory in use", 698], ["Memory reserved by requests", 1093]] as const) {
			const meter = screen.getByRole("meter", { name });
			const shown = `${percent.toLocaleString()}% of allocatable`;
			expect(meter.getAttribute("aria-valuetext")).toBe(shown);
			expect(screen.getByText(shown)).toBeTruthy();
		}
		expect(within(capacityCell("CPU capacity", "Allocatable")).getByText("7.84 CPU cores")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Allocatable")).getByText("28.73 GiB")).toBeTruthy();
	});

	it("shows In use and Reserved percentages once nodes report allocatable capacity", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 12, ready_nodes: 12, pods: 300, running_pods: 300, namespaces: 27, active_namespaces: 27, workloads: 412, warnings: 0, requested_cpu: "91300m", limited_cpu: "140500m", allocatable_cpu: "120", requested_memory: "310.9Gi", limited_memory: "402Gi", allocatable_memory: "480Gi", truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-08-30T12:01:00Z", availability: "available", fresh: true, node_metrics: { availability: "available", fresh: true, complete: true, total: 12, cpu: "13200m", memory: "197.7Gi", observed_at: "2026-08-30T12:01:00Z" }, pod_metrics: { availability: "unavailable", fresh: false, complete: false, total: 0 }, pods: [], nodes: [], truncated: false });
		renderPage();
		const cpu = await screen.findByRole("meter", { name: "CPU in use" });
		expect(cpu.getAttribute("aria-valuenow")).toBe("11");
		expect(screen.getByRole("meter", { name: "CPU reserved by requests" }).getAttribute("aria-valuenow")).toBe("76");
		expect(screen.getByRole("meter", { name: "Memory in use" }).getAttribute("aria-valuenow")).toBe("41");
		expect(screen.getByRole("meter", { name: "Memory reserved by requests" }).getAttribute("aria-valuenow")).toBe("65");
		expect(within(capacityCell("CPU capacity", "Allocatable")).getByText("120 CPU cores")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Allocatable")).getByText("480 GiB")).toBeTruthy();
		expect(screen.queryByText("Needs allocatable capacity")).toBeNull();
	});

	it.each(["forbidden", "unauthorized"])("names missing node read access (%s) instead of missing allocatable capacity", async (failureClass) => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 0, ready_nodes: 0, pods: 300, running_pods: 300, namespaces: 27, active_namespaces: 27, workloads: 412, warnings: 0, requested_cpu: "91300m", requested_memory: "310.9Gi", usage_cpu: "13200m", truncated: false, partial_failures: [{ resource_id: "core~v1~nodes", class: failureClass }], sync: { state: "ready", age_s: 0, partial: false } });
		renderPage();
		const panel = (await screen.findByRole("heading", { name: "CPU capacity" })).closest("section")!;
		expect(within(capacityCell("CPU capacity", "Allocatable")).getByText("Needs node read access (list nodes)")).toBeTruthy();
		expect(within(capacityCell("Memory capacity", "Allocatable")).getByText("Needs node read access (list nodes)")).toBeTruthy();
		expect(within(panel).getAllByText("Needs node read access (list nodes)")).toHaveLength(3);
		expect(within(capacityCell("CPU capacity", "Requested")).getByText("91.3 CPU cores")).toBeTruthy();
		expect(screen.queryByText("Needs allocatable capacity")).toBeNull();
	});

	it("keeps the allocatable wording when nodes were listed without allocatable capacity", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, requested_cpu: "2", requested_memory: "2Gi", truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
		renderPage();
		await screen.findByRole("heading", { name: "CPU capacity" });
		expect(screen.getAllByText("Needs allocatable capacity").length).toBeGreaterThanOrEqual(2);
		expect(screen.queryByText("Needs node read access (list nodes)")).toBeNull();
	});

	it.each(["overview", "timeline"])("keeps the four preparation rows until the complete report publishes on the %s tab", async (view) => {
		window.history.replaceState(null, "", `/agent/kubernetes?view=${view}`);
		const core = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...core, sync: { state: "ready", age_s: 0, partial: false, pending_kinds: 7 } });
		// The core kinds are listed; seven more are still on their way.
		const listed = { state: "ready", partial: false, age_s: 0, kinds: { Pod: { state: "ready", observed_at: "2026-08-30T12:00:00Z", records: 4, partial: false } }, total_kinds: 8, ready_kinds: 1, failing_kinds: 0, pending_kinds: 7, truncated: false };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(listed);
		const { container } = renderPage();
		await screen.findByRole("region", { name: "Preparing your cluster" });
		expect(container.querySelectorAll("[data-step]")).toHaveLength(4);
		expect(container.querySelectorAll("[role=progressbar]")).toHaveLength(1);
		expect(container.querySelectorAll("[data-pending-note]")).toHaveLength(0);
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...core, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...listed, total_kinds: 1, pending_kinds: 0 });
		await browserClick(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => expect(container.querySelector("[data-preparing-panel]")).toBeNull(), { timeout: 7000 });
	}, 10_000);

	it("blocks the overview and shows how old the snapshot is when a stale sync reports pending kinds", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, sync: { state: "stale", age_s: 420, partial: true, pending: ["core~v1~configmaps"], pending_kinds: 3 } });
		// A snapshot this old stays blocked even while other kinds are loading.
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ state: "stale", partial: true, age_s: 420, kinds: { Pod: { state: "ready", observed_at: "2026-08-30T12:00:00Z", records: 4, partial: false } }, total_kinds: 4, ready_kinds: 1, failing_kinds: 0, pending_kinds: 3, truncated: false });
		const { container } = renderPage();
		const block = await waitFor(() => {
			const found = container.querySelector('[data-sync-health="degraded"]');
			expect(found).toBeTruthy();
			return found!;
		});
		expect(block.textContent).toContain("The data shown is 7 minutes old. New data appears after the next successful sync.");
		expect(screen.queryByText(/Loading \d+ more resource types?/)).toBeNull();
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(screen.queryByRole("heading", { name: "CPU capacity" })).toBeNull();
		expect(container.querySelectorAll("[data-sync-health]")).toHaveLength(1);
	});

	it("keeps the Timeline tab and view=timeline when Breaks only is chosen after a tab-bar switch", async () => {
		renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		fireEvent.click(screen.getByRole("tab", { name: "Timeline", exact: true }));
		const control = await screen.findByRole("tablist", { name: "Timeline events" });
		fireEvent.click(within(control).getByRole("tab", { name: "Breaks only" }));
		await waitFor(() => expect(new URLSearchParams(window.location.search).get("breaks")).toBe("1"));
		const query = new URLSearchParams(window.location.search);
		expect(query.get("view")).toBe("timeline");
		expect(screen.getByLabelText("Current location").textContent).toContain("view=timeline");
		expect(screen.getByRole("tab", { name: "Timeline", exact: true }).getAttribute("aria-selected")).toBe("true");
		expect(within(screen.getByRole("tablist", { name: "Timeline events" })).getByRole("tab", { name: "Breaks only" }).getAttribute("aria-selected")).toBe("true");
		await waitFor(() => expect(vi.mocked(api.kubernetesTimeline).mock.calls.at(-1)?.[0].breaks).toBe(1));
		act(() => { window.history.back(); });
		await waitFor(() => expect(screen.getByRole("tab", { name: "Overview", exact: true }).getAttribute("aria-selected")).toBe("true"));
		expect(new URLSearchParams(window.location.search).get("view")).toBeNull();
	});

	it.each([["logs", "Logs"], ["events", "Events"], ["yaml", "YAML"], ["related", "Related"], ["timeline", "Timeline"]])("closes the drawer from the %s tab in one URL write and Back reopens it there", async (tab, label) => {
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false });
		renderWorkloads();
		await browserClick(await screen.findByRole("button", { name: /^checkout, default, Deployment, / }));
		const drawer = await screen.findByRole("dialog", { name: "Details panel" });
		await browserClick(within(within(drawer).getByRole("tablist", { name: "Resource detail views" })).getByRole("tab", { name: label }));
		await waitFor(() => expect(new URLSearchParams(window.location.search).get("tab")).toBe(tab));
		const before = window.history.length;
		await browserClick(screen.getByRole("button", { name: "Close panel" }));
		// The close commits in a transition; wait for the panel to go.
		await waitFor(() => expect(screen.queryByRole("dialog", { name: "Details panel" })).toBeNull());
		const closed = new URLSearchParams(window.location.search);
		expect(closed.has("r")).toBe(false);
		expect(closed.has("tab")).toBe(false);
		expect(closed.get("view")).toBe("resources");
		expect(screen.queryByRole("dialog", { name: "Details panel" })).toBeNull();
		expect(window.history.length).toBe(before + 1);
		await settle();
		expect(screen.queryByRole("dialog", { name: "Details panel" })).toBeNull();
		expect(new URLSearchParams(window.location.search).has("r")).toBe(false);
		act(() => { window.history.back(); });
		const reopened = await screen.findByRole("dialog", { name: "Details panel" });
		const query = new URLSearchParams(window.location.search);
		expect(query.get("r")).toBe("apps~v1~deployments/default/checkout");
		expect(query.get("tab")).toBe(tab);
		expect(within(within(reopened).getByRole("tablist", { name: "Resource detail views" })).getByRole("tab", { name: label }).getAttribute("aria-selected")).toBe("true");
	});

	it("keeps view=timeline when Breaks only follows a tab-bar switch with browser-ordered clicks", async () => {
		renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		await browserClick(screen.getByRole("tab", { name: "Timeline", exact: true }));
		const control = await screen.findByRole("tablist", { name: "Timeline events" });
		await browserClick(within(control).getByRole("tab", { name: "Breaks only" }));
		await waitFor(() => expect(new URLSearchParams(window.location.search).get("breaks")).toBe("1"));
		await settle();
		const query = new URLSearchParams(window.location.search);
		expect(query.get("view")).toBe("timeline");
		expect(query.get("breaks")).toBe("1");
		expect(screen.getByRole("tab", { name: "Timeline", exact: true }).getAttribute("aria-selected")).toBe("true");
	});

	it("opens the focused Timeline from an Issues row Timeline button", async () => {
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [{ root: { kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid" }, rule: "pod.crash_loop", severity: "critical", count: 1, broken: true, broke_at: "2026-10-23T07:30:00Z" }], totals: {}, truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
		window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
		renderPage();
		await browserClick(await screen.findByRole("button", { name: "Timeline for checkout" }));
		// The navigation commits in a transition; wait for the Timeline tab it selects.
		await waitFor(() => expect(screen.getByRole("tab", { name: "Timeline", exact: true }).getAttribute("aria-selected")).toBe("true"));
		const query = new URLSearchParams(window.location.search);
		expect(Object.fromEntries(query)).toMatchObject({ view: "timeline", root_uid: "checkout-uid", namespace: "shop", center: "2026-10-23T07:30:00Z" });
		expect(await screen.findByRole("link", { name: "Clear root filter" })).toBeTruthy();
	});

	it("clears an obsolete drawer tab only from the URL it reads and keeps the resource open", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources&r=apps~v1~deployments/default/checkout&tab=actions");
		renderPage();
		expect(await screen.findByRole("dialog", { name: "Details panel" })).toBeTruthy();
		await waitFor(() => expect(new URLSearchParams(window.location.search).has("tab")).toBe(false));
		expect(new URLSearchParams(window.location.search).get("r")).toBe("apps~v1~deployments/default/checkout");
	});
});

describe("KubernetesPage sync gate", () => {
	const healthyOverview = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
	const readyKind = { state: "ready" as const, observed_at: "2026-10-26T09:12:00Z", records: 12, partial: false };
	// A report of the whole index: every kind the cluster serves is listed here,
	// so what the gates read is what the cluster-wide route returns.
	const report = (state: string, kinds: Record<string, unknown>, counts: { failing?: number; pending?: number } = {}) => ({
		state, partial: state !== "ready" && state !== "syncing", age_s: 0,
		kinds: kinds as Record<string, never>,
		total_kinds: Object.keys(kinds).length,
		ready_kinds: Object.values(kinds).filter((kind) => (kind as { state?: string }).state === "ready").length,
		failing_kinds: counts.failing ?? 0,
		pending_kinds: counts.pending ?? 0,
		truncated: false,
	});
	// A blocked cluster is set up the way the gate receives it: one aggregate
	// state plus the per-kind rows the surface names.
	function blockWith(state: string, kinds: Record<string, unknown>, counts?: { failing?: number; pending?: number }) {
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(report(state, kinds, counts));
	}

	it.each(["overview", "resources", "issues", "timeline", "topology", "nodes", "releases", "gitops", "traffic"])("blocks the %s view behind the sync health surface", async (view) => {
		window.history.replaceState(null, "", `/agent/kubernetes${view === "overview" ? "" : `?view=${view}`}`);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		blockWith("error", { Node: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" } }, { failing: 1 });
		const { container } = renderPage();
		await screen.findByRole("heading", { name: "Cannot connect to this cluster" });
		expect(container.querySelectorAll("[data-sync-health]")).toHaveLength(1);
		expect(container.querySelector('[data-sync-health="failed"]')).toBeTruthy();
		// No cluster data anywhere: no counts, charts or graph for this view.
		for (const name of ["Cluster health", "Kubernetes issues", "Kubernetes change timeline", "Kubernetes traffic flows", "Kubernetes resources", "Nodes"]) expect(screen.queryByRole("region", { name })).toBeNull();
		expect(screen.queryByRole("heading", { name: "CPU capacity" })).toBeNull();
		expect(screen.queryByRole("region", { name: "Kubernetes topology" })).toBeNull();
		for (const query of [api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesIssues, api.kubernetesTimeline, api.kubernetesGraph, api.kubernetesTraffic, api.kubernetesUsage, api.kubernetesReleases, api.kubernetesGitOpsApps]) expect(vi.mocked(query)).not.toHaveBeenCalled();
	});

	// Published failures never take data away from an operator mid-incident.
	const published = "2026-10-26T08:00:00Z";

	it("keeps committed overview values and snapshot time through successful warming, then accepts committed empty", async () => {
		const sync = { state: "ready", age_s: 10, partial: false };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, allocatable_cpu: "8", allocatable_memory: "16Gi", requested_cpu: "2", sync });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Pod: readyKind }), first_ready_at: published });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await screen.findByRole("region", { name: "Cluster health" });
		// The snapshot is from an earlier day, so it carries its date.
		const snapshot = `Updated ${new Date(healthyOverview.observed_at).toLocaleDateString([], { month: "short", day: "numeric" })}, ${new Date(healthyOverview.observed_at).toLocaleTimeString([], { hourCycle: "h23" })}`;
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, observed_at: "2026-10-28T00:13:00Z", nodes: 0, pods: 0, sync: { state: "syncing", age_s: 780, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("syncing", { Pod: { ...readyKind, state: "pending" } }), first_ready_at: published });
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => expect(client.getQueryData(["kubernetes", "_", "kubernetes-overview"])).toMatchObject({ nodes: 3, pods: 4, allocatable_cpu: "8", observed_at: healthyOverview.observed_at, sync: { state: "syncing" } }));
		expect(within(screen.getByRole("region", { name: "Cluster health" })).getByText(snapshot)).toBeTruthy();
		expect(container.querySelector("[data-preparing-panel], [data-sync-health]")).toBeNull();
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, nodes: 0, pods: 0, sync });
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => expect(client.getQueryData(["kubernetes", "_", "kubernetes-overview"])).toMatchObject({ nodes: 0, pods: 0 }));
	});

	it.each([false, true])("treats cold typed inventory warmup as progress only after the authoritative report (published: %s)", async (alreadyPublished) => {
		const progress = { step: "listing" as const, step_index: 2, step_total: 4, steps_done: ["connected"], counts: { Pod: 4 }, kinds_done: 1, kinds_total: 4, started_at: "2026-10-30T05:11:50Z", updated_at: "2026-10-30T05:11:56Z" };
		const warmingReport = { ...report("syncing", { Pod: { ...readyKind, state: "pending" } }), ...(alreadyPublished ? { first_ready_at: published } : { progress }) };
		const readyReport = { ...report("ready", { Pod: readyKind }), first_ready_at: published };
		const notReady = new ApiError(503, "Kubernetes inventory has not finished syncing", { code: "inventory_not_ready", retryable: true });
		let ready = false;
		let finishReport!: (value: typeof warmingReport) => void;
		vi.mocked(api.kubernetesOverview).mockImplementation(async () => { if (!ready) throw notReady; return healthyOverview; });
		vi.mocked(api.kubernetesSyncHealth).mockReturnValueOnce(new Promise(resolve => { finishReport = resolve; })).mockImplementation(async () => ready ? readyReport : warmingReport);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		vi.useFakeTimers();
		try {
			const rendered = renderPage(client);
			await act(async () => { await vi.advanceTimersByTimeAsync(50); });
			expect(client.getQueryState(["kubernetes", "_", "kubernetes-overview"])?.status).toBe("error");
			expect(screen.queryByRole("alert")).toBeNull();
			expect(rendered.container.querySelector("[data-preparing-panel]")).toBeNull();
			expect(screen.getByRole("status", { name: "Loading cluster sync status" })).toBeTruthy();
			await act(async () => { finishReport(warmingReport); await vi.advanceTimersByTimeAsync(50); });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			expect(screen.queryByRole("alert")).toBeNull();
			if (alreadyPublished) expect(rendered.container.querySelector("[data-sync-health]")).toBeNull();
			expect(rendered.container.querySelector("[data-sync-state]")?.textContent).toBe(alreadyPublished ? "Syncing" : "Preparing");
			if (alreadyPublished) {
				expect(rendered.container.querySelector("[data-preparing-panel]")).toBeNull();
				expect(screen.getByLabelText("Loading Kubernetes overview")).toBeTruthy();
			} else {
				const preparing = screen.getByRole("region", { name: "Preparing your cluster" });
				expect(preparing.querySelectorAll("[data-step]")).toHaveLength(4);
				expect(within(preparing).getAllByRole("progressbar")).toHaveLength(1);
				expect(within(preparing).getByRole("progressbar").getAttribute("aria-valuenow")).toBe("1");
			}
			expect(screen.queryByText("No broken workloads")).toBeNull();
			expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
			ready = true;
			await act(async () => { await vi.advanceTimersByTimeAsync(5_100); });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
			expect(rendered.container.querySelector("[data-preparing-panel]")).toBeNull();
			expect(screen.queryByRole("alert")).toBeNull();
			expect(vi.mocked(api.kubernetesSyncHealth).mock.calls.length).toBeGreaterThan(1);
		} finally { vi.useRealTimers(); }
	});

	it("retains authorized overview values and observation time through typed inventory warmup", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, allocatable_cpu: "8" });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Pod: readyKind }), first_ready_at: published });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await screen.findByRole("region", { name: "Cluster health" });
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(503, "not ready", { code: "inventory_not_ready", retryable: true }));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("syncing", { Pod: { ...readyKind, state: "pending" } }), first_ready_at: published });
		await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-overview"], exact: true }); await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-sync-health"], exact: true }); });
		await waitFor(() => expect(container.querySelector("[data-sync-state]")?.textContent).toBe("Syncing"));
		expect(client.getQueryData(["kubernetes", "_", "kubernetes-overview"])).toMatchObject({ nodes: 3, pods: 4, allocatable_cpu: "8", observed_at: healthyOverview.observed_at });
		expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(container.querySelector("[data-preparing-panel], [data-sync-health]")).toBeNull();
		expect(screen.queryByRole("alert")).toBeNull();
	});

	it.each([
		new ApiError(503, "Kubernetes inventory has not finished syncing"),
		new ApiError(503, "Kubernetes inventory has not finished syncing", { code: "unavailable" }),
		new ApiError(500, "Kubernetes inventory has not finished syncing", { code: "inventory_not_ready" }),
		new Error("Kubernetes inventory has not finished syncing"),
	])("keeps non-warming overview failures visible despite warmup-like wording: %s", async (error) => {
		vi.mocked(api.kubernetesOverview).mockRejectedValue(error);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Pod: readyKind }), first_ready_at: published });
		const { container } = renderPage();
		expect((await screen.findByRole("alert")).textContent).toContain("Kubernetes inventory has not finished syncing");
		expect(container.querySelector("[data-preparing-panel]")).toBeNull();
	});

	it("keeps a credential fault visible on cold reload without a report/overview reset storm", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "ready", age_s: 1, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(502, "Cluster credentials unavailable", { code: "credential_unavailable", first_ready_at: published }));
		const { container } = renderPage();
		await waitFor(() => expect(container.querySelector("[data-sync-state=failed]")?.textContent).toBe("Sync failed"));
		await settle();
		expect(vi.mocked(api.kubernetesSyncHealth)).toHaveBeenCalledTimes(1);
		expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBeLessThanOrEqual(2);
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(container.querySelector("[data-preparing-panel]")).toBeNull();
	});

	it("lets an authoritative credential fault win over cached success and never returns to Preparing", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "ready", age_s: 1, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Pod: readyKind }), first_ready_at: published });
		const { container } = renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(502, "Cluster credentials unavailable", { code: "credential_unavailable", first_ready_at: published }));
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		await waitFor(() => expect(container.querySelector("[data-sync-state=failed]")?.textContent).toBe("Sync failed"));
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(screen.queryByText("No broken workloads")).toBeNull();
		expect(container.querySelector("[data-preparing-panel]")).toBeNull();
		expect((await openSyncDetails()).textContent).toMatch(/credentials are missing or were rejected/);
	});

	// Access lost after the first sync takes the data off screen, so there is no
	// data for the top bar to date: the full panel names the failure instead of
	// an overview skeleton that would never finish.
	it.each(["overview", "resources"])("replaces the endless %s skeleton with the failure panel when a synced cluster loses access", async (view) => {
		window.history.replaceState(null, "", `/agent/kubernetes${view === "overview" ? "" : `?view=${view}`}`);
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "ready", age_s: 1, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Pod: readyKind }), first_ready_at: published });
		const { container } = renderPage();
		await waitFor(() => expect(container.querySelector('[data-sync-state="ready"]')).toBeTruthy());
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(502, "Cluster credentials unavailable", { code: "credential_unavailable", first_ready_at: published }));
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
		const panel = await screen.findByRole("heading", { name: "Cannot read this cluster right now" });
		const block = panel.closest("[data-sync-health]")!;
		expect(block.getAttribute("data-sync-health")).toBe("failed");
		expect(block.textContent).toContain("This cluster synced before, but Versus cannot read it now. Cluster data appears again after the next successful sync.");
		expect(block.textContent).toMatch(/credentials are missing or were rejected/);
		expect(within(block as HTMLElement).getByRole("button", { name: "Retry sync" })).toBeTruthy();
		await settle();
		expect(screen.queryByLabelText("Loading Kubernetes overview")).toBeNull();
		expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe("Sync failed");
	});

	it.each(["partial", "stale", "error"])("keeps every view open and reports %s only in the top bar after the first publication", async (state) => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		const kinds = state === "error"
			? { Node: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" } }
			: state === "partial"
				? { Node: { ...readyKind, partial: true, error: "record_rejected", skipped: 2 }, Pod: readyKind }
				: { Node: readyKind, Pod: readyKind };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...report(state, kinds, { failing: state === "error" || state === "partial" ? 1 : 0 }),
			age_s: 120,
			first_ready_at: published,
		});
		const { container } = renderPage();
		const head = state === "error" ? "Sync failed" : "Sync incomplete";
		const time = `${new Date(healthyOverview.observed_at).toLocaleDateString([], { month: "short", day: "numeric" })}, ${new Date(healthyOverview.observed_at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" })}`;
		// The top bar names the state and dates the data on screen.
		await waitFor(() => expect(container.querySelector("[data-sync-state]")?.textContent).toBe(`${head} — showing data from ${time}`));
		// No in-page failure section, no blocking surface, and the views are open.
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.queryByRole("region", { name: "Cluster sync status" })).toBeNull();
		expect(screen.queryByRole("region", { name: "Preparing your cluster" })).toBeNull();
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(screen.queryByRole("heading", { name: "CPU capacity" })).toBeTruthy();
		// The overview card uses the same words as the top bar.
		expect(within(screen.getByRole("region", { name: "Cluster health" })).getByText(`${head} — showing data from ${time}`)).toBeTruthy();
		// Retry moved into the top-bar details.
		expect(screen.queryByRole("button", { name: "Retry sync" })).toBeNull();
		const details = await openSyncDetails();
		expect(within(details).getByText(head)).toBeTruthy();
		expect(within(details).getByRole("button", { name: "Retry sync" })).toBeTruthy();
	});

	// The server always sends the overview's own sync envelope, and on a failing
	// cycle that envelope reads error. The first answer must still be shown.
	it.each(["error", "partial"])("shows a synced cluster's first overview answer at once when its envelope and report read %s", async (state) => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "error", age_s: 420, partial: true } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...report(state, { Node: state === "error" ? { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "timeout" } : { ...readyKind, partial: true, error: "record_rejected", skipped: 1 }, Pod: readyKind }, { failing: 1 }),
			first_ready_at: published,
		});
		const { container } = renderPage();
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(vi.mocked(api.kubernetesOverview)).toHaveBeenCalledTimes(1);
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.queryByLabelText("Loading Kubernetes overview")).toBeNull();
		expect(container.querySelector("[data-sync-state]")?.textContent).toMatch(/^Sync (failed|incomplete) — showing data from ([A-Z][a-z]{2} \d{1,2}, )?\d{2}:\d{2}$/);
	});

	// Every read failing at once is one failure: the panel, not a second overview card.
	it("shows one failure surface when the overview and the report both lose access", async () => {
		const lost = new ApiError(502, "Cluster credentials unavailable", { error: "Cluster credentials unavailable", code: "credential_unavailable", first_ready_at: published });
		vi.mocked(api.kubernetesOverview).mockRejectedValue(lost);
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(lost);
		const { container } = renderPage();
		const heading = await screen.findByRole("heading", { name: "Cannot read this cluster right now" });
		await settle();
		expect(screen.queryByText("Couldn't load Kubernetes overview")).toBeNull();
		expect(screen.getAllByRole("button", { name: "Retry sync" })).toHaveLength(1);
		expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
		const badge = heading.parentElement!.querySelector(".pill-bad")!;
		expect(badge.className.split(/\s+/)).toContain("pill");
		expect(container.querySelectorAll("[data-sync-health]")).toHaveLength(1);
	});

	it("names a revoked credential as a failure in the top-bar details instead of hiding it", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...report("error", { Secret: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" } }, { failing: 1 }),
			first_ready_at: published,
		});
		const { container } = renderPage();
		await waitFor(() => expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toMatch(/^Sync failed — showing data from /));
		const details = await openSyncDetails();
		expect(details.querySelector('[data-sync-problem="Secret"]')?.textContent).toContain("The connector has no permission to read this.");
		// The data is still readable, with no failure section over it.
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(container.querySelector("[data-sync-health]")).toBeNull();
	});

	it("shows data and only the existing top-bar indicator when reloaded mid-resync", async () => {
		// A reload is a new mount: the very first report already carries the
		// durable first-publication time.
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "syncing", age_s: 30, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...report("syncing", { Node: readyKind, Pod: { ...readyKind, state: "pending", observed_at: "0001-01-01T00:00:00Z" } }, { pending: 1 }),
			first_ready_at: published,
		});
		const { container } = renderPage();
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		await waitFor(() => expect(container.querySelector('[data-sync-state="preparing"]')?.textContent).toBe("Syncing"));
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.queryByRole("region", { name: "Preparing your cluster" })).toBeNull();
	});

	it("does not fabricate Preparing while the authoritative report is pending on reload", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		let resolve!: (value: ReturnType<typeof report> & { first_ready_at: string }) => void;
		vi.mocked(api.kubernetesSyncHealth).mockReturnValue(new Promise(done => { resolve = done; }));
		const { container } = renderPage();
		await screen.findByRole("status", { name: "Loading cluster sync status" });
		expect(container.querySelector("[data-preparing-panel], [data-sync-health]")).toBeNull();
		expect(container.querySelector("[data-sync-state]")?.textContent).toBe("Loading");
		await act(async () => { resolve({ ...report("syncing", { Node: readyKind }), first_ready_at: published }); });
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(container.querySelector("[data-preparing-panel], [data-sync-health]")).toBeNull();
		expect(container.querySelector("[data-sync-state]")?.textContent).toBe("Syncing");
	});

	it("refetches a warming snapshot when a published cluster becomes ready after restart", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		const warming = { ...report("syncing", { Pod: { ...readyKind, state: "pending" } }), first_ready_at: published };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(warming);
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [], truncated: false, sync: { state: "syncing", age_s: 0, partial: false } });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await waitFor(() => expect(vi.mocked(api.kubernetesWorkloads)).toHaveBeenCalled());
		expect(screen.queryByText("No workloads in this scope.")).toBeNull();
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "restored-api", uid: "restored-uid" }], truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
		const ready = { ...report("ready", { Pod: readyKind }), first_ready_at: published };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
		await act(async () => { client.setQueryData(["kubernetes", "_", "kubernetes-sync-health"], ready); });
		// The refetch after readiness runs through several query hops; under a
		// loaded full-suite run that can take longer than the default 1 s wait.
		expect(await screen.findByText("restored-api", {}, { timeout: 5000 })).toBeTruthy();
		expect(container.querySelector("[data-preparing-panel], [data-sync-health]")).toBeNull();
	});

	it("settles late warming responses after readiness without overlapping or cross-scope refreshes", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		const warming = { ...report("syncing", { Pod: { ...readyKind, state: "pending" } }), first_ready_at: published };
		const ready = { ...report("ready", { Pod: readyKind }), first_ready_at: published };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(warming);
		let finish!: (value: Awaited<ReturnType<typeof api.kubernetesWorkloads>>) => void;
		vi.mocked(api.kubernetesWorkloads).mockReturnValueOnce(new Promise(resolve => { finish = resolve; }));
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await waitFor(() => expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(1));
		const empty = { items: [], truncated: false, sync: { state: "syncing" as const, age_s: 0, partial: false } };
		const otherKey = ["kubernetes", "other", "kubernetes-workloads"];
		const inactiveKey = ["kubernetes", "_", "kubernetes-detail", "inactive"];
		client.setQueryData(otherKey, empty);
		client.setQueryData(inactiveKey, empty);
		const otherFetch = vi.fn().mockResolvedValue(empty);
		const otherObserver = new QueryObserver(client, { queryKey: otherKey, queryFn: otherFetch, staleTime: Infinity });
		const stopOther = otherObserver.subscribe(() => {});
		vi.useFakeTimers();
		try {
			vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
			await act(async () => { client.setQueryData(["kubernetes", "_", "kubernetes-sync-health"], ready); await vi.advanceTimersByTimeAsync(20); });
			// Ready arrives first, while the initial request still has no data.
			await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(1);
			let finishRetry!: typeof finish;
			vi.mocked(api.kubernetesWorkloads).mockResolvedValueOnce(empty).mockReturnValueOnce(new Promise(resolve => { finishRetry = resolve; }));
			await act(async () => { finish(empty); await vi.advanceTimersByTimeAsync(20); });
			await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(2);
			await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(3);
			// A slow retry is not cancelled/restarted on each poll.
			await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(3);
			await act(async () => { finishRetry({ ...empty, items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "late-api", uid: "late-uid" }], sync: { state: "ready", age_s: 0, partial: false } }); await vi.advanceTimersByTimeAsync(20); });
			expect(screen.getByText("late-api")).toBeTruthy();
			await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(3);
			expect(client.getQueryState(otherKey)?.isInvalidated).toBe(false);
			expect(otherFetch).not.toHaveBeenCalled();
			expect(client.getQueryState(inactiveKey)?.isInvalidated).toBe(false);
			expect(container.querySelector("[data-preparing-panel], [data-sync-health]")).toBeNull();
		} finally {
			stopOther();
			vi.useRealTimers();
		}
	});

	it.each([
		["typed not-ready", "ready"], ["malformed success", "ready"],
		["typed not-ready", "degraded"], ["typed not-ready", "failed"],
	])("bounds late %s recovery under %s health to five scoped retries, then offers an explicit retry instead of polling forever", async (response, state) => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		const recoveryReport = { ...report(state === "failed" ? "error" : "ready", {
			Pod: state === "ready" ? readyKind : { ...readyKind, state: state === "failed" ? "error" : "ready", partial: true, error: state === "failed" ? "unavailable" : "timeout" },
		}, { failing: state === "ready" ? 0 : 1 }), first_ready_at: published };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(recoveryReport);
		let fail!: (error: ApiError) => void;
		let finish!: (value: Awaited<ReturnType<typeof api.kubernetesWorkloads>>) => void;
		vi.mocked(api.kubernetesWorkloads).mockReturnValueOnce(new Promise((resolve, reject) => { finish = resolve; fail = reject; }));
		const { container } = renderPage();
		await waitFor(() => expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(1));
		if (state !== "ready") expect(container.querySelector(`[data-sync-state="${state}"]`)?.textContent).toMatch(/^Sync (failed|incomplete)/);
		vi.useFakeTimers();
		try {
			const error = new ApiError(503, "warming", { code: "inventory_not_ready", retryable: true });
			const malformed = { items: [], counts: {}, truncated: false, sync: { state: "", age_s: 0, partial: false } };
			if (response === "typed not-ready") vi.mocked(api.kubernetesWorkloads).mockRejectedValue(error);
			else vi.mocked(api.kubernetesWorkloads).mockResolvedValue(malformed);
			await act(async () => {
				if (response === "typed not-ready") fail(error);
				else finish(malformed);
				await vi.advanceTimersByTimeAsync(20);
			});
			for (let retry = 0; retry < 6; retry++) await act(async () => { await vi.advanceTimersByTimeAsync(1_050); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(6);
			expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
			expect(screen.getByText("Resources unavailable")).toBeTruthy();
			expect(screen.queryByText("Loading resources")).toBeNull();
			expect(container.querySelector("[data-preparing-panel]")).toBeNull();
			expect(screen.queryByText("0 total")).toBeNull();
			await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(6);
			vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [], counts: { Deployment: 0, StatefulSet: 0, DaemonSet: 0, Job: 0, CronJob: 0, Pod: 0 }, truncated: false, sync: { state: "ready", age_s: 0, partial: false } });
			fireEvent.click(screen.getByRole("button", { name: "Retry" }));
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			expect(screen.getByText("No workloads in this scope.")).toBeTruthy();
			expect(screen.getByText("0 total")).toBeTruthy();
		} finally { vi.useRealTimers(); }
	});

	it.each(["cronjobs", "batch~v1~cronjobs"])("keeps pending %s counts unknown until the scope is actually listed", async pending => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Pod: readyKind }), first_ready_at: published });
		const listing = { items: [], counts: { Deployment: 2, CronJob: 0 }, truncated: false, sync: { state: "ready", age_s: 0, partial: false, pending: [pending] } };
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue(listing);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		renderWorkloads(client);
		await screen.findByText("Count unavailable");
		const kinds = screen.getByRole("tablist", { name: "Workload kind" });
		expect(within(kinds).getByRole("tab", { name: "CronJob" }).textContent).toBe("CronJob");
		expect(within(kinds).getByRole("tab", { name: /Deployment/ }).textContent).toBe("Deployment2");
		expect(within(kinds).getByRole("tab", { name: "All" }).textContent).toBe("All");
		expect(screen.queryByText("2 total")).toBeNull();
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ ...listing, counts: { Deployment: 2, StatefulSet: 0, DaemonSet: 0, Job: 0, CronJob: 0, Pod: 0 }, sync: { ...listing.sync, pending: [] } });
		await act(async () => { await client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-workloads"] }); });
		await screen.findByText("2 total");
		expect(within(kinds).getByRole("tab", { name: /CronJob/ }).textContent).toBe("CronJob0");
	});

	it.each([
		["malformed success", false], ["malformed success", true],
		["typed not-ready", false], ["typed not-ready", true],
	] as const)("recovers a late %s with unchanged ready authority (cached publication: %s)", async (response, cached) => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		const ready = { ...report("ready", { Pod: readyKind }), first_ready_at: published };
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
		const workloadKey = ["kubernetes", "_", "kubernetes-workloads", "All", "", "All", undefined];
		const committed = { items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "committed-api", uid: "committed-uid" }], counts: { Deployment: 1 }, truncated: false, sync: { state: "ready", age_s: 0, partial: false } };
		const malformed = { items: [], counts: {}, truncated: false, sync: { state: "", age_s: 0, partial: false } };
		let finish!: (value: typeof malformed) => void;
		let fail!: (error: ApiError) => void;
		vi.mocked(api.kubernetesWorkloads).mockReturnValueOnce(new Promise((resolve, reject) => { finish = resolve; fail = reject; }));
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		if (cached) client.setQueryData(workloadKey, committed);
		let emit!: Parameters<typeof api.kubernetesCommitStream>[0];
		vi.mocked(api.kubernetesCommitStream).mockImplementation((onEvent, signal) => {
			emit = onEvent;
			return new Promise(resolve => signal?.addEventListener("abort", () => resolve(), { once: true }));
		});
		const { container } = renderPage(client);
		await waitFor(() => expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(1));
		vi.useFakeTimers();
		try {
			// Readiness and its durable first-publication time do not change again.
			await act(async () => { await vi.advanceTimersByTimeAsync(2_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(1);
			vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ ...committed, items: [{ ...committed.items[0], name: "recovered-api" }] });
			await act(async () => {
				if (response === "malformed success") finish(malformed);
				else fail(new ApiError(503, "Inventory is not ready", { code: "inventory_not_ready", retryable: true }));
				await vi.advanceTimersByTimeAsync(20);
			});
			expect(screen.queryByText("No workloads in this scope.")).toBeNull();
			expect(screen.queryByText("0 total")).toBeNull();
			if (cached) expect(screen.getByText("committed-api")).toBeTruthy();
			else expect(screen.getByText(response === "typed not-ready" ? "Loading resources" : "Resources unavailable")).toBeTruthy();
			await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
			expect(screen.getByText("recovered-api")).toBeTruthy();
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(2);
			await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(2);
			// A real complete-empty publication from the existing stream replaces rows.
			vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ ...malformed, counts: { Deployment: 0, StatefulSet: 0, DaemonSet: 0, Job: 0, CronJob: 0, Pod: 0 }, sync: committed.sync });
			await act(async () => { emit({ event: "committed", data: JSON.stringify({ revision: 1, cluster_id: "east", kinds: ["Pod"] }) }); await vi.advanceTimersByTimeAsync(800); });
			expect(screen.queryByText("recovered-api")).toBeNull();
			expect(screen.getByText("No workloads in this scope.")).toBeTruthy();
			expect(screen.getByText("0 total")).toBeTruthy();
			const settledReads = vi.mocked(api.kubernetesWorkloads).mock.calls.length;
			await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(settledReads);
			expect(container.querySelector("[data-preparing-panel], [data-sync-health]")).toBeNull();
		} finally {
			vi.useRealTimers();
		}
	});

	it("scrubs cached protected projections on a whole-cycle permission report before any view refetch, then recovers", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		const ready = { ...report("ready", { Pod: readyKind, Deployment: readyKind }), first_ready_at: published };
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
		const row = { resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "protected-api", uid: "protected-uid" };
		let emitLog!: Parameters<typeof api.kubernetesWorkloadLogStream>[5];
		vi.mocked(api.kubernetesWorkloadLogStream).mockImplementation((_kind, _namespace, _name, _uid, _options, emit, signal) => {
			emitLog = emit;
			return new Promise(resolve => signal.addEventListener("abort", () => resolve(), { once: true }));
		});
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [row], counts: { Deployment: 1 }, truncated: false, sync: healthyOverview.sync });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await screen.findByText("protected-api");
		fireEvent.click(screen.getByRole("button", { name: "Logs for protected-api" }));
		await screen.findByRole("dialog", { name: "Details panel" });
		const logSignal = vi.mocked(api.kubernetesWorkloadLogStream).mock.calls.at(-1)?.[6];
		await act(async () => { emitLog({ event: "line", container: "app", text: "authorized synthetic output" }); });
		await screen.findByText("authorized synthetic output");
		const oldStream = vi.mocked(api.kubernetesCommitStream).mock.calls.at(-1)!;
		const graphKey = ["kubernetes", "_", "kubernetes-graph", "cached"];
		const namespaceKey = ["kubernetes", "_", "kubernetes-issues", "platform"];
		const otherClusterKey = ["kubernetes", "other", "kubernetes-workloads"];
		client.setQueryData(graphKey, { nodes: [row] });
		client.setQueryData(namespaceKey, { items: [row] });
		client.setQueryData(otherClusterKey, { items: [row] });
		let finish!: (value: { nodes: typeof row[] }) => void;
		const lateKey = ["kubernetes", "_", "kubernetes-graph", "late"];
		const lateRead = client.fetchQuery({ queryKey: lateKey, queryFn: () => new Promise<{ nodes: typeof row[] }>(resolve => { finish = resolve; }) }).catch(() => undefined);
		const readsBeforeDenial = vi.mocked(api.kubernetesWorkloads).mock.calls.length;
		const deniedKind = { ...readyKind, state: "error" as const, error: "forbidden", partial: true, cycle_failure: true };
		const denied = { ...report("error", { Pod: deniedKind, Deployment: deniedKind }), first_ready_at: published, failing: [{ kind: "Pod", class: "forbidden" }, { kind: "Deployment", class: "forbidden" }] };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(denied);
		await act(async () => { client.setQueryData(["kubernetes", "_", "kubernetes-sync-health"], denied); });
		await waitFor(() => expect(container.querySelector("[data-sync-state]")?.textContent).toMatch(/^Sync failed/));
		expect(screen.queryByText("protected-api")).toBeNull();
		expect(screen.queryByRole("dialog", { name: "Details panel" })).toBeNull();
		expect(screen.queryByText("1 total")).toBeNull();
		expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(readsBeforeDenial);
		expect(logSignal?.aborted).toBe(true);
		expect(client.getQueryData(graphKey)).toBeUndefined();
		expect(client.getQueryData(namespaceKey)).toBeUndefined();
		expect(client.getQueryData(otherClusterKey)).toEqual({ items: [row] });
		expect((await openSyncDetails()).textContent).toContain("The connector has no permission to read this.");
		await act(async () => {
			emitLog({ event: "line", container: "app", text: "retired synthetic output" });
			oldStream[0]({ event: "sync", data: JSON.stringify({ state: "ready", age_s: 0, partial: false }) });
			oldStream[0]({ event: "records", data: "{}" });
			await lateRead;
		});
		expect(client.getQueryData(lateKey)).toBeUndefined();
		expect(screen.queryByText("protected-api")).toBeNull();
		expect(screen.queryByText(/synthetic output/)).toBeNull();
		expect(oldStream[1]?.aborted).toBe(true);
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ ...row, name: "reauthorized-api" }], counts: { Deployment: 1 }, truncated: false, sync: healthyOverview.sync });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
		await act(async () => { client.setQueryData(["kubernetes", "_", "kubernetes-sync-health"], ready); });
		expect(await screen.findByText("reauthorized-api")).toBeTruthy();
		const currentGraph = { nodes: [{ ...row, name: "reauthorized-api" }] };
		client.setQueryData(lateKey, currentGraph);
		await act(async () => { finish({ nodes: [row] }); await lateRead; });
		expect(client.getQueryData(lateKey)).toEqual(currentGraph);
		expect(screen.queryByText("protected-api")).toBeNull();
		expect(screen.queryByRole("dialog", { name: "Details panel" })).toBeNull();
		// An old callback can outlive both the denial and the successful refresh.
		// It must not invalidate or overwrite the new authority's publication.
		const reauthorizedReads = vi.mocked(api.kubernetesWorkloads).mock.calls.length;
		vi.useFakeTimers();
		try {
			await act(async () => {
				emitLog({ event: "line", container: "app", text: "retired after refresh" });
				oldStream[0]({ event: "sync", data: JSON.stringify({ state: "error", partial: true }) });
				oldStream[0]({ event: "records", data: "{}" });
				await vi.advanceTimersByTimeAsync(800);
			});
			expect(screen.queryByText("retired after refresh")).toBeNull();
			expect(screen.getByText("reauthorized-api")).toBeTruthy();
			expect(client.getQueryData(lateKey)).toEqual(currentGraph);
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(reauthorizedReads);
		} finally { vi.useRealTimers(); }
	});

	it("recovers through report polling after correlated overview denial and a held cycle-authority failure", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		const ready = { ...report("ready", { Pod: readyKind }), first_ready_at: published };
		const denied = { ...report("error", { Pod: { ...readyKind, state: "error" as const, error: "forbidden", partial: true, cycle_failure: true } }), first_ready_at: published };
		const row = { resource_id: "apps~v1~deployments", kind: "Deployment", name: "before-permission-loss" };
		let phase: "initial" | "denied" | "recovered" = "initial";
		vi.mocked(api.kubernetesOverview).mockImplementation(async () => {
			if (phase === "denied") throw new ApiError(403, "Upstream permission denied", { code: "cluster_permission_denied", retryable: false });
			return healthyOverview;
		});
		vi.mocked(api.kubernetesSyncHealth).mockImplementation(async () => phase === "denied" ? denied : ready);
		vi.mocked(api.kubernetesWorkloads).mockImplementation(async () => ({ items: [{ ...row, name: phase === "recovered" ? "after-reauthorization" : row.name }], counts: { Deployment: 1 }, truncated: false, sync: healthyOverview.sync }));
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await screen.findByText(row.name);
		let denyOverview!: (error: ApiError) => void;
		let finishReport!: (value: typeof denied) => void;
		vi.mocked(api.kubernetesOverview).mockReturnValueOnce(new Promise((_resolve, reject) => { denyOverview = reject; }));
		vi.mocked(api.kubernetesSyncHealth).mockReturnValueOnce(new Promise(resolve => { finishReport = resolve; }));
		vi.useFakeTimers();
		try {
			phase = "denied";
			await act(async () => {
				void client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-overview"], exact: true });
				void client.invalidateQueries({ queryKey: ["kubernetes", "_", "kubernetes-sync-health"], exact: true });
				await vi.advanceTimersByTimeAsync(20);
			});
			await act(async () => { denyOverview(new ApiError(403, "Upstream permission denied", { code: "cluster_permission_denied", retryable: false })); finishReport(denied); await vi.advanceTimersByTimeAsync(20); });
			expect(container.querySelector("[data-sync-state]")?.textContent).toMatch(/^Sync failed/);
			expect(screen.queryByText(row.name)).toBeNull();
			const overviewReads = vi.mocked(api.kubernetesOverview).mock.calls.length;
			const inventoryReads = vi.mocked(api.kubernetesWorkloads).mock.calls.length;
			const reportReads = vi.mocked(api.kubernetesSyncHealth).mock.calls.length;
			await act(async () => { await vi.advanceTimersByTimeAsync(10_000); });
			expect(api.kubernetesOverview).toHaveBeenCalledTimes(overviewReads);
			expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(inventoryReads);
			expect(vi.mocked(api.kubernetesSyncHealth).mock.calls.length).toBeGreaterThan(reportReads);
			expect(vi.mocked(api.kubernetesSyncHealth).mock.calls.length).toBeLessThanOrEqual(reportReads + 2);
			phase = "recovered";
			// Only real query responses change: no ready cache injection or Refresh.
			await act(async () => { await vi.advanceTimersByTimeAsync(5_100); });
			expect(client.getQueryData(["kubernetes", "_", "kubernetes-sync-health"])).toMatchObject({ state: "ready", first_ready_at: published });
			expect(client.getQueryState(["kubernetes", "_", "kubernetes-overview"])).toMatchObject({ status: "success" });
			await act(async () => { await vi.advanceTimersByTimeAsync(100); });
			expect(vi.mocked(api.kubernetesWorkloads).mock.calls.length).toBeGreaterThan(inventoryReads);
			expect(client.getQueryState(["kubernetes", "_", "kubernetes-workloads", "All", "", "All", undefined])).toMatchObject({ status: "success" });
			expect(client.getQueryData(["kubernetes", "_", "kubernetes-workloads", "All", "", "All", undefined])).toMatchObject({ items: [{ name: "after-reauthorization" }] });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			expect(screen.getByText("after-reauthorization")).toBeTruthy();
			expect(screen.queryByText(row.name)).toBeNull();
			expect(client.getQueryData(["kubernetes", "_", "kubernetes-sync-health"])).toMatchObject({ state: "ready", first_ready_at: published });
		} finally { vi.useRealTimers(); }
	});

	it.each([401, 403, 404])("stops authority recovery traffic when the application report route returns HTTP %s", async (status) => {
		const denied = { ...report("error", { Pod: { ...readyKind, state: "error" as const, error: "forbidden", partial: true, cycle_failure: true } }), first_ready_at: published };
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(403, "Application permission denied"));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValueOnce(denied).mockRejectedValue(new ApiError(status, "Report is unavailable to this session"));
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		vi.useFakeTimers();
		try {
			await act(async () => { renderPage(client); await vi.advanceTimersByTimeAsync(50); });
			expect(client.getQueryData(["kubernetes", "_", "kubernetes-sync-health"])).toMatchObject({ state: "error" });
			await act(async () => { await vi.advanceTimersByTimeAsync(5_100); });
			expect(api.kubernetesSyncHealth).toHaveBeenCalledTimes(2);
			const overviewReads = vi.mocked(api.kubernetesOverview).mock.calls.length;
			await act(async () => { await vi.advanceTimersByTimeAsync(20_000); });
			expect(api.kubernetesSyncHealth).toHaveBeenCalledTimes(2);
			expect(api.kubernetesOverview).toHaveBeenCalledTimes(overviewReads);
			expect(api.kubernetesWorkloads).not.toHaveBeenCalled();
		} finally { vi.useRealTimers(); }
	});

	it("does not continuously poll a confirmed missing connector", async () => {
		mockNeverConfigured();
		vi.useFakeTimers();
		try {
			await act(async () => { renderPage(); });
			await act(async () => { await vi.advanceTimersByTimeAsync(50); });
			expect(screen.getByText("Connect a Kubernetes cluster to see it here.")).toBeTruthy();
			const overviewReads = vi.mocked(api.kubernetesOverview).mock.calls.length;
			const reportReads = vi.mocked(api.kubernetesSyncHealth).mock.calls.length;
			await act(async () => { await vi.advanceTimersByTimeAsync(20_000); });
			expect(api.kubernetesOverview).toHaveBeenCalledTimes(overviewReads);
			expect(api.kubernetesSyncHealth).toHaveBeenCalledTimes(reportReads);
			expect(api.kubernetesWorkloads).not.toHaveBeenCalled();
		} finally { vi.useRealTimers(); }
	});

	it.each(["unavailable", "timeout"])("retains authorized cached rows on a non-permission cycle failure: %s", async (error) => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		const ready = { ...report("ready", { Pod: readyKind }), first_ready_at: published };
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", name: "retained-api" }], truncated: false, sync: healthyOverview.sync });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		renderPage(client);
		const row = await screen.findByText("retained-api");
		const failed = { ...report("error", { Pod: { ...readyKind, state: "error" as const, error, partial: true, cycle_failure: true } }), first_ready_at: published, class: error };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(failed);
		await act(async () => { client.setQueryData(["kubernetes", "_", "kubernetes-sync-health"], failed); });
		await screen.findByRole("button", { name: /^Sync failed/ });
		expect(screen.getByText("retained-api")).toBe(row);
		expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(1);
	});

	it("evicts newly unreadable Secret projections without wiping unrelated workload or other-cluster caches", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		const ready = { ...report("ready", { Pod: readyKind, Secret: readyKind }), first_ready_at: published };
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", name: "readable-api" }], truncated: false, sync: healthyOverview.sync });
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		renderPage(client);
		const row = await screen.findByText("readable-api");
		const secretKey = ["kubernetes", "_", "kubernetes-detail", "core~v1~secrets", "shop", "settings"];
		const graphKey = ["kubernetes", "_", "kubernetes-graph", "shop"];
		const otherKey = ["kubernetes", "other", "kubernetes-detail", "core~v1~secrets", "shop", "settings"];
		client.setQueryData(secretKey, { resource: { kind: "Secret", name: "settings" } });
		client.setQueryData(graphKey, { nodes: [{ kind: "Secret", name: "settings" }] });
		client.setQueryData(otherKey, { resource: { kind: "Secret", name: "settings" } });
		const pendingGraphKey = ["kubernetes", "_", "kubernetes-graph", "pending"];
		let finishGraph!: (value: { nodes: Array<{ kind: string }> }) => void;
		const pendingGraph = client.fetchQuery({ queryKey: pendingGraphKey, queryFn: () => new Promise<{ nodes: Array<{ kind: string }> }>(resolve => { finishGraph = resolve; }) }).catch(() => undefined);
		const gap = { ...ready, unreadable_kinds: 1, kinds: { Pod: readyKind, Secret: { ...readyKind, state: "error" as const, error: "forbidden", partial: true } }, unreadable: [{ kind: "Secret", class: "forbidden" }] };
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(gap);
		await act(async () => { client.setQueryData(["kubernetes", "_", "kubernetes-sync-health"], gap); });
		await screen.findByRole("button", { name: "Resource types not fully shown: 1 not readable" });
		expect(screen.getByText("readable-api")).toBe(row);
		expect(api.kubernetesWorkloads).toHaveBeenCalledTimes(1);
		expect(client.getQueryData(secretKey)).toBeUndefined();
		expect(client.getQueryData(graphKey)).toBeUndefined();
		expect(client.getQueryData(otherKey)).toBeDefined();
		await act(async () => { finishGraph({ nodes: [{ kind: "Secret" }] }); await pendingGraph; });
		expect(client.getQueryData(pendingGraphKey)).toBeUndefined();
	});

	it("never reopens Preparing on a per-view refetch after the first publication", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "syncing", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("syncing", { Node: readyKind }), first_ready_at: published });
		// The issues view's own envelope says syncing while its rows are there.
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [{ rule: "CrashLoopBackOff", severity: "critical", root: { kind: "Pod", namespace: "shop", name: "checkout-abc", uid: "pod-uid" }, evidence: { partial: false, warning_events: 0, from: "2026-10-23T07:00:00Z", to: "2026-10-23T08:00:00Z" } }], totals: { critical: 1 }, truncated: false, sync: { state: "syncing", age_s: 0, partial: false } });
		const { container } = renderPage();
		await screen.findByRole("region", { name: "Kubernetes issues" });
		// The rows stay, and the whole-view Preparing panel never renders.
		expect(await screen.findByText("CrashLoopBackOff")).toBeTruthy();
		expect(screen.queryByRole("region", { name: "Preparing your cluster" })).toBeNull();
		expect(container.querySelector("[data-preparing-panel]")).toBeNull();
	});

	it("still blocks a cluster that has never published, whatever a view reports", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "syncing", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(report("syncing", { Node: { state: "pending", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "0001-01-01T00:00:00Z", records: 0, partial: false } }, { pending: 1 }));
		const { container } = renderPage();
		await waitFor(() => expect(container.querySelector('[data-sync-health="preparing"]')).toBeTruthy());
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(vi.mocked(api.kubernetesWorkloads)).not.toHaveBeenCalled();
	});

	it("names a kind that dropped records, with a plain-words reason and a working Retry", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, pods: 507, running_pods: 507, workloads: 295 });
		blockWith("partial", {
			Deployment: readyKind,
			Node: { state: "partial", observed_at: "2026-10-26T07:56:00Z", last_attempt_at: "2026-10-26T07:59:00Z", records: 12, partial: true, error: "record_rejected", skipped: 3 },
			Pod: { ...readyKind, records: 507 },
		}, { failing: 1 });
		const { container } = renderPage();
		const block = await waitFor(() => {
			const found = container.querySelector('[data-sync-health="degraded"]');
			expect(found).toBeTruthy();
			return found!;
		});
		expect(block.textContent).toContain("Cannot finish syncing this cluster");
		expect(block.textContent).toContain("Some resource types did not finish their first sync. Cluster data appears here once they do.");
		const problem = block.querySelector('[data-sync-problem="Node"]')!;
		expect(problem.textContent).toContain("Some objects could not be read. Everything else is up to date.");
		expect(problem.textContent).toContain("3 objects not shown");
		expect(problem.textContent).toContain("since");
		expect(block.textContent).not.toMatch(/loading/i);
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		// The top bar reports the same state instead of reading as connectivity.
		expect(container.querySelector('[data-sync-state="degraded"]')?.textContent).toBe("Sync incomplete");
		expect(screen.queryByText("Live")).toBeNull();
		const before = vi.mocked(api.kubernetesSyncHealth).mock.calls.length;
		const overviewBefore = vi.mocked(api.kubernetesOverview).mock.calls.length;
		await browserClick(screen.getByRole("button", { name: "Retry sync" }));
		await waitFor(() => expect(vi.mocked(api.kubernetesSyncHealth).mock.calls.length).toBeGreaterThan(before));
		// Retry asks the authoritative route again, and the view snapshot with it.
		await waitFor(() => expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBeGreaterThan(overviewBefore));
	});

	it("reports a kind whose listing errored as a failed sync and names the denial", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, pods: 507, running_pods: 507, workloads: 295 });
		blockWith("error", {
			Deployment: readyKind,
			Node: { state: "error", observed_at: "0001-01-01T00:00:00Z", completed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T07:59:00Z", records: 0, partial: true, error: "forbidden" },
			Pod: { ...readyKind, records: 507 },
		}, { failing: 1 });
		const { container } = renderPage();
		const block = await waitFor(() => {
			const found = container.querySelector('[data-sync-health="failed"]');
			expect(found).toBeTruthy();
			return found!;
		});
		expect(block.textContent).toContain("Cannot connect to this cluster");
		expect(block.querySelector('[data-sync-problem="Node"]')?.textContent).toContain("The connector has no permission to read this.");
		expect(block.textContent).not.toContain("0001");
		expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe("Sync failed");
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
	});

	it("keeps the deep link and opens the resource drawer with the sync health surface", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources&r=apps~v1~deployments/default/checkout");
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		blockWith("error", { Node: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" } }, { failing: 1 });
		renderPage();
		const drawer = await screen.findByRole("dialog", { name: "Details panel" });
		expect(within(drawer).getByRole("heading", { name: "Cannot connect to this cluster" })).toBeTruthy();
		expect(within(drawer).queryByRole("tablist", { name: "Resource detail views" })).toBeNull();
		expect(new URLSearchParams(window.location.search).get("r")).toBe("apps~v1~deployments/default/checkout");
		expect(vi.mocked(api.kubernetesDescribe)).not.toHaveBeenCalled();
	});

	it("shows the data again and drops the surface once the sync is ready", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth)
			.mockResolvedValueOnce(report("error", { Node: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" } }, { failing: 1 }))
			.mockResolvedValue(report("ready", { Node: readyKind, Pod: readyKind }));
		const { container } = renderPage();
		await screen.findByRole("heading", { name: "Cannot connect to this cluster" });
		await waitFor(() => expect(container.querySelector("[data-sync-health]")).toBeNull(), { timeout: 7000 });
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
	}, 10_000);

	// Every view's own envelope only covers the kinds that view asked for, so a
	// failure outside that set used to render data anyway. The cluster-wide
	// report is what closes the gate now.
	it("blocks every view and names a failing kind the per-view envelope never covered", async () => {
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...ready, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			state: "error", partial: true, age_s: 0,
			kinds: {
				Deployment: { state: "ready", observed_at: "2026-10-26T09:12:00Z", records: 295, partial: false },
				Node: { state: "ready", observed_at: "2026-10-26T09:12:00Z", records: 12, partial: false },
				Pod: { state: "ready", observed_at: "2026-10-26T09:12:00Z", records: 507, partial: false },
				Secret: { state: "error", observed_at: "0001-01-01T00:00:00Z", completed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" },
			},
			total_kinds: 4, ready_kinds: 3, failing_kinds: 1, pending_kinds: 0, truncated: false,
		});
		const { container } = renderPage();
		const block = await waitFor(() => {
			const found = container.querySelector('[data-sync-health="failed"]');
			expect(found).toBeTruthy();
			return found!;
		});
		const problem = block.querySelector('[data-sync-problem="Secret"]');
		expect(problem?.textContent).toContain("The connector has no permission to read this.");
		expect(problem?.textContent).toContain("last tried");
		// The ready envelope of the view does not open the gate.
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		for (const query of [api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesIssues, api.kubernetesUsage]) expect(vi.mocked(query)).not.toHaveBeenCalled();
		expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe("Sync failed");
	});

	it("names a held kind with the class the index recorded instead of claiming no kind failed", async () => {
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...ready, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			state: "error", partial: true, age_s: 0,
			kinds: {
				Deployment: { state: "ready", observed_at: "2026-10-26T09:12:00Z", records: 295, partial: false },
				Node: { state: "ready", observed_at: "2026-10-26T09:12:00Z", records: 12, partial: false },
				Pod: { state: "ready", observed_at: "2026-10-26T09:12:00Z", records: 507, partial: false },
				StatefulSet: { state: "error", observed_at: "0001-01-01T00:00:00Z", completed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "budget_exhausted" },
			},
			total_kinds: 4, ready_kinds: 3, failing_kinds: 1, pending_kinds: 0, truncated: false,
		});
		const { container } = renderPage();
		const block = await waitFor(() => {
			const found = container.querySelector('[data-sync-health="failed"]');
			expect(found).toBeTruthy();
			return found!;
		});
		expect(block.querySelector('[data-sync-problem="StatefulSet"]')?.textContent).toContain("This sync ran out of time. The rest is read in the next one.");
		expect(block.textContent).not.toContain("did not report which");
	});

	it("reads a kind that is still to be listed as preparing, never as ready", async () => {
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...ready, sync: { state: "ready", age_s: 0, partial: false } });
		// The real first-sync wire: a waiting kind is pending with partial:false.
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			state: "syncing", partial: false, age_s: 0,
			kinds: {
				Pod: { state: "ready", observed_at: "2026-10-26T09:12:00Z", records: 507, partial: false },
				Node: { state: "pending", observed_at: "0001-01-01T00:00:00Z", completed_at: "0001-01-01T00:00:00Z", last_attempt_at: "0001-01-01T00:00:00Z", records: 0, partial: false },
			},
			total_kinds: 2, ready_kinds: 1, failing_kinds: 0, pending_kinds: 1, truncated: false,
		});
		const { container } = renderPage();
		await screen.findByRole("progressbar", { name: "Waiting for the first read to start" });
		expect(container.querySelector('[data-sync-health="preparing"]')).toBeTruthy();
		// A kind that is only waiting is never listed as a failure.
		expect(container.querySelectorAll("[data-sync-problem]")).toHaveLength(0);
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(vi.mocked(api.kubernetesWorkloads)).not.toHaveBeenCalled();
	});

	// Before a cluster publishes anything its report lists every known kind as
	// pending, so a full kinds map must still read as "nothing to show yet".
	it("reads a cluster whose kinds are all still to be listed as preparing, not as started", async () => {
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...ready, sync: { state: "ready", age_s: 0, partial: false } });
		const known = ["ClusterRole", "ConfigMap", "CronJob", "DaemonSet", "Deployment", "Event", "Gateway", "HTTPRoute", "HorizontalPodAutoscaler", "Ingress", "Job", "Namespace", "Node", "PersistentVolumeClaim", "Pod", "ReplicaSet", "Secret", "Service", "ServiceAccount", "StatefulSet"];
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			state: "syncing", partial: false, age_s: 0,
			kinds: Object.fromEntries(known.map((name) => [name, { state: "pending" as const, observed_at: "0001-01-01T00:00:00Z", completed_at: "0001-01-01T00:00:00Z", last_attempt_at: "0001-01-01T00:00:00Z", records: 0, partial: false }])),
			total_kinds: known.length, ready_kinds: 0, failing_kinds: 0, pending_kinds: known.length, truncated: false,
		});
		const { container } = renderPage();
		await screen.findByRole("progressbar", { name: "Waiting for the first read to start" });
		expect(container.querySelector('[data-sync-health="preparing"]')).toBeTruthy();
		expect(container.querySelector('[data-sync-health="ready"]')).toBeNull();
		// No kind is failing, so nothing is named as a problem.
		expect(container.querySelectorAll("[data-sync-problem]")).toHaveLength(0);
		for (const query of [api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesIssues, api.kubernetesUsage]) expect(vi.mocked(query)).not.toHaveBeenCalled();
	});

	it("keeps the views closed while the cluster-wide report is still on its way", async () => {
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...ready, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockImplementation(() => new Promise(() => {}));
		const { container } = renderPage();
		await screen.findByRole("status", { name: "Loading cluster sync status" });
		expect(container.querySelector("[data-preparing-panel]")).toBeNull();
		// A ready envelope from the view is not evidence that the cluster is
		// ready, so no view opens and no view query starts before the report
		// answers. The Overview's issue and change reads are the exception:
		// they start with the report, and the server refuses them itself when
		// the inventory is not ready. Nothing they return is shown meanwhile.
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(screen.queryByRole("region", { name: "Break timeline" })).toBeNull();
		for (const query of [api.kubernetesWorkloads, api.kubernetesNodes, api.kubernetesUsage]) expect(vi.mocked(query)).not.toHaveBeenCalled();
		await waitFor(() => expect(api.kubernetesIssues).toHaveBeenCalledTimes(1));
		expect(api.kubernetesChanges).toHaveBeenCalledTimes(1);
	});

	it("keeps the cluster closed when the sync health report cannot be read", async () => {
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...ready, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(500, "index unavailable"));
		const { container } = renderPage();
		const block = await waitFor(() => {
			const found = container.querySelector('[data-sync-health="failed"]');
			expect(found).toBeTruthy();
			return found!;
		});
		// Unreadable health is not health: the views stay closed and the surface
		// says the cause is not known rather than claiming nothing failed.
		expect(block.textContent).toContain("Retry the sync. If this continues, check the Versus server log for the cause.");
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(vi.mocked(api.kubernetesWorkloads)).not.toHaveBeenCalled();
	});

	// A kind can start failing long after the page settled, and a blocked cluster
	// can recover, so the report is re-read on a timer and whenever the stream
	// says new records landed. Neither needs Retry or a window focus.
	it("re-checks the report so a later failure re-blocks the views and a recovery opens them again", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		let emit: (event: { event: string; data: string }) => void = () => {};
		vi.mocked(api.kubernetesCommitStream).mockImplementation(async (onEvent, signal) => {
			emit = onEvent as typeof emit;
			await new Promise<void>((resolve) => signal?.addEventListener("abort", () => resolve(), { once: true }));
		});
		const ready = report("ready", { Pod: readyKind });
		const failing = report("error", { Pod: readyKind, Secret: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" } }, { failing: 1 });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();

		// Even a healthy report is scheduled for a bounded recheck.
		const query = client.getQueryCache().getAll().find((entry) => entry.queryKey.includes("kubernetes-sync-health"));
		const interval = query?.options.refetchInterval as number | ((q: unknown) => number | false) | undefined;
		const intervalMs = typeof interval === "function" ? interval(query) : interval;
		expect(typeof intervalMs).toBe("number");
		expect(intervalMs).toBeGreaterThan(0);
		expect(intervalMs as number).toBeLessThanOrEqual(15_000);

		// Change notices are paced: a second one waits for the refresh interval after the first.
		// The page's clock is driven by hand here, so each refresh runs when the test moves time
		// past that interval, not when the real clock happens to get there.
		vi.useFakeTimers();
		try {
			// A kind starts failing while the page is open: the next report blocks every view.
			vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(failing);
			act(() => emit({ event: "committed", data: JSON.stringify({ revision: 1, cluster_id: "east", kinds: ["Pod"] }) }));
			await act(async () => { await vi.advanceTimersByTimeAsync(commitRefreshIntervalMs); });
			expect(container.querySelector('[data-sync-health="failed"]')).toBeTruthy();
			expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();

			// And it recovers, again with no user action.
			vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(ready);
			act(() => emit({ event: "committed", data: JSON.stringify({ revision: 2, cluster_id: "east", kinds: ["Pod"] }) }));
			await act(async () => { await vi.advanceTimersByTimeAsync(commitRefreshIntervalMs); });
			expect(container.querySelector("[data-sync-health]")).toBeNull();
			expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
		} finally {
			vi.useRealTimers();
		}
	});

	// A background resync is not a reason to replace rows that are already in
	// hand. Preparing belongs to a cluster that has never published anything.
	it("keeps the Workloads rows through a background resync", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("syncing", { Node: readyKind, Pod: readyKind }, { pending: 1 }), first_ready_at: published });
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false, sync: { state: "syncing", age_s: 4, partial: false } });
		renderWorkloads();
		const workloads = await screen.findByRole("region", { name: "Workloads" });
		expect(await within(workloads).findByText("checkout")).toBeTruthy();
		expect(within(workloads).queryByRole("region", { name: "Preparing your cluster" })).toBeNull();
		expect(workloads.querySelector(".sk")).toBeNull();
	});

	it("shows Preparing for Workloads on a cluster that has never published", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		// The report is settled but names no publication: this is a first sync.
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(report("ready", { Node: readyKind, Pod: readyKind }));
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "default", name: "checkout", uid: "checkout-uid" }], truncated: false, sync: { state: "syncing", age_s: 0, partial: false } });
		renderWorkloads();
		const workloads = await screen.findByRole("region", { name: "Workloads" });
		expect(await within(workloads).findByRole("region", { name: "Preparing your cluster" })).toBeTruthy();
		expect(within(workloads).queryByText("checkout")).toBeNull();
	});

	// A dead credential must be named on whatever tab the operator is on. The
	// last report that succeeded is never preferred over the failing one, and the
	// failure still says when the cluster first published — but an age is only
	// stated for data that is actually on screen, and this page loaded none.
	it("names a revoked credential on a non-Overview view instead of leaving it blank", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(502, "credential revoked", { error: "credential revoked" }));
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(502, "credential revoked", { error: "credential revoked", first_ready_at: published, age_s: 300 }));
		vi.mocked(api.kubernetesWorkloads).mockRejectedValue(new ApiError(502, "credential revoked"));
		const { container } = renderPage();
		// Nothing was loaded, so the label dates no data.
		await waitFor(() => expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe("Sync failed"));
		// No data reached the screen, so the failure panel stands in for it.
		expect(await screen.findByRole("heading", { name: "Cannot read this cluster right now" })).toBeTruthy();
		expect(screen.queryByLabelText("Loading Kubernetes overview")).toBeNull();
		// Nothing is blank: the inventory names its own failure.
		expect(await screen.findByText("Could not load the resources.")).toBeTruthy();
	});

	it("shows the live sync timeout over stale stream progress while preserving the last-good observation time", async () => {
		const observed = "2026-11-02T09:00:00Z";
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, observed_at: observed });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Pod: readyKind }), first_ready_at: published });
		const { container } = renderPage();
		const loaded = await screen.findByRole("region", { name: "Cluster health" });
		await waitFor(() => expect(api.kubernetesCommitStream).toHaveBeenCalledOnce());
		const emit = vi.mocked(api.kubernetesCommitStream).mock.calls[0][0];
		const progress = { event: "sync", data: JSON.stringify({ state: "refreshing", age: 0, reason: "collector_refresh", cluster_id: "production" }) };
		act(() => emit(progress));
		await waitFor(() => expect(container.querySelector("[data-sync-state]")?.textContent).toBe("Syncing"));
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(504, "Kubernetes read timed out", { error: { code: "request_timeout" } }));
		// A repeat of the same state is not read again; a change of its cause is.
		act(() => emit({ ...progress, data: JSON.stringify({ state: "refreshing", age: 1, reason: "collection_stale", cluster_id: "production" }) }));
		const expected = `Sync failed — showing data from ${new Date(observed).toLocaleDateString([], { month: "short", day: "numeric" })}, ${new Date(observed).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" })}`;
		await waitFor(() => expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe(expected));
		expect(screen.getByRole("region", { name: "Cluster health" })).toBe(loaded);
	});

	it("never keeps the last good report saying ready when the next read fails", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		let emit: (event: { event: string; data: string }) => void = () => {};
		vi.mocked(api.kubernetesCommitStream).mockImplementation(async (onEvent, signal) => {
			emit = onEvent as typeof emit;
			await new Promise<void>((resolve) => signal?.addEventListener("abort", () => resolve(), { once: true }));
		});
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValueOnce({ ...report("ready", { Node: readyKind, Pod: readyKind }), first_ready_at: published });
		const { container } = renderPage();
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(container.querySelector('[data-sync-state="ready"]')).toBeTruthy();

		// The credential is revoked while the page is open: the cached report keeps
		// saying ready, and it must not be believed over the failure.
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(502, "credential revoked", { error: "credential revoked", first_ready_at: published, age_s: 120 }));
		act(() => emit({ event: "committed", data: JSON.stringify({ revision: 1, cluster_id: "east", kinds: ["Pod"] }) }));
		await waitFor(() => expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toMatch(/^Sync failed/), { timeout: 6000 });
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.queryByRole("heading", { name: "Cannot connect to this cluster" })).toBeNull();
		// The data the operator was reading is still there.
		expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
	}, 15_000);

	// A published cluster whose credential was removed is not a product
	// nobody configured. The overview words both the same way, so the page leans
	// on the one read a dead credential cannot suppress — the health report.
	const deadCredentialKinds = { Secret: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "unauthorized" } };

	it("names a dead credential as a failure on a live session instead of showing connector setup", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue(healthyOverview);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("ready", { Node: readyKind, Pod: readyKind }), first_ready_at: published, age_s: 180 });
		const { container } = renderPage();
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();

		// The credential dies while the page is open. The overview answers with the
		// same words a never-configured deployment gets, and the report still
		// answers, which is what says this cluster exists.
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(503, "Kubernetes connector is not configured"));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("error", deadCredentialKinds, { failing: 1 }), first_ready_at: published, age_s: 180 });
		fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));

		await waitFor(() => expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toMatch(/^Sync failed — showing data from /));
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(within(await openSyncDetails()).getByRole("button", { name: "Retry sync" })).toBeTruthy();
		expect(screen.queryByRole("article", { name: "Kubernetes connector" })).toBeNull();
		expect(screen.getByRole("tablist", { name: "Kubernetes views" })).toBeTruthy();
		// Every view keeps the data it had.
		expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(screen.queryByRole("alert")).toBeNull();
	});

	it("renders the tabs and the failure, never setup or a blank view, on a cold reload with a dead credential", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=resources");
		// The same setup wording, and no cluster read succeeds. Only the report
		// answers, so this is a configured cluster with a dead credential. It even
		// carries a real snapshot age, which still describes data this page never
		// loaded.
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(503, "Kubernetes connector is not configured"));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("error", deadCredentialKinds, { failing: 1 }), first_ready_at: published, age_s: 240 });
		vi.mocked(api.kubernetesWorkloads).mockRejectedValue(new ApiError(502, "credential revoked"));
		const { container } = renderPage();
		// Nothing is on screen, so the label claims no age for it: a snapshot age
		// is not a claim about data this page never loaded.
		await waitFor(() => expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe("Sync failed"));
		expect(screen.queryByRole("article", { name: "Kubernetes connector" })).toBeNull();
		expect(screen.getByRole("tablist", { name: "Kubernetes views" })).toBeTruthy();
		// The view names its own failure rather than going blank.
		expect(await screen.findByText("Could not load the resources.")).toBeTruthy();
	});

	it("treats a coded credential answer as a fault even when it repeats the setup words", async () => {
		const fault = { error: "Kubernetes connector is not configured", code: "credential_unavailable", action: "Configure a credential source.", retryable: false };
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(503, fault.error, fault));
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(new ApiError(503, fault.error, fault));
		const { container } = renderPage();
		expect(await screen.findByRole("heading", { name: "Cannot connect to this cluster" })).toBeTruthy();
		expect(container.querySelector('[data-sync-health="failed"]')).toBeTruthy();
		expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe("Sync failed");
		expect(screen.queryByRole("article", { name: "Kubernetes connector" })).toBeNull();
	});

	// The cluster list fails with the same credential fault as every other read,
	// so it is not a reason to replace the page with a generic error: the report
	// still answers, and the failure belongs on screen.
	it("names the failure when the cluster list is the read that fails", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes");
		const fault = { error: "Kubernetes connector is not configured", code: "credential_unavailable", retryable: false };
		vi.mocked(api.kubernetesClusters).mockRejectedValue(new ApiError(503, fault.error, fault));
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(503, "Kubernetes connector is not configured"));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report("error", deadCredentialKinds, { failing: 1 }), first_ready_at: published, age_s: 90 });
		const { container } = renderPage(undefined, false);
		await waitFor(() => expect(container.querySelector('[data-sync-state="failed"]')?.textContent).toBe("Sync failed"));
		expect(screen.queryByText(/Couldn't load clusters/)).toBeNull();
		expect(screen.queryByRole("article", { name: "Kubernetes connector" })).toBeNull();
	});
});

describe("Kubernetes unreadable kinds", () => {
	const healthyOverview = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-08-30T12:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0 };
	const readyKind = { state: "ready" as const, observed_at: "2026-10-26T09:12:00Z", records: 12, partial: false };
	const forbidden = { state: "error" as const, observed_at: "0001-01-01T00:00:00Z", completed_at: "0001-01-01T00:00:00Z", last_attempt_at: "0001-01-01T00:00:00Z", records: 0, partial: true, error: "forbidden" };
	const base = { partial: false, age_s: 0, total_kinds: 4, ready_kinds: 2, failing_kinds: 0, pending_kinds: 0, truncated: false };

	// A least-privilege install lacks secrets and serviceaccounts. That is a
	// capability gap, so the explorer must open and say what it cannot show.
	it("opens every view and names the kinds the connector may not read, exactly once", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...base, state: "ready", unreadable_kinds: 2,
			kinds: { Pod: readyKind, Deployment: readyKind, Secret: forbidden, ServiceAccount: forbidden },
			unreadable: [
				{ kind: "Secret", state: "error", class: "forbidden", records: 0, since: "2026-10-26T10:49:24Z" },
				{ kind: "ServiceAccount", state: "error", class: "forbidden", records: 0, since: "2026-10-26T10:49:24Z" },
			],
		});
		const { container } = renderPage();
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		// No blocking surface: the sync itself is healthy.
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(container.querySelectorAll("[data-sync-problem]")).toHaveLength(0);
		// The page body carries no note; the top-bar sync details name the kinds.
		expect(container.querySelector("[data-unreadable-note]")).toBeNull();
		fireEvent.mouseEnter(await screen.findByRole("button", { name: "Resource types not fully shown: 2 not readable" }));
		const note = screen.getByRole("region", { name: "Sync status details" }).querySelector<HTMLElement>("[data-unreadable-note]")!;
		expect(note.textContent).toBe("The connector may not read:Secret — The connector has no permission to read this.ServiceAccount — The connector has no permission to read this.Everything else is shown.");
		// Each kind is named once.
		expect(note.textContent!.match(/Secret/g)).toHaveLength(1);
		expect(note.textContent!.match(/ServiceAccount/g)).toHaveLength(1);
		expect(note.outerHTML).not.toMatch(/sev-warn|sev-critical|amber/);
	});

	it("names unreadable kinds on a view that is not Overview, and when another kind blocks the sync", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=nodes");
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "requesting", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...base, state: "error", partial: true, failing_kinds: 1, unreadable_kinds: 1,
			// The kind carries the stable first-failure time; the retry time is newer.
			kinds: { Pod: readyKind, Secret: forbidden, Node: { state: "error", observed_at: "0001-01-01T00:00:00Z", completed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T11:40:00Z", records: 0, partial: true, error: "timeout", failing_since: "2026-10-26T10:49:24Z" } },
			failing: [{ kind: "Node", state: "error", class: "timeout", records: 0, since: "2026-10-26T10:49:24Z" }],
			unreadable: [{ kind: "Secret", state: "error", class: "forbidden", records: 0, since: "2026-10-26T10:49:24Z" }],
		});
		const { container } = renderPage();
		await screen.findByRole("heading", { name: "Cannot connect to this cluster" });
		// The real sync fault still closes the views; the unreadable kind is not it.
		expect(container.querySelectorAll("[data-sync-problem]")).toHaveLength(1);
		expect(container.querySelector('[data-sync-problem="Secret"]')).toBeNull();
		expect(container.querySelector('[data-sync-problem="Node"]')?.textContent).toContain("The cluster is slow to answer or is limiting reads.");
		// The stable first-failure time is what "since" prints, never a zero time.
		expect(container.querySelector('[data-sync-problem="Node"]')?.textContent).toContain("since");
		expect(container.querySelector('[data-sync-problem="Node"]')?.textContent).not.toContain("0001");
		expect(container.querySelector("[data-unreadable-note]")).toBeNull();
		const details = await openSyncDetails();
		expect(details.querySelector("[data-unreadable-note]")?.textContent).toContain("Secret");
		expect(screen.queryByRole("region", { name: "Nodes" })).toBeNull();
	});

	// Only Node and Secret LISTs are refused. The overview answers ready but
	// partial, naming the refused kinds in partial_failures. The broken-issues
	// read alone is denied: that one section degrades, the rest stays on screen.
	it("keeps the Overview body when only Node and Secret are refused and the broken-issues read is denied", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, cluster_id: "limited-cluster", nodes: 0, ready_nodes: 0, pods: 1, running_pods: 1, workloads: 1,
			usage_source: "unavailable", metrics_status: "unavailable", metrics_fresh: false, truncated: false,
			partial_failures: [{ resource_id: "core~v1~nodes", class: "forbidden" }, { resource_id: "core~v1~secrets", class: "forbidden" }],
			sync: { state: "ready", age_s: 30, partial: true } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...base, state: "ready", first_ready_at: "2026-10-26T09:12:00Z", unreadable_kinds: 2,
			kinds: { Pod: readyKind, Deployment: readyKind, Node: forbidden, Secret: forbidden },
			unreadable: [
				{ kind: "Node", state: "error", class: "forbidden", records: 0, since: "2026-10-26T10:49:24Z" },
				{ kind: "Secret", state: "error", class: "forbidden", records: 0, since: "2026-10-26T10:49:24Z" },
			],
		});
		const denied = { action: "Grant the connector identity the required read-only Kubernetes RBAC permissions.", code: "cluster_permission_denied", error: "Kubernetes denied access to this resource.", partial: true, retryable: false };
		vi.mocked(api.kubernetesIssues).mockRejectedValue(new ApiError(403, denied.error, denied));
		const { container } = renderPage();
		expect(await screen.findByRole("region", { name: "Cluster health" })).toBeTruthy();
		await waitFor(() => expect(api.kubernetesIssues).toHaveBeenCalled());
		await settle();
		// The denial of one sub-read never blanks the Overview.
		expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
		expect(screen.getByRole("heading", { name: "CPU capacity" })).toBeTruthy();
		expect(screen.getByRole("region", { name: "Overview topology" })).toBeTruthy();
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.queryByText(/Couldn't load Kubernetes overview/)).toBeNull();
		// The broken count alone is unknown, and the denial is named in the one
		// coverage marker next to the refused kind.
		expect(screen.getByRole("button", { name: "Broken unknown" })).toBeTruthy();
		expect(screen.getAllByRole("button", { name: "Incomplete data" })).toHaveLength(1);
		fireEvent.click(screen.getByRole("button", { name: "Incomplete data" }));
		const details = screen.getByRole("region", { name: "Resource coverage details" });
		expect(details.textContent).toContain("Node is not readable with this connector's permissions.");
		expect(details.textContent).toContain("Broken issues are not readable with this connector's permissions.");
	});

	// error+partial means none of the overview's kinds could be read, so its
	// zero counts are not shown as Cluster health.
	it("withholds the Overview body when none of the overview's kinds is readable", async () => {
		const refused = ["core~v1~nodes", "core~v1~pods", "core~v1~namespaces", "apps~v1~deployments", "apps~v1~statefulsets", "apps~v1~daemonsets", "batch~v1~jobs", "batch~v1~cronjobs"]
			.map((resource_id) => ({ resource_id, class: "forbidden" }));
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, cluster_id: "limited-cluster", nodes: 0, ready_nodes: 0, pods: 0, running_pods: 0, namespaces: 0, active_namespaces: 0, workloads: 0,
			partial_failures: refused, sync: { state: "error", age_s: 30, partial: true } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({
			...base, state: "ready", first_ready_at: "2026-10-26T09:12:00Z", unreadable_kinds: 2,
			kinds: { ConfigMap: readyKind, Service: readyKind, Node: forbidden, Pod: forbidden },
			unreadable: [
				{ kind: "Node", state: "error", class: "forbidden", records: 0, since: "2026-10-26T10:49:24Z" },
				{ kind: "Pod", state: "error", class: "forbidden", records: 0, since: "2026-10-26T10:49:24Z" },
			],
		});
		const { container } = renderPage();
		await screen.findByRole("button", { name: "Resource types not fully shown: 2 not readable" });
		await settle();
		expect(container.querySelector("[data-unreadable-note]")).toBeNull();
		expect(screen.queryByRole("region", { name: "Cluster health" })).toBeNull();
		expect(screen.queryByRole("heading", { name: "CPU capacity" })).toBeNull();
		expect(screen.queryByRole("region", { name: "Overview topology" })).toBeNull();
	});

	it("shows no note at all when every kind is readable", async () => {
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...healthyOverview, sync: { state: "ready", age_s: 0, partial: false } });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...base, state: "ready", kinds: { Pod: readyKind, Deployment: readyKind } });
		const { container } = renderPage();
		await screen.findByRole("region", { name: "Cluster health" });
		expect(container.querySelector("[data-unreadable-note]")).toBeNull();
		expect(screen.queryByRole("button", { name: /^Resource types not fully shown/ })).toBeNull();
	});
});

describe("Kubernetes fleet sync health", () => {
	const fleetCluster = (id: string) => ({ id, health: "healthy" as const, provider: "generic", nodes: 2, ready_nodes: 2, pods: 4, running_pods: 4, warnings: 0, sync: { state: "ready", age_s: 0, partial: false }, observed_at: "2026-10-09T12:00:00Z" });

	it("gives every fleet row the cluster's own report, so a row cannot read ready while the explorer reads failed", async () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		// The fleet renders when the catalog lists more than one cluster and no
		// single cluster is open, so the catalog itself answers with the fleet.
		vi.mocked(api.kubernetesClusters).mockResolvedValue({ multiple: true, clusters: [fleetCluster("east")] });
		vi.mocked(api.kubernetesClusterSyncHealth).mockResolvedValue({
			state: "error", partial: true, age_s: 0,
			kinds: { Secret: { state: "error", observed_at: "0001-01-01T00:00:00Z", last_attempt_at: "2026-10-26T09:12:03Z", records: 0, partial: true, error: "forbidden" } },
			total_kinds: 1, ready_kinds: 0, failing_kinds: 1, pending_kinds: 0, truncated: false,
		});
		renderPage(client);
		expect(await screen.findByRole("article", { name: "Cluster east" })).toBeTruthy();
		expect(vi.mocked(api.kubernetesClusterSyncHealth)).toHaveBeenCalledWith("east");
		// The report resolves outside React's act scope, so wait for it to land.
		await waitFor(() => expect(screen.getByRole("article", { name: "Cluster east" }).querySelector("[data-sync-state-label]")?.textContent).toBe("Failed"));
		const synced = screen.getByRole("article", { name: "Cluster east" });
		// The catalog envelope still says ready; no count from it is shown.
		expect(within(synced).queryByRole("meter")).toBeNull();
		expect(within(synced).queryByText("0 warnings")).toBeNull();
	});
});

describe("Preparation and snapshot age regressions", () => {
 it("uses authoritative progress after a core-only overview becomes ready", async () => {
  const report = await api.kubernetesSyncHealth();
  vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...report, state: "syncing", pending_kinds: 8, first_ready_at: undefined, progress: { step: "listing", step_index: 2, step_total: 4, steps_done: ["connected", "building"], counts: { Pod: 18 }, kinds_done: 12, kinds_total: 20, remaining_kinds: ["ConfigMap"], kind_status: { ConfigMap: "pending" }, started_at: "2026-10-27T12:00:00Z", updated_at: "2026-10-27T12:00:16Z" } });
  renderPage();
  const panel = await screen.findByRole("region", { name: "Preparing your cluster" });
  expect(within(panel).getByRole("progressbar").getAttribute("aria-valuenow")).toBe("12");
  expect(within(panel).getByText("Still to read: ConfigMap")).toBeTruthy();
  expect(within(panel).queryByText(/unknown/i)).toBeNull();
 });
 it("labels the snapshot age rather than suggesting a sync duration", async () => {
  const overview = await api.kubernetesOverview();
  vi.spyOn(Date, "now").mockReturnValue(Date.parse(overview.observed_at) + 261000);
  vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...overview, partial_failures: [], sync: { state: "ready", age_s: 261, partial: false } });
  const issues = await api.kubernetesIssues();
  vi.mocked(api.kubernetesIssues).mockResolvedValue({ ...issues, sync: { state: "ready", age_s: 261, partial: false } });
  renderPage();
  expect(await screen.findByText("Updated 261 s ago")).toBeTruthy();
  expect(screen.queryByText(/Synced 261s/)).toBeNull();
 });
});

// A cluster whose sync keeps failing: the report answers (state error, published
// before) while the data reads answer 503. Every answer arrives after a short
// network delay, and the commit feed sends its first notice right after it
// connects, the way a server does on every new connection.
describe("Kubernetes reads that keep failing", () => {
	const unavailable = (retryable: boolean) => new ApiError(503, "The Kubernetes connector is configured, but its credential cannot be resolved.", {
		code: "connector_credential_unresolved", error: "The Kubernetes connector is configured, but its credential cannot be resolved.",
		action: "Restore or rotate the connector credential, then retry.", retryable,
	});
	const failedReport = {
		state: "error", partial: true, age_s: 30, first_ready_at: "2026-10-26T08:00:00Z",
		kinds: { Pod: { state: "error" as const, observed_at: "2026-10-26T09:12:00Z", records: 12, partial: true, error: "unavailable", failing_since: "2026-10-26T09:00:00Z" } },
		total_kinds: 1, ready_kinds: 0, failing_kinds: 1, pending_kinds: 0, truncated: false,
		failing: [{ kind: "Pod", state: "error", class: "unavailable", records: 12, since: "2026-10-26T09:00:00Z" }],
	};
	const issue: KubernetesIssue = {
		root: { kind: "StatefulSet", namespace: "shop", name: "ledger", uid: "ledger-uid" },
		occurrence_id: "ledger-crash", rule: "pod.crash_loop", severity: "critical", count: 3, broken: true, broke_at: "2026-10-26T09:30:00Z",
	};
	const dataReads = () => [api.kubernetesOverview, api.kubernetesIssues, api.kubernetesWorkloads, api.kubernetesNamespaces, api.kubernetesUsage, api.kubernetesIssueAlerts, api.kubernetesNodes, api.kubernetesTimeline, api.kubernetesGraph];
	const callCount = () => dataReads().reduce((sum, read) => sum + vi.mocked(read).mock.calls.length, 0);
	const answerLater = <T,>(answer: () => T) => () => new Promise<T>((resolve, reject) => {
		setTimeout(() => { try { resolve(answer()); } catch (error) { reject(error); } }, 80);
	});

	function failEveryRead(retryable: boolean) {
		window.history.replaceState(null, "", "/agent/kubernetes?view=issues");
		vi.mocked(api.kubernetesSyncHealth).mockImplementation(answerLater(() => failedReport as never));
		for (const read of dataReads()) vi.mocked(read).mockImplementation(answerLater(() => { throw unavailable(retryable); }) as never);
		let revision = 0;
		vi.mocked(api.kubernetesCommitStream).mockImplementation((onEvent, signal) => new Promise<void>((resolve) => {
			setTimeout(() => {
				if (!signal?.aborted) onEvent({ event: "committed", id: "", data: JSON.stringify({ cluster_id: "production", revision: ++revision, kinds: ["Pod"] }) });
			}, 30);
			signal?.addEventListener("abort", () => resolve(), { once: true });
		}));
	}

	// What the reader sees, sampled every 100 simulated milliseconds: each
	// distinct consecutive state is recorded once.
	async function watch(container: HTMLElement, milliseconds: number) {
		const seen: string[] = [];
		for (let elapsed = 0; elapsed < milliseconds; elapsed += 100) {
			await act(async () => { await vi.advanceTimersByTimeAsync(100); });
			const state = [
				container.querySelector('[aria-label="Loading Kubernetes overview"], [aria-label="Loading cluster sync status"]') ? "loading" : "",
				container.querySelector("[data-sync-health]") ? "failed-panel" : "",
				screen.queryByRole("region", { name: "Kubernetes issues" }) ? "issues" : "",
			].filter(Boolean).join("+") || "blank";
			if (seen[seen.length - 1] !== state) seen.push(state);
		}
		return seen;
	}

	it("backs off a read that keeps answering 503 and keeps the failure on screen without flashing", async () => {
		failEveryRead(true);
		vi.useFakeTimers();
		const { container } = renderPage();
		await watch(container, 1_000);
		expect(container.querySelector('[data-sync-health="failed"]')).toBeTruthy();
		const settledCalls = callCount();
		const seen = await watch(container, 60_000);
		// Backoff from 2 s doubling, never faster than the normal 5 s cadence:
		// a handful of overview reads a minute, not one per round trip.
		expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBeLessThanOrEqual(8);
		expect(callCount() - settledCalls).toBeLessThanOrEqual(16);
		// The failure panel stays put: no loader between the retries.
		expect(seen).toEqual(["failed-panel+issues"]);
	});

	it("does not retry a read the server says is not retryable", async () => {
		failEveryRead(false);
		vi.useFakeTimers();
		const { container } = renderPage();
		await watch(container, 1_000);
		expect(container.querySelector('[data-sync-health="failed"]')).toBeTruthy();
		const overviewCalls = vi.mocked(api.kubernetesOverview).mock.calls.length;
		expect(overviewCalls).toBe(1);
		await watch(container, 60_000);
		expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBe(overviewCalls);
	});

	it("asks again once, at once, when the reader presses Retry", async () => {
		failEveryRead(true);
		vi.useFakeTimers();
		const { container } = renderPage();
		await watch(container, 1_000);
		const before = vi.mocked(api.kubernetesOverview).mock.calls.length;
		expect(before).toBe(1);
		const retry = container.querySelector<HTMLButtonElement>("[data-sync-retry]")!;
		await act(async () => { fireEvent.click(retry); });
		expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBe(before + 1);
		// The answer lands and the failure stays steady; nothing else is asked.
		const seen = await watch(container, 1_000);
		expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBe(before + 1);
		expect(seen).toEqual(["failed-panel+issues"]);
	});

	it("keeps the Issues view's loaded list when only the overview and alert settings answer 503", async () => {
		failEveryRead(true);
		const loaded = { items: [issue], totals: { critical: 1 }, broken: { total: 1 }, truncated: false, sync: { state: "error", age_s: 30, partial: true } };
		vi.mocked(api.kubernetesIssues).mockImplementation(answerLater(() => loaded) as never);
		vi.mocked(api.kubernetesNamespaces).mockImplementation(answerLater(() => ({ items: ["shop"], sync: { state: "ready", age_s: 0, partial: false } })) as never);
		vi.useFakeTimers();
		const { container } = renderPage();
		await watch(container, 2_000);
		const issues = screen.getByRole("region", { name: "Kubernetes issues" });
		expect(issues.textContent).toContain("shop/ledger");
		const seen = await watch(container, 60_000);
		expect(seen).toEqual(["issues"]);
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.getByRole("region", { name: "Kubernetes issues" })).toBe(issues);
	});
});

// Answers that mean "wait" or "the history store is away" are not cluster
// failures, and a history store that refuses writes is not a cluster that
// cannot be read. Each is named for what it is.
describe("Kubernetes passing failures and history-store faults", () => {
	const published = "2026-10-26T08:00:00Z";
	const loadedOverview = { connector: "kubernetes", cluster_id: "production", observed_at: "2026-10-26T09:00:00Z", nodes: 3, ready_nodes: 3, pods: 4, running_pods: 4, namespaces: 2, active_namespaces: 2, workloads: 2, warnings: 0, sync: { state: "ready", age_s: 0, partial: false } };
	const readyReport = { state: "ready", partial: false, age_s: 0, first_ready_at: published, kinds: { Pod: { state: "ready" as const, observed_at: "2026-10-26T09:00:00Z", records: 4, partial: false } }, total_kinds: 1, ready_kinds: 1, failing_kinds: 0, pending_kinds: 0, truncated: false };
	const answer = (code: string, message: string, action: string) => {
		const error = new ApiError(503, message, { code, error: message, action, retryable: true });
		error.retryAfterMs = 5_000;
		return error;
	};
	const reconnectingAnswer = () => answer("connector_reconnecting", "Versus is reconnecting to the Kubernetes cluster.", "Retry shortly; Versus reconnects on its own.");
	const historyStoreAnswer = () => answer("history_store_unavailable", "The history database is temporarily unavailable.", "Restore the history store and retry.");
	async function step(milliseconds: number) {
		for (let elapsed = 0; elapsed < milliseconds; elapsed += 100) await act(async () => { await vi.advanceTimersByTimeAsync(100); });
	}
	const noCredentialWording = () => {
		expect(document.body.textContent).not.toMatch(/rotate|credential/i);
		expect(screen.queryByRole("heading", { name: "Cannot read this cluster right now" })).toBeNull();
	};

	it("says it is reconnecting and keeps the loaded overview when the overview answers connector_reconnecting", async () => {
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(readyReport as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		vi.useFakeTimers();
		const { container } = renderPage();
		await step(1_000);
		const health = screen.getByRole("region", { name: "Cluster health" });
		vi.mocked(api.kubernetesOverview).mockRejectedValue(reconnectingAnswer());
		await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" })); });
		await step(1_000);
		expect(container.querySelector("[data-kubernetes-reconnecting]")?.textContent).toBe("Reconnecting to the cluster…");
		expect(screen.getByRole("region", { name: "Cluster health" })).toBe(health);
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.queryByRole("alert")).toBeNull();
		noCredentialWording();
	});

	it("shows the reconnecting state, not the failed panel, when a published cluster has no overview yet", async () => {
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...readyReport, state: "error", partial: true, failing_kinds: 1, kinds: { Pod: { state: "error" as const, observed_at: "2026-10-26T09:00:00Z", records: 4, partial: true, error: "unavailable" } } } as never);
		vi.mocked(api.kubernetesOverview).mockRejectedValue(reconnectingAnswer());
		vi.useFakeTimers();
		const { container } = renderPage();
		await step(1_000);
		expect(container.querySelector("[data-kubernetes-reconnecting]")?.textContent).toBe("Reconnecting to the cluster…");
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(screen.queryByRole("alert")).toBeNull();
		noCredentialWording();
	});

	it.each([
		["server_timeout", "Versus did not finish this read in time.", "Couldn't refresh status — try again in 5s"],
		["history_store_timeout", "The history database read timed out.", "The history database is not responding"],
	])("keeps the last sync state with a neutral line when the status read answers %s", async (code, message, note) => {
		vi.useFakeTimers();
		vi.setSystemTime(Date.parse("2026-10-26T09:00:00Z"));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...readyReport, age_s: 3 } as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await step(1_000);
		const status = () => container.querySelector<HTMLElement>("[data-sync-state]")!;
		expect(status().getAttribute("data-sync-state")).toBe("ready");
		// The status read now times out; the cluster sync itself said nothing new.
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(answer(code, message, "Retry shortly."));
		await act(async () => { await client.refetchQueries({ predicate: (query) => query.queryKey.includes("kubernetes-sync-health") }); });
		expect(vi.mocked(api.kubernetesSyncHealth).mock.calls.length).toBeGreaterThan(1);
		await step(1_000);
		expect(status().getAttribute("data-sync-state")).toBe("ready");
		expect(shownText(status().querySelector("[data-sync-label]"))).toMatch(/^(Last synced \d+s ago|Updates disconnected — refreshing every 30s)$/);
		expect(status().querySelector("[data-sync-refresh-note]")?.textContent).toBe(note);
		expect(document.body.textContent).not.toMatch(/Sync failed/);
		expect(document.body.textContent).not.toMatch(/Cluster: |The last read of this resource type failed. Versus tries again on the next sync./);
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		expect(status().className).not.toMatch(/sev-critical/);
	});

	// Larger steps for waits measured in minutes; each still lets queries settle.
	async function stepSeconds(seconds: number) {
		for (let elapsed = 0; elapsed < seconds; elapsed++) await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
	}
	const refetchStatus = (client: QueryClient) => act(async () => { await client.refetchQueries({ predicate: (query) => query.queryKey.includes("kubernetes-sync-health") }); });

	const timeoutAnswer = () => answer("server_timeout", "Versus did not finish this read in time.", "Retry shortly.");
	const status = (container: HTMLElement) => container.querySelector<HTMLElement>("[data-sync-state]")!;

	it("stays calm on a healthy report with an old snapshot until its stale_in_s has passed since it was received", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(Date.parse("2026-10-26T09:00:00Z"));
		// A healthy report routinely stands behind an observation older than the
		// shortest stale limit; stale_in_s is what says when it goes stale.
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...readyReport, age_s: 297, stale_in_s: 120 } as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await step(1_000);
		expect(status(container).getAttribute("data-sync-state")).toBe("ready");
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(timeoutAnswer());
		await refetchStatus(client);
		await stepSeconds(6);
		expect(status(container).getAttribute("data-sync-state")).toBe("ready");
		expect(status(container).className).not.toContain("text-sev-warning-text");
		await stepSeconds(100);
		expect(status(container).getAttribute("data-sync-state")).toBe("ready");
		// 120 s after the last good report was received.
		await stepSeconds(15);
		expect(status(container).getAttribute("data-sync-state")).toBe("degraded");
		expect(shownText(status(container).querySelector("[data-sync-label]"))).toMatch(/^Status may be out of date, last updated \d+ minutes? ago$/);
		expect(status(container).className).toContain("text-sev-warning-text");
		expect(status(container).querySelector("[data-sync-refresh-note]")?.textContent).toMatch(/^Couldn't refresh status — (try again in \d+s|retrying…)$/);
		expect(document.body.textContent).not.toMatch(/Sync failed|Cluster: /);
	});

	it("turns amber at the stale moment by its own timer when no read or render happens in between", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(Date.parse("2026-10-26T09:00:00Z"));
		vi.spyOn(Math, "random").mockReturnValue(1);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...readyReport, stale_in_s: 7 } as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await step(1_000);
		const receivedAt = client.getQueryCache().find({ predicate: (query) => query.queryKey.includes("kubernetes-sync-health") })!.state.dataUpdatedAt;
		// A long Retry-After parks the status read past the stale moment.
		const failure = timeoutAnswer();
		failure.retryAfterMs = 600_000;
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(failure);
		await refetchStatus(client);
		await step(100);
		const reads = vi.mocked(api.kubernetesSyncHealth).mock.calls.length;
		expect(status(container).getAttribute("data-sync-state")).toBe("ready");
		await act(async () => { await vi.advanceTimersByTimeAsync(receivedAt + 7_000 - Date.now() - 50); });
		expect(status(container).getAttribute("data-sync-state")).toBe("ready");
		await act(async () => { await vi.advanceTimersByTimeAsync(100); });
		expect(vi.mocked(api.kubernetesSyncHealth).mock.calls.length, "no status read in between").toBe(reads);
		expect(status(container).getAttribute("data-sync-state")).toBe("degraded");
	});

	it("names the same snapshot age when amber as the green line did, grown by the time since, and as Cluster health", async () => {
		vi.useFakeTimers();
		// The snapshot on screen is 20 s old; the report's oldest observation is
		// far older and is not the age the page shows.
		vi.setSystemTime(Date.parse("2026-10-26T09:00:20Z"));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...readyReport, age_s: 400, stale_in_s: 40 } as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await step(1_000);
		const green = shownText(status(container).querySelector("[data-sync-label]")) ?? "";
		const greenAge = Number(/^Last synced (\d+)s ago$/.exec(green)?.[1]);
		expect(greenAge).toBeGreaterThanOrEqual(20);
		expect(greenAge).toBeLessThan(25);
		const startedAt = Date.now();
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(timeoutAnswer());
		await refetchStatus(client);
		await stepSeconds(45);
		expect(status(container).getAttribute("data-sync-state")).toBe("degraded");
		const elapsed = (Date.now() - startedAt) / 1000;
		const health = screen.getByRole("region", { name: "Cluster health" });
		const cardAge = Number(/Updated (\d+) s ago/.exec(health.textContent ?? "")?.[1]);
		// The card and the green line before it name the same snapshot.
		expect(Math.abs(cardAge - (greenAge + elapsed))).toBeLessThanOrEqual(2);
		expect(shownText(status(container).querySelector("[data-sync-label]"))).toBe(`Status may be out of date, last updated ${syncDuration(greenAge + elapsed)} ago`);
		expect(syncDuration(cardAge)).toBe(syncDuration(greenAge + elapsed));
	});

	it("never turns amber from failed status reads when the report names no stale_in_s", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(Date.parse("2026-10-26T09:00:00Z"));
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...readyReport, age_s: 400 } as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await step(1_000);
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(timeoutAnswer());
		await refetchStatus(client);
		await stepSeconds(600);
		expect(status(container).getAttribute("data-sync-state")).toBe("ready");
		expect(status(container).className).not.toContain("text-sev-warning-text");
		expect(status(container).querySelector("[data-sync-refresh-note]")).toBeTruthy();
	});

	it("falls back to preparing, never a failed sync, when the status read times out before any report, then says it couldn't load", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(Date.parse("2026-10-26T09:00:00Z"));
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(answer("server_timeout", "Versus did not finish this read in time.", "Retry shortly."));
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const { container } = renderPage();
		await step(1_000);
		const status = () => container.querySelector<HTMLElement>("[data-sync-state]")!;
		// No report has ever answered: the neutral code takes the syncing path.
		expect(status().getAttribute("data-sync-state")).toBe("preparing");
		expect(status().querySelector("[data-sync-label]")?.textContent).toBe("Preparing");
		expect(document.body.textContent).not.toMatch(/Sync failed|Cluster: |The last read of this resource type failed. Versus tries again on the next sync./);
		expect(container.querySelector('[data-sync-health="failed"]')).toBeNull();
		await stepSeconds(181);
		expect(status().querySelector("[data-sync-label]")?.textContent).toBe("Couldn't load sync status — try again");
		expect(status().className).toContain("text-ink-300");
		expect(document.body.textContent).not.toMatch(/Sync failed/);
	});

	// The note counts down to the read the backoff actually schedules, failure
	// after failure. Jitter is pinned so each wait is the full step: 2, 4, 8,
	// 16 s, never under the 5 s Retry-After.
	it.each([
		["a ready cluster", readyReport, [5, 5, 8, 16]],
		["a first sync, which polls every second while answering", { ...readyReport, state: "syncing", first_ready_at: undefined }, [5, 5, 8, 16]],
	])("re-reads the status on the backoff and counts the note down to each read, for %s", async (_name, report, waits) => {
		vi.useFakeTimers();
		vi.setSystemTime(Date.parse("2026-10-26T09:00:00Z"));
		vi.spyOn(Math, "random").mockReturnValue(1);
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(report as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		const { container } = renderPage(client);
		await step(1_000);
		const reads = () => vi.mocked(api.kubernetesSyncHealth).mock.calls.length;
		const note = () => container.querySelector("[data-sync-refresh-note]")?.textContent;
		vi.mocked(api.kubernetesSyncHealth).mockRejectedValue(timeoutAnswer());
		await refetchStatus(client);
		// Each check runs 0.1 s after the failure it describes.
		await step(100);
		for (const wait of waits) {
			const before = reads();
			expect(note()).toBe(`Couldn't refresh status — try again in ${wait}s`);
			await step(1_000);
			expect(note()).toBe(`Couldn't refresh status — try again in ${wait - 1}s`);
			await step(wait * 1_000 - 1_200);
			expect(reads(), `no read before the ${wait}s wait ends`).toBe(before);
			await step(200);
			expect(reads(), `one read when the ${wait}s wait ends`).toBe(before + 1);
		}
	});

	it.each([
		["server_timeout", "Couldn't refresh — try again"],
		["history_store_timeout", "The history database is not responding"],
	])("names a %s Workloads refresh failure calmly in the header, not above the list", async (code, note) => {
		vi.useFakeTimers();
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(readyReport as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		vi.mocked(api.kubernetesWorkloads).mockResolvedValue({ items: [{ resource_id: "apps~v1~deployments", kind: "Deployment", namespace: "shop", name: "checkout", uid: "uid-checkout" }], counts: { Deployment: 1 }, truncated: false, sync: { state: "ready", age_s: 0, partial: false } } as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		renderWorkloads(client);
		await step(1_000);
		const inventory = screen.getByRole("region", { name: "Workloads" });
		expect(within(inventory).getByText("checkout")).toBeTruthy();
		vi.mocked(api.kubernetesWorkloads).mockRejectedValue(answer(code, "failed", "Retry shortly."));
		await act(async () => { await client.refetchQueries({ predicate: (query) => query.queryKey.includes("kubernetes-workloads") }); });
		await step(500);
		const line = inventory.querySelector<HTMLElement>("[data-workloads-refresh-note]");
		expect(line?.textContent).toBe(note);
		// It sits in the card header, on that header's one line.
		expect(line?.closest("header")).toBeTruthy();
		expect(line?.className.split(/\s+/)).toEqual(expect.arrayContaining(["truncate", "text-ink-300"]));
		expect(inventory.textContent).not.toMatch(/Resources refresh is unavailable|authorized observation/);
		expect(within(inventory).getByText("checkout")).toBeTruthy();
	});

	it.each([
		["server_timeout", "Couldn't refresh — try again; showing the last usage figures"],
		["history_store_timeout", "The history database is not responding; showing the last usage figures"],
	])("names a %s usage refresh failure by its cause on the Overview usage card", async (code, line) => {
		vi.useFakeTimers();
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(readyReport as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		vi.mocked(api.kubernetesUsage).mockResolvedValue({ observed_at: "2026-10-26T09:00:00Z", availability: "available", fresh: true, truncated: false, cpu_milli: 700, memory_bytes: 1073741824 } as never);
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		renderPage(client);
		await step(1_000);
		vi.mocked(api.kubernetesUsage).mockRejectedValue(answer(code, "failed", "Retry shortly."));
		await act(async () => { await client.refetchQueries({ predicate: (query) => query.queryKey.includes("kubernetes-usage") }); });
		await step(500);
		expect(screen.getByText(line)).toBeTruthy();
		expect(screen.queryByText(/^CPU and memory usage could not be read/)).toBeNull();
	});

	it("keeps the Cluster health state on one line that truncates instead of wrapping", async () => {
		vi.useFakeTimers();
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(readyReport as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const { container } = renderPage();
		await step(1_000);
		const pill = container.querySelector<HTMLElement>("[data-cluster-health-state]")!;
		expect(pill.className.split(/\s+/)).toEqual(expect.arrayContaining(["min-w-0", "max-w-full"]));
		expect(pill.firstElementChild?.className).toBe("truncate");
		expect(pill.getAttribute("title")).toBe(pill.textContent);
		expect(pill.parentElement!.className.split(/\s+/)).not.toContain("flex-wrap");
	});

	it("names an unavailable history store on the Timeline without an error or credential wording", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=timeline");
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(readyReport as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		vi.mocked(api.kubernetesTimeline).mockRejectedValue(historyStoreAnswer());
		vi.useFakeTimers();
		const { container } = renderPage();
		await step(1_000);
		const timeline = screen.getByRole("region", { name: "Kubernetes change timeline" });
		expect(within(timeline).getByText(/Saved history could not be read right now\./)).toBeTruthy();
		expect(within(timeline).queryByText(/Could not load the timeline/)).toBeNull();
		expect(container.querySelector("[data-sync-health]")).toBeNull();
		noCredentialWording();
	});

	it("says the count is unknown instead of zero when the history store could not count the range", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=timeline");
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(readyReport as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue(loadedOverview as never);
		const change = { id: "change-1", cluster: "production", kind: "Deployment", namespace: "shop", name: "checkout", uid: "uid-1", type: "image_changed" as const, fields: [], at: "2026-10-26T09:10:00Z" };
		vi.mocked(api.kubernetesTimeline).mockResolvedValue({ items: [{ type: "change", id: change.id, at: change.at, change }], total: 0, crash_count: 0, counts: { change: 0, crash: 0, break: 0 }, count_unknown: true, since: "2026-10-26T08:10:00Z", until: "2026-10-26T09:10:00Z", gaps: [], sync: { state: "ready", age_s: 0, partial: false } } as never);
		vi.useFakeTimers();
		renderPage();
		await step(1_000);
		const timeline = screen.getByRole("region", { name: "Kubernetes change timeline" });
		expect(within(timeline).getByText("Count unknown")).toBeTruthy();
		expect(timeline.textContent).not.toMatch(/\b0 (events?|changes?)\b|\b0 crash/);
		expect(within(timeline).getByRole("button", { name: "Open change details" })).toBeTruthy();
	});

	it("titles a history-store failure as a database problem, not as a cluster that cannot be read", async () => {
		const storageKind = (error: string) => ({ state: "error" as const, observed_at: "2026-10-26T09:00:00Z", records: 4, partial: true, error, failing_since: "2026-10-26T09:00:00Z" });
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue({ ...readyReport, state: "error", partial: true, failing_kinds: 2, ready_kinds: 0, total_kinds: 2,
			kinds: { Pod: storageKind("storage_unavailable"), Deployment: storageKind("storage_rejected") },
			failing: [{ kind: "Pod", state: "error", class: "storage_unavailable", records: 4, since: "2026-10-26T09:00:00Z" }, { kind: "Deployment", state: "error", class: "storage_rejected", records: 2, since: "2026-10-26T09:00:00Z" }] } as never);
		vi.mocked(api.kubernetesOverview).mockRejectedValue(new ApiError(503, "The history database is temporarily unavailable.", { code: "storage_unavailable", retryable: true }));
		vi.useFakeTimers();
		const { container } = renderPage();
		await step(1_000);
		const panel = container.querySelector<HTMLElement>('[data-sync-health="failed"]')!;
		expect(within(panel).getByRole("heading").textContent).toBe("Versus cannot save this cluster's history right now");
		expect(panel.querySelector('[data-sync-problem="Pod"]')?.textContent).toContain("The history database did not answer");
		expect(panel.querySelector('[data-sync-problem="Deployment"]')?.textContent).toContain("The history database refused");
		expect(panel.textContent).not.toContain("The cluster could not be read.");
		expect(screen.queryByRole("heading", { name: "Cannot read this cluster right now" })).toBeNull();
	});

	it("dates the snapshot when it is not from today", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(new Date(2026, 10, 23, 10, 0, 0));
		const observed = new Date(2026, 10, 21, 23, 37, 5).toISOString();
		vi.mocked(api.kubernetesSyncHealth).mockResolvedValue(readyReport as never);
		vi.mocked(api.kubernetesOverview).mockResolvedValue({ ...loadedOverview, observed_at: observed } as never);
		renderPage();
		await step(1_000);
		const health = screen.getByRole("region", { name: "Cluster health" });
		expect(within(health).getByText(`Updated ${new Date(observed).toLocaleDateString([], { month: "short", day: "numeric" })}, ${new Date(observed).toLocaleTimeString([], { hourCycle: "h23" })}`)).toBeTruthy();
	});
});

// The Timeline header states the window's count from its first page for the
// whole walk; later pages count nothing. Times are read in the reader's zone.
describe("Kubernetes Timeline header and row times while paging", () => {
	const zone = process.env.TZ;
	beforeAll(() => { process.env.TZ = "Asia/Ho_Chi_Minh"; });
	afterAll(() => { process.env.TZ = zone; });
	const now = Date.parse("2026-11-24T19:45:00Z"); // 02:45 on Nov 25 for the reader
	const change = (id: string, at: string) => ({ type: "change" as const, id, at, change: { id, cluster: "production", kind: "Deployment", namespace: "shop", name: `checkout-${id}`, uid: `uid-${id}`, type: "image_changed" as const, fields: [], at } });
	const page = (items: ReturnType<typeof change>[], overrides: Record<string, unknown>) => ({ items, total: 0, crash_count: 0, counts: { change: 0, crash: 0, break: 0 }, limit: 2, since: "2026-11-24T18:45:00Z", until: "2026-11-24T19:45:00Z", gaps: [], sync: { state: "ready", age_s: 0, partial: false }, ...overrides });
	async function step(milliseconds: number) {
		for (let elapsed = 0; elapsed < milliseconds; elapsed += 100) await act(async () => { await vi.advanceTimersByTimeAsync(100); });
	}
	// A later page as the server answers it: rows, a cursor, and
	// `count_unknown` with no count fields at all.
	const laterPage = (items: ReturnType<typeof change>[], next?: string) => ({ items, count_unknown: true, limit: 2, ...(next ? { next } : {}), since: "2026-11-24T18:45:00Z", until: "2026-11-24T19:45:00Z", gaps: [], sync: { state: "ready", age_s: 0, partial: false } });
	async function walkThreePages(first: object) {
		vi.useFakeTimers();
		vi.setSystemTime(now);
		window.history.replaceState(null, "", "/agent/kubernetes?view=timeline");
		const pages: Record<string, object> = {
			"page-2": laterPage([change("c", "2026-11-24T19:20:00Z"), change("d", "2026-11-24T19:10:00Z")], "page-3"),
			"page-3": laterPage([change("e", "2026-11-24T19:05:00Z")]),
		};
		vi.mocked(api.kubernetesTimeline).mockImplementation(async (options) => (options.cursor ? pages[options.cursor] : first) as never);
		renderPage();
		await step(1_000);
		const timeline = screen.getByRole("region", { name: "Kubernetes change timeline" });
		const header = () => timeline.querySelector("[data-timeline-count]")?.textContent;
		const headers = [header()];
		for (const row of ["checkout-c", "checkout-e"]) {
			fireEvent.click(within(timeline).getByRole("button", { name: "Next page" }));
			await step(1_000);
			expect(within(timeline).getByText(row)).toBeTruthy();
			headers.push(header());
			// Nothing on the card says zero while rows are listed.
			expect(timeline.textContent).not.toMatch(/\b0 (events?|changes?)\b|\b0 crash/);
		}
		return headers;
	}

	it("keeps a counted window's first-page count on every later page", async () => {
		const headers = await walkThreePages(page([change("a", "2026-11-24T19:40:00Z"), change("b", "2026-11-24T19:30:00Z")], { total: 18, crash_count: 3, counts: { change: 15, crash: 3, break: 0 }, next: "page-2" }));
		expect(headers).toEqual(["15 changes and 3 crashes", "15 changes and 3 crashes", "15 changes and 3 crashes"]);
	});

	it("keeps saying the count is unknown on every later page of an uncounted window", async () => {
		const headers = await walkThreePages(page([change("a", "2026-11-24T19:40:00Z"), change("b", "2026-11-24T19:30:00Z")], { count_unknown: true, next: "page-2" }));
		expect(headers).toEqual(["Count unknown", "Count unknown", "Count unknown"]);
	});

	it("never says zero events over rows on screen, even on the first page", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(now);
		window.history.replaceState(null, "", "/agent/kubernetes?view=timeline");
		vi.mocked(api.kubernetesTimeline).mockResolvedValue(page([change("a", "2026-11-24T19:40:00Z")], {}) as never);
		renderPage();
		await step(1_000);
		const timeline = screen.getByRole("region", { name: "Kubernetes change timeline" });
		expect(timeline.querySelector("[data-timeline-count]")?.textContent).toBe("Count unknown");
	});

	it("dates a row from an earlier day and leaves today's rows as a time", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(now);
		window.history.replaceState(null, "", "/agent/kubernetes?view=timeline");
		// 16:59 UTC on Nov 24 is 23:59 on Nov 24 for the reader, the day before.
		const yesterday = "2026-11-24T16:59:00Z";
		const today = "2026-11-24T19:40:00Z";
		vi.mocked(api.kubernetesTimeline).mockResolvedValue(page([change("a", today), change("b", yesterday)], { total: 2, counts: { change: 2, crash: 0, break: 0 } }) as never);
		renderPage();
		await step(1_000);
		const timeline = screen.getByRole("region", { name: "Kubernetes change timeline" });
		const hm = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
		expect(timeline.querySelector(`time[datetime="${yesterday}"]`)?.textContent).toBe(`${new Date(yesterday).toLocaleDateString([], { month: "short", day: "numeric" })}, ${hm(yesterday)}`);
		expect(timeline.querySelector(`time[datetime="${today}"]`)?.textContent).toBe(hm(today));
	});

	it("lets a long sync status shrink in the mobile top bar instead of wrapping it", async () => {
		vi.useFakeTimers();
		vi.setSystemTime(now);
		renderPage();
		await step(1_000);
		// The status group takes only the room the stacked action row has left,
		// so its text width never decides whether the row wraps.
		const group = document.querySelector<HTMLElement>("[data-kubernetes-topbar-status]")!;
		const classes = group.className.split(/\s+/);
		for (const token of ["min-w-0", "flex-1", "basis-0", "sm:flex-none", "sm:basis-auto"]) expect(classes).toContain(token);
		expect(within(group).getByRole("button", { name: "Refresh Kubernetes data" }).className.split(/\s+/)).toContain("shrink-0");
	});
});

describe("Overview first load", () => {
	const listed = { id: "production", health: "healthy" as const, provider: "generic", nodes: 3, ready_nodes: 3, pods: 18, running_pods: 18, warnings: 0, sync: { state: "ready", age_s: 0, partial: false }, observed_at: "2026-08-30T12:00:00Z" };
	const ready = { state: "ready", age_s: 0, partial: false };
	const brokenIssue: KubernetesIssue = { root: { kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid" }, rule: "pod.crash_loop", severity: "critical", count: 1, broken: true };
	const listedClient = () => {
		const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
		client.setQueryData(["kubernetes-clusters"], { multiple: false, clusters: [listed] });
		return client;
	};
	const never = <T,>() => new Promise<T>(() => {});

	it("starts the issue and change reads with the overview and the sync report", async () => {
		vi.mocked(api.kubernetesOverview).mockImplementation(never);
		vi.mocked(api.kubernetesSyncHealth).mockImplementation(never);
		renderPage(listedClient());
		// Neither the overview nor the report has answered, and both reads are
		// already on their way.
		await waitFor(() => expect(api.kubernetesIssues).toHaveBeenCalledTimes(1));
		expect(api.kubernetesChanges).toHaveBeenCalledTimes(1);
		expect(vi.mocked(api.kubernetesIssues).mock.calls[0][0]).toMatchObject({ broken: true, limit: 5 });
		expect(vi.mocked(api.kubernetesChanges).mock.calls[0][2]).toBe("single");
		expect(api.kubernetesOverview).toHaveBeenCalledTimes(1);
		expect(api.kubernetesSyncHealth).toHaveBeenCalledTimes(1);
	});

	it("waits for the overview when no cluster is listed, so a deployment without a connector asks nothing else", async () => {
		mockNeverConfigured();
		renderPage();
		await screen.findByRole("article", { name: "Kubernetes connector" });
		expect(api.kubernetesIssues).not.toHaveBeenCalled();
		expect(api.kubernetesChanges).not.toHaveBeenCalled();
	});

	it("shows loading, never Unknown, until each count answers, then the number", async () => {
		let answerIssues!: (page: KubernetesIssuePage) => void;
		let answerChanges!: (page: Awaited<ReturnType<typeof api.kubernetesChanges>>) => void;
		vi.mocked(api.kubernetesIssues).mockImplementation(() => new Promise((resolve) => { answerIssues = resolve; }));
		vi.mocked(api.kubernetesChanges).mockImplementation(() => new Promise((resolve) => { answerChanges = resolve; }));
		renderPage(listedClient());
		const health = await screen.findByRole("region", { name: "Cluster health" });
		const card = await screen.findByRole("region", { name: "Break timeline" });
		const brokenTile = within(card).getByRole("button", { name: /^Broken/ });
		const changeTile = within(card).getByRole("button", { name: /Changes in 60 min/ });
		expect(within(health).getByText("Broken: Loading")).toBeTruthy();
		expect(within(health).getByText("Warnings: Loading")).toBeTruthy();
		expect(within(health).queryByText(/unknown/i)).toBeNull();
		expect(brokenTile.getAttribute("data-broken-count")).toBe("loading");
		expect(changeTile.getAttribute("data-change-count")).toBe("loading");
		expect(within(brokenTile).getAllByText("Loading")).toHaveLength(2);
		expect(within(changeTile).getByText("Loading")).toBeTruthy();
		expect(within(card).queryByText("Unknown")).toBeNull();
		expect(within(card).getByRole("status", { name: "" }).textContent).toBe("Broken: Loading. Changes in 60 min: Loading.");

		await act(async () => { answerChanges({ items: [], total: 1001, count_capped: true, gaps: [], sync: ready }); });
		await waitFor(() => expect(changeTile.getAttribute("data-change-count")).toBe("known"));
		expect(changeTile.querySelector("strong")?.textContent).toBe("1,000+");
		// The broken count is still being read: still loading, still not Unknown.
		expect(brokenTile.getAttribute("data-broken-count")).toBe("loading");
		expect(within(health).queryByText("Broken unknown")).toBeNull();

		await act(async () => { answerIssues({ items: [brokenIssue], totals: { critical: 1 }, current_totals: { critical: 1, warning: 4 }, broken: { total: 38, by_severity: { critical: 38 } }, truncated: false, sync: ready }); });
		await waitFor(() => expect(brokenTile.getAttribute("data-broken-count")).toBe("known"));
		expect(within(health).getByRole("button", { name: "38 broken" })).toBeTruthy();
		expect(within(health).getByRole("button", { name: "4 warnings" })).toBeTruthy();
		expect(within(health).queryByText("Broken: Loading")).toBeNull();
		expect(within(card).getByText("Broken: 38. Changes in 60 min: 1,000+.")).toBeTruthy();
	});

	it("says Unknown only after a failed change read", async () => {
		vi.mocked(api.kubernetesChanges).mockRejectedValue(new ApiError(500, "history store failed"));
		renderPage(listedClient());
		const card = await screen.findByRole("region", { name: "Break timeline" });
		const changeTile = within(card).getByRole("button", { name: /Changes in 60 min/ });
		await waitFor(() => expect(changeTile.getAttribute("data-change-count")).toBe("unknown"));
		expect(changeTile.querySelector("strong")?.textContent).toBe("Unknown");
	});

	it("checks access to stored data while the server warms, and asks again when it says to", async () => {
		const warming = new ApiError(503, "inventory not ready", { code: "inventory_not_ready", retryable: true });
		warming.retryAfterMs = 300;
		let stillWarming = true;
		vi.mocked(api.kubernetesIssues).mockImplementation(async () => {
			if (stillWarming) throw warming;
			return { items: [brokenIssue], totals: { critical: 1 }, broken: { total: 1, by_severity: { critical: 1 } }, truncated: false, sync: ready };
		});
		vi.useFakeTimers();
		try {
			renderPage(listedClient());
			// The overview answers, the card mounts, and the warming answers land.
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			const card = screen.getByRole("region", { name: "Break timeline" });
			const health = screen.getByRole("region", { name: "Cluster health" });
			expect(card.querySelector("[data-checking-access]")?.textContent).toBe("Checking access to stored data…");
			expect(within(card).getByRole("status", { name: "" }).textContent).toBe("Checking access to stored data…");
			expect(within(health).getByText("Broken: Loading")).toBeTruthy();
			expect(within(card).queryByText("Could not load the breaks.")).toBeNull();
			expect(within(card).queryByText("Unknown")).toBeNull();
			stillWarming = false;
			const asked = vi.mocked(api.kubernetesIssues).mock.calls.length;
			// Nothing is asked before the server's Retry-After has passed …
			await act(async () => { await vi.advanceTimersByTimeAsync(200); });
			expect(vi.mocked(api.kubernetesIssues).mock.calls.length).toBe(asked);
			// … and the next read goes out when it has, well before any fixed
			// failure cadence would, and fills the card.
			await act(async () => { await vi.advanceTimersByTimeAsync(200); });
			expect(vi.mocked(api.kubernetesIssues).mock.calls.length).toBe(asked + 1);
			expect(within(card).getByRole("button", { name: /^Broken/ }).getAttribute("data-broken-count")).toBe("known");
			expect(card.querySelector("[data-checking-access]")).toBeNull();
			expect(within(health).getByRole("button", { name: "1 broken" })).toBeTruthy();
		} finally { vi.useRealTimers(); }
	});

	const fiveRows = (prefix: string): KubernetesIssue[] => Array.from({ length: 5 }, (_, index) => ({
		root: { kind: "Deployment", namespace: `team-0${index}`, name: `${prefix}-${index}`, uid: `${prefix}-uid-${index}` },
		rule: "pod.crash_loop", severity: index % 2 ? "warning" : "critical", count: 1, broken: true, broke_at: new Date(Date.now() - 60_000).toISOString(),
		changes: [{ change: { id: `${prefix}-change-${index}`, cluster: "production", kind: "Deployment", namespace: `team-0${index}`, name: `${prefix}-${index}`, uid: `${prefix}-uid-${index}`, type: "image_changed", fields: [{ path: "image", from: "v1", to: "v2" }], at: new Date(Date.now() - 120_000).toISOString() }, relation: "same_object", lead_seconds: 60 }],
		evidence: { terminations: [{ reason: "OOMKilled", exit_code: 137, count: 2, last: new Date().toISOString() }], waiting: [{ reason: "CrashLoopBackOff", count: 2 }], warning_events: 3, restarts: 4, from: new Date(Date.now() - 600_000).toISOString(), to: new Date().toISOString() },
	}));

	it("reserves the rows area while the rows load and sizes it to the rows once they land", async () => {
		let answerIssues!: (page: KubernetesIssuePage) => void;
		vi.mocked(api.kubernetesIssues).mockImplementation(() => new Promise((resolve) => { answerIssues = resolve; }));
		renderPage(listedClient());
		const card = await screen.findByRole("region", { name: "Break timeline" });
		// The overview and the changes have answered; the issue rows have not.
		await waitFor(() => expect(within(card).getByRole("button", { name: /Changes in 60 min/ }).getAttribute("data-change-count")).toBe("known"));
		const reserved = card.querySelector<HTMLElement>("[data-issue-rows]")!;
		expect(reserved.getAttribute("data-issue-rows")).toBe("5");
		expect(reserved.className.split(/\s+/)).toEqual(expect.arrayContaining(["h-[60rem]", "sm:h-[35rem]", "overflow-y-auto"]));
		expect(reserved.getAttribute("aria-label")).toBe("Loading break timeline");
		expect(card.querySelector("[data-more-reserved]")?.className).toContain("h-[33px]");
		await act(async () => { answerIssues({ items: fiveRows("svc"), totals: { critical: 3, warning: 2 }, current_totals: { critical: 3, warning: 2 }, broken: { total: 12, by_severity: { critical: 7, warning: 5 } }, truncated: false, sync: ready }); });
		await within(card).findAllByRole("article");
		const landed = card.querySelector<HTMLElement>("[data-issue-rows]")!;
		// The same box now holds the five rows at their own height: the
		// reserve ends with the loading, and only a cap for very tall rows stays.
		expect(landed.getAttribute("data-issue-rows")).toBe("5");
		expect(landed.className).not.toMatch(/(^|\s)(sm:)?(min-)?h-\[/);
		expect(landed.className.split(/\s+/)).toEqual(expect.arrayContaining(["max-h-[75rem]", "sm:max-h-[55rem]", "overflow-y-auto"]));
		expect(within(landed).getAllByRole("article")).toHaveLength(5);
		expect(landed.getAttribute("aria-label")).toBeNull();
		// The line reserved for "more" now holds it, at its height (py-2, a
		// text-xs line and a border: 33 px).
		expect(card.querySelector("[data-more-reserved]")).toBeNull();
		const more = within(card).getByRole("button", { name: /7 more/ });
		expect(more.className.split(/\s+/)).toEqual(expect.arrayContaining(["py-2", "text-xs", "border-t"]));
	});

	it("sizes the rows area to three landed rows, with no reserved list height left under them", async () => {
		let answerIssues!: (page: KubernetesIssuePage) => void;
		vi.mocked(api.kubernetesIssues).mockImplementation(() => new Promise((resolve) => { answerIssues = resolve; }));
		renderPage(listedClient());
		const card = await screen.findByRole("region", { name: "Break timeline" });
		await waitFor(() => expect(card.querySelector("[data-issue-rows]")?.getAttribute("aria-label")).toBe("Loading break timeline"));
		await act(async () => { answerIssues({ items: fiveRows("svc").slice(0, 3), totals: { critical: 2, warning: 1 }, current_totals: { critical: 2, warning: 1 }, broken: { total: 3, by_severity: { critical: 2, warning: 1 } }, truncated: false, sync: ready }); });
		await within(card).findAllByRole("article");
		const rows = card.querySelector<HTMLElement>("[data-issue-rows]")!;
		expect(rows.getAttribute("data-issue-rows")).toBe("3");
		expect(within(rows).getAllByRole("article")).toHaveLength(3);
		expect(rows.className).not.toMatch(/(^|\s)(sm:)?(min-)?h-\[/);
		expect(card.querySelector("[data-more-reserved]")).toBeNull();
		// The card itself sets no height of its own either.
		expect(card.className).not.toMatch(/(^|\s)(sm:)?(min-)?h-/);
	});

	it("shows no rows area once an answer has no broken rows", async () => {
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [], totals: { critical: 0, warning: 0 }, current_totals: { critical: 0, warning: 0 }, broken: { total: 0, by_severity: {} }, truncated: false, sync: ready });
		renderPage(listedClient());
		const card = await screen.findByRole("region", { name: "Break timeline" });
		await waitFor(() => expect(within(card).getByRole("button", { name: /^Broken/ }).getAttribute("data-broken-count")).toBe("known"));
		expect(card.querySelector("[data-issue-rows]")).toBeNull();
		expect(card.querySelector("[data-more-reserved]")).toBeNull();
	});

	it("shows a counted issue answer after a restart even while the cluster sync next to it reports an error", async () => {
		// The order QA recorded after a restart: every read answers "not ready"
		// with Retry-After 1, then the overview, the changes and the issues
		// answer 200 in that order. The issue answer counts 12 broken and
		// carries five rows while its sync still says error.
		const warming = () => { const error = new ApiError(503, "inventory not ready", { code: "inventory_not_ready", retryable: true }); error.retryAfterMs = 1_000; return error; };
		const ready = { connector: "kubernetes", cluster_id: "production", observed_at: new Date().toISOString(), nodes: 63, ready_nodes: 63, pods: 1038, running_pods: 1000, namespaces: 12, active_namespaces: 12, workloads: 300, warnings: 18, usage_source: "unavailable", metrics_status: "unavailable", metrics_fresh: false, truncated: false };
		let phase = 0;
		vi.mocked(api.kubernetesOverview).mockImplementation(async () => { if (phase < 1) throw warming(); return ready; });
		vi.mocked(api.kubernetesChanges).mockImplementation(async () => { if (phase < 1) throw warming(); return { items: [], total: 1001, count_capped: true, gaps: [], sync: { state: "ready", age_s: 0, partial: false } }; });
		vi.mocked(api.kubernetesIssues).mockImplementation(async () => {
			if (phase < 1) throw warming();
			return { items: fiveRows("imagepull"), totals: { critical: 3, warning: 2 }, current_totals: { critical: 29, warning: 18 }, broken: { total: 12, by_severity: { critical: 7, warning: 5 } }, truncated: false, sync: { state: "error", age_s: 4, partial: true } };
		});
		vi.useFakeTimers();
		try {
			renderPage(listedClient());
			await act(async () => { await vi.advanceTimersByTimeAsync(50); });
			phase = 1;
			const seen: string[] = [];
			const unknownText = () => {
				const text = document.body.textContent ?? "";
				for (const words of ["Broken unknown", "Warnings unknown", "Could not load the breaks"]) if (text.includes(words)) seen.push(words);
			};
			for (let step = 0; step < 30; step++) {
				await act(async () => { await vi.advanceTimersByTimeAsync(100); });
				unknownText();
			}
			expect(seen).toEqual([]);
			const health = screen.getByRole("region", { name: "Cluster health" });
			const card = screen.getByRole("region", { name: "Break timeline" });
			expect(within(health).getByRole("button", { name: "12 broken" })).toBeTruthy();
			expect(within(health).getByRole("button", { name: "18 warnings" })).toBeTruthy();
			expect(within(card).getAllByRole("article")).toHaveLength(5);
			expect(within(card).getByRole("button", { name: /^Broken/ }).getAttribute("data-broken-count")).toBe("known");
		} finally { vi.useRealTimers(); }
	});

	it("checks access again, and never says unknown, when an issue answer's authority is not established yet", async () => {
		let established = false;
		vi.mocked(api.kubernetesIssues).mockImplementation(async () => established
			? { items: fiveRows("svc"), totals: { critical: 3 }, current_totals: { critical: 3, warning: 6 }, broken: { total: 12, by_severity: { critical: 12 } }, truncated: false, sync: ready }
			: { items: [], totals: {}, broken: { total: 0, by_severity: {} }, truncated: false, sync: ready, authority: "unknown" });
		vi.useFakeTimers();
		try {
			renderPage(listedClient());
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			const health = screen.getByRole("region", { name: "Cluster health" });
			const card = screen.getByRole("region", { name: "Break timeline" });
			expect(card.querySelector("[data-checking-access]")?.textContent).toBe("Checking access to stored data…");
			expect(within(health).getByText("Broken: Loading")).toBeTruthy();
			for (const words of ["Broken unknown", "Warnings unknown", "Could not load the breaks", "Unknown"]) expect(document.body.textContent).not.toContain(words);
			established = true;
			const before = vi.mocked(api.kubernetesIssues).mock.calls.length;
			// Asked again on the short checking step, not a growing backoff.
			await act(async () => { await vi.advanceTimersByTimeAsync(2_100); });
			expect(vi.mocked(api.kubernetesIssues).mock.calls.length).toBeGreaterThan(before);
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			expect(within(health).getByRole("button", { name: "12 broken" })).toBeTruthy();
			expect(within(health).getByRole("button", { name: "6 warnings" })).toBeTruthy();
			expect(within(card).getAllByRole("article")).toHaveLength(5);
			expect(card.querySelector("[data-checking-access]")).toBeNull();
		} finally { vi.useRealTimers(); }
	});

	it("keeps the two Overview cards' small text and pills at readable contrast, and names each row by the text it shows", async () => {
		vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: fiveRows("crashloop-svc"), totals: { critical: 3, warning: 2 }, current_totals: { critical: 3, warning: 7 }, broken: { total: 12, by_severity: { critical: 7, warning: 5 } }, truncated: false, sync: ready });
		vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [], total: 3, gaps: [], sync: ready });
		renderPage(listedClient());
		const card = await screen.findByRole("region", { name: "Break timeline" });
		await within(card).findAllByRole("article");
		const health = screen.getByRole("region", { name: "Cluster health" });
		await within(health).findByRole("button", { name: "12 broken" });
		for (const region of [health, card]) {
			// The faint ink is 3.7:1 (dark) and 3.2:1 (light) at this size.
			expect([...region.querySelectorAll(".text-ink-400")].map((element) => element.textContent)).toEqual([]);
			for (const pill of region.querySelectorAll(".pill-bad")) expect(pill.className.split(/\s+/)).toEqual(expect.arrayContaining(["text-ink-100", "[[data-theme=light]_&]:text-sev-critical-text"]));
			for (const pill of region.querySelectorAll(".pill-warn")) expect(pill.className.split(/\s+/)).toContain("text-sev-warning-text");
			for (const pill of region.querySelectorAll(".pill-good")) expect(pill.className.split(/\s+/)).toContain("text-sev-ok-text");
			for (const button of region.querySelectorAll(".btn-primary")) expect(button.className.split(/\s+/).filter((c) => /(^|:)text-(ink|white)/.test(c))).toEqual([]);
		}
		// The row action uses the shared primary button, with no text override of its own.
		expect(card.querySelectorAll("[data-row-action].btn-primary").length).toBeGreaterThan(0);
		expect(card.querySelectorAll(".pill-bad").length).toBeGreaterThan(0);
		expect(card.querySelectorAll(".pill-warn").length).toBeGreaterThan(0);
		expect(within(card).getByText("Changes in 60 min").className).toContain("text-ink-200");
		// Each row's subject button is named with the words it shows.
		const subjects = [...card.querySelectorAll<HTMLButtonElement>("[data-issue-subject]")];
		expect(subjects).toHaveLength(5);
		for (const subject of subjects) expect(subject.getAttribute("aria-label")).toBe(`Open resource ${subject.textContent}`);
		expect(subjects[0].textContent).toBe("team-00/crashloop-svc-0");
	});

	const budgetSpent = () => new ApiError(504, "The Kubernetes read reached its safety budget.", { code: "operation_budget_exhausted", message: "The Kubernetes read reached its safety budget.", action: "Narrow the namespace, resource category, search query, or requested result limits.", retryable: true });

	it("keeps Cluster health on its loading chips while a retry of a failed issue read is in flight", async () => {
		// After a restart: the issue read fails on its budget before the overview
		// answers; when the overview lands the cards mount and the issue read is
		// asked again, and that retry is still on its way.
		let answerOverview!: () => void;
		const overview = await api.kubernetesOverview();
		vi.mocked(api.kubernetesOverview).mockImplementation(() => new Promise((resolve) => { answerOverview = () => resolve(overview); }));
		let calls = 0;
		vi.mocked(api.kubernetesIssues).mockImplementation(() => { calls++; return calls === 1 ? Promise.reject(budgetSpent()) : new Promise(() => {}); });
		const client = listedClient();
		renderPage(client);
		await waitFor(() => expect(client.getQueryState(["kubernetes", "_", "kubernetes-issues", "broken", null])?.status).toBe("error"));
		await act(async () => { answerOverview(); });
		const health = await screen.findByRole("region", { name: "Cluster health" });
		const card = screen.getByRole("region", { name: "Break timeline" });
		await waitFor(() => expect(calls).toBe(2));
		expect(within(health).getByText("Broken: Loading")).toBeTruthy();
		expect(within(health).getByText("Warnings: Loading")).toBeTruthy();
		expect(within(health).queryByText("Broken unknown")).toBeNull();
		expect(within(health).queryByText("Warnings unknown")).toBeNull();
		expect(within(card).getByRole("button", { name: /^Broken/ }).getAttribute("data-broken-count")).toBe("loading");
		expect(within(card).queryByText(/Could not load the breaks/)).toBeNull();
	});

	it("shows a budget answer on the Overview as a passing state, without advice to narrow filters", async () => {
		vi.mocked(api.kubernetesOverview).mockRejectedValue(budgetSpent());
		renderPage(listedClient());
		const calm = await screen.findByText("The cluster read is busy right now. Trying again shortly.");
		expect(calm.closest("[data-calm-failure]")).toBeTruthy();
		expect(document.body.textContent).not.toContain("Narrow the namespace");
		expect(screen.queryByText("Couldn't load Kubernetes overview")).toBeNull();
	});

	const unreachable = () => { const error = new ApiError(503, "The cluster did not respond.", { code: "connector_unreachable", message: "The cluster did not respond.", action: "Versus asks again in a second.", retryable: true }); error.retryAfterMs = 1_000; return error; };

	it("asks the overview again at the server's hint and says so calmly while the cluster does not respond", async () => {
		let answering = false;
		const overview = await api.kubernetesOverview();
		vi.mocked(api.kubernetesOverview).mockImplementation(async () => { if (!answering) throw unreachable(); return overview; });
		vi.useFakeTimers();
		try {
			renderPage(listedClient());
			await act(async () => { await vi.advanceTimersByTimeAsync(50); });
			const calm = screen.getByText("The cluster did not respond. Trying again…");
			expect(calm.closest("[data-calm-failure]")).toBeTruthy();
			expect(screen.queryByText("Couldn't load Kubernetes overview")).toBeNull();
			answering = true;
			const asked = vi.mocked(api.kubernetesOverview).mock.calls.length;
			// Asked again a second later, not on the 5 s failure cadence.
			await act(async () => { await vi.advanceTimersByTimeAsync(1_100); });
			expect(vi.mocked(api.kubernetesOverview).mock.calls.length).toBeGreaterThan(asked);
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			expect(screen.getByRole("region", { name: "Cluster health" })).toBeTruthy();
			expect(screen.queryByText("The cluster did not respond. Trying again…")).toBeNull();
		} finally { vi.useRealTimers(); }
	});

	it("keeps Cluster health loading between short retries of an issue read the cluster did not answer", async () => {
		let answering = false;
		vi.mocked(api.kubernetesIssues).mockImplementation(async () => {
			if (!answering) throw unreachable();
			return { items: [brokenIssue], totals: { critical: 1 }, current_totals: { critical: 1, warning: 3 }, broken: { total: 1, by_severity: { critical: 1 } }, truncated: false, sync: ready };
		});
		const client = listedClient();
		vi.useFakeTimers();
		try {
			renderPage(client);
			await act(async () => { await vi.advanceTimersByTimeAsync(50); });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			const health = screen.getByRole("region", { name: "Cluster health" });
			const card = screen.getByRole("region", { name: "Break timeline" });
			// Between retries: the read has failed and is not in flight.
			expect(client.getQueryState(["kubernetes", "_", "kubernetes-issues", "broken", null])?.fetchStatus).toBe("idle");
			expect(within(health).getByText("Broken: Loading")).toBeTruthy();
			expect(within(health).queryByText("Broken unknown")).toBeNull();
			expect(within(card).queryByText(/Could not load the breaks/)).toBeNull();
			answering = true;
			await act(async () => { await vi.advanceTimersByTimeAsync(1_100); });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			expect(within(health).getByRole("button", { name: "1 broken" })).toBeTruthy();
		} finally { vi.useRealTimers(); }
	});

	it("asks a warming read again within 2 s even when the answer says to wait 30 s", async () => {
		const warming = new ApiError(503, "inventory not ready", { code: "inventory_not_ready", retryable: true });
		warming.retryAfterMs = 30_000;
		let stillWarming = true;
		vi.mocked(api.kubernetesIssues).mockImplementation(async () => {
			if (stillWarming) throw warming;
			return { items: [brokenIssue], totals: { critical: 1 }, current_totals: { critical: 1 }, broken: { total: 1, by_severity: { critical: 1 } }, truncated: false, sync: ready };
		});
		vi.useFakeTimers();
		try {
			renderPage(listedClient());
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			await act(async () => { await vi.advanceTimersByTimeAsync(20); });
			const card = screen.getByRole("region", { name: "Break timeline" });
			expect(card.querySelector("[data-checking-access]")).toBeTruthy();
			stillWarming = false;
			const asked = vi.mocked(api.kubernetesIssues).mock.calls.length;
			await act(async () => { await vi.advanceTimersByTimeAsync(2_000); });
			expect(vi.mocked(api.kubernetesIssues).mock.calls.length).toBeGreaterThan(asked);
			expect(within(card).getByRole("button", { name: /^Broken/ }).getAttribute("data-broken-count")).toBe("known");
			expect(card.querySelector("[data-checking-access]")).toBeNull();
		} finally { vi.useRealTimers(); }
	});

	it("writes nothing to browser storage through a full Overview load, a stream event and a refresh", async () => {
		// Every way to write to browser storage is watched. The page's own
		// storage objects are replaced by recording stand-ins (the test
		// environment's storage is not built on Storage.prototype, so spying
		// on the prototype would see nothing), and IndexedDB, which jsdom does
		// not have, by a stand-in that records any open or delete.
		const writes: string[] = [];
		const recording = (area: string): Storage => {
			const items = new Map<string, string>();
			return {
				get length() { return items.size; },
				key: (index: number) => [...items.keys()][index] ?? null,
				getItem: (name: string) => items.get(name) ?? null,
				setItem: (name: string) => { writes.push(`${area}.setItem:${name}`); },
				removeItem: (name: string) => { writes.push(`${area}.removeItem:${name}`); },
				clear: () => { writes.push(`${area}.clear`); },
			};
		};
		const originals = { local: Object.getOwnPropertyDescriptor(window, "localStorage"), session: Object.getOwnPropertyDescriptor(window, "sessionStorage") };
		Object.defineProperty(window, "localStorage", { configurable: true, value: recording("local") });
		Object.defineProperty(window, "sessionStorage", { configurable: true, value: recording("session") });
		vi.stubGlobal("indexedDB", {
			open: (name: string) => { writes.push(`indexedDB.open:${name}`); return {}; },
			deleteDatabase: (name: string) => { writes.push(`indexedDB.deleteDatabase:${name}`); return {}; },
		});
		try {
			vi.mocked(api.kubernetesIssues).mockResolvedValue({ items: [brokenIssue], totals: { critical: 1 }, current_totals: { critical: 1, warning: 2 }, broken: { total: 1, by_severity: { critical: 1 } }, truncated: false, sync: ready });
			vi.mocked(api.kubernetesChanges).mockResolvedValue({ items: [{ id: "c1", cluster: "production", kind: "Deployment", namespace: "shop", name: "checkout", uid: "checkout-uid", type: "image_changed", at: new Date().toISOString() }], total: 1, gaps: [], sync: ready });
			// The stream delivers one commit once the page is loaded.
			let deliver!: () => void;
			vi.mocked(api.kubernetesCommitStream).mockImplementation((onEvent, signal) => new Promise<void>((resolve) => {
				deliver = () => onEvent({ event: "committed", id: "9", data: JSON.stringify({ revision: 9, evidence_sequence: 9, kinds: ["Pod"], cluster_id: "production" }) });
				if (signal?.aborted) resolve();
				else signal?.addEventListener("abort", () => resolve(), { once: true });
			}));
			const client = listedClient();
			renderPage(client);
			const card = await screen.findByRole("region", { name: "Break timeline" });
			const health = screen.getByRole("region", { name: "Cluster health" });
			// Fully loaded: overview, issues and changes have all answered.
			await waitFor(() => expect(within(card).getByRole("button", { name: /Changes in 60 min/ }).getAttribute("data-change-count")).toBe("known"));
			await waitFor(() => expect(within(health).getByRole("button", { name: "2 warnings" })).toBeTruthy());
			await within(card).findByRole("article", { name: "Deployment checkout" });
			await waitFor(() => expect(client.isFetching()).toBe(0));
			// One stream event, and the refresh it causes.
			const beforeEvent = vi.mocked(api.kubernetesIssues).mock.calls.length;
			act(() => deliver());
			await waitFor(() => expect(vi.mocked(api.kubernetesIssues).mock.calls.length).toBeGreaterThan(beforeEvent));
			await waitFor(() => expect(client.isFetching()).toBe(0));
			// A manual refresh.
			const beforeRefresh = vi.mocked(api.kubernetesIssues).mock.calls.length;
			fireEvent.click(screen.getByRole("button", { name: "Refresh Kubernetes data" }));
			await waitFor(() => expect(vi.mocked(api.kubernetesIssues).mock.calls.length).toBeGreaterThan(beforeRefresh));
			await waitFor(() => expect(client.isFetching()).toBe(0));
			expect(writes).toEqual([]);
		} finally {
			vi.unstubAllGlobals();
			if (originals.local) Object.defineProperty(window, "localStorage", originals.local);
			if (originals.session) Object.defineProperty(window, "sessionStorage", originals.session);
		}
	});
});

describe("Kubernetes cluster settings gear", () => {
	const fields = { namespace: "namespace", pod: "pod", container: "container" };
	beforeEach(() => {
		vi.spyOn(api, "kubernetesAgentSettings").mockResolvedValue({ learning: { logs: false, events: false, metrics: false, traces: false, scope: { include: [], exclude: [] } }, break_logs: { linked_source: "", fields: { loki: fields, elasticsearch: fields, cloudwatchlogs: fields, graylog: fields, splunk: fields, signoz: fields } }, can_write: true, linked_source_missing: false, sources: [], detected: { workloads: 1, namespaces: 1, metrics_server: false, traces: null } });
		vi.spyOn(api, "kubernetesLearningStatus").mockResolvedValue({ state: "running", reason: "", workers: 1, clusters: [], warnings: [], effective_settings: {}, observed_at: null });
		vi.spyOn(api, "kubernetesLearningFindings").mockResolvedValue({ items: [], next_cursor: null });
	});
	const gear = () => screen.getByRole("tab", { name: "Cluster settings" });
	const view = () => new URLSearchParams(window.location.search).get("view");

	it("is the last tab, icon only, and its deep link opens the Settings view", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=settings");
		renderPage();
		const settings = await screen.findByRole("region", { name: "Cluster settings" });
		expect(within(settings).getByRole("heading", { level: 2 }).textContent).toBe("Settings");
		await within(settings).findByRole("region", { name: "Log capture at break" });
		const tabs = within(screen.getByRole("tablist", { name: "Kubernetes views" })).getAllByRole("tab");
		expect(tabs.at(-1)).toBe(gear());
		expect(tabs.at(-2)?.textContent).toBe("Agent");
		expect(gear().textContent).toBe("");
		expect(gear().className.split(" ")).toContain("ml-auto");
		expect(gear().getAttribute("aria-selected")).toBe("true");
		expect(gear().getAttribute("tabindex")).toBe("0");
		expect(gear().getAttribute("aria-controls")).toBe("kubernetes-view-panel");
		// The same active tint and ring as a text tab.
		for (const token of ["bg-accent-subtle", "ring-1", "ring-inset", "ring-accent/40"]) expect(gear().className.split(" ")).toContain(token);
		expect(gear().querySelector("svg")?.getAttribute("class")).toContain("text-link");
		const agent = screen.getByRole("tab", { name: "Agent", exact: true });
		expect(agent.getAttribute("aria-selected")).toBe("false");
		expect(agent.className).not.toContain("bg-accent-subtle");
		fireEvent.click(agent);
		await screen.findByRole("region", { name: "Kubernetes Agent" });
		expect(view()).toBe("agent");
		expect(gear().getAttribute("aria-selected")).toBe("false");
		expect(gear().querySelector("svg")?.getAttribute("class")).toContain("text-ink-400");
		fireEvent.click(gear());
		await screen.findByRole("region", { name: "Cluster settings" });
		expect(view()).toBe("settings");
	});

	it("is reached with the arrow keys after Agent and wraps to Overview", async () => {
		window.history.replaceState(null, "", "/agent/kubernetes?view=agent");
		renderPage();
		await screen.findByRole("region", { name: "Kubernetes Agent" });
		fireEvent.keyDown(screen.getByRole("tab", { name: "Agent", exact: true }), { key: "ArrowRight" });
		await waitFor(() => expect(document.activeElement).toBe(gear()));
		expect(gear().getAttribute("aria-selected")).toBe("true");
		expect(view()).toBe("settings");
		fireEvent.keyDown(gear(), { key: "ArrowRight" });
		await waitFor(() => expect(screen.getByRole("tab", { name: "Overview", exact: true }).getAttribute("aria-selected")).toBe("true"));
		expect(view()).toBeNull();
		fireEvent.keyDown(screen.getByRole("tab", { name: "Overview", exact: true }), { key: "ArrowLeft" });
		await waitFor(() => expect(gear().getAttribute("aria-selected")).toBe("true"));
		fireEvent.keyDown(gear(), { key: "ArrowLeft" });
		await waitFor(() => expect(screen.getByRole("tab", { name: "Agent", exact: true }).getAttribute("aria-selected")).toBe("true"));
	});

	it("shows a Settings tooltip on hover and on focus, and none otherwise", async () => {
		renderPage();
		await screen.findByRole("tablist", { name: "Kubernetes views" });
		expect(screen.queryByRole("tooltip")).toBeNull();
		fireEvent.mouseEnter(gear());
		expect(screen.getByRole("tooltip").textContent).toBe("Settings");
		fireEvent.mouseLeave(gear());
		expect(screen.queryByRole("tooltip")).toBeNull();
		fireEvent.focus(gear());
		expect(screen.getByRole("tooltip").textContent).toBe("Settings");
		fireEvent.keyDown(gear(), { key: "Escape" });
		expect(screen.queryByRole("tooltip")).toBeNull();
		fireEvent.focus(gear());
		fireEvent.blur(gear());
		expect(screen.queryByRole("tooltip")).toBeNull();
		// The tooltip sits outside the scrolling rail, which would clip it.
		fireEvent.mouseEnter(gear());
		expect(screen.getByRole("tablist", { name: "Kubernetes views" }).contains(screen.getByRole("tooltip"))).toBe(false);
		expect(screen.getByRole("tablist", { name: "Kubernetes views" }).textContent).not.toMatch(/[·•∙]| \. /);
	});
});
