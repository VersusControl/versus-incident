// @vitest-environment jsdom
import { act, cleanup, renderHook } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createElement, type ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError } from "./api";
import type { ServerSentEvent } from "./sse";
import {
  commitRefreshIntervalMs, commitStreamGraceMs, commitStreamHiddenReleaseMs,
  useKubernetesCommitEvents, useKubernetesQuery,
} from "./useKubernetesCluster";

// A hidden tab gives its commit feed connection back after a while and
// reconnects when shown again. The feed is a scripted fake that ends when its
// signal aborts, as the real fetch does. The visibility event bubbles to the
// window as in a browser, so React Query's own focus refetch runs too.

let visibility: DocumentVisibilityState = "visible";
const setVisibility = (next: DocumentVisibilityState) => act(() => {
  visibility = next;
  document.dispatchEvent(new Event("visibilitychange", { bubbles: true }));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  visibility = "visible";
});

const families = ["kubernetes-overview", "kubernetes-issues", "kubernetes-changes"] as const;
type Family = typeof families[number];

const committed = (revision: number): ServerSentEvent => ({
  event: "committed", id: String(revision),
  data: JSON.stringify({ revision, evidence_sequence: revision, kinds: ["Pod"], cluster_id: "east" }),
});

const advance = async (ms: number) => { await act(async () => { await vi.advanceTimersByTimeAsync(ms); }); };

interface Connection {
  emit: (event: ServerSentEvent) => void;
  signal: AbortSignal;
  close: () => void;
}

function mountPage(options: { refuse?: () => ApiError | undefined } = {}) {
  vi.useFakeTimers();
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
  const connections: Connection[] = [];
  vi.spyOn(api, "kubernetesCommitStream").mockImplementation(async (emit, signal) => {
    const refusal = options.refuse?.();
    if (refusal) throw refusal;
    await new Promise<void>((resolve, reject) => {
      connections.push({ emit, signal: signal!, close: resolve });
      signal!.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
    });
  });
  const counts = Object.fromEntries(families.map((family) => [family, 0])) as Record<Family, number>;
  const cache = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => createElement(QueryClientProvider, { client: cache }, children);
  const states: string[] = [];
  const view = renderHook(() => {
    const feed = useKubernetesCommitEvents(true);
    const read = (family: Family) => async () => { counts[family]++; return { family }; };
    useKubernetesQuery({ queryKey: [families[0]], queryFn: read(families[0]) });
    useKubernetesQuery({ queryKey: [families[1]], queryFn: read(families[1]) });
    useKubernetesQuery({ queryKey: [families[2]], queryFn: read(families[2]) });
    states.push(feed.streamState);
    return feed;
  }, { wrapper });
  const send = (event: ServerSentEvent) => act(() => connections.at(-1)!.emit(event));
  const reset = () => { for (const family of families) counts[family] = 0; states.length = 0; };
  const total = () => families.reduce((sum, family) => sum + counts[family], 0);
  return { ...view, cache, connections, counts, states, send, reset, total };
}

async function liveAt(page: ReturnType<typeof mountPage>, revision: number) {
  await advance(10);
  page.send(committed(revision));
  await advance(commitRefreshIntervalMs * 2);
  expect(page.result.current.streamState).toBe("live");
  page.reset();
}

describe("Kubernetes commit feed in a hidden tab", () => {
  it("keeps the connection through quick tab switches and lets it go once the tab stays hidden", async () => {
    const page = mountPage();
    await liveAt(page, 5);
    for (let flip = 0; flip < 5; flip++) {
      setVisibility("hidden");
      await advance(commitStreamHiddenReleaseMs - 1_000);
      setVisibility("visible");
      await advance(500);
    }
    expect(page.connections).toHaveLength(1);
    expect(page.connections[0].signal.aborted).toBe(false);
    setVisibility("hidden");
    await advance(commitStreamHiddenReleaseMs + 10);
    expect(page.connections[0].signal.aborted).toBe(true);
    expect(page.connections).toHaveLength(1);
    page.unmount();
    page.cache.clear();
  });

  it("makes no reads and no reconnects while the tab stays hidden", async () => {
    const page = mountPage();
    await liveAt(page, 5);
    setVisibility("hidden");
    await advance(10 * 60_000);
    expect(page.connections).toHaveLength(1);
    expect(page.connections[0].signal.aborted).toBe(true);
    expect(page.total()).toBe(0);
    page.unmount();
    page.cache.clear();
  });

  it("reconnects at once when shown, without a disconnected state, and reads nothing beyond the focus refetch on an unmoved generation", async () => {
    const page = mountPage();
    await liveAt(page, 5);
    setVisibility("hidden");
    await advance(60_000);
    setVisibility("visible");
    await advance(10);
    expect(page.connections).toHaveLength(2);
    expect(page.connections[1].signal.aborted).toBe(false);
    await advance(commitStreamGraceMs - 1_000);
    page.send(committed(5));
    await advance(commitStreamGraceMs + commitRefreshIntervalMs);
    expect(page.states).not.toContain("reconnecting");
    expect(page.result.current.streamState).toBe("live");
    // React Query asks each read once when the tab is shown; the feed adds none.
    for (const family of families) expect(page.counts[family], family).toBe(1);
    // The next commit is a change like any other: each read is asked again.
    page.send(committed(6));
    await advance(commitRefreshIntervalMs * 2);
    for (const family of families) expect(page.counts[family], family).toBe(2);
    page.unmount();
    page.cache.clear();
  });

  it("asks every read again when the tab comes back to a moved generation", async () => {
    const page = mountPage();
    await liveAt(page, 5);
    setVisibility("hidden");
    await advance(60 * 60_000);
    setVisibility("visible");
    await advance(10);
    expect(page.connections).toHaveLength(2);
    // The focus refetch has answered, but nothing says at which generation,
    // so the moved generation asks each read once more.
    for (const family of families) expect(page.counts[family], family).toBe(1);
    page.reset();
    page.send(committed(42));
    await advance(commitRefreshIntervalMs * 2);
    for (const family of families) expect(page.counts[family], family).toBe(1);
    page.unmount();
    page.cache.clear();
  });

  it.each([true, false])("ends at the announced generation when a read on return was served before it (stamped answers: %s)", async (stamped) => {
    vi.useFakeTimers();
    vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
    const emits: Array<(event: ServerSentEvent) => void> = [];
    vi.spyOn(api, "kubernetesCommitStream").mockImplementation(async (emit, signal) => {
      await new Promise<void>((_resolve, reject) => {
        emits.push(emit);
        signal!.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
      });
    });
    let serverGeneration = 5;
    let holding = false;
    const held: Array<() => void> = [];
    let reads = 0;
    const cache = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => createElement(QueryClientProvider, { client: cache }, children);
    const view = renderHook(() => {
      useKubernetesCommitEvents(true);
      return useKubernetesQuery({ queryKey: ["kubernetes-overview"], queryFn: async () => {
        reads++;
        // The server reads its state when the request arrives.
        const seen = serverGeneration;
        if (holding) await new Promise<void>((resolve) => held.push(resolve));
        return stamped ? { seen, revision: seen, evidence_sequence: seen } : { seen };
      } });
    }, { wrapper });
    const send = (event: ServerSentEvent) => act(() => emits.at(-1)!(event));
    await advance(10);
    send(committed(5));
    await advance(commitRefreshIntervalMs * 2);
    setVisibility("hidden");
    await advance(commitStreamHiddenReleaseMs + 60_000);
    holding = true;
    reads = 0;
    // The focus refetch reaches the server at generation 5 and stays in flight.
    setVisibility("visible");
    await advance(10);
    expect(reads).toBe(1);
    // A commit lands before the new connection's first event names it.
    serverGeneration = 42;
    send(committed(42));
    holding = false;
    for (const resolve of held.splice(0)) resolve();
    await advance(commitRefreshIntervalMs * 3);
    expect((view.result.current.data as { seen: number }).seen).toBe(42);
    expect(reads).toBe(2);
    view.unmount();
    cache.clear();
  });

  it("runs the access fence when the reconnect after a hidden spell is refused", async () => {
    let revoked = false;
    const page = mountPage({ refuse: () => revoked ? new ApiError(403, "Forbidden", { code: "forbidden" }) : undefined });
    await liveAt(page, 5);
    const pageReads = () => page.cache.getQueryCache().findAll().filter((query) => families.includes(query.queryKey[2] as Family));
    expect(pageReads()).toHaveLength(families.length);
    for (const query of pageReads()) expect(query.state.data).toBeDefined();
    setVisibility("hidden");
    await advance(commitStreamHiddenReleaseMs + 10);
    revoked = true;
    await advance(60_000);
    setVisibility("visible");
    await advance(10);
    for (const query of pageReads()) {
      expect(query.state.data, String(query.queryKey[2])).toBeUndefined();
      expect(query.state.error).toBeInstanceOf(ApiError);
    }
    expect(page.result.current.streamState).toBe("reconnecting");
    page.unmount();
    page.cache.clear();
  });

  it("does not open a second stream when a hide lands during reconnect backoff", async () => {
    let failing = true;
    const page = mountPage({ refuse: () => failing ? new ApiError(503, "Unavailable", { code: "history_store_unavailable", retryable: true }) : undefined });
    const calls = () => vi.mocked(api.kubernetesCommitStream).mock.calls.length;
    // Four refusals in a row: the next retry is 16 s away.
    for (let waited = 0; calls() < 4 && waited < 60_000; waited += 100) await advance(100);
    expect(calls()).toBe(4);
    setVisibility("hidden");
    await advance(commitStreamHiddenReleaseMs + 10);
    failing = false;
    setVisibility("visible");
    await advance(10);
    expect(calls()).toBe(5);
    expect(page.connections).toHaveLength(1);
    // The backoff that was pending when the tab was hidden never fires.
    await advance(60_000);
    expect(calls()).toBe(5);
    expect(page.connections).toHaveLength(1);
    expect(page.connections[0].signal.aborted).toBe(false);
    page.unmount();
    page.cache.clear();
  });

  it("stays quiet while hidden after access was refused, and asks again once when shown", async () => {
    let revoked = false;
    const page = mountPage({ refuse: () => revoked ? new ApiError(403, "Forbidden", { code: "forbidden" }) : undefined });
    await liveAt(page, 5);
    revoked = true;
    // The server ends the stream; the reconnect is refused and the fence runs.
    await act(async () => page.connections[0].close());
    await advance(10);
    expect(page.result.current.streamState).toBe("reconnecting");
    const calls = () => vi.mocked(api.kubernetesCommitStream).mock.calls.length;
    setVisibility("hidden");
    await advance(commitStreamHiddenReleaseMs + 10);
    page.reset();
    const hiddenAt = calls();
    await advance(10 * 60_000);
    expect(calls()).toBe(hiddenAt);
    expect(page.total()).toBe(0);
    revoked = false;
    setVisibility("visible");
    await advance(10);
    expect(calls()).toBe(hiddenAt + 1);
    page.send(committed(5));
    await advance(commitRefreshIntervalMs * 2);
    expect(page.result.current.streamState).toBe("live");
    await advance(60_000);
    expect(calls()).toBe(hiddenAt + 1);
    page.unmount();
    page.cache.clear();
  });

  it("opens nothing after an unmount while hidden", async () => {
    const page = mountPage();
    await liveAt(page, 5);
    setVisibility("hidden");
    await advance(commitStreamHiddenReleaseMs + 10);
    page.unmount();
    setVisibility("visible");
    await advance(60_000);
    expect(vi.mocked(api.kubernetesCommitStream).mock.calls.length).toBe(1);
    // An unmount inside the hide delay leaves no timer behind either.
    const again = mountPage();
    await liveAt(again, 5);
    setVisibility("hidden");
    await advance(1_000);
    again.unmount();
    await advance(60_000);
    setVisibility("visible");
    await advance(60_000);
    expect(again.connections).toHaveLength(1);
    expect(vi.mocked(api.kubernetesCommitStream).mock.calls.length).toBe(2);
    page.cache.clear();
    again.cache.clear();
  });
});
