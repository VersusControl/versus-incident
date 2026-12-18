// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { api, ApiError } from "@/lib/api";
import { copyText } from "@/lib/clipboard";
import { AwsIssuesPage } from "./AwsIssuesPage";
import { renderAwsPage } from "../shared/renderAwsPage";
import { DATA, PROD, issue, issuesPage, openIssues, rejectedIssues } from "./issuesFixtures";
import { openPageWarnings } from "@/test-utils/pageWarnings";
import { awsAccount, awsSettings } from "../awsFixtures";

const access = vi.hoisted(() => ({ permissions: null as string[] | null }));

vi.mock("@/lib/useEffectiveRole", () => ({
  useEffectiveRole: () => ({
    loading: false,
    session: { data: access.permissions === null ? undefined : { roles: ["custom"], permissions: access.permissions } },
  }),
}));

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: { ...actual.api, awsIssues: vi.fn(), awsIssuesReject: vi.fn(), awsIssueReopen: vi.fn(), awsSettings: vi.fn() },
  };
});

vi.mock("@/lib/clipboard", () => ({ copyText: vi.fn(async () => true) }));

vi.mock("@/components/TopBar", () => ({
  TopBar: ({ title, titleAside }: { title: string; titleAside?: React.ReactNode }) => (
    <>
      <h1>{title}</h1>
      {titleAside}
    </>
  ),
}));

beforeEach(() => {
  access.permissions = null;
  vi.mocked(api.awsSettings).mockRejectedValue(new ApiError(404, "not found"));
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  cleanup();
  vi.clearAllMocks();
});

const page = (path = "/aws/issues") => renderAwsPage(<AwsIssuesPage />, path, "/aws/issues");

/** An in-memory Storage for this browser's page size: the runner's own localStorage is not callable. */
function memoryStorage(): Storage {
  const m = new Map<string, string>();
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

function number(k: string): HTMLElement {
  const el = document.querySelector(`[data-number="${k}"]`);
  if (!el) throw new Error(`no number ${k}`);
  return el as HTMLElement;
}

describe("AWS Issues queue", () => {
  it("lists the Regions with issues, not Settings' Regions, and keeps a selected Region listed", async () => {
    Element.prototype.scrollIntoView = vi.fn();
    vi.mocked(api.awsSettings).mockResolvedValue(
      awsSettings({ accounts: [awsAccount({ account_id: PROD, regions: { selected: ["us-east-1", "eu-west-1"], enabled: 2, not_enabled: [] } })] }),
    );
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ regions: ["ap-south-1", "global"] }));
    page("/aws/issues?region=sa-east-1");
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    await waitFor(() => expect(api.awsSettings).toHaveBeenCalled());
    fireEvent.click(screen.getByRole("button", { name: /^Regions: / }));
    const list = await screen.findByRole("listbox");
    // "All" counts the listed Regions; "global" is a choice, never counted.
    expect(within(list).getAllByRole("option").map((o) => o.textContent)).toEqual(["2 regions", "ap-south-1 Mumbai", "sa-east-1 São Paulo", "Global"]);
    expect(list.textContent).not.toMatch(/[·•∙]| — |complete|partly unknown/);
  });

  it("labels the Region picker All, not 0 regions, before the first answer", async () => {
    vi.mocked(api.awsIssues).mockReturnValue(new Promise(() => {}));
    page();
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalled());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("labels the Region picker All, not 0 regions, when the queue fails to load", async () => {
    vi.mocked(api.awsIssues).mockRejectedValue(new ApiError(500, "boom"));
    page();
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalled());
    await waitFor(() => expect(document.querySelector("[data-loading]")).toBeNull());
    const picker = screen.getByRole("button", { name: /^Regions: / });
    expect(picker.textContent).toContain("All");
    expect(picker.textContent).not.toContain("0 regions");
  });

  it("shows the summary once, the warning line, the Open rows and the Rejected count", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(vi.mocked(api.awsIssues).mock.calls[0][0]).toEqual({ limit: 20, cursor: undefined });
    expect(number("open").textContent).toContain("7");
    expect(number("critical").textContent).toContain("1");
    expect(number("accounts").textContent).toContain("4/4");
    // The warning sits behind the top-bar icon, never as a line under the numbers.
    expect(document.querySelector("[data-summary-card] [data-warning-line]")).toBeNull();
    expect(openPageWarnings()?.querySelectorAll("[data-warning-line]")).toHaveLength(1);
    expect(screen.getByRole("tab", { name: /Rejected/ }).textContent).toContain("3");
    expect(screen.getByRole("tab", { name: "Open" }).getAttribute("aria-selected")).toBe("true");
    // The likely cause shows only when one was found.
    const rows = document.querySelectorAll("[data-issue]");
    expect(rows).toHaveLength(3);
    expect(rows[0].querySelector("[data-cause]")?.textContent).toContain("Runner image updated");
    expect(rows[2].querySelector("[data-cause]")?.textContent).toBe("");
    expect(rows[1].textContent).toContain("Acknowledged");
    expect(screen.getByRole("link", { name: "Attack sequence detected on cluster ci-eks" }).getAttribute("href")).toBe("/aws/issues/iss-crit");
  });

  it("never shows an unread count as zero", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(
      issuesPage({ summary: { open: 0, critical: 0, high: 0, worth_a_look: 0, accounts_read: 0, accounts_total: 4, rejected_count: 0 }, items: [] }),
    );
    page();
    await screen.findByText("Not assessed: no account was read");
    for (const k of ["open", "critical", "high", "worth_a_look"]) {
      expect(number(k).textContent).toContain("—");
      expect(number(k).textContent).not.toMatch(/\b0\b/);
    }
    expect(screen.queryByText("No open issues")).toBeNull();
  });

  it("pages with limit and cursor: Next shows only the next page, Previous goes back, no next_cursor is the last page", async () => {
    const [a, b, c] = openIssues();
    vi.mocked(api.awsIssues).mockImplementation(async (q) =>
      q?.cursor === "cur-2" ? issuesPage({ items: [c], total: 21 }) : issuesPage({ items: [a, b], next_cursor: "cur-2", total: 21 }),
    );
    page();
    await screen.findByText(a.title);
    expect(document.querySelectorAll("[data-issue]")).toHaveLength(2);
    expect(document.querySelector("[data-range]")?.textContent).toBe("1–2 of 21");
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(c.title);
    expect(vi.mocked(api.awsIssues).mock.calls[1][0]).toMatchObject({ limit: 20, cursor: "cur-2" });
    // Only page 2's rows, numbered after page 1's.
    expect(document.querySelectorAll("[data-issue]")).toHaveLength(1);
    expect(screen.queryByText(a.title)).toBeNull();
    expect(document.querySelector("[data-range]")?.textContent).toBe("21–21 of 21");
    expect(screen.getByRole("button", { name: "Next" }).getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    await screen.findByText(a.title);
    expect(document.querySelectorAll("[data-issue]")).toHaveLength(2);
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("true");
  });

  it("treats a page without next_cursor as the last one", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(screen.getByRole("button", { name: "Next" }).getAttribute("aria-disabled")).toBe("true");
    expect(api.awsIssues).toHaveBeenCalledTimes(1);
  });

  it("shows the range against the server's total for the whole filter, with a State filter or a search too", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ next_cursor: "cur-2", total: 7 }));
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(document.querySelector("[data-range]")?.textContent).toBe("1–3 of 7");
    cleanup();
    // The summary still counts every open issue; the total counts only what the filter lists.
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ next_cursor: "cur-2", total: 5 }));
    page("/aws/issues?state=acknowledged&q=cluster");
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(document.querySelector("[data-range]")?.textContent).toBe("1–3 of 5");
    expect(screen.getByRole("button", { name: "Next" }).getAttribute("aria-disabled")).toBe("false");
  });

  it("keeps focus on Next while the next page loads and on the last page", async () => {
    const [a, b, c] = openIssues();
    let release: () => void = () => {};
    const gate = new Promise<void>((r) => (release = r));
    vi.mocked(api.awsIssues).mockImplementation(async (q) => {
      if (q?.cursor === "cur-2") {
        await gate;
        return issuesPage({ items: [c], total: 3 });
      }
      return issuesPage({ items: [a, b], next_cursor: "cur-2", total: 3 });
    });
    page();
    await screen.findByText(a.title);
    const next = screen.getByRole("button", { name: "Next" }) as HTMLButtonElement;
    next.focus();
    fireEvent.click(next);
    // While page 2 loads the button says it is unavailable but stays focusable and focused.
    await waitFor(() => expect(next.getAttribute("aria-disabled")).toBe("true"));
    expect(next.disabled).toBe(false);
    expect(document.activeElement).toBe(next);
    // A second press while busy reads nothing more.
    fireEvent.click(next);
    release();
    await screen.findByText(c.title);
    const after = screen.getByRole("button", { name: "Next" }) as HTMLButtonElement;
    expect(after.getAttribute("aria-disabled")).toBe("true");
    expect(after.disabled).toBe(false);
    expect(document.activeElement).toBe(after);
    expect(vi.mocked(api.awsIssues).mock.calls.filter(([q]) => q?.cursor === "cur-2")).toHaveLength(1);
    // Previous on page 1 is a no-op, not a move.
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    expect(screen.getByText(a.title)).toBeTruthy();
  });

  it("remembers the page size in this browser, reads it next time, and starts again from page 1", async () => {
    vi.stubGlobal("localStorage", memoryStorage());
    // The page-size list scrolls its chosen option into view; the DOM here has no layout.
    Element.prototype.scrollIntoView = vi.fn();
    const [a, b, c] = openIssues();
    vi.mocked(api.awsIssues).mockImplementation(async (q) =>
      q?.cursor === "cur-2" ? issuesPage({ items: [c] }) : issuesPage({ items: [a, b], next_cursor: "cur-2" }),
    );
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(c.title);
    fireEvent.click(screen.getByRole("button", { name: "Rows per page" }));
    fireEvent.mouseDown(await screen.findByRole("option", { name: "50" }));
    await waitFor(() => expect(vi.mocked(api.awsIssues)).toHaveBeenLastCalledWith({ limit: 50, cursor: undefined }));
    await screen.findByText(a.title);
    expect(window.localStorage.getItem("versus.aws.issues.pageSize")).toBe("50");
    cleanup();
    vi.mocked(api.awsIssues).mockClear();
    page();
    await screen.findByText(a.title);
    expect(vi.mocked(api.awsIssues).mock.calls[0][0]).toEqual({ limit: 50, cursor: undefined });
  });

  it("hides the checkboxes and Reopen without the issues write permission", async () => {
    access.permissions = ["infrastructure:view"];
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    const { unmount } = page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(document.querySelectorAll("[data-select]")).toHaveLength(0);
    expect(screen.queryByRole("checkbox")).toBeNull();
    unmount();

    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: rejectedIssues() }));
    page("/aws/issues?tab=rejected");
    await screen.findByText("Bucket northwind-public-assets is public");
    expect(screen.queryByRole("button", { name: "Reopen" })).toBeNull();
  });

  it("shows the checkboxes with the issues write permission", async () => {
    access.permissions = ["infrastructure:view", "infrastructure:issues:write"];
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(document.querySelectorAll("[data-select]")).toHaveLength(3);
  });

  it("bulk rejects the ticked issues with one reason, refusing a short reason first", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    vi.mocked(api.awsIssuesReject).mockResolvedValue({ results: [{ id: "iss-crit", result: "rejected" }, { id: "iss-1", result: "rejected" }] });
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Attack sequence detected on cluster ci-eks" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Cluster API for prod-eks is open to the internet" }));
    const bar = document.querySelector("[data-bulk-bar]") as HTMLElement;
    expect(bar.textContent).toContain("2 selected");
    fireEvent.click(within(bar).getByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject 2 issues" });
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: "no" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    expect(within(dialog).getByText("Write at least 3 characters")).toBeTruthy();
    expect(api.awsIssuesReject).not.toHaveBeenCalled();
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: "  Old status site, shut down soon  " } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(api.awsIssuesReject).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.awsIssuesReject).mock.calls[0][0]).toEqual({ ids: ["iss-crit", "iss-1"], reason: "Old status site, shut down soon", review_on: undefined });
    await screen.findByText("2 issues rejected");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("lists Rejected rows with where, who, when, the shortened reason as text, the review date and Reopen", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: rejectedIssues() }));
    vi.mocked(api.awsIssueReopen).mockResolvedValue({ issue: issue({ id: "iss-rej-2" }) });
    page("/aws/issues?tab=rejected");
    await screen.findByText("Bucket northwind-public-assets is public");
    expect(api.awsIssues).toHaveBeenCalledWith(expect.objectContaining({ state: "rejected" }));
    const rows = document.querySelectorAll("[data-rejected]");
    const parts = (el: Element | null) => Array.from(el?.querySelectorAll("[data-meta] > *") ?? []).map((e) => e.textContent ?? "");
    expect(parts(rows[0].querySelector("[data-rejected-line]"))).toEqual([
      "111122223333",
      "bucket northwind-public-assets",
      "rejected by admin@local",
      "2026-11-18",
      "Static website assets, public on purpose",
    ]);
    const second = rows[1] as HTMLElement;
    const line = parts(second.querySelector("[data-rejected-line]"));
    expect(line.slice(0, 5)).toEqual([DATA, "eu-west-1", "cluster prod-eks", "rejected by admin@local", "2026-11-21"]);
    expect(line[5].startsWith("<b>Access</b> limited")).toBe(true);
    expect(line[5].endsWith("…")).toBe(true);
    // The reason is user text: markup in it is shown, never rendered.
    expect(second.querySelector("b")).toBeNull();
    expect(second.querySelector("[data-review-on]")?.textContent).toBe("Review on 2027-01-15");
    expect(rows[0].querySelector("[data-review-on]")).toBeNull();
    // No bulk checkboxes on the Rejected tab.
    expect(document.querySelectorAll("[data-select]")).toHaveLength(0);
    fireEvent.click(within(second).getByRole("button", { name: "Reopen" }));
    await waitFor(() => expect(api.awsIssueReopen).toHaveBeenCalledWith("iss-rej-2"));
  });

  it("opens an issue from an old ?id= link on its own page", async () => {
    page("/aws/issues?id=iss-9");
    await waitFor(() => expect(screen.getByTestId("location").textContent).toBe("/aws/issues/iss-9"));
    expect(api.awsIssues).not.toHaveBeenCalled();
  });

  it("sends the filters to the server and to the PDF export", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    page("/aws/issues?kind=security&severity=high&account=111122223333&tier=act_now");
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    expect(api.awsIssues).toHaveBeenCalledWith(
      expect.objectContaining({ kind: "security", severity: "high", account: "111122223333", tier: "act_now", limit: 20 }),
    );
    fireEvent.click(screen.getByRole("button", { name: "Export" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "PDF" }));
    const href = String(open.mock.calls[0][0]);
    expect(href.startsWith("/aws/issues/report?")).toBe(true);
    const qs = new URLSearchParams(href.split("?")[1]);
    expect(Object.fromEntries(qs)).toEqual({ account: "111122223333", kind: "security", severity: "high", tier: "act_now", print: "1" });
    open.mockRestore();
  });

  it("searches on the server once typing stops, from page 1, and exports the same search", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    const open = vi.spyOn(window, "open").mockReturnValue(null);
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    const box = screen.getByRole("searchbox", { name: "Search issues" });
    fireEvent.change(box, { target: { value: "check" } });
    fireEvent.change(box, { target: { value: "checkout" } });
    await waitFor(() => expect(screen.getByTestId("location").textContent).toBe("/aws/issues?q=checkout"));
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalledTimes(2));
    // The pause after typing sends one search, not one per keystroke.
    expect(vi.mocked(api.awsIssues).mock.calls[1][0]).toEqual({ q: "checkout", limit: 20, cursor: undefined });
    fireEvent.click(screen.getByRole("button", { name: "Export" }));
    fireEvent.click(screen.getByRole("menuitem", { name: "PDF" }));
    expect(String(open.mock.calls[0][0])).toBe("/aws/issues/report?q=checkout&print=1");
    open.mockRestore();
  });

  it("keeps the shown rows and says so inline when the next page fails", async () => {
    const [a, b] = openIssues();
    vi.mocked(api.awsIssues).mockImplementation(async (q) => {
      if (q?.cursor) throw new ApiError(500, "boom");
      return issuesPage({ items: [a, b], next_cursor: "cur-2" });
    });
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${a.title}` }));
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await waitFor(() => expect(document.querySelector("[data-next-error]")).not.toBeNull());
    // Still page 1, with its rows and ticks, and no page-wide error.
    expect(document.querySelectorAll("[data-issue]")).toHaveLength(2);
    expect(document.querySelector("[data-bulk-bar]")?.textContent).toContain("1 selected");
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("true");
    expect(screen.queryByText(/Couldn't load AWS Issues/)).toBeNull();
  });

  it("starts again from page 1 without a word when the server refuses a cursor", async () => {
    const [a, b, c] = openIssues();
    let refused = false;
    vi.mocked(api.awsIssues).mockImplementation(async (q) => {
      if (q?.cursor) {
        refused = true;
        throw new ApiError(400, "bad cursor", { error: "cursor must be a next_cursor this list returned", code: "invalid_cursor" });
      }
      return refused ? issuesPage({ items: [a, b, c], next_cursor: null }) : issuesPage({ items: [a, b], next_cursor: "cur-old" });
    });
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(c.title);
    expect(vi.mocked(api.awsIssues).mock.lastCall?.[0]).toEqual({ limit: 20, cursor: undefined });
    expect(document.querySelector("[data-next-error]")).toBeNull();
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("true");
  });

  it("on page 1, the minute's refresh replaces the rows in place and shows no bar", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const [a, b, c] = openIssues();
    vi.mocked(api.awsIssues)
      .mockResolvedValueOnce(issuesPage({ items: [a, b] }))
      .mockResolvedValueOnce(issuesPage({ items: [c, a] }));
    page();
    await screen.findByText(b.title);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    await screen.findByText(c.title);
    expect(screen.queryByText(b.title)).toBeNull();
    expect(vi.mocked(api.awsIssues).mock.calls[1][0]).toEqual({ limit: 20, cursor: undefined });
    expect(document.querySelector("[data-list-changed]")).toBeNull();
  });

  it("on page 2, the minute's refresh updates the counts, changes no row, and offers Show latest", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const [a, b, c] = openIssues();
    vi.mocked(api.awsIssues)
      .mockResolvedValueOnce(issuesPage({ items: [a, b], next_cursor: "cur-2" }))
      .mockResolvedValueOnce(issuesPage({ items: [c] }))
      .mockResolvedValueOnce(
        issuesPage({ items: [a], next_cursor: "cur-2", summary: { open: 8, critical: 1, high: 2, worth_a_look: 5, accounts_read: 4, accounts_total: 4, rejected_count: 3 } }),
      )
      .mockResolvedValueOnce(issuesPage({ items: [a], next_cursor: null }));
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(c.title);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    await waitFor(() => expect(number("open").textContent).toContain("8"));
    expect(vi.mocked(api.awsIssues).mock.calls[2][0]).toEqual({ limit: 20 });
    // No row moved: page 2's row is still the one listed, and page 2 was not read again.
    expect(document.querySelectorAll("[data-issue]")).toHaveLength(1);
    expect(screen.getByText(c.title)).toBeTruthy();
    expect(api.awsIssues).toHaveBeenCalledTimes(3);
    const bar = document.querySelector("[data-list-changed]") as HTMLElement;
    expect(bar.textContent).toContain("The list has changed.");
    fireEvent.click(within(bar).getByRole("button", { name: "Show latest" }));
    // Back on page 1 with its latest read, read once more behind it.
    await screen.findByText(a.title);
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalledTimes(4));
    expect(vi.mocked(api.awsIssues).mock.calls[3][0]).toEqual({ limit: 20, cursor: undefined });
    expect(document.querySelectorAll("[data-issue]")).toHaveLength(1);
    expect(document.querySelector("[data-list-changed]")).toBeNull();
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("true");
  });

  it("on page 2, the reader's own write never raises the changed bar, even with a minute's read in flight", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const [r1, r2] = rejectedIssues();
    const r3 = { ...r2, id: "iss-rej-3", title: "Third rejected issue" };
    let releaseMinute: () => void = () => {};
    const minute = new Promise<void>((r) => (releaseMinute = r));
    let heads = 0;
    vi.mocked(api.awsIssues).mockImplementation(async (q) => {
      if (q?.cursor === "cur-2") return issuesPage({ items: [r3], total: 3 });
      heads += 1;
      if (heads === 1) return issuesPage({ items: [r1, r2], next_cursor: "cur-2", total: 3 });
      // The minute's read started before the write answers after it, with page 1 as the write left it.
      if (heads === 2) await minute;
      return issuesPage({ items: [r1], next_cursor: "cur-2", total: 2, rejected_count: 2 });
    });
    vi.mocked(api.awsIssueReopen).mockResolvedValue({ issue: issue({ id: r3.id }) });
    page("/aws/issues?tab=rejected");
    await screen.findByText(r1.title);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(r3.title);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    await waitFor(() => expect(heads).toBe(2));
    fireEvent.click(within(document.querySelector("[data-rejected]") as HTMLElement).getByRole("button", { name: "Reopen" }));
    await waitFor(() => expect(api.awsIssueReopen).toHaveBeenCalledWith(r3.id));
    await waitFor(() => expect(heads).toBeGreaterThanOrEqual(3));
    await act(async () => {
      releaseMinute();
      await minute;
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(document.querySelector("[data-list-changed]")).toBeNull();
    // The next minute reads page 1 as the write left it: still no bar.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    await waitFor(() => expect(heads).toBeGreaterThanOrEqual(4));
    expect(document.querySelector("[data-list-changed]")).toBeNull();
  });

  it("on page 2, shows no bar when page 1 lists the same rows at the same versions", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const [a, b, c] = openIssues();
    vi.mocked(api.awsIssues)
      .mockResolvedValueOnce(issuesPage({ items: [a, b], next_cursor: "cur-2" }))
      .mockResolvedValueOnce(issuesPage({ items: [c] }))
      .mockResolvedValueOnce(issuesPage({ items: [a, b], next_cursor: "cur-2" }))
      .mockResolvedValueOnce(issuesPage({ items: [a, { ...b, version: b.version + 1 }], next_cursor: "cur-2" }));
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(c.title);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalledTimes(3));
    expect(document.querySelector("[data-list-changed]")).toBeNull();
    // A new version of a page 1 row is a change.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    await waitFor(() => expect(document.querySelector("[data-list-changed]")).not.toBeNull());
  });

  it("bulk rejects only ticked rows still listed", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const [a, , c] = openIssues();
    vi.mocked(api.awsIssues).mockResolvedValueOnce(issuesPage()).mockResolvedValueOnce(issuesPage({ items: [a] }));
    vi.mocked(api.awsIssuesReject).mockResolvedValue({ results: [{ id: a.id, result: "rejected" }] });
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${a.title}` }));
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${c.title}` }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    await waitFor(() => expect(screen.queryByText(c.title)).toBeNull());
    const bar = document.querySelector("[data-bulk-bar]") as HTMLElement;
    expect(bar.textContent).toContain("1 selected");
    fireEvent.click(within(bar).getByRole("button", { name: "Reject…" }));
    const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: "Known and accepted" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(api.awsIssuesReject).toHaveBeenCalledTimes(1));
    expect(vi.mocked(api.awsIssuesReject).mock.calls[0][0].ids).toEqual([a.id]);
  });

  it("clears the ticks and starts at page 1 when the filters or the tab change", async () => {
    const [a] = openIssues();
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("checkbox", { name: `Select ${a.title}` }));
    expect(document.querySelector("[data-bulk-bar]")).not.toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Security" }));
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalledWith({ kind: "security", limit: 20, cursor: undefined }));
    expect(document.querySelector("[data-bulk-bar]")).toBeNull();
    // Back to the first filters: the ticks do not come back.
    fireEvent.click(await screen.findByRole("button", { name: "All", pressed: false }));
    await screen.findByText(a.title);
    expect(document.querySelector("[data-bulk-bar]")).toBeNull();

    fireEvent.click(await screen.findByRole("checkbox", { name: `Select ${a.title}` }));
    fireEvent.click(screen.getByRole("tab", { name: /Rejected/ }));
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalledWith({ state: "rejected", limit: 20, cursor: undefined }));
    fireEvent.click(await screen.findByRole("tab", { name: "Open" }));
    await screen.findByText(a.title);
    expect(document.querySelector("[data-bulk-bar]")).toBeNull();
    expect(screen.getByRole("checkbox", { name: `Select ${a.title}` })).toHaveProperty("checked", false);
  });

  it.each([
    ["a filter", () => fireEvent.click(screen.getByRole("button", { name: "Security" })), { kind: "security" }],
    ["the tab", () => fireEvent.click(screen.getByRole("tab", { name: /Rejected/ })), { state: "rejected" }],
    ["the search", () => fireEvent.change(screen.getByRole("searchbox", { name: "Search issues" }), { target: { value: "bucket" } }), { q: "bucket" }],
  ])("goes back to page 1 when %s changes on a later page", async (_, change, query) => {
    const [a, b, c] = openIssues();
    vi.mocked(api.awsIssues).mockImplementation(async (q) =>
      q?.cursor === "cur-2" ? issuesPage({ items: [c] }) : issuesPage({ items: [a, b], next_cursor: "cur-2" }),
    );
    page();
    await screen.findByText(a.title);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await screen.findByText(c.title);
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("false");
    change();
    await waitFor(() => expect(api.awsIssues).toHaveBeenLastCalledWith({ ...query, limit: 20, cursor: undefined }));
    await screen.findByText(a.title);
    expect(screen.getByRole("button", { name: "Previous" }).getAttribute("aria-disabled")).toBe("true");
    expect(document.querySelector("[data-range]")?.textContent).toMatch(/^1–2/);
  });

  it("disables Reject above 200 ticked issues", async () => {
    const many = Array.from({ length: 201 }, (_, i) => issue({ id: `iss-${i}`, title: `Issue ${i}` }));
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: many }));
    page();
    await screen.findByText("Issue 200");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all listed issues" }));
    const bar = document.querySelector("[data-bulk-bar]") as HTMLElement;
    expect(bar.textContent).toContain("201 selected");
    expect(within(bar).getByRole("button", { name: "Reject…" })).toHaveProperty("disabled", true);
    expect(bar.textContent).toContain("Reject at most 200 at a time");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select Issue 0" }));
    expect(within(bar).getByRole("button", { name: "Reject…" })).toHaveProperty("disabled", false);
  });

  it("reads the list again when a reopen is refused because the issue changed", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: rejectedIssues() }));
    vi.mocked(api.awsIssueReopen).mockRejectedValue(new ApiError(409, "not rejected", { error: "the issue is not rejected", code: "not_rejected" }));
    page("/aws/issues?tab=rejected");
    await screen.findByText("Bucket northwind-public-assets is public");
    fireEvent.click(screen.getAllByRole("button", { name: "Reopen" })[0]);
    await waitFor(() => expect(api.awsIssues).toHaveBeenCalledTimes(2));
  });

  describe("rule notes in the not-assessed area", () => {
    const CI = "3 CI roles use an unrecognised OIDC provider and are not judged";
    const area = () => document.querySelector("[data-not-assessed]") as HTMLElement | null;

    it("shows each note as a quiet line with the account and the rule in words, and nothing to add or copy", async () => {
      vi.mocked(api.awsIssues).mockResolvedValue(
        issuesPage({
          not_assessed: [
            {
              account: DATA,
              not_assessed: [{ rule: "public-bucket", missing: ["the S3 buckets"], add: ["s3:GetBucketPolicyStatus"] }],
              notes: [{ rule: "ci-trust-unpinned", note: CI }],
            },
          ],
        }),
      );
      page();
      await screen.findByRole("heading", { name: "Not assessed" });
      const note = area()?.querySelector('[data-rule-note="ci-trust-unpinned"]') as HTMLElement;
      expect(note.textContent).toBe(`${DATA}: CI trust not pinned to a repository. ${CI}`);
      expect(note.querySelector("button")).toBeNull();
      expect(note.textContent).not.toMatch(/add this permission/i);
      // The permission row keeps its own Copy; the note adds none.
      expect(area()?.querySelectorAll("[data-copy-add]")).toHaveLength(1);
      expect(area()?.querySelectorAll("[data-add]")).toHaveLength(1);
    });

    it("shows the notes of an account that has no rows, empty or null", async () => {
      vi.mocked(api.awsIssues).mockResolvedValue(
        issuesPage({
          not_assessed: [
            { account: PROD, not_assessed: [], notes: [{ rule: "ci-trust-unpinned", note: CI }] },
            { account: DATA, not_assessed: null, notes: [{ rule: "brand-new-rule", note: "<b>2</b> items not judged" }] },
          ],
        }),
      );
      page();
      await screen.findByRole("heading", { name: "Not assessed" });
      expect(area()?.querySelectorAll("[data-not-assessed-row]")).toHaveLength(0);
      const notes = [...(area()?.querySelectorAll("[data-rule-note]") ?? [])].map((n) => n.textContent);
      expect(notes).toEqual([`${PROD}: CI trust not pinned to a repository. ${CI}`, `${DATA}: Brand new rule. <b>2</b> items not judged`]);
      // Note text is plain text: markup is shown, never rendered.
      expect(area()?.querySelector("b")).toBeNull();
      expect(area()?.querySelector("[data-not-assessed-panel] button")).toBeNull();
      expect(area()?.querySelector("[data-not-assessed-summary]")?.textContent).toContain("2 notes");
    });

    it("changes nothing when notes are absent or empty", async () => {
      for (const notes of [undefined, []]) {
        vi.mocked(api.awsIssues).mockResolvedValue(
          issuesPage({ not_assessed: [{ account: DATA, not_assessed: [{ rule: "public-bucket", missing: ["the S3 buckets"] }], ...(notes ? { notes } : {}) }] }),
        );
        const { unmount } = page();
        await screen.findByRole("heading", { name: "Not assessed" });
        expect(document.querySelector("[data-rule-notes]")).toBeNull();
        expect(area()?.querySelectorAll("[data-not-assessed-row]")).toHaveLength(1);
        unmount();
      }
      // No rows and no notes: no area at all.
      vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ not_assessed: [{ account: DATA, not_assessed: [], notes: [] }] }));
      page();
      await screen.findByText("Attack sequence detected on cluster ci-eks");
      expect(area()).toBeNull();
    });
  });

  it("lists an IAM gap once per account with its Regions, the server's fix, and actions that wrap at their parts", async () => {
    const KEY = ["iam:GenerateCredentialReport"];
    const SERVER_FIX =
      "turn on optional data credential report (it needs iam:GenerateCredentialReport from the optional policy), or run aws iam generate-credential-report";
    vi.mocked(api.awsIssues).mockResolvedValue(
      issuesPage({
        not_assessed: [
          {
            account: DATA,
            not_assessed: [
              { rule: "access-key-old-in-use", missing: ["the IAM credential report"], add: KEY, fix: SERVER_FIX },
              { rule: "access-key-old-in-use", region: "eu-west-1", missing: ["the IAM credential report in eu-west-1"], add: KEY, fix: SERVER_FIX },
              { rule: "function-url-no-auth", region: "us-east-1", missing: ["the function URL settings in us-east-1"], add: ["lambda:ListFunctionUrlConfigs"] },
              { rule: "function-url-no-auth", region: "eu-west-1", missing: ["the function URL settings in eu-west-1"], add: ["lambda:ListFunctionUrlConfigs"] },
            ],
          },
        ],
      }),
    );
    page();
    const section = (await screen.findByRole("heading", { name: "Not assessed" })).closest("section") as HTMLElement;
    const rows = [...section.querySelectorAll("[data-not-assessed-row]")] as HTMLElement[];
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain(`${DATA}: Old access key still in use, needs the IAM credential report`);
    // The server's fix, as it sent it, with the first letter raised.
    expect(rows[0].querySelector("[data-fix]")?.textContent).toBe(`T${SERVER_FIX.slice(1)}`);
    expect(rows[0].querySelector("[data-add]")).toBeNull();
    expect(rows[1].textContent).toContain(`${DATA}eu-west-1, us-east-1: Function URL without auth, needs the function URL settings`);
    // Account and Regions are set apart by space, not a dot.
    expect(rows[1].querySelector(".ml-3 [data-region]")).not.toBeNull();
    // Each Region is one unit that never wraps inside its name; the list wraps only after a comma.
    const regions = [...rows[1].querySelectorAll("[data-region]")] as HTMLElement[];
    expect(regions.map((r) => r.textContent)).toEqual(["eu-west-1", "us-east-1"]);
    for (const r of regions) expect(r.className).toContain("whitespace-nowrap");
    expect(rows[0].querySelectorAll("[data-region]")).toHaveLength(0);
    const action = rows[1].querySelector("[data-add]") as HTMLElement;
    expect(action.textContent).toBe("lambda:ListFunctionUrlConfigs");
    // Break points after ":" and between the camel-case words, never inside one.
    expect(action.querySelectorAll("wbr")).toHaveLength(4);
    expect(action.className).not.toContain("break-all");
  });

  it("stacks the review date and Reopen under the title of a rejected row, so the title keeps its row on a phone", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: rejectedIssues() }));
    page("/aws/issues?tab=rejected");
    await screen.findByText("Cluster API for data-eks is open to the internet");
    const row = document.querySelector('[data-issue="iss-rej-2"]') as HTMLElement;
    const titleRow = row.querySelector("[data-title-row]") as HTMLElement;
    expect(titleRow.className).toContain("basis-full");
    expect(titleRow.className).toContain("sm:basis-0");
    expect(titleRow.querySelector("[data-rejected-line]")).not.toBeNull();
    expect(titleRow.querySelector("[data-review-on], [data-reopen]")).toBeNull();
    const actions = row.querySelector("[data-row-actions]") as HTMLElement;
    expect(actions.querySelector("[data-review-on]")?.textContent).toBe("Review on 2027-01-15");
    expect(actions.querySelector("[data-reopen]")).not.toBeNull();
  });

  it("says an administrator rejected it when the actor is the open-source gateway caller", async () => {
    const [first] = rejectedIssues();
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: [{ ...first, rejection: { ...first.rejection!, by: "gateway" } }] }));
    page("/aws/issues?tab=rejected");
    await screen.findByText(first.title);
    const line = document.querySelector("[data-rejected-line]")?.textContent ?? "";
    expect(line).toContain("rejected by an administrator");
    expect(line).not.toContain("gateway");
  });

  it("gives an empty likely-cause cell no row on a phone", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage());
    page();
    await screen.findByText("Attack sequence detected on cluster ci-eks");
    const cells = [...document.querySelectorAll("[data-issue] [data-cause]")];
    expect(cells[0].className).not.toContain("hidden");
    expect(cells[2].className).toContain("hidden");
    expect(cells[2].className).toContain("sm:block");
  });

  it("lists an exposure issue like any security issue", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(
      issuesPage({
        items: [issue({ id: "iss-exp", rule: "public-share", kind: "security", severity: "high", title: "Snapshot snap-0abc is shared with everyone", where: "snapshot snap-0abc" })],
      }),
    );
    page("/aws/issues?kind=security");
    await screen.findByText("Snapshot snap-0abc is shared with everyone");
    const row = document.querySelector('[data-issue="iss-exp"]') as HTMLElement;
    expect(row.querySelector("[data-severity]")?.textContent).toBe("High");
    expect(row.textContent).toContain("snapshot snap-0abc");
  });

  it("uses the server's place words and account name", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: [issue({ where: "group checkout", account_name: "prod" })] }));
    page();
    await screen.findByText("Cluster API for prod-eks is open to the internet");
    expect([...(document.querySelector("[data-issue] [data-where]")?.querySelectorAll("[data-meta] > *") ?? [])].map((e) => e.textContent)).toEqual(["prod", "eu-west-1", "group checkout"]);
  });

  it("lists what could not be assessed, never as clear", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(
      issuesPage({
        not_assessed: [
          { account: DATA, not_assessed: [{ rule: "public_bucket", missing: ["the bucket policies"], add: ["s3:GetBucketPolicyStatus"] }] },
          { account: DATA, not_assessed: [{ rule: "cluster_insight", region: "eu-west-1", missing: ["the EKS cluster insights in eu-west-1"] }] },
          { account: PROD, not_assessed: [{ rule: "role-trusts-unknown-account", missing: ["the account labels"] }] },
        ],
      }),
    );
    page();
    const card = await screen.findByRole("heading", { name: "Not assessed" });
    const section = card.closest("section") as HTMLElement;
    // Collapsed to one line until asked for.
    const toggle = within(section).getByRole("button", { name: "Show" });
    expect(section.querySelector("[data-not-assessed-summary]")?.textContent).toContain("3 checks not assessed");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect((section.querySelector("[data-not-assessed-panel]") as HTMLElement).hidden).toBe(true);
    expect(within(section).queryByRole("button", { name: "Copy the permission for Public bucket" })).toBeNull();
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(toggle.textContent).toBe("Hide");
    expect((section.querySelector("[data-not-assessed-panel]") as HTMLElement).hidden).toBe(false);
    expect(section.textContent).toContain("Public bucket, needs the bucket policies");
    // The Region is named once, beside the account, not again in the input's words.
    expect(section.textContent).toContain(`${DATA}eu-west-1: Cluster insight, needs the EKS cluster insights`);
    expect(section.textContent).toContain("Role trusting an unknown account, needs the account labels");
    expect(section.querySelector("[data-add]")?.textContent).toBe("s3:GetBucketPolicyStatus");
    fireEvent.click(within(section).getByRole("button", { name: "Copy the permission for Public bucket" }));
    await waitFor(() =>
      expect(copyText).toHaveBeenCalledWith(JSON.stringify({ Effect: "Allow", Action: "s3:GetBucketPolicyStatus", Resource: "*" }, null, 2)),
    );
  });
});

describe("AWS Issues: no dot separators", () => {
  it("lays out the place, rejected and not-assessed lines as separate parts with no dot", async () => {
    vi.mocked(api.awsIssues).mockResolvedValue(
      issuesPage({
        items: [issue({ account: DATA, region: "eu-south-2", where: "stack ingest-trial", since_known: true, since: "2026-11-26T13:02:00Z" })],
        not_assessed: [
          {
            account: DATA,
            not_assessed: [{ rule: "cluster_insight", region: "eu-west-1", missing: ["the EKS cluster insights in eu-west-1"] }],
            notes: [{ rule: "brand-new-rule", note: "2 items not judged" }],
          },
        ],
      }),
    );
    page();
    await screen.findByRole("heading", { name: "Not assessed" });
    fireEvent.click(screen.getByRole("button", { name: "Show" }));
    const where = document.querySelector("[data-where]") as HTMLElement;
    expect(Array.from(where.querySelectorAll("[data-meta] > *")).map((e) => e.textContent).slice(0, 3)).toEqual([DATA, "eu-south-2", "stack ingest-trial"]);
    expect(document.body.textContent).not.toMatch(/[·•∙]/);
    cleanup();
    vi.mocked(api.awsIssues).mockResolvedValue(issuesPage({ items: rejectedIssues() }));
    page("/aws/issues?tab=rejected");
    await screen.findByText("Bucket northwind-public-assets is public");
    expect(document.body.textContent).not.toMatch(/[·•∙]/);
  });
});

