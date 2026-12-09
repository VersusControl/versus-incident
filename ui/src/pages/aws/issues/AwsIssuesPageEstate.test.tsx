// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api, ApiError, type AwsIssue, type AwsIssuesPage as IssuesPageData, type AwsIssuesQuery } from "@/lib/api";
import { AwsIssuesPage } from "./AwsIssuesPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { issue, issuesPage } from "./issuesFixtures";

// The queue over a large estate, as a user meets it: a thousand issues paged
// 50 at a time by a keyset cursor while the estate changes underneath, the
// minute's head refresh, and the counts the page must never show as zero
// when they are not known. The viewer chose 50 rows a page before.

vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({ loading: false, session: { data: undefined } }),
}));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return { ...actual, api: { ...actual.api, awsIssues: vi.fn(), awsIssuesReject: vi.fn(), awsIssueReopen: vi.fn(), awsSettings: vi.fn() } };
});

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title }: { title: string }) => <h1>{title}</h1>,
}));

/** This browser's storage, holding the page size the viewer chose: the runner's own localStorage is not callable. */
function storageWith(entries: Record<string, string>): Storage {
  const m = new Map(Object.entries(entries));
  return {
    get length() {
      return m.size;
    },
    clear: () => m.clear(),
    getItem: (k) => m.get(k) ?? null,
    setItem: (k, v) => void m.set(k, String(v)),
    removeItem: (k) => void m.delete(k),
    key: (i) => [...m.keys()][i] ?? null,
  };
}

beforeEach(() => {
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
  vi.stubGlobal("localStorage", storageWith({ "versus.aws.issues.pageSize": "50" }));
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  cleanup();
  vi.clearAllMocks();
});

// ---------- a keyset-paged fake of the list endpoint ----------

const RANK: Record<string, number> = { critical: 0, high: 1, medium: 2, low: 3 };
type Key = [number, string, string];
const keyOf = (i: AwsIssue): Key => [RANK[i.severity], i.opened_at, i.id];
const cmp = (a: Key, b: Key) => a[0] - b[0] || a[1].localeCompare(b[1]) || a[2].localeCompare(b[2]);
const ACTIVE = new Set(["open", "acknowledged", "regressed"]);

const idOf = (n: number) => `iss-${String(n).padStart(4, "0")}`;
const titleOf = (n: number) => `Estate issue ${String(n).padStart(4, "0")}`;

/** An estate of n issues: 100 critical, 200 high, 400 medium, the rest low, in queue order. */
function estate(n: number): AwsIssue[] {
  return Array.from({ length: n }, (_, i) =>
    issue({
      id: idOf(i),
      title: titleOf(i),
      severity: i < 100 ? "critical" : i < 300 ? "high" : i < 700 ? "medium" : "low",
      tier: i < 300 ? "act_now" : "worth_a_look",
      opened_at: new Date(Date.UTC(2026, 9, 1) + i * 60_000).toISOString(),
    }),
  );
}

/** The list endpoint over a live estate: sorted by severity, opened time and ID, paged after the cursor's key. */
function fakeServer(seed: AwsIssue[]) {
  const issues = new Map(seed.map((i) => [i.id, i]));
  const srv = {
    issues,
    calls: [] as AwsIssuesQuery[],
    /** Runs before the nth call (1-based) is served. */
    before: new Map<number, () => void>(),
    list(q: AwsIssuesQuery): IssuesPageData {
      srv.calls.push(q);
      srv.before.get(srv.calls.length)?.();
      const live = [...issues.values()]
        .filter((i) => (q.state ? i.state === q.state : ACTIVE.has(i.state)))
        .sort((a, b) => cmp(keyOf(a), keyOf(b)));
      const limit = q.limit ?? 50;
      let start = 0;
      if (q.cursor) {
        const after = JSON.parse(atob(q.cursor)) as Key;
        start = live.findIndex((i) => cmp(keyOf(i), after) > 0);
        if (start < 0) start = live.length;
      }
      const items = live.slice(start, start + limit);
      const more = start + limit < live.length;
      // The summary counts every open issue whatever the state filter, as the server's does.
      const open = [...issues.values()].filter((i) => ACTIVE.has(i.state));
      const count = (s: string) => open.filter((i) => i.severity === s).length;
      const rejectedCount = [...issues.values()].filter((i) => i.state === "rejected").length;
      return issuesPage({
        items,
        next_cursor: more ? btoa(JSON.stringify(keyOf(items[items.length - 1]))) : null,
        summary: {
          open: open.length,
          critical: count("critical"),
          high: count("high"),
          worth_a_look: open.filter((i) => i.tier === "worth_a_look").length,
          accounts_read: 4,
          accounts_total: 4,
          rejected_count: rejectedCount,
        },
        rejected_count: rejectedCount,
        total: live.length,
      });
    },
  };
  vi.mocked(api.awsIssues).mockImplementation(async (q) => srv.list(q ?? {}));
  return srv;
}

const listedIds = () => Array.from(document.querySelectorAll("[data-issue]"), (el) => el.getAttribute("data-issue") ?? "");
const rangeText = () => document.querySelector("[data-range]")?.textContent ?? "";
const nextButton = () => screen.getByRole("button", { name: "Next" }) as HTMLButtonElement;
// A hang guard for pages rendered under jsdom; the test waits on the rows, not on time.
const GUARD = { timeout: 20_000 };

/** Clicks Next and waits for the next page to be read and shown. */
async function next(srv: ReturnType<typeof fakeServer>): Promise<void> {
  const asked = srv.calls.length;
  const range = rangeText();
  fireEvent.click(nextButton());
  await waitFor(() => {
    expect(srv.calls.length).toBe(asked + 1);
    expect(rangeText()).not.toBe(range);
  }, GUARD);
}

/**
 * Walks from the shown page to the last with Next, and returns every row
 * each page showed, in order, with each row's severity as last shown.
 */
async function walkAll(srv: ReturnType<typeof fakeServer>): Promise<{ ids: string[]; severity: Map<string, string> }> {
  const ids: string[] = [];
  const severity = new Map<string, string>();
  const take = () => {
    // The range counts the rows the earlier pages showed.
    expect(rangeText().startsWith(`${(ids.length + 1).toLocaleString("en-US")}–`)).toBe(true);
    for (const el of document.querySelectorAll("[data-issue]")) {
      const id = el.getAttribute("data-issue") ?? "";
      ids.push(id);
      severity.set(id, el.querySelector("[data-severity]")?.getAttribute("data-severity") ?? "");
    }
  };
  take();
  for (let guard = 0; guard < 60; guard++) {
    if (nextButton().getAttribute("aria-disabled") === "true") return { ids, severity };
    await next(srv);
    take();
  }
  throw new Error("Next never ended");
}

/** The quiet "list has changed" bar, or null. */
const changedBar = () => document.querySelector("[data-list-changed]") as HTMLElement | null;

/** Clicks Show latest and waits for page 1 to be read again with no cursor. */
async function showLatest(srv: ReturnType<typeof fakeServer>): Promise<void> {
  const asked = srv.calls.length;
  fireEvent.click(screen.getByRole("button", { name: "Show latest" }));
  await waitFor(() => {
    expect(srv.calls.length).toBe(asked + 1);
    expect(changedBar()).toBeNull();
    expect(rangeText().startsWith("1–")).toBe(true);
  }, GUARD);
  expect(srv.calls[asked].cursor).toBeUndefined();
}

/** Every issue the server lists now, in its order. */
const live = (srv: ReturnType<typeof fakeServer>) =>
  [...srv.issues.values()].filter((i) => ACTIVE.has(i.state)).sort((a, b) => cmp(keyOf(a), keyOf(b))).map((i) => i.id);

/** Opens the queue over n issues and moves to page `page` with Next. */
async function onPage(n: number, page: number) {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const srv = fakeServer(estate(n));
  renderAwsPage(<AwsIssuesPage />, "/aws/issues", "/aws/issues");
  await screen.findByText(titleOf(0));
  for (let p = 1; p < page; p++) await next(srv);
  return srv;
}

const tick = async () => {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(60_000);
  });
};

/** Waits out one minute and its read of page 1. */
const refresh = async (srv: ReturnType<typeof fakeServer>) => {
  const asked = srv.calls.length;
  await tick();
  await waitFor(() => expect(srv.calls.length).toBe(asked + 1));
  // Let the read settle into state before looking for the bar.
  await act(async () => {
    await Promise.resolve();
  });
};

describe("AWS Issues queue over a large estate", () => {
  it("pages 1,030 issues by 50 to the end with no row lost while issues change between pages", { timeout: 60_000 }, async () => {
    const srv = fakeServer(estate(1030));
    // Before the third page: a listed issue is acknowledged, an unlisted one is
    // acknowledged, one resolves, and a listed critical drops to low, so the
    // server sends it again on a later page.
    srv.before.set(3, () => {
      srv.issues.set(idOf(20), { ...srv.issues.get(idOf(20))!, state: "acknowledged" });
      srv.issues.set(idOf(600), { ...srv.issues.get(idOf(600))!, state: "acknowledged" });
      srv.issues.delete(idOf(700));
      srv.issues.set(idOf(5), { ...srv.issues.get(idOf(5))!, severity: "low" });
    });
    renderAwsPage(<AwsIssuesPage />, "/aws/issues", "/aws/issues");
    await screen.findByText(titleOf(0));
    expect(listedIds()).toHaveLength(50);
    // The whole set is counted from the summary, so the range names it.
    expect(rangeText()).toBe("1–50 of 1,030");
    const { ids, severity } = await walkAll(srv);

    // Every issue still open is shown; the resolved one is not. Only the
    // issue that moved after its page was read shows again, where it now sorts.
    expect(ids).not.toContain(idOf(700));
    for (let i = 0; i < 1030; i++) if (i !== 700) expect(ids).toContain(idOf(i));
    expect(ids.filter((id) => ids.indexOf(id) !== ids.lastIndexOf(id))).toEqual([idOf(5), idOf(5)]);
    expect(severity.get(idOf(5))).toBe("low");
    // 50 from the first page, then pages after each cursor: 21 reads in all, each of 50.
    expect(srv.calls).toHaveLength(21);
    for (const [n, q] of srv.calls.entries()) {
      expect(q.limit).toBe(50);
      expect(Boolean(q.cursor)).toBe(n > 0);
    }
    // Only the last page's rows show, and there is no page after it.
    expect(listedIds()).toHaveLength(30);
    expect(rangeText()).toBe("1,001–1,030");
    expect(document.querySelector(`[data-issue="${idOf(1029)}"]`)).not.toBeNull();
    expect(document.querySelector("[data-next-error]")).toBeNull();
    expect(nextButton().getAttribute("aria-disabled")).toBe("true");
  });

  it("walks back with Previous to the pages it came from", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 3);
    expect(listedIds()[0]).toBe(idOf(100));
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() => expect(listedIds()[0]).toBe(idOf(50)), GUARD);
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() => expect(listedIds()[0]).toBe(idOf(0)), GUARD);
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("true");
    // Pages read a moment ago are shown as read, not read again.
    expect(srv.calls).toHaveLength(3);
  });

  it("on page 2, a page 1 issue resolving offers the latest list, which reaches every row once", { timeout: 60_000 }, async () => {
    const srv = await onPage(120, 2);
    // An issue on the first page resolves: the new first page ends with the old second page's first row.
    srv.issues.delete(idOf(3));
    const before = listedIds();
    await refresh(srv);
    // The refresh changes no row, it only offers the latest list.
    await waitFor(() => expect(changedBar()).not.toBeNull());
    expect(listedIds()).toEqual(before);
    await showLatest(srv);
    expect(listedIds()).toHaveLength(50);
    const { ids } = await walkAll(srv);
    expect(ids).toEqual(live(srv));
    expect(ids).toHaveLength(119);
  });

  // An issue that sorts in above the first page's end pushes the old first
  // page's last rows past it. On a later page the refresh changes no row;
  // Show latest goes back to page 1, and every row is reachable once.
  it("keeps every open issue reachable when a new critical issue opens", { timeout: 60_000 }, async () => {
    const srv = await onPage(120, 2);
    srv.issues.set("iss-new", issue({ id: "iss-new", title: "New attack on prod", severity: "critical", tier: "act_now", opened_at: "2026-09-01T00:00:00Z" }));
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    expect(changedBar()?.closest("[aria-live='polite']")).not.toBeNull();
    // The rows have not moved under the user: page 2 still starts at issue 50.
    expect(listedIds()).toHaveLength(50);
    expect(listedIds()[0]).toBe(idOf(50));
    // The counts are the server's for the whole filter, so they do update.
    expect(document.querySelector('[data-number="critical"]')?.textContent).toContain("101");
    await showLatest(srv);
    expect(listedIds()[0]).toBe("iss-new");
    const { ids } = await walkAll(srv);
    expect(ids).toEqual(live(srv));
    expect(ids).toHaveLength(121);
  });
});

describe("AWS Issues head refresh never loses or repeats a row", () => {
  /** After a refresh on a later page: the rows are as they were, and the bar offers the latest list. */
  const unchangedWithBar = async (before: string[]) => {
    await waitFor(() => expect(changedBar()).not.toBeNull());
    expect(listedIds()).toEqual(before);
  };
  const moveTo = (srv: ReturnType<typeof fakeServer>, id: string, after: number) => {
    // Re-sorts the issue just after estate issue `after` (high severity there).
    const ref = srv.issues.get(idOf(after))!;
    srv.issues.set(id, { ...srv.issues.get(id)!, severity: ref.severity, opened_at: new Date(Date.parse(ref.opened_at) + 30_000).toISOString() });
  };

  it("two issues sorting in above the first page's end in one refresh", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 3);
    for (const id of ["iss-new-a", "iss-new-b"]) {
      srv.issues.set(id, issue({ id, title: id, severity: "critical", tier: "act_now", opened_at: "2026-09-01T00:00:00Z" }));
    }
    const before = listedIds();
    await refresh(srv);
    await unchangedWithBar(before);
    await showLatest(srv);
    await screen.findByText("iss-new-a");
    const { ids } = await walkAll(srv);
    expect(ids).toEqual(live(srv));
    expect(ids).toHaveLength(302);
  });

  // An issue that moves down from page 1 into a later page's range: the
  // rows stay as shown until Show latest; then it is shown once, where it now sorts.
  it("an issue on page 1 moving down into page 3's range", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 3);
    moveTo(srv, idOf(5), 120);
    const before = listedIds();
    await refresh(srv);
    await unchangedWithBar(before);
    await showLatest(srv);
    expect(listedIds()).not.toContain(idOf(5));
    const { ids, severity } = await walkAll(srv);
    expect(ids).toEqual(live(srv));
    expect(ids).toHaveLength(300);
    expect(ids.filter((id) => id === idOf(5))).toHaveLength(1);
    expect(severity.get(idOf(5))).toBe("high");
  });

  it("an issue on page 1 moving down into page 2's range while another sorts in above", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 3);
    moveTo(srv, idOf(5), 60);
    srv.issues.set("iss-new", issue({ id: "iss-new", title: "iss-new", severity: "critical", tier: "act_now", opened_at: "2026-09-01T00:00:00Z" }));
    const before = listedIds();
    await refresh(srv);
    await unchangedWithBar(before);
    await showLatest(srv);
    await screen.findByText("iss-new");
    const { ids } = await walkAll(srv);
    expect(ids).toEqual(live(srv));
    expect(ids).toHaveLength(301);
  });

  it("an issue on page 1 resolving while page 2 shows", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    srv.issues.delete(idOf(7));
    const before = listedIds();
    await refresh(srv);
    await unchangedWithBar(before);
    await showLatest(srv);
    expect(listedIds()).not.toContain(idOf(7));
    const { ids } = await walkAll(srv);
    expect(ids).toEqual(live(srv));
    expect(ids).toHaveLength(299);
  });

  it("on page 1, the refresh updates it in place and shows no bar", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 1);
    srv.issues.set("iss-new", issue({ id: "iss-new", title: "iss-new", severity: "critical", tier: "act_now", opened_at: "2026-09-01T00:00:00Z" }));
    await refresh(srv);
    await screen.findByText("iss-new");
    expect(listedIds()).toHaveLength(50);
    expect(listedIds()[0]).toBe("iss-new");
    expect(listedIds()).not.toContain(idOf(49));
    expect(changedBar()).toBeNull();
    const { ids } = await walkAll(srv);
    expect(ids).toEqual(live(srv));
    expect(ids).toHaveLength(301);
  });

  it("ticks belong to the page they were made on: Show latest clears them, and only rows ticked on the shown page are sent", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    vi.mocked(api.awsIssuesReject).mockResolvedValue({ results: [{ id: idOf(10), result: "rejected" }] });
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${titleOf(60)}` }));
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${titleOf(70)}` }));
    expect(document.querySelector("[data-bulk-bar]")?.textContent).toContain("2 selected");
    srv.issues.set("iss-new", issue({ id: "iss-new", title: "iss-new", severity: "critical", tier: "act_now", opened_at: "2026-09-01T00:00:00Z" }));
    const before = listedIds();
    await refresh(srv);
    await unchangedWithBar(before);
    // The refresh changed no row, so the ticks stand.
    expect(document.querySelector("[data-bulk-bar]")?.textContent).toContain("2 selected");
    await showLatest(srv);
    await screen.findByText("iss-new");
    expect(document.querySelector("[data-bulk-bar]")).toBeNull();
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${titleOf(10)}` }));
    expect(document.querySelector("[data-bulk-bar]")?.textContent).toContain("1 selected");
    fireEvent.click(screen.getByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
    fireEvent.change(dialog.querySelector("textarea") as HTMLTextAreaElement, { target: { value: "Known and accepted" } });
    fireEvent.click(screen.getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(api.awsIssuesReject).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.awsIssuesReject).mock.calls[0][0].ids).toEqual([idOf(10)]);
  });
});

describe("AWS Issues head refresh edge cases", () => {
  it("offers the latest list when an issue sorts into a later page", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 3);
    // Issue 250, not yet shown, rises to sort just after issue 60 (page 2).
    const ref = srv.issues.get(idOf(60))!;
    srv.issues.set(idOf(250), { ...srv.issues.get(idOf(250))!, severity: ref.severity, opened_at: new Date(Date.parse(ref.opened_at) + 30_000).toISOString() });
    await refresh(srv);
    // Page 1 is unchanged, but the counts moved: the bar offers the latest list.
    await waitFor(() => expect(changedBar()).not.toBeNull());
    await showLatest(srv);
    const { ids } = await walkAll(srv);
    expect(ids.filter((id) => id === idOf(250))).toHaveLength(1);
  });

  it("offers the latest list when page 1 only changed versions, and keeps the rows", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    srv.issues.set(idOf(4), { ...srv.issues.get(idOf(4))!, state: "acknowledged", version: 9 });
    const before = listedIds();
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    expect(listedIds()).toEqual(before);
    await showLatest(srv);
    expect(document.querySelector(`[data-issue="${idOf(4)}"] [data-state]`)?.textContent).toBe("Acknowledged");
  });

  it("keeps the rows and the bar as they were when a refresh fails, then shows no bar for an unchanged page", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    const before = listedIds();
    // An unchanged page 1: no bar.
    await refresh(srv);
    expect(changedBar()).toBeNull();
    // A failed read: still no bar, rows kept.
    vi.mocked(api.awsIssues).mockRejectedValueOnce(new ApiError(503, "unavailable"));
    await tick();
    expect(changedBar()).toBeNull();
    expect(listedIds()).toEqual(before);
    // A change, then a failure, then the page back as shown: the bar, once shown, stays until the user acts.
    srv.issues.delete(idOf(2));
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    vi.mocked(api.awsIssues).mockRejectedValueOnce(new ApiError(503, "unavailable"));
    await tick();
    expect(changedBar()).not.toBeNull();
    expect(listedIds()).toEqual(before);
    expect(document.querySelector("[data-next-error]")).toBeNull();
  });

  it("a Next in flight across page 1's refresh lands on the page after the rows it came from, and the next minute offers what it missed", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 1);
    let release: () => void = () => undefined;
    const gate = new Promise<void>((r) => (release = r));
    const serve = vi.mocked(api.awsIssues).getMockImplementation()!;
    vi.mocked(api.awsIssues).mockImplementation(async (q) => {
      if (q?.cursor) await gate;
      return serve(q);
    });
    fireEvent.click(nextButton());
    await waitFor(() => expect(nextButton().getAttribute("aria-disabled")).toBe("true"));
    // While page 2 is in flight, a new critical opens and the minute passes: page 1 refreshes in place.
    srv.issues.set("iss-new", issue({ id: "iss-new", title: "iss-new", severity: "critical", tier: "act_now", opened_at: "2026-09-01T00:00:00Z" }));
    await tick();
    await act(async () => {
      release();
      await gate;
    });
    await waitFor(() => expect(rangeText().startsWith("51–")).toBe(true), GUARD);
    // Page 2 follows the page 1 the reader saw: issues 50 to 99, none repeated.
    expect(listedIds()).toEqual(Array.from({ length: 50 }, (_, i) => idOf(50 + i)));
    // That page 1 lacked the new issue: the next minute offers the latest list.
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
  });

  it("clears the bar and reads the shown page and page 1 again after a write", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    vi.mocked(api.awsIssuesReject).mockResolvedValue({ results: [{ id: idOf(60), result: "rejected" }] });
    srv.issues.delete(idOf(2));
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${titleOf(60)}` }));
    fireEvent.click(screen.getByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
    fireEvent.change(dialog.querySelector("textarea") as HTMLTextAreaElement, { target: { value: "Known and accepted" } });
    const asked = srv.calls.length;
    srv.issues.set(idOf(60), { ...srv.issues.get(idOf(60))!, state: "rejected" });
    fireEvent.click(screen.getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(srv.calls.length).toBe(asked + 2), GUARD);
    await waitFor(() => expect(changedBar()).toBeNull());
    await waitFor(() => expect(listedIds()).not.toContain(idOf(60)), GUARD);
    // The shown page was read again after the cursor it came from: 50 current rows, none repeated, none skipped.
    expect(listedIds()).toEqual(live(srv).slice(49, 99));
    // Page 1 read after the write is the new baseline: a quiet minute shows no bar.
    await refresh(srv);
    expect(changedBar()).toBeNull();
  });

  it("keeps keyboard focus in the queue after Show latest", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    srv.issues.delete(idOf(2));
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    const button = screen.getByRole("button", { name: "Show latest" });
    act(() => button.focus());
    await showLatest(srv);
    await waitFor(() => expect(document.querySelector("[data-queue]")?.contains(document.activeElement)).toBe(true));
    expect(document.activeElement).not.toBe(document.body);
  });

  it("shows the bar when the counts move with page 1's rows unchanged, and none when neither changed", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    // Nothing changed: no bar.
    await refresh(srv);
    expect(changedBar()).toBeNull();
    // A new low issue sorts after every shown row: page 1's rows stay the same, the open count rises.
    srv.issues.set("iss-late", issue({ id: "iss-late", title: "iss-late", severity: "low", tier: "worth_a_look", opened_at: "2027-01-01T00:00:00Z" }));
    const before = listedIds();
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    expect(listedIds()).toEqual(before);
    // Show latest resets the baseline: on page 2 again, the next unchanged minute shows no bar.
    await showLatest(srv);
    await next(srv);
    await refresh(srv);
    expect(changedBar()).toBeNull();
  });

  it("puts the bar in a polite live region with a button reached by Tab", { timeout: 60_000 }, async () => {
    const srv = await onPage(300, 2);
    const region = document.querySelector("[data-list-changed-live]") as HTMLElement;
    // The live region is there before the bar, so the bar's arrival is announced.
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.textContent).toBe("");
    srv.issues.delete(idOf(2));
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    expect(region.textContent).toContain("The list has changed.");
    const button = within(region).getByRole("button", { name: "Show latest" });
    expect(button.tabIndex).toBe(0);
    expect(button.hasAttribute("disabled")).toBe(false);
  });
});

describe("AWS Issues change bar baseline", () => {
  /** 300 issues; the last `rejected` of them are rejected. Opens `path` and moves to page `page`. */
  async function loaded(path: string, rejected: number, page: number) {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const srv = fakeServer(estate(300).map((i, n) => (n >= 300 - rejected ? { ...i, state: "rejected" as const } : i)));
    vi.mocked(api.awsIssuesReject).mockImplementation(async ({ ids }) => {
      for (const id of ids) srv.issues.set(id, { ...srv.issues.get(id)!, state: "rejected", version: 99 });
      return { results: ids.map((id) => ({ id, result: "rejected" })) };
    });
    vi.mocked(api.awsIssueReopen).mockImplementation(async (id) => {
      srv.issues.set(id, { ...srv.issues.get(id)!, state: "open", version: 98 });
      return { issue: srv.issues.get(id)! };
    });
    renderAwsPage(<AwsIssuesPage />, path, "/aws/issues");
    await waitFor(() => expect(listedIds().length).toBe(50), GUARD);
    for (let p = 1; p < page; p++) await next(srv);
    return srv;
  }
  const rejectTicked = async (title: string) => {
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${title}` }));
    fireEvent.click(screen.getByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
    fireEvent.change(dialog.querySelector("textarea") as HTMLTextAreaElement, { target: { value: "Known and accepted" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  };

  it("shows no bar over several quiet minutes, or after a failed read", { timeout: 60_000 }, async () => {
    const srv = await loaded("/aws/issues", 20, 2);
    await refresh(srv);
    await refresh(srv);
    vi.mocked(api.awsIssues).mockRejectedValueOnce(new ApiError(503, "unavailable"));
    await tick();
    await refresh(srv);
    expect(changedBar()).toBeNull();
  });

  it("shows no bar after the user's own bulk reject, on either tab", { timeout: 60_000 }, async () => {
    const srv = await loaded("/aws/issues", 20, 2);
    await rejectTicked(titleOf(60));
    // The write reads page 1 again: the new counts are the baseline.
    await waitFor(() => expect(listedIds()).not.toContain(idOf(60)), GUARD);
    await waitFor(() => expect(document.querySelector("[data-rejected-count]")?.textContent).toBe("21"));
    await refresh(srv);
    await refresh(srv);
    expect(changedBar()).toBeNull();
    // The Rejected tab starts on its page 1, read now, and keeps no stale baseline.
    fireEvent.click(screen.getByRole("tab", { name: /Rejected/ }));
    await waitFor(() => expect(listedIds()).toContain(idOf(60)), GUARD);
    await refresh(srv);
    await refresh(srv);
    expect(changedBar()).toBeNull();
  });

  it("on the Rejected tab, follows only the rejected count, and a reopen there resets it", { timeout: 60_000 }, async () => {
    const srv = await loaded("/aws/issues?tab=rejected", 120, 2);
    // An open issue resolving changes the open count, not this tab's list.
    srv.issues.delete(idOf(3));
    await refresh(srv);
    expect(changedBar()).toBeNull();
    // A rejected issue on a later, unseen page resolving changes the rejected count: the bar shows.
    srv.issues.delete(idOf(299));
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    // The user's reopen reads the shown page and page 1 again and clears the bar, and it does not come back.
    fireEvent.click(within(document.querySelector(`[data-issue="${idOf(250)}"]`) as HTMLElement).getByRole("button", { name: "Reopen" }));
    await waitFor(() => expect(changedBar()).toBeNull());
    await waitFor(() => expect(listedIds()).not.toContain(idOf(250)), GUARD);
    await refresh(srv);
    await refresh(srv);
    expect(changedBar()).toBeNull();
  });

  it("shows the bar for a new issue that sorts into a later page", { timeout: 60_000 }, async () => {
    const srv = await loaded("/aws/issues", 0, 3);
    // A new high issue that sorts inside page 3's range: page 1 is unchanged, the open and high counts move.
    const ref = srv.issues.get(idOf(120))!;
    srv.issues.set("iss-new", { ...ref, id: "iss-new", title: "iss-new", opened_at: new Date(Date.parse(ref.opened_at) + 30_000).toISOString() });
    await refresh(srv);
    await waitFor(() => expect(changedBar()).not.toBeNull());
    await showLatest(srv);
    const { ids } = await walkAll(srv);
    expect(ids.filter((id) => id === "iss-new")).toHaveLength(1);
    expect(ids).toHaveLength(301);
  });
});

describe("AWS Issues counts that are not known", () => {
  const page = () => renderAwsPage(<AwsIssuesPage />, "/aws/issues", "/aws/issues");
  const rejectedTab = () => document.querySelector("[data-rejected-count]")?.textContent;
  const number = (k: string) => document.querySelector(`[data-number="${k}"]`)?.textContent ?? "";

  it.each([
    ["the page's own count", { rejected_count: 12 }, { rejected_count: 99 }, "12"],
    ["the summary's count when the page has none", { rejected_count: undefined }, { rejected_count: 12 }, "12"],
    ["a known zero as 0", { rejected_count: 0 }, { rejected_count: 0 }, "0"],
    ["a large count with separators", { rejected_count: 1234 }, { rejected_count: 1234 }, "1,234"],
    ["a dash when neither says", { rejected_count: undefined }, { rejected_count: undefined }, "—"],
  ])("the Rejected tab shows %s", async (_, top, summary, want) => {
    const base = issuesPage();
    vi.mocked(api.awsIssues).mockResolvedValue({
      ...base,
      ...top,
      summary: { ...base.summary!, ...(summary as { rejected_count: number }) },
    });
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(rejectedTab()).toBe(want);
  });

  it("shows a count the server left null as a dash, never as zero, even when accounts were read", async () => {
    const base = issuesPage();
    vi.mocked(api.awsIssues).mockResolvedValue({
      ...base,
      summary: { ...base.summary!, open: null as unknown as number, critical: undefined as unknown as number, high: 2 },
    });
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(number("open")).toContain("—");
    expect(number("open")).not.toMatch(/\b0\b/);
    expect(number("critical")).toContain("—");
    expect(number("high")).toContain("2");
  });

  it("shows no count as alarming when no account was read, even if the server sent numbers", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(
      issuesPage({ summary: { open: 5, critical: 3, high: 2, worth_a_look: 0, accounts_read: 0, accounts_total: 4, rejected_count: 1 } }),
    );
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    for (const k of ["open", "critical", "high", "worth_a_look"]) expect(number(k)).toContain("—");
    expect(number("critical")).not.toContain("3");
    expect(number("accounts")).toContain("0/4");
  });
});
