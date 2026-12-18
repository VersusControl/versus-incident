// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { IdText } from "./IdText";
import { idCharsThatFit, ID_MIN } from "@/lib/awsResources";
import { ListCard } from "./ListCard";
import { ListPager } from "./ListPager";
import { ListTable, type ListColumn } from "./ListTable";

interface Row {
  id: string;
  name: string;
  owner: string | null;
  read: string;
  count: number;
}

const ROWS: Row[] = [
  { id: "r1", name: "payments-api-with-a-name-longer-than-its-column", owner: "checkout", read: "read", count: 1234 },
  { id: "r2", name: "ledger-db", owner: null, read: "not read yet", count: 0 },
];

const COLUMNS: ListColumn<Row>[] = [
  { key: "name", header: "Name", width: "w-[30%]", sortKey: "name", cell: (r) => r.name },
  { key: "owner", header: "Owner", width: "w-[20%]", cell: (r) => r.owner, emptyLabel: "No owner" },
  { key: "read", header: "Read", width: "w-[20%]", cell: (r) => r.read },
  { key: "count", header: "Count", width: "w-[10%]", kind: "number", align: "right", cell: (r) => r.count.toLocaleString("en-US") },
];

const DOTS = /[·•∙]| \. /;

afterEach(cleanup);

function table(props: Partial<Parameters<typeof ListTable<Row>>[0]> = {}) {
  return render(
    <ListTable<Row>
      label="Things"
      columns={COLUMNS}
      rows={ROWS}
      rowKey={(r) => r.id}
      rowData={(r) => ({ "data-thing": r.id })}
      status="ready"
      empty={{ title: "No things" }}
      pager={<ListPager start={1} end={2} total={2} page={1} pageCount={1} canPrevious={false} canNext={false} onPrevious={() => {}} onNext={() => {}} />}
      {...props}
    />,
  );
}

describe("ListCard", () => {
  it("fits the window: a flex column whose body scrolls and whose footer stays outside the scroll", () => {
    render(
      <ListCard label="Things" toolbar={<p>tools</p>} footer={<p data-foot>foot</p>} data={{ "data-hook": "" }}>
        <p>body</p>
      </ListCard>,
    );
    const card = screen.getByRole("region", { name: "Things" });
    expect(card.hasAttribute("data-hook")).toBe(true);
    expect(card.className).toMatch(/\bflex\b/);
    expect(card.className).toContain("flex-col");
    expect(card.className).toContain("overflow-hidden");
    expect(card.className).toContain("lg:flex-1");
    const body = card.querySelector("[data-list-scroll]")!;
    expect(body.className.split(" ")).toEqual(expect.arrayContaining(["min-h-0", "flex-1", "overflow-auto"]));
    expect(body.querySelector("[data-foot]")).toBeNull();
    expect(card.lastElementChild?.className).toContain("shrink-0");
    expect(card.lastElementChild?.querySelector("[data-foot]")).not.toBeNull();
    // No height taken from the window.
    expect(card.outerHTML).not.toMatch(/vh|calc\(/);
  });

  it("content fit: no inner vertical scroll", () => {
    render(
      <ListCard label="Small" fit="content">
        <p>body</p>
      </ListCard>,
    );
    const body = screen.getByRole("region", { name: "Small" }).querySelector("[data-list-scroll]")!;
    expect(body.className).not.toContain("overflow-auto");
    expect(body.className).toContain("overflow-x-auto");
  });
});

describe("ListTable", () => {
  it("keeps the header at the top of the scroll body", () => {
    const onSort = vi.fn();
    table({ sort: { key: "count", dir: "desc", onSort } });
    const headRow = screen.getAllByRole("row")[0];
    expect(headRow.closest("thead")).not.toBeNull();
    for (const cls of ["[&_th]:sticky", "[&_th]:top-0", "[&_th]:z-sticky", "[&_th]:bg-surface-raised"]) expect(headRow.className).toContain(cls);
    expect(headRow.closest("[data-list-scroll]")).not.toBeNull();
    expect(screen.getByRole("columnheader", { name: /Name/ }).getAttribute("aria-sort")).toBe("none");
    fireEvent.click(within(screen.getByRole("columnheader", { name: /Name/ })).getByRole("button"));
    expect(onSort).toHaveBeenCalledWith("name");
  });

  it("draws a known-empty value as the dash with hidden words, and leaves not-read words as they are", () => {
    table();
    const ledger = document.querySelector('[data-thing="r2"]') as HTMLElement;
    const cells = within(ledger).getAllByRole("cell");
    const dash = cells[1].querySelector("[data-empty-value]");
    expect(dash).not.toBeNull();
    expect(dash!.textContent).toBe("—No owner");
    expect(cells[2].textContent).toBe("not read yet");
    expect(cells[2].querySelector("[data-empty-value]")).toBeNull();
    // A zero is a value, not an empty one.
    expect(cells[3].textContent).toBe("0");
  });

  it("cuts text cells to one line with the full value in the tooltip", () => {
    table();
    const cell = within(document.querySelector('[data-thing="r1"]') as HTMLElement).getAllByRole("cell")[0];
    expect(cell.className).toContain("truncate");
    expect(cell.getAttribute("title")).toBe(ROWS[0].name);
    const num = within(document.querySelector('[data-thing="r1"]') as HTMLElement).getAllByRole("cell")[3];
    expect(num.className).toContain("tabular-nums");
    expect(num.className).toContain("text-right");
  });

  it("keeps the header and shows one empty line with one action", () => {
    table({ rows: [], empty: { title: "No things match", action: <button type="button">Clear filters</button>, data: { "data-empty-list": "" } } });
    expect(screen.getAllByRole("columnheader")).toHaveLength(4);
    const empty = document.querySelector("[data-empty-list]")!;
    expect(empty.textContent).toBe("No things matchClear filters");
    expect(within(empty as HTMLElement).getAllByRole("button")).toHaveLength(1);
  });

  it("first load: placeholder rows under the header, no loading words", () => {
    table({ rows: [], status: "loading", pager: undefined });
    expect(screen.getAllByRole("columnheader")).toHaveLength(4);
    expect(document.querySelectorAll("tbody tr.sk-row").length).toBeGreaterThan(0);
    expect(document.body.textContent).not.toMatch(/Loading/);
    expect(screen.getByRole("region", { name: "Things" }).getAttribute("aria-busy")).toBe("true");
  });

  it("opens a row on click and Enter, but not from a control inside it", () => {
    const onOpen = vi.fn();
    const cols: ListColumn<Row>[] = [...COLUMNS, { key: "act", header: "Act", width: "w-20", kind: "action", cell: () => <button type="button">Act</button> }];
    table({ columns: cols, onOpen });
    const row = document.querySelector('[data-thing="r1"]') as HTMLElement;
    fireEvent.click(within(row).getByRole("button", { name: "Act" }));
    expect(onOpen).not.toHaveBeenCalled();
    fireEvent.click(within(row).getAllByRole("cell")[0]);
    fireEvent.keyDown(row, { key: "Enter" });
    expect(onOpen).toHaveBeenCalledTimes(2);
  });

  it("selects rows by tick box, and all at once", () => {
    const onChange = vi.fn();
    table({ selection: { selected: new Set(["r1"]), onChange, label: (r) => `Select ${r.id}` } });
    fireEvent.click(screen.getByRole("checkbox", { name: "Select r2" }));
    expect([...onChange.mock.calls[0][0]].sort()).toEqual(["r1", "r2"]);
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all" }));
    expect([...onChange.mock.calls[1][0]].sort()).toEqual(["r1", "r2"]);
  });

  it("renders no dot separator", () => {
    table({
      groups: [{ key: "g", header: "Group one", rows: ROWS, footer: "2 more" }],
      rows: undefined,
      pager: <ListPager start={51} end={100} total={1000} capped page={2} pageCount={20} canPrevious canNext onPrevious={() => {}} onNext={() => {}} />,
    });
    const text = (screen.getByRole("region", { name: "Things" }) as HTMLElement).innerText ?? document.body.textContent;
    expect(document.body.textContent).not.toMatch(DOTS);
    expect(text).not.toMatch(DOTS);
  });
});

describe("ListPager", () => {
  const base = { page: 2, canPrevious: true, canNext: true, onPrevious: () => {}, onNext: () => {} };

  it("says the range, a capped total with +, and the page of pages", () => {
    render(<ListPager {...base} start={51} end={100} total={1234} capped pageCount={25} />);
    expect(document.querySelector("[data-range]")!.textContent).toBe("51–100 of 1,234+");
    expect(document.querySelector("[data-pages]")!.textContent).toBe("Page 2 of 25+");
    expect(screen.getByRole("button", { name: "Previous" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Next" })).toBeTruthy();
    expect(document.body.textContent).not.toMatch(DOTS);
  });

  it("drops Page x of y for one page or an unknown count", () => {
    const { rerender } = render(<ListPager {...base} page={1} start={1} end={3} total={3} pageCount={1} />);
    expect(document.querySelector("[data-range]")!.textContent).toBe("1–3 of 3");
    expect(document.querySelector("[data-pages]")).toBeNull();
    rerender(<ListPager {...base} start={51} end={100} />);
    expect(document.querySelector("[data-range]")!.textContent).toBe("51–100");
    expect(document.querySelector("[data-pages]")).toBeNull();
  });

  it("keeps the buttons focusable at an end and while busy, and does nothing on them", () => {
    const onNext = vi.fn();
    const onPrevious = vi.fn();
    const { rerender } = render(<ListPager {...base} page={1} start={1} end={50} total={50} canPrevious={false} canNext={false} onNext={onNext} onPrevious={onPrevious} />);
    const next = screen.getByRole("button", { name: "Next" });
    expect((next as HTMLButtonElement).disabled).toBe(false);
    expect(next.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(next);
    fireEvent.click(screen.getByRole("button", { name: "Previous" }));
    expect(onNext).not.toHaveBeenCalled();
    expect(onPrevious).not.toHaveBeenCalled();
    rerender(<ListPager {...base} start={51} end={100} busy onNext={onNext} onPrevious={onPrevious} />);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(onNext).not.toHaveBeenCalled();
    rerender(<ListPager {...base} start={51} end={100} onNext={onNext} onPrevious={onPrevious} />);
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    expect(onNext).toHaveBeenCalledTimes(1);
  });

  it("offers rows per page and one alert line when a page fails", () => {
    const onChange = vi.fn();
    render(<ListPager {...base} start={1} end={25} total={100} pageCount={4} pageSize={{ value: 25, options: [25, 50, 100], onChange }} error="Couldn't load the next page" />);
    fireEvent.change(screen.getByLabelText("Rows per page"), { target: { value: "50" } });
    expect(onChange).toHaveBeenCalledWith(50);
    expect(screen.getAllByRole("alert")).toHaveLength(1);
  });
});

describe("IdText", () => {
  it("cuts a long ID once in the middle, with the full ID in the tooltip and for screen readers", () => {
    const arn = "arn:aws:lambda:eu-west-1:111122223333:function:orders-export-nightly-backfill";
    const onCopy = vi.fn();
    render(<IdText id={arn} onCopy={onCopy} copyLabel={`Copy ARN ${arn}`} />);
    const id = document.querySelector("[data-id]")!;
    expect(id.getAttribute("title")).toBe(arn);
    const shown = id.querySelector('[aria-hidden="true"]')!.textContent!;
    expect(shown).toHaveLength(26);
    expect(shown.split("…")).toHaveLength(2);
    expect(id.querySelector(".sr-only")!.textContent).toBe(arn);
    fireEvent.click(screen.getByRole("button", { name: `Copy ARN ${arn}` }));
    expect(onCopy).toHaveBeenCalledTimes(1);
  });

  it("keeps as many characters as the cell has room for beside the copy button", () => {
    // 172 px cell, 24 px button, 8 px gap, 7.2 px a character: 140 px of room holds 19.
    expect(idCharsThatFit({ cell: 172, char: 7.2, button: 24, gap: 8, max: 26 })).toBe(19);
    expect(idCharsThatFit({ cell: 400, char: 7.2, button: 24, gap: 8, max: 26 })).toBe(26);
    expect(idCharsThatFit({ cell: 20, char: 7.2, button: 24, gap: 8, max: 26 })).toBe(ID_MIN);
    // Not laid out yet (jsdom, a hidden tab): the full allowance, never zero.
    expect(idCharsThatFit({ cell: 0, char: 0, button: 0, gap: 0, max: 26 })).toBe(26);
  });

  it("cuts a long ID to its cell's width, once in the middle", () => {
    const arn = "arn:aws:lambda:eu-west-1:111122223333:function:orders-export-nightly-backfill";
    const width = vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(172);
    const rect = vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
      const w = this.hasAttribute("data-copy") ? 24 : this.getAttribute("aria-hidden") === "true" ? (this.textContent?.length ?? 0) * 7.2 : 0;
      return { width: w, height: 16, top: 0, left: 0, right: w, bottom: 16, x: 0, y: 0, toJSON: () => ({}) } as DOMRect;
    });
    const real = window.getComputedStyle.bind(window);
    // jsdom has no Tailwind: the row's gap-2 is 8 px.
    const style = vi.spyOn(window, "getComputedStyle").mockImplementation((el, pseudo) => {
      const s = real(el, pseudo);
      return el instanceof HTMLElement && el.className.includes("gap-2") ? ({ ...s, columnGap: "8px" } as CSSStyleDeclaration) : s;
    });
    try {
      render(<IdText id={arn} onCopy={() => {}} />);
      const shown = document.querySelector('[data-id] [aria-hidden="true"]')!.textContent!;
      expect(shown).toHaveLength(19);
      expect(shown.split("…")).toHaveLength(2);
      expect(shown.endsWith("backfill")).toBe(true);
    } finally {
      width.mockRestore();
      rect.mockRestore();
      style.mockRestore();
    }
  });

  it("leaves more room between the ID and its copy button than the focus ring reaches", () => {
    // The ring is a 2 px outline 2 px outside the button: 4 px. The gap is 8 px.
    render(<IdText id="i-0f3c9a1b7e2d45c68" onCopy={() => {}} />);
    const row = document.querySelector("[data-id]")!.parentElement!;
    expect(row.className).toMatch(/\bgap-2\b/);
  });

  it("keeps a short ID whole and shows no copy button without a handler", () => {
    render(<IdText id="i-0f3c9a1b7e2d45c68" />);
    expect(document.querySelector('[data-id] [aria-hidden="true"]')!.textContent).toBe("i-0f3c9a1b7e2d45c68");
    expect(screen.queryByRole("button")).toBeNull();
  });
});
