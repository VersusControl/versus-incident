// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import path from "node:path";
import { ApiError, api, type FinOpsBridgeRow, type FinOpsReportView } from "@/lib/api";
import { FinOpsReportPage } from "./FinOpsReportPage";
import { coverageView } from "../shared/estateFixtures";
import { finopsReportFixture } from "../../../../../tests/ui/finops/fixtures";

// The print route renders the report model built by
// versus-incident/tests/ui/finops/fixtures.ts (the 09c design).
const fixture = finopsReportFixture();

vi.mock("@/lib/api", async (importActual) => {
  const actual = await importActual<typeof import("@/lib/api")>();
  return {
    ...actual,
    api: { ...actual.api, awsCoverage: vi.fn(), finopsReport: vi.fn(), getSSODeployment: vi.fn() },
  };
});

function renderReport(report: FinOpsReportView, route = "/aws/finops/report?period=2026-10") {
  vi.mocked(api.finopsReport).mockResolvedValue(report);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[route]}>
        <Routes>
          <Route path="/aws/finops/report" element={<FinOpsReportPage />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const text = () => document.body.textContent ?? "";

afterEach(cleanup);
beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.awsCoverage).mockResolvedValue(coverageView());
  vi.mocked(api.getSSODeployment).mockRejectedValue(new ApiError(404, "not found"));
  window.print = vi.fn();
});

describe("FinOps report with the AWS connector off or no account", () => {
  it("shows the shared connector-off card, not \"Cost data is off\", and reads no report", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ enabled: false, summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 } }));
    renderReport(fixture.report);
    await waitFor(() => expect(document.querySelector("[data-aws-off]")).toBeTruthy());
    expect(text()).not.toContain("Cost data is off");
    expect(api.finopsReport).not.toHaveBeenCalled();
  });

  it("shows the no-accounts card when no account is connected", async () => {
    vi.mocked(api.awsCoverage).mockResolvedValue(coverageView({ summary: { accounts_read: 0, accounts_total: 0, not_read: 0, capped: 0, off_in_aws: 0 } }));
    renderReport(fixture.report);
    await waitFor(() => expect(document.querySelector("[data-empty]")?.textContent).toContain("No AWS account is connected."));
    expect(api.finopsReport).not.toHaveBeenCalled();
  });
});

describe("FinOps report print route", () => {
  it("renders two pages from the report model", async () => {
    renderReport(fixture.report);
    const page1 = await screen.findByRole("region", { name: "Page 1" });
    const page2 = screen.getByRole("region", { name: "Page 2" });
    expect(document.querySelectorAll(".finops-page")).toHaveLength(2);
    expect(page1.getAttribute("data-page")).toBe("1");

    const p1 = page1.textContent ?? "";
    for (const s of [
      "AWS cost report: October 2026",
      "Frozen Nov 5",
      "Deployment: default, 3 accounts",
      "$43,520",
      "+$3,640",
      "Over budget by $2,900",
      "What moved the cost",
      "New release uses a paid gateway; a private route fixes it",
      "6 to 9 servers for a load test; no action needed",
      "Untagged reporting copy; data team to claim or remove",
      "Expected",
      "Page 1 of 2",
    ]) {
      expect(p1, s).toContain(s);
    }
    const p2 = page2.textContent ?? "";
    for (const s of [
      "Spend by service",
      "Spend by account",
      "Savings found: $1,890 a month",
      "up to $610 a month, before other savings",
      "or: Stop reporting-db outside working hours $90",
      "VPC endpoints for S3, ECR in vpc-prod",
      "Expected increases",
      "Planned load test until Nov 15",
      "Marked Oct 14",
      "About this report",
      "Net amortized, after discounts and credits",
      "To Oct 31, complete",
      "Nov 5 09:14 UTC",
      "Read only",
      "Page 2 of 2",
    ]) {
      expect(p2, s).toContain(s);
    }
    // The sentences sit in the list under the waterfall, not inside it.
    expect(page1.querySelectorAll("td[colspan]")).toHaveLength(0);
    expect(within(page1).getByRole("region", { name: "Why the cost moved" }).querySelectorAll("li")).toHaveLength(3);
  });

  it("is quiet: no ⓘ buttons, no AWS actions", async () => {
    renderReport(fixture.report);
    await screen.findByRole("region", { name: "Page 1" });
    expect(screen.queryAllByRole("button", { name: /^About / })).toHaveLength(0);
    expect(text()).not.toMatch(/\b(Approve|Run)\b/);
    expect(text()).not.toMatch(/NaN|undefined|null/);
  });

  it("prints no resource marker when the bridge has no resource note", async () => {
    renderReport({ ...fixture.report, bridge: { ...fixture.report.bridge, resource_note: undefined } });
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    expect(card.textContent).toContain("+$1,980");
    expect(card.textContent).not.toContain("Resources not named");
    expect(card.textContent).not.toContain("* ");
  });

  it("prints the resource status word and the note once as a footnote when resource detail is too large", async () => {
    const note = "Resource detail is too large to read for this period, so resources are not named; the amounts are complete";
    renderReport({ ...fixture.report, bridge: { ...fixture.report.bridge, resource_note: note } });
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const t = card.textContent ?? "";
    expect(within(card).getByText("Resources not named*")).toBeTruthy();
    // On paper the note is printed, once, under the card; no ⓘ to open.
    expect(t.split(note)).toHaveLength(2);
    expect(within(card).getByText(`* ${note}`).tagName).toBe("P");
    expect(within(card).queryAllByRole("button")).toHaveLength(0);
    // The drivers and amounts still print; nothing reads as empty or zero.
    expect(t).toContain("+$1,980");
    expect(t).not.toMatch(/no resources?/i);
    expect(t).not.toMatch(/\$0(?![\d,.])/);
  });

  it("prints the resource status word on the marked row only and keeps a single footnote", async () => {
    const note = "Resource detail is too large to read for this period, so resources are not named; the amounts are complete";
    const rows = (fixture.report.bridge.rows ?? []).map((r) => (r.id === "drv-nat" ? { ...r, resources: "too_large" } : r));
    renderReport({ ...fixture.report, bridge: { ...fixture.report.bridge, rows, resource_note: note } });
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const marked = within(card).getByText("Network traffic").closest("tbody")!;
    const normal = within(card).getByText("More servers").closest("tbody")!;
    expect(marked.textContent).toContain("Resources not named*");
    expect(normal.textContent).not.toContain("Resources not named");
    // Header word plus the row word; the note itself prints once.
    expect(within(card).getAllByText("Resources not named*")).toHaveLength(2);
    expect((card.textContent ?? "").split(note)).toHaveLength(2);
    for (const tb of [marked, normal]) {
      const t = tb.textContent ?? "";
      expect(t).not.toMatch(/no resources?/i);
      expect(t).not.toMatch(/\$0(?![\d,.])/);
    }
    expect(marked.textContent).toContain("+$1,980");
    expect(normal.textContent).toContain("+$1,240");
  });

  it("is forced light", async () => {
    const { container } = renderReport(fixture.report);
    await screen.findByRole("region", { name: "Page 1" });
    expect(container.querySelector(".finops-report")?.getAttribute("data-theme")).toBe("light");
  });

  it("makes no request after it loads", async () => {
    const fetchSpy = vi.fn(() => Promise.reject(new Error("network used after load")));
    vi.stubGlobal("fetch", fetchSpy);
    renderReport(fixture.report);
    await screen.findByRole("region", { name: "Page 2" });
    await waitFor(() => expect(api.getSSODeployment).toHaveBeenCalled());
    const reportCalls = vi.mocked(api.finopsReport).mock.calls.length;
    const orgCalls = vi.mocked(api.getSSODeployment).mock.calls.length;
    window.dispatchEvent(new Event("focus"));
    window.dispatchEvent(new Event("online"));
    await new Promise((r) => setTimeout(r, 50));
    expect(vi.mocked(api.finopsReport).mock.calls.length).toBe(reportCalls);
    expect(reportCalls).toBe(1);
    expect(vi.mocked(api.getSSODeployment).mock.calls.length).toBe(orgCalls);
    expect(fetchSpy).not.toHaveBeenCalled();
    vi.unstubAllGlobals();
  });

  it("says Not final while the bill is open", async () => {
    const r = structuredClone(fixture.report);
    r.frozen = null;
    r.can_freeze = false;
    r.not_final = true;
    renderReport(r);
    const page1 = await screen.findByRole("region", { name: "Page 1" });
    expect(within(page1).getByText("Not final")).toBeTruthy();
    expect(text()).not.toContain("Frozen");
    expect(text()).toContain("To Oct 31, not final");
    expect(text()).toContain("Generated");
  });

  it("opens the print dialog once with ?print=1", async () => {
    renderReport(fixture.report, "/aws/finops/report?period=2026-10&print=1");
    await screen.findByRole("region", { name: "Page 1" });
    await waitFor(() => expect(window.print).toHaveBeenCalledOnce());
  });

  it("asks for the requested month", async () => {
    renderReport(fixture.report);
    await screen.findByRole("region", { name: "Page 1" });
    expect(vi.mocked(api.finopsReport).mock.calls[0][0]).toEqual({ period: "2026-10", compare: undefined });
    expect(window.print).not.toHaveBeenCalled();
  });

  it("names a month-to-date base by its days and the total as to date", async () => {
    const r = structuredClone(fixture.report);
    r.period = {
      key: "mtd", label: "November 2026", short: "November",
      range: { start: "2026-11-01", end: "2026-11-09" }, calendar: { start: "2026-11-01", end: "2026-11-30" },
      open: true, complete_days: 9,
    };
    r.compare = { key: "prev_period", label: "October", short: "October", range: { start: "2026-10-01", end: "2026-10-09" }, available: true };
    renderReport(r);
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const names = Array.from(card.querySelectorAll("tbody th[scope=row]")).map((th) => th.textContent);
    expect(names[0]).toBe("Oct 1–9");
    expect(names[names.length - 1]).toBe("November to date");
    expect(names).not.toContain("October");
  });

  it("prints no $0 savings total when nothing adds to it", async () => {
    const r = structuredClone(fixture.report);
    r.savings = { ...r.savings, total: { monthly_micros: 0, count: 0, commitment_monthly_micros: 0, commitment_count: 0 } };
    renderReport(r);
    const section = await screen.findByRole("region", { name: "Savings found" });
    expect(within(section).getByRole("heading").textContent).toBe("Savings found");
    expect(section.textContent).not.toMatch(/\$0 a month/);
  });

  it("prints the commitment line alone when only commitments were found", async () => {
    const r = structuredClone(fixture.report);
    r.savings = { top: [], total: { monthly_micros: 0, count: 0, commitment_monthly_micros: 441_000_000, commitment_count: 1 } };
    renderReport(r);
    const section = await screen.findByRole("region", { name: "Savings found" });
    expect(section.textContent).toContain("Up to $441 a month, before other savings");
    expect(section.textContent).not.toContain("None found");
    expect(section.textContent).not.toMatch(/\$0(?![\d,.])/);
  });

  it("fits a phone and covers the window on screen while paper keeps A4", () => {
    const css = readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), "finops-print.css"), "utf8").replace(/\s+/g, " ");
    // Its own scroll layer over the whole window, so the light theme reaches the bottom.
    expect(css).toMatch(/\.finops-report \{ position: fixed; inset: 0; overflow: auto;/);
    // A phone gets the sheet at the screen's width.
    const phone = css.match(/@media screen and \(max-width: 840px\) \{(.*?)\} \}/)?.[1] ?? "";
    expect(phone).toMatch(/\.finops-page \{ width: auto;/);
    // Print undoes the screen layer and keeps the A4 page height.
    const print = css.slice(css.indexOf("@media print"));
    expect(print).toMatch(/\.finops-report \{ position: static; overflow: visible;/);
    expect(print).toContain("height: calc(279mm - 20mm)");
  });
});

const usd = (n: number) => n * 1_000_000;

function driver(id: string, label: string, amount: number, sentence?: string, extra: Partial<FinOpsBridgeRow> = {}): FinOpsBridgeRow {
  return {
    id, cause: "usage_up", label, amount_micros: usd(amount), account: "111122223333", account_name: "Production",
    service: `svc.${id}`, service_label: `Service ${id}`, status: "open",
    ...(sentence ? { sentence, increase_id: `inc-${id}` } : {}),
    ...extra,
  };
}

function whyReport(rows: FinOpsBridgeRow[]): FinOpsReportView {
  const r = structuredClone(fixture.report);
  const other: FinOpsBridgeRow = { id: "drv-other", cause: "other", label: "Everything else", amount_micros: usd(114), lines: 9 };
  const base = usd(3903);
  const total = base + rows.reduce((t, x) => t + x.amount_micros, 0) + other.amount_micros;
  r.bridge = { ...r.bridge, rows, other, base_micros: base, total_micros: total, steady: false, resource_note: undefined };
  return r;
}

const NAT_LABEL = "Used more: network traffic (NAT) through nat-0a1b2c3d";
const NAT_SENTENCE = "Network traffic (NAT) in Production went up $392 this month. It started on Dec 2.";
const S3_TEXT = "Object storage in Production went up $126 this month.";
const S3_NOTE = "This row: $90 against the same days of November, from a higher unit price.";
const DOWN_NOTE = "This row: down $300 against the same days of November.";

function fourRows(): FinOpsBridgeRow[] {
  return [
    driver("nat", NAT_LABEL, 392, NAT_SENTENCE, { resource_id: "nat-0a1b2c3d" }),
    driver("s3", "Price changed: object storage", 90, `${S3_TEXT} ${S3_NOTE}`, { cause: "price_change" }),
    driver("sqs", "Used more: queues", 40),
    driver("fn", "Discount covered less: functions", -300, `Functions in Production went up $40 this month. ${DOWN_NOTE}`, { cause: "discount_change" }),
  ];
}

const waterfall = (card: HTMLElement) => card.querySelector("table")!;
const rowLabels = (table: HTMLElement) => Array.from(table.querySelectorAll("tbody th[scope=row] [data-label]")).map((e) => e.textContent);
const rowMarker = (table: HTMLElement, label: string) => {
  const th = Array.from(table.querySelectorAll("tbody th[scope=row]")).find((x) => x.querySelector("[data-label]")?.textContent === label);
  return th?.querySelector("[data-marker]")?.textContent ?? null;
};
const entries = (list: HTMLElement) => Array.from(list.querySelectorAll<HTMLElement>("li[data-entry]"));

describe("FinOps report: what moved the cost and why the cost moved", () => {
  it("keeps the waterfall one line per row, with no sentence inside the table", async () => {
    renderReport(whyReport(fourRows()));
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const table = waterfall(card);
    expect(table.querySelectorAll("td[colspan]")).toHaveLength(0);
    expect(table.querySelectorAll("tbody tr")).toHaveLength(7);
    const t = table.textContent ?? "";
    for (const s of ["went up", "This row", "It started"]) expect(t, s).not.toContain(s);
  });

  it("lists one entry per row with a sentence, in waterfall order, keyed by the same marker", async () => {
    renderReport(whyReport(fourRows()));
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const table = waterfall(card);
    const list = await screen.findByRole("region", { name: "Why the cost moved" });
    const es = entries(list);
    expect(es.map((e) => e.querySelector("[data-label]")?.textContent)).toEqual([NAT_LABEL, "Price changed: object storage", "Discount covered less: functions"]);
    expect(es.map((e) => e.querySelector("[data-marker]")?.textContent)).toEqual(["1", "2", "3"]);
    expect(rowMarker(table, "Used more: network traffic (NAT)")).toBe("1");
    expect(rowMarker(table, "Price changed: object storage")).toBe("2");
    expect(rowMarker(table, "Discount covered less: functions")).toBe("3");
    // No sentence, no marker and no entry.
    expect(rowMarker(table, "Used more: queues")).toBeNull();
    expect(rowMarker(table, "Everything else")).toBeNull();
    expect(list.textContent).not.toContain("queues");
    expect(table.querySelectorAll("[data-marker]")).toHaveLength(3);
  });

  it("shows the short label in the waterfall and the full label in the list", async () => {
    renderReport(whyReport(fourRows()));
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const table = waterfall(card);
    expect(rowLabels(table)).toContain("Used more: network traffic (NAT)");
    expect(table.textContent).not.toContain("nat-0a1b2c3d");
    const list = screen.getByRole("region", { name: "Why the cost moved" });
    expect(entries(list)[0].querySelector("[data-label]")?.textContent).toBe(NAT_LABEL);
    expect(entries(list)[0].querySelector("[data-sentence]")?.textContent).toBe(NAT_SENTENCE);
    expect(entries(list)[0].querySelector("[data-row-note]")).toBeNull();
  });

  it("puts the row note on its own line with the figure in mono", async () => {
    renderReport(whyReport(fourRows()));
    const list = await screen.findByRole("region", { name: "Why the cost moved" });
    const e = entries(list)[1];
    expect(e.querySelector("[data-sentence]")?.textContent).toBe(S3_TEXT);
    const note = e.querySelector<HTMLElement>("[data-row-note]")!;
    expect(note.textContent).toBe(S3_NOTE);
    expect(note.querySelector(".font-mono")?.textContent).toBe("$90");
  });

  it("keeps the wording of a decrease row note", async () => {
    renderReport(whyReport(fourRows()));
    const list = await screen.findByRole("region", { name: "Why the cost moved" });
    const note = entries(list)[2].querySelector<HTMLElement>("[data-row-note]")!;
    expect(note.textContent).toBe(DOWN_NOTE);
    expect(note.querySelector(".font-mono")?.textContent).toBe("$300");
  });

  it("names the list for both directions when it holds a decrease row", async () => {
    const down = driver("ec2", "Used less: compute", -60, "Compute in Production cost $60 less than in the same days of November.", { cause: "usage_down" });
    renderReport(whyReport([driver("nat", NAT_LABEL, 392, NAT_SENTENCE), down]));
    const list = await screen.findByRole("region", { name: "Why the cost moved" });
    expect(entries(list).map((e) => e.querySelector("[data-label]")?.textContent)).toEqual([NAT_LABEL, "Used less: compute"]);
    expect(list.querySelector("h2")?.textContent).toBe("Why the cost moved");
    expect(text()).not.toMatch(/why each increase/i);
  });

  it("lists all twelve increases of a full bridge", async () => {
    const rows = Array.from({ length: 12 }, (_, i) => driver(`d${i + 1}`, `Used more: service ${i + 1}`, 100 - i, `Service ${i + 1} went up this month.`));
    renderReport(whyReport(rows));
    const list = await screen.findByRole("region", { name: "Why the cost moved" });
    const es = entries(list);
    expect(es).toHaveLength(12);
    expect(es.map((e) => e.querySelector("[data-marker]")?.textContent)).toEqual(rows.map((_, i) => String(i + 1)));
    expect(es.map((e) => e.querySelector("[data-label]")?.textContent)).toEqual(rows.map((r) => r.label));
  });

  it("has no list when no row has a sentence", async () => {
    renderReport(whyReport([driver("sqs", "Used more: queues", 40)]));
    await screen.findByRole("region", { name: "What moved the cost" });
    expect(screen.queryByRole("region", { name: "Why the cost moved" })).toBeNull();
    expect(document.querySelectorAll("[data-marker]")).toHaveLength(0);
  });

  it("prints no why sentence for a row whose change history is incomplete, and keeps its row note", async () => {
    const incomplete = { state: "history_incomplete", text: "Change history incomplete" } as const;
    renderReport(
      whyReport([
        driver("nat", NAT_LABEL, 392, NAT_SENTENCE, { resource_id: "nat-0a1b2c3d", why: incomplete }),
        driver("s3", "Price changed: object storage", 90, `${S3_TEXT} ${S3_NOTE}`, { cause: "price_change", why: incomplete }),
        driver("sqs", "Used more: queues", 40),
      ]),
    );
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const list = await screen.findByRole("region", { name: "Why the cost moved" });
    const es = entries(list);
    // The row with only a sentence has no entry and no marker; the one with a note keeps the note alone.
    expect(es.map((e) => e.querySelector("[data-label]")?.textContent)).toEqual(["Price changed: object storage"]);
    expect(es[0].querySelector("[data-sentence]")).toBeNull();
    expect(es[0].querySelector("[data-row-note]")?.textContent).toBe(S3_NOTE);
    expect(rowMarker(waterfall(card), "Used more: network traffic (NAT)")).toBeNull();
    expect(rowMarker(waterfall(card), "Price changed: object storage")).toBe("1");
    expect(list.textContent).not.toContain("went up");
    expect(text()).not.toContain("Change history incomplete");
  });

  it("separates no text with a dot", async () => {
    renderReport(whyReport(fourRows()));
    await screen.findByRole("region", { name: "Why the cost moved" });
    expect(text()).not.toMatch(/[·•∙]/);
  });

  it("moves the entries that do not fit page 1 to the top of page 2, before spend by service", async () => {
    const rows = Array.from({ length: 6 }, (_, i) => driver(`d${i + 1}`, `Used more: service ${i + 1}`, 100 - i, `Service ${i + 1} went up this month.`));
    // Each entry ends 500px further down page 1; a printed page holds 259mm (about 979px).
    const rect = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      // Only page 1 has a layout here; the rest measures as fitting one sheet.
      const n = this.closest('[data-page="1"]') ? Number(this.getAttribute("data-entry") ?? 0) : 0;
      return { top: 0, left: 0, right: 0, width: 0, x: 0, y: 0, height: 0, bottom: n * 500, toJSON: () => ({}) } as DOMRect;
    });
    try {
      renderReport(whyReport(rows));
      const page1 = await screen.findByRole("region", { name: "Page 1" });
      const page2 = screen.getByRole("region", { name: "Page 2" });
      await waitFor(() => expect(page1.querySelectorAll("li[data-entry]")).toHaveLength(1));
      const rest = Array.from(page2.querySelectorAll("li[data-entry]")).map((e) => e.getAttribute("data-entry"));
      expect(rest).toEqual(["2", "3", "4", "5", "6"]);
      // The whole waterfall stays on page 1.
      expect(page1.querySelector("table")?.querySelectorAll("tbody tr")).toHaveLength(9);
      const list2 = page2.querySelector("li[data-entry]")!;
      const spend = within(page2).getByRole("region", { name: "Spend by service" });
      expect(list2.compareDocumentPosition(spend) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      for (const li of document.querySelectorAll("li[data-entry]")) expect(li.className).toContain("finops-block");
    } finally {
      rect.mockRestore();
    }
  });
});

describe("FinOps report: labels and page fit", () => {
  it("flows past page 2 onto as many sheets as it needs, each with its header and a true Page N of M", async () => {
    const rows = Array.from({ length: 12 }, (_, i) => driver(`d${i + 1}`, `Used more: service ${i + 1}`, 100 - i, `Service ${i + 1} went up this month.`));
    // Page 1 holds entry 1; on the later sheet every block (entry or section) is 300px tall, one under the other.
    const rect = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      const zero = { top: 0, left: 0, right: 0, width: 0, x: 0, y: 0, height: 0, bottom: 0, toJSON: () => ({}) };
      const sheet = this.closest<HTMLElement>("[data-page]");
      if (!sheet) return zero as DOMRect;
      if (sheet.dataset.page === "1") return { ...zero, bottom: Number(this.getAttribute("data-entry") ?? 0) * 500 } as DOMRect;
      const blocks = Array.from(sheet.querySelectorAll<HTMLElement>("[data-entry], [data-block]"));
      const i = blocks.indexOf(this);
      if (i < 0) return zero as DOMRect;
      return { ...zero, top: 100 + i * 300, bottom: 400 + i * 300 } as DOMRect;
    });
    try {
      renderReport(whyReport(rows));
      await screen.findByRole("region", { name: "Page 1" });
      await waitFor(() => expect(document.querySelectorAll("section[data-page]").length).toBeGreaterThan(2));
      const sheets = Array.from(document.querySelectorAll<HTMLElement>("section[data-page]"));
      const m = sheets.length;
      sheets.forEach((sheet, i) => {
        expect(sheet.getAttribute("data-page")).toBe(String(i + 1));
        expect(sheet.querySelector("footer")?.textContent).toBe(`Page ${i + 1} of ${m}`);
        expect(sheet.textContent).toContain("AWS cost report");
      });
      // Every entry once, whole, in order, and all before Spend by service.
      const entries = Array.from(document.querySelectorAll("li[data-entry]")).map((e) => e.getAttribute("data-entry"));
      expect(entries).toEqual(rows.map((_, i) => String(i + 1)));
      const spend = screen.getByRole("region", { name: "Spend by service" });
      const last = document.querySelectorAll("li[data-entry]")[11];
      expect(last.compareDocumentPosition(spend) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      // The measured sheet is put back to its own size.
      for (const sheet of sheets) expect(sheet.style.width).toBe("");
    } finally {
      rect.mockRestore();
    }
  });

  it("keeps the full label, resource included, on a waterfall row with no marker", async () => {
    renderReport(
      whyReport([
        driver("nat", NAT_LABEL, 392, NAT_SENTENCE, { resource_id: "nat-0a1b2c3d", short_label: "Used more: network traffic (NAT)" }),
        driver("ec2a", "Used less: EC2 compute through i-0aaa", -50, undefined, { resource_id: "i-0aaa", short_label: "Used less: EC2 compute" }),
        driver("ec2b", "Used less: EC2 compute through i-0bbb", -40, undefined, { resource_id: "i-0bbb", short_label: "Used less: EC2 compute" }),
      ]),
    );
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    const labels = rowLabels(waterfall(card));
    // The marked row's resource is named in its list entry; the others keep theirs in the table.
    expect(labels).toContain("Used more: network traffic (NAT)");
    expect(labels).toContain("Used less: EC2 compute through i-0aaa");
    expect(labels).toContain("Used less: EC2 compute through i-0bbb");
  });

  it("measures page 1 at the printed sheet's width, whatever the window, and puts the sheet back", async () => {
    const rows = Array.from({ length: 6 }, (_, i) => driver(`d${i + 1}`, `Used more: service ${i + 1}`, 100 - i, `Service ${i + 1} went up this month.`));
    // Text wraps more on the 210mm sheet than in a wider window: each entry ends 500px down at 210mm, 200px otherwise.
    const rect = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      const n = Number(this.getAttribute("data-entry") ?? 0);
      const sheet = this.closest<HTMLElement>("[data-page]");
      const step = sheet?.style.width === "210mm" ? 500 : 200;
      return { top: 0, left: 0, right: 0, width: 0, x: 0, y: 0, height: 0, bottom: n * step, toJSON: () => ({}) } as DOMRect;
    });
    try {
      renderReport(whyReport(rows));
      const page1 = await screen.findByRole("region", { name: "Page 1" });
      await waitFor(() => expect(page1.querySelectorAll("li[data-entry]")).toHaveLength(1));
      expect(page1.style.width).toBe("");
      expect(page1.style.padding).toBe("");
    } finally {
      rect.mockRestore();
    }
  });
});

describe("FinOps report: short label and row note fields", () => {
  function fieldRows(): FinOpsBridgeRow[] {
    return [
      driver("nat", NAT_LABEL, 392, NAT_SENTENCE, { resource_id: "nat-0a1b2c3d", short_label: "Used more: network traffic (NAT)" }),
      driver("s3", "Price changed: object storage", 90, S3_TEXT, { cause: "price_change", short_label: "Price changed: object storage", row_note: S3_NOTE }),
      driver("db", "New: databases through db-1 (from Oct 20)", 75, "Databases went up $75 this month.", { cause: "new_resource", resource_id: "db-1", short_label: "New: databases (from Oct 20)" }),
      driver("fn", "Discount covered less: functions", -300, undefined, { cause: "discount_change", short_label: "Discount covered less: functions", row_note: DOWN_NOTE }),
    ];
  }

  it("reads short_label and row_note when the report has them", async () => {
    renderReport(whyReport(fieldRows()));
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    expect(rowLabels(waterfall(card))).toEqual(expect.arrayContaining(["Used more: network traffic (NAT)", "New: databases (from Oct 20)"]));
    expect(waterfall(card).textContent).not.toMatch(/nat-0a1b2c3d|db-1/);
    const es = entries(screen.getByRole("region", { name: "Why the cost moved" }));
    expect(es.map((e) => e.querySelector("[data-marker]")?.textContent)).toEqual(["1", "2", "3", "4"]);
    expect(es[1].querySelector("[data-sentence]")?.textContent).toBe(S3_TEXT);
    expect(es[1].querySelector("[data-row-note]")?.textContent).toBe(S3_NOTE);
    expect(es[2].querySelector("[data-label]")?.textContent).toBe("New: databases through db-1 (from Oct 20)");
    expect(es[2].querySelector("[data-row-note]")).toBeNull();
    // A row note with no sentence still gets its entry, wording kept.
    expect(es[3].querySelector("[data-sentence]")).toBeNull();
    expect(es[3].querySelector("[data-row-note]")?.textContent).toBe(DOWN_NOTE);
  });

  it("derives the same label and note from an older report's text", async () => {
    const legacy = fieldRows().map((f) => {
      const r: FinOpsBridgeRow = { ...f };
      delete r.short_label;
      delete r.row_note;
      return f.row_note ? { ...r, sentence: r.sentence ? `${r.sentence} ${f.row_note}` : f.row_note } : r;
    });
    renderReport(whyReport(legacy));
    const card = await screen.findByRole("region", { name: "What moved the cost" });
    expect(rowLabels(waterfall(card))).toEqual(expect.arrayContaining(["Used more: network traffic (NAT)", "New: databases (from Oct 20)"]));
    const es = entries(screen.getByRole("region", { name: "Why the cost moved" }));
    expect(es).toHaveLength(4);
    expect(es[1].querySelector("[data-sentence]")?.textContent).toBe(S3_TEXT);
    expect(es[1].querySelector("[data-row-note]")?.textContent).toBe(S3_NOTE);
    expect(es[3].querySelector("[data-row-note]")?.textContent).toBe(DOWN_NOTE);
  });
});
