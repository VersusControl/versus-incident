// @vitest-environment jsdom
import { describe, it, expect, afterEach, beforeEach, vi } from "vitest";
import {
  render,
  screen,
  cleanup,
  fireEvent,
  waitFor,
  within,
} from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, useLocation } from "react-router-dom";
import { ToastProvider } from "@/components/Toast";
import { PatternsPage } from "./PatternsPage";
import {
  api,
  type Pattern,
  type SeasonalBucket,
} from "@/lib/api";

// The logs LIST endpoint strips `samples` and (on the Postgres backend) can
// carry a leaner baseline set than the full record. These pin that opening the
// peek FETCHES the pattern DETAIL (the same read the full page uses) and
// renders the complete baselines — incl. the hour-of-day grid — and the
// redacted sample example from THAT detail, not the thin list row.
//
// The deployment / license probes answer 403 (community / OSS) so the
// licensed-admin bulk column stays absent and each row shows exactly one
// unambiguous "View details" eye.
vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      listPatterns: vi.fn(),
      listPatternsIndex: vi.fn(),
      getPattern: vi.fn(),
      listBaselines: vi
        .fn()
        .mockRejectedValue(new actual.ApiError(403, "community")),
      listServiceOverrides: vi.fn().mockResolvedValue([]),
      getAgentConfig: vi
        .fn()
        .mockRejectedValue(new actual.ApiError(401, "unauthorized")),
      getSSODeployment: vi
        .fn()
        .mockRejectedValue(new actual.ApiError(403, "community")),
    },
  };
});

afterEach(cleanup);

function seasonalOneWarmedHour(): SeasonalBucket[] {
  return Array.from({ length: 24 }, (_, h) =>
    h === 0
      ? { mean: 7.5, variance: 0.25, count: 4 }
      : { mean: 0, variance: 0, count: 0 },
  );
}

// listRow is what the LIST endpoint returns: NO samples, and no seasonal /
// cumulative baselines (the leaner Postgres list shape).
function listRow(overrides: Partial<Pattern> = {}): Pattern {
  return {
    id: "p-checkout-1",
    template: "payment <*> failed",
    first_seen: new Date().toISOString(),
    last_seen: new Date().toISOString(),
    count: 1200,
    baseline_frequency: 1.3,
    verdict: "",
    rule_name: "checkout",
    source: "logs",
    service: "checkout",
    readiness: { ready: false, seen: 40, needed: 100, rate_per_min: 2 },
    ...overrides,
  };
}

// detail is the DETAIL read: full baselines + the redacted sample ring.
function detail(overrides: Partial<Pattern> = {}): Pattern {
  return {
    ...listRow(),
    baseline_variance: 0.25,
    baseline_avg: 1.1,
    seasonal: seasonalOneWarmedHour(),
    samples: ["payment 8471 failed", "payment 22 failed"],
    ...overrides,
  };
}

function renderPage(path = "/agent/logs") {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <MemoryRouter
          initialEntries={[path]}
          future={{ v7_startTransition: true, v7_relativeSplatPath: true }}
        >
          <LocationProbe />
          <PatternsPage />
        </MemoryRouter>
      </ToastProvider>
    </QueryClientProvider>,
  );
}

function LocationProbe() {
  const location = useLocation();
  return <div data-testid="search">{location.search}</div>;
}

async function openPeek(): Promise<HTMLElement> {
  const eye = await screen.findByTitle("View details");
  fireEvent.click(eye);
  return screen.getByRole("dialog", { name: "Details panel" });
}

describe("PatternsPage peek — fetches the pattern DETAIL", () => {
  beforeEach(() => {
    vi.mocked(api.listServiceOverrides).mockResolvedValue([]);
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [listRow()],
      total: 1,
      next_offset: null,
    });
    vi.mocked(api.getPattern).mockResolvedValue(detail());
  });

  it("calls getPattern for the opened row (same read as the full page)", async () => {
    renderPage();
    await openPeek();
    expect(api.getPattern).toHaveBeenCalledWith("p-checkout-1");
    expect(screen.getAllByText("1,200").length).toBeGreaterThan(1);
  });

  it("renders the redacted sample example from the fetched detail", async () => {
    renderPage();
    const panel = await openPeek();
    // The list row carries NO samples — the example can only come from detail.
    expect(await within(panel).findByText("payment 22 failed")).toBeTruthy();
    expect(within(panel).getByText("Example log line")).toBeTruthy();
    expect(
      within(panel).queryByText("No example captured yet"),
    ).toBeNull();
  });

  it("renders the detail's baselines incl. the warmed hour-of-day cell", async () => {
    renderPage();
    const panel = await openPeek();
    // seasonal[0] warmed to 7.5/s — only present on the detail read.
    expect(await within(panel).findByText("7.5")).toBeTruthy();
    // The cumulative-mean baseline is likewise a detail-only number.
    expect(within(panel).getByText(/≈ 1\.1\/s/)).toBeTruthy();
  });

  it("wraps the pattern template instead of scrolling it sideways", async () => {
    renderPage();
    const panel = await openPeek();
    const pre = within(panel).getByText("payment <*> failed");
    expect(pre.tagName).toBe("PRE");
    // The whole template is visible — it wraps rather than scrolling left/right.
    expect(pre.className).toContain("whitespace-pre-wrap");
    expect(pre.className).toContain("break-words");
    expect(pre.className).not.toContain("overflow-auto");
  });
});

// The Logs Verdict cell renders a learning hint next to the "Still learning"
// pill: "Seen 40 of 100 times", with what happens at 100 on hover. The server always ships a
// positive `needed` (a non-positive auto_promote_after is normalized to the
// default upstream), so the cell always has a count target to render against.
describe("PatternsPage — Verdict cell learning hint", () => {
  beforeEach(() => {
    vi.mocked(api.listServiceOverrides).mockResolvedValue([]);
    vi.mocked(api.getPattern).mockResolvedValue(detail());
  });

  it("shows the seen/needed progress meter when a count target exists", async () => {
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [
        listRow({
          readiness: { ready: false, seen: 40, needed: 100, rate_per_min: 2 },
        }),
      ],
      total: 1,
      next_offset: null,
    });
    renderPage();
    const row = await screen.findByText("payment <*> failed");
    const cell = row.closest("tr")!;
    const seen = within(cell).getByText("Seen 40 of 100 times");
    expect(within(cell).getByText("Still learning")).toBeTruthy();
    expect(screen.getByRole("tab", { name: /Still learning/ })).toBeTruthy();
    expect(seen.closest("[title]")?.getAttribute("title")).toBe("After 100 matching log lines, the agent counts this pattern as normal and marks it Known. From then on, only a surge can raise an alert.");
  });
});

// The Patterns list is served as bounded pages (a cheap total + one page), not
// the whole catalog. These pin the paged wiring: the whole-set total drives the
// header, and a server-advertised next page surfaces a "Load more" control that
// pulls the following page on demand.
describe("PatternsPage — empty catalog", () => {
  beforeEach(() => {
    vi.mocked(api.listServiceOverrides).mockResolvedValue([]);
    vi.mocked(api.listPatternsIndex).mockResolvedValue({ patterns: [], total: 0, next_offset: null });
  });

  it("names the configured learning pattern instead of saying logs are being catalogued", async () => {
    vi.mocked(api.getAgentConfig).mockResolvedValueOnce({
      regex: { default_pattern: "(?i).*error.*", rules: [] },
    } as unknown as Awaited<ReturnType<typeof api.getAgentConfig>>);
    renderPage();
    expect(await screen.findByText("No patterns learned yet")).toBeTruthy();
    expect(
      await screen.findByText(/learns only log lines that match the log line filter \(\?i\)\.\*error\.\*; other lines are read and skipped/),
    ).toBeTruthy();
    expect(screen.queryByText(/builds the catalog as logs flow in/)).toBeNull();
  });

  it("still explains the skip when the agent config cannot be read", async () => {
    renderPage();
    expect(
      await screen.findByText(/learns only log lines that match the log line filter in Agent settings/),
    ).toBeTruthy();
  });
});

describe("PatternsPage — server-side paging", () => {
  beforeEach(() => {
    vi.mocked(api.listServiceOverrides).mockResolvedValue([]);
    vi.mocked(api.getPattern).mockResolvedValue(detail());
  });

  it("renders the whole-set total in the header, not the loaded page size", async () => {
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [listRow()],
      total: 4200,
      next_offset: null,
    });
    renderPage();
    // The subtitle reflects the server total (4,200), not the one loaded row.
    expect(await screen.findByText(/4,200 log patterns learned/)).toBeTruthy();
  });

  it("loads the next page when Load more is clicked", async () => {
    vi.mocked(api.listPatternsIndex)
      .mockResolvedValueOnce({
        patterns: [listRow({ id: "p-1", template: "first page <*>" })],
        total: 2,
        next_offset: 1,
      })
      .mockResolvedValueOnce({
        patterns: [listRow({ id: "p-2", template: "second page <*>" })],
        total: 2,
        next_offset: null,
      });
    renderPage();

    // First page rendered; the load-more control advertises more rows.
    expect(await screen.findByText("first page <*>")).toBeTruthy();
    const more = await screen.findByTestId("pattern-load-more");
    fireEvent.click(within(more).getByRole("button"));

    // The second page is fetched and appended.
    expect(await screen.findByText("second page <*>")).toBeTruthy();
    expect(api.listPatternsIndex).toHaveBeenCalledWith({
      offset: 1,
      sort: "count",
      dir: "desc",
    });
  });
});

describe("PatternsPage — group by service and facet filters", () => {
  const rows = [
    listRow({ id: "c1", template: "checkout one", service: "checkout" }),
    listRow({ id: "a1", template: "auth one", service: "auth", rule_name: "auth" }),
    listRow({ id: "c2", template: "checkout two", service: "checkout" }),
    listRow({ id: "c3", template: "checkout three", service: "checkout" }),
  ];

  beforeEach(() => {
    vi.mocked(api.listServiceOverrides).mockResolvedValue([]);
    vi.mocked(api.getPattern).mockResolvedValue(detail());
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: rows,
      total: rows.length,
      next_offset: null,
    });
  });

  it("previews two rows per service and expands the rest on demand", async () => {
    renderPage("/agent/logs?group=service");
    const toggle = await screen.findByRole("button", { name: "Expand checkout (3)" });
    expect(screen.getByText("checkout one")).toBeTruthy();
    expect(screen.getByText("checkout two")).toBeTruthy();
    expect(screen.queryByText("checkout three")).toBeNull();
    expect(screen.getByText("auth one")).toBeTruthy();

    fireEvent.click(toggle);
    expect(screen.getByText("checkout three")).toBeTruthy();
    const collapse = screen.getByRole("button", { name: "Collapse checkout (3)" });
    expect(collapse.getAttribute("aria-expanded")).toBe("true");
  });

  it("groups patterns without a service once, under words", async () => {
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [listRow({ id: "u1", template: "one", service: "_unknown" }), listRow({ id: "u2", template: "two", service: "" })],
      total: 2,
      next_offset: null,
    });
    renderPage("/agent/logs?group=service");
    await screen.findByText("one");
    const groups = document.querySelectorAll("[data-group-header]");
    expect([...groups].map((group) => group.textContent)).toEqual(["No service found2"]);
    expect(document.querySelector("main")?.innerHTML).not.toContain("_unknown");
  });

  it("reveals hidden rows from the Show more row", async () => {
    renderPage("/agent/logs?group=service");
    fireEvent.click(await screen.findByRole("button", { name: "Show 1 more in checkout" }));
    expect(screen.getByText("checkout three")).toBeTruthy();
  });

  it("defaults to By service and keeps Flat available as an explicit URL choice", async () => {
    renderPage();
    await screen.findByRole("button", { name: "Expand checkout (3)" });
    expect(screen.getByRole("tab", { name: "By service" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.getByRole("tab", { name: "Flat" }).getAttribute("aria-selected")).toBe("false");

    cleanup();
    renderPage("/agent/logs?group=flat");
    expect(await screen.findByText("checkout three")).toBeTruthy();
    expect(screen.getByRole("tab", { name: "Flat" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.queryByRole("button", { name: /Expand checkout/ })).toBeNull();
  });

  it("falls back to the grouped default for an unknown group value", async () => {
    renderPage("/agent/logs?group=unrecognized");
    await screen.findByRole("button", { name: "Expand checkout (3)" });
    expect(screen.getByRole("tab", { name: "By service" }).getAttribute("aria-selected")).toBe("true");
    expect(screen.getByRole("tab", { name: "Flat" }).getAttribute("aria-selected")).toBe("false");
  });

  it("keeps unknown scope values inert and preserves them when clearing an unknown facet", async () => {
    renderPage("/agent/logs?scope=unrecognized&f.service=missing");
    expect(await screen.findByRole("button", { name: "Remove filter Service: missing" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Ignored/ })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Remove filter Service: missing" }));
    expect(await screen.findByText("checkout one")).toBeTruthy();
    expect(screen.getByTestId("search").textContent).toBe("?scope=unrecognized");
  });

  it("applies a deep-linked facet filter and shows it as a removable chip", async () => {
    renderPage("/agent/logs?f.service=auth");
    expect(await screen.findByText("auth one")).toBeTruthy();
    expect(screen.queryByText("checkout one")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Remove filter Service: auth" }));
    expect(await screen.findByText("checkout one")).toBeTruthy();
  });

  it("checks a value in the filter panel, including an unassigned service", async () => {
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [...rows, listRow({ id: "u1", template: "unassigned one", service: "" })],
      total: rows.length + 1,
      next_offset: null,
    });
    renderPage();
    await screen.findByText("auth one");
    fireEvent.click(screen.getByRole("button", { name: /^Filters/ }));
    const panel = screen.getByRole("dialog", { name: "Filters" });
    const service = within(panel).getByRole("group", { name: /Service/ });

    const auth = within(service).getByRole("checkbox", { name: /auth/ }) as HTMLInputElement;
    fireEvent.click(auth);
    expect(auth.checked).toBe(true);
    expect(await screen.findByRole("button", { name: "Remove filter Service: auth" })).toBeTruthy();
    expect(screen.queryByText("checkout one")).toBeNull();

    const boxes = within(service).getAllByRole("checkbox") as HTMLInputElement[];
    const unassigned = boxes.find((b) => !b.checked && !/auth|checkout/.test(b.closest("label")?.textContent ?? ""));
    fireEvent.click(unassigned!);
    expect(unassigned!.checked).toBe(true);
    expect(await screen.findByText("unassigned one")).toBeTruthy();
  });
});


// The list is paged on the server, so Count and Last seen sort the whole set
// there: a header click refetches from offset 0 with the new sort, the rows
// keep the server's order, and a row that moves between pages during a
// refetch shows once.
describe("PatternsPage — server-side sort and Last seen", () => {
  const sortButton = (name: RegExp) =>
    within(screen.getByRole("columnheader", { name })).getByTitle(
      "Sort by this column",
    );

  beforeEach(() => {
    vi.mocked(api.listServiceOverrides).mockResolvedValue([]);
    vi.mocked(api.getPattern).mockResolvedValue(detail());
    vi.mocked(api.listPatternsIndex).mockReset();
  });

  it("sends the sort to the server and reloads from offset 0", async () => {
    vi.mocked(api.listPatternsIndex).mockImplementation(async (opts) => {
      if (opts?.sort === "last_seen") {
        // Server order is kept as sent, even though it is not count order.
        return {
          patterns: [
            listRow({ id: "n-low", template: "newest low <*>", count: 5 }),
            listRow({ id: "n-high", template: "newest high <*>", count: 900 }),
          ],
          total: 2,
          next_offset: null,
        };
      }
      return opts?.offset
        ? {
            patterns: [listRow({ id: "c-2", template: "count page two <*>" })],
            total: 2,
            next_offset: null,
          }
        : {
            patterns: [listRow({ id: "c-1", template: "count page one <*>" })],
            total: 2,
            next_offset: 1,
          };
    });
    renderPage("/agent/logs?group=flat");

    expect(await screen.findByText("count page one <*>")).toBeTruthy();
    expect(api.listPatternsIndex).toHaveBeenLastCalledWith({
      offset: 0,
      sort: "count",
      dir: "desc",
    });
    fireEvent.click(
      within(await screen.findByTestId("pattern-load-more")).getByRole("button"),
    );
    expect(await screen.findByText("count page two <*>")).toBeTruthy();

    fireEvent.click(sortButton(/Last seen/));

    expect(await screen.findByText("newest low <*>")).toBeTruthy();
    expect(api.listPatternsIndex).toHaveBeenLastCalledWith({
      offset: 0,
      sort: "last_seen",
      dir: "desc",
    });
    expect(screen.queryByText("count page two <*>")).toBeNull();
    const order = screen
      .getAllByRole("button", { name: /^View pattern / })
      .map((b) => b.getAttribute("aria-label"));
    expect(order).toEqual(["View pattern n-low", "View pattern n-high"]);
  });

  it("keeps the total and actions while the new sort loads, and marks the table busy", async () => {
    let releaseLastSeen: (() => void) | undefined;
    const lastSeenPage = {
      patterns: [listRow({ id: "n-1", template: "newest <*>" })],
      total: 2,
      next_offset: null,
    };
    vi.mocked(api.listPatternsIndex).mockImplementation((opts) =>
      opts?.sort === "last_seen"
        ? new Promise((resolve) => {
            releaseLastSeen = () => resolve(lastSeenPage);
          })
        : Promise.resolve({
            patterns: [listRow({ id: "c-1", template: "by count <*>" })],
            total: 2,
            next_offset: 1,
          }),
    );
    renderPage("/agent/logs?group=flat");
    expect(await screen.findByText("by count <*>")).toBeTruthy();
    const table = () => screen.getByRole("table");
    expect(table().getAttribute("aria-busy")).toBe("false");

    fireEvent.click(sortButton(/Last seen/));
    await waitFor(() => expect(releaseLastSeen).toBeDefined());

    expect(screen.getByText("2 log patterns learned")).toBeTruthy();
    expect(
      (screen.getByRole("button", { name: /Clear all patterns/ }) as HTMLButtonElement).disabled,
    ).toBe(false);
    expect(screen.getByText("by count <*>")).toBeTruthy();
    expect(table().getAttribute("aria-busy")).toBe("true");
    expect(screen.queryByTestId("pattern-load-more")).toBeNull();

    releaseLastSeen?.();
    expect(await screen.findByText("newest <*>")).toBeTruthy();
    expect(table().getAttribute("aria-busy")).toBe("false");
    expect(screen.queryByText("by count <*>")).toBeNull();
    expect(api.listPatternsIndex).toHaveBeenLastCalledWith({
      offset: 0,
      sort: "last_seen",
      dir: "desc",
    });
  });

  it("shows a row once when it appears on two loaded pages", async () => {
    vi.mocked(api.listPatternsIndex).mockImplementation(async (opts) =>
      opts?.offset
        ? {
            // p-2 moved down between the two reads and is served again.
            patterns: [
              listRow({ id: "p-2", template: "moving <*>" }),
              listRow({ id: "p-3", template: "third <*>" }),
            ],
            total: 3,
            next_offset: null,
          }
        : {
            patterns: [
              listRow({ id: "p-1", template: "first <*>" }),
              listRow({ id: "p-2", template: "moving <*>" }),
            ],
            total: 3,
            next_offset: 2,
          },
    );
    renderPage("/agent/logs?group=flat");

    fireEvent.click(
      within(await screen.findByTestId("pattern-load-more")).getByRole("button"),
    );
    expect(await screen.findByText("third <*>")).toBeTruthy();
    expect(screen.getAllByText("moving <*>")).toHaveLength(1);
    expect(
      screen.getAllByRole("button", { name: /^View pattern / }),
    ).toHaveLength(3);
  });

  it("marks the active sort with aria-sort and flips it on a second click", async () => {
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [listRow()],
      total: 1,
      next_offset: null,
    });
    renderPage("/agent/logs?group=flat");
    await screen.findByText("payment <*> failed");

    const count = () => screen.getByRole("columnheader", { name: /Count/ });
    const lastSeen = () =>
      screen.getByRole("columnheader", { name: /Last seen/ });
    expect(count().getAttribute("aria-sort")).toBe("descending");
    expect(lastSeen().getAttribute("aria-sort")).toBe("none");

    fireEvent.click(sortButton(/Last seen/));
    expect(lastSeen().getAttribute("aria-sort")).toBe("descending");
    expect(count().getAttribute("aria-sort")).toBe("none");

    fireEvent.click(sortButton(/Last seen/));
    expect(lastSeen().getAttribute("aria-sort")).toBe("ascending");
    await waitFor(() =>
      expect(api.listPatternsIndex).toHaveBeenLastCalledWith({
        offset: 0,
        sort: "last_seen",
        dir: "asc",
      }),
    );
  });

  it("shows a last-seen stamp ahead of the browser clock as just now", async () => {
    const ahead = new Date(Date.now() + 3 * 60_000).toISOString();
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [listRow({ last_seen: ahead })],
      total: 1,
      next_offset: null,
    });
    renderPage("/agent/logs?group=flat");
    const row = (await screen.findByText("payment <*> failed")).closest("tr")!;
    const cell = within(row).getByText("just now");
    expect(cell.getAttribute("title")).toMatch(/^\d{4}-\d{2}-\d{2} /);
  });

  it("spans every header column in the empty state", async () => {
    vi.mocked(api.listPatternsIndex).mockResolvedValue({
      patterns: [],
      total: 0,
      next_offset: null,
    });
    renderPage();
    const empty = await screen.findByText("No patterns learned yet");
    const headers = screen.getAllByRole("columnheader");
    expect(empty.closest("td")?.getAttribute("colspan")).toBe(
      String(headers.length),
    );
  });
});

describe("PatternsPage — table on a phone", () => {
  beforeEach(() => {
    vi.mocked(api.listServiceOverrides).mockResolvedValue([]);
    vi.mocked(api.listPatternsIndex).mockResolvedValue({ patterns: [listRow()], total: 1, next_offset: null });
    vi.mocked(api.getPattern).mockResolvedValue(detail());
  });
  afterEach(() => vi.restoreAllMocks());

  // jsdom lays nothing out: give the table's box a phone width and the table
  // its desktop width, as at 390 px.
  it("fades the right edge of the table's own scroller when columns are hidden", async () => {
    vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockImplementation(function (this: HTMLElement) {
      return this.querySelector(":scope > table.ddt") ? 356 : 0;
    });
    vi.spyOn(HTMLElement.prototype, "scrollWidth", "get").mockImplementation(function (this: HTMLElement) {
      return this.querySelector(":scope > table.ddt") ? 691 : 0;
    });
    renderPage("/agent/logs?group=flat");
    const header = await screen.findByRole("columnheader", { name: /Last seen/ });
    const scroller = header.closest("table")!.parentElement as HTMLElement;
    await waitFor(() => expect(scroller.dataset.overflowEnd).toBe("true"));
    expect(scroller.dataset.overflowStart).toBeUndefined();
    expect(scroller.style.maskImage || scroller.style.getPropertyValue("-webkit-mask-image")).toContain("transparent 100%");
  });

  it("does not fade when the table fits (desktop)", async () => {
    renderPage("/agent/logs?group=flat");
    const header = await screen.findByRole("columnheader", { name: /Last seen/ });
    const scroller = header.closest("table")!.parentElement as HTMLElement;
    expect(scroller.dataset.overflowEnd).toBeUndefined();
    expect(scroller.style.maskImage).toBe("");
  });
});
