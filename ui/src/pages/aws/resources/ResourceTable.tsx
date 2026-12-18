import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { Link } from "react-router-dom";
import clsx from "clsx";
import { EmptyValue } from "@/components/feedback";
import { IdText } from "@/components/list/IdText";
import { ListPager } from "@/components/list/ListPager";
import { ListTable, type ListColumn } from "@/components/list/ListTable";
import { useToast } from "@/components/toastContext";
import { copyText } from "@/lib/clipboard";
import { fmtNumber, SEVERITY_LABEL, type IssueSeverity } from "@/lib/awsEstate";
import { RESOURCES_PAGE_SIZE, topSeverity, type ResourceItem, type ResourceIssues, type ResourceSort, type SortDirection } from "@/lib/awsResources";
import { fourStepSeverity, severityChip } from "@/lib/severity";

// The resource table: Name, ID, Type, Account, Region and Issues, sorted on
// the server, a page of 50 at a time, on the shared list table.

const SEVERITIES: IssueSeverity[] = ["critical", "high", "medium", "low"];
const DOT: Record<IssueSeverity, string> = {
  critical: "bg-sev-critical",
  high: "bg-sev-high",
  medium: "bg-sev-warn",
  low: "bg-sev-info",
};

function IdCell({ item }: { item: ResourceItem }) {
  const toast = useToast();
  const id = item.id || item.arn;
  return (
    <IdText
      id={id}
      tip={item.arn && item.arn !== id ? `${id}\n${item.arn}` : id}
      copyLabel={`Copy ARN ${item.arn}`}
      copyTitle="Copy ARN"
      onCopy={() =>
        void copyText(item.arn).then((ok) => toast.push(ok ? { title: "ARN copied", tone: "ok" } : { title: "Couldn't copy the ARN", tone: "error" }))
      }
    />
  );
}

const PANEL_WIDTH = 208;
const PANEL_HEIGHT = 190;

/**
 * One chip: the most severe severity and its count. Clicking (or tapping)
 * it opens the breakdown by severity; hovering opens it too. The panel holds
 * a link, so it is a disclosure, not a tooltip, and it renders in a portal
 * so the table's scroll box never clips it. It opens below the chip, or
 * above it near the bottom of the window. A transparent padding joins it to
 * the chip, so the pointer can cross over without closing it.
 *
 * Keyboard: Tab from an open chip goes into the panel, Shift+Tab from the
 * panel back to the chip, and Tab past the panel's last control goes on to
 * whatever follows the chip. The panel closes when focus leaves both. Only
 * one panel is open at a time.
 */
let closeOpenPanel: (() => void) | null = null;

const FOCUSABLE = 'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

function IssueChip({ issues, item }: { issues: ResourceIssues; item: ResourceItem }) {
  const [open, setOpen] = useState<false | "hover" | "click">(false);
  const [pos, setPos] = useState({ left: 0, top: 0, above: false });
  const button = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const panelId = useId();
  const close = useCallback(() => setOpen(false), []);

  // Opening this panel closes any other one.
  useEffect(() => {
    if (!open) return;
    if (closeOpenPanel && closeOpenPanel !== close) closeOpenPanel();
    closeOpenPanel = close;
    return () => {
      if (closeOpenPanel === close) closeOpenPanel = null;
    };
  }, [open, close]);

  useLayoutEffect(() => {
    if (!open) return;
    const place = () => {
      const r = button.current?.getBoundingClientRect();
      if (!r) return;
      // The chip scrolled out of the table's scroll box (or under its header): the panel closes with it.
      const box = button.current?.closest("[data-list-scroll]");
      if (box) {
        const b = box.getBoundingClientRect();
        const head = box.querySelector("thead th")?.getBoundingClientRect().height ?? 0;
        if (b.height > 0 && (r.bottom <= b.top + head || r.top >= b.bottom)) {
          setOpen(false);
          return;
        }
      }
      const above = window.innerHeight - r.bottom < PANEL_HEIGHT && r.top > window.innerHeight - r.bottom;
      const left = Math.max(8, Math.min(r.right - PANEL_WIDTH, window.innerWidth - PANEL_WIDTH - 8));
      setPos({ left, top: above ? r.top : r.bottom, above });
    };
    place();
    window.addEventListener("resize", place);
    window.addEventListener("scroll", place, true);
    return () => {
      window.removeEventListener("resize", place);
      window.removeEventListener("scroll", place, true);
    };
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      const t = e.target as Node;
      if (!button.current?.contains(t) && !panel.current?.contains(t)) setOpen(false);
    };
    document.addEventListener("mousedown", onDown);
    return () => document.removeEventListener("mousedown", onDown);
  }, [open]);

  const top = topSeverity(issues);
  if (!top) return null;
  const plus = issues.capped ? "+" : "";
  const n = issues.by_severity?.[top] ?? issues.count;
  // Exactly this resource's issues: the owner filter matches the ARN whole.
  const viewAll = `/aws/issues?account=${encodeURIComponent(item.account)}&owner=${encodeURIComponent(item.arn)}`;
  const inside = (el: EventTarget | null) => el instanceof Node && (button.current?.contains(el) || panel.current?.contains(el));
  const leave = (e: React.MouseEvent) => {
    if (open === "hover" && !inside(e.relatedTarget)) setOpen(false);
  };
  const escape = (e: React.KeyboardEvent) => {
    if (e.key !== "Escape" || !open) return;
    e.stopPropagation();
    setOpen(false);
    button.current?.focus();
  };
  const panelControls = () => Array.from(panel.current?.querySelectorAll<HTMLElement>(FOCUSABLE) ?? []);
  const chipKeys = (e: React.KeyboardEvent) => {
    escape(e);
    if (e.key !== "Tab" || e.shiftKey || !open) return;
    const first = panelControls()[0];
    if (!first) return;
    e.preventDefault();
    first.focus();
  };
  const panelKeys = (e: React.KeyboardEvent) => {
    escape(e);
    if (e.key !== "Tab") return;
    const controls = panelControls();
    if (e.shiftKey && e.target === controls[0]) {
      e.preventDefault();
      button.current?.focus();
    } else if (!e.shiftKey && e.target === controls[controls.length - 1]) {
      // On to what follows the chip in the page, not to the end of the document where the panel lives.
      e.preventDefault();
      const all = Array.from(document.querySelectorAll<HTMLElement>(FOCUSABLE)).filter((el) => !panel.current?.contains(el));
      const after = all[all.indexOf(button.current as HTMLElement) + 1];
      setOpen(false);
      (after ?? button.current)?.focus();
    }
  };
  const focusLeaves = (e: React.FocusEvent) => {
    if (!inside(e.relatedTarget)) setOpen(false);
  };

  return (
    <>
      <button
        ref={button}
        type="button"
        className={clsx("inline-flex rounded-full border px-2.5 py-0.5 text-2xs font-medium tabular-nums", severityChip[fourStepSeverity[top]])}
        aria-expanded={Boolean(open)}
        aria-controls={panelId}
        onClick={() => setOpen((o) => (o === "click" ? false : "click"))}
        onMouseEnter={() => setOpen((o) => o || "hover")}
        onMouseLeave={leave}
        onKeyDown={chipKeys}
        onBlur={focusLeaves}
        data-issues-chip={top}
      >
        {fmtNumber(n)}
        {plus} {SEVERITY_LABEL[top]}
      </button>
      {open &&
        createPortal(
          <div
            ref={panel}
            id={panelId}
            className={clsx("fixed z-50", pos.above ? "-translate-y-full pb-1" : "pt-1")}
            style={{ left: pos.left, top: pos.top, width: PANEL_WIDTH }}
            onMouseLeave={leave}
            onKeyDown={panelKeys}
            onBlur={focusLeaves}
            data-issues-popover
          >
            <div className="rounded-card border border-ink-500 bg-surface-raised p-3 text-xs shadow-lg">
              <p className="mb-1.5 font-medium text-ink-50">
                {fmtNumber(issues.count)}
                {plus} open {issues.count === 1 && !issues.capped ? "issue" : "issues"}
              </p>
              <ul>
                {SEVERITIES.filter((s) => (issues.by_severity?.[s] ?? 0) > 0).map((s) => (
                  <li key={s} className="flex items-center gap-2 py-0.5 text-ink-200" data-severity-count={s}>
                    <span className={clsx("h-2 w-2 shrink-0 rounded-full", DOT[s])} aria-hidden="true" />
                    <span className="flex-1">{SEVERITY_LABEL[s]}</span>
                    <span className="font-mono tabular-nums">{fmtNumber(issues.by_severity?.[s])}</span>
                  </li>
                ))}
              </ul>
              <Link to={viewAll} className="mt-1.5 inline-block text-link hover:underline">
                View all {fmtNumber(issues.count)}
                {plus} ›
              </Link>
            </div>
          </div>,
          document.body,
        )}
    </>
  );
}

function IssuesCell({ item }: { item: ResourceItem }) {
  const issues = item.issues;
  if (!issues) {
    return (
      <span className="text-xs text-ink-400" data-issues-none="not_read">
        Not read
      </span>
    );
  }
  if (issues.count <= 0 && issues.capped) {
    // The account holds more open issues than one read takes: none were seen here, but some may exist.
    return (
      <span className="text-xs text-ink-400" data-issues-unknown>
        Not counted<span className="sr-only">: this account has more open issues than one read takes</span>
      </span>
    );
  }
  if (issues.count <= 0) return <EmptyValue label="No open issues" />;
  return <IssueChip issues={issues} item={item} />;
}

/**
 * Region and Issues have fixed widths; the percentage columns add up to 60%,
 * so every column fits a table of 42rem or more without a sideways scroll:
 * the card beside the filters at 1280 wide with the sidebar open. Region is
 * sized for the longest Region code (ap-southeast-5, us-gov-west-1) and is
 * never cut, so codes that differ only in their last digit stay apart. Name,
 * Type and Account cut with the full value in the tooltip; the ID cuts in the
 * middle to fit its cell.
 */
const TABLE_MIN_WIDTH = "min-w-[42rem]";
const REGION_WIDTH = "w-[8rem]";

function columns(accountName: (id: string) => string): ListColumn<ResourceItem>[] {
  const account = (item: ResourceItem) => item.account_name || accountName(item.account);
  return [
    {
      key: "name",
      header: "Name",
      width: "w-[14%]",
      sortKey: "name",
      cell: (item) =>
        item.name ? (
          <span data-name>{item.name}</span>
        ) : (
          <span className="text-ink-400" data-no-name>
            No name
          </span>
        ),
      tip: (item) => item.name || undefined,
    },
    { key: "id", header: "ID", width: "w-[22%]", kind: "id", cell: (item) => <IdCell item={item} /> },
    { key: "type", header: "Type", width: "w-[13%]", sortKey: "type", cell: (item) => item.type_label || item.type },
    {
      key: "account",
      header: "Account",
      width: "w-[11%]",
      sortKey: "account",
      cell: account,
      tip: (item) => (account(item) === item.account ? item.account : `${account(item)} (${item.account})`),
    },
    { key: "region", header: "Region", width: REGION_WIDTH, sortKey: "region", cell: (item) => item.region },
    { key: "issues", header: "Issues", width: "w-[8.5rem]", kind: "chip", sortKey: "issues", cell: (item) => <IssuesCell item={item} /> },
  ];
}

export function ResourceTable({
  items,
  total,
  totalCapped,
  page,
  hasNext,
  sort,
  dir,
  loading,
  filtered,
  accountName,
  onSort,
  onPrev,
  onNext,
  onFirst,
  onClear,
}: {
  items: ResourceItem[];
  total: number;
  totalCapped: boolean;
  page: number;
  hasNext: boolean;
  sort: ResourceSort;
  dir: SortDirection;
  loading: boolean;
  filtered: boolean;
  accountName: (id: string) => string;
  onSort: (key: ResourceSort) => void;
  onPrev: () => void;
  onNext: () => void;
  onFirst: () => void;
  onClear: () => void;
}) {
  const from = (page - 1) * RESOURCES_PAGE_SIZE + 1;
  const to = from + items.length - 1;
  // A cursor past the end (the list shrank since the link was made): the total still stands.
  const pastEnd = items.length === 0 && page > 1;
  const empty = pastEnd
    ? {
        title: "Nothing on this page",
        action: (
          <button type="button" className="btn btn-primary" onClick={onFirst}>
            Back to first page
          </button>
        ),
        data: { "data-empty-page": "" },
      }
    : {
        title: filtered ? "No resources match these filters" : "No resources",
        action: filtered ? (
          <button type="button" className="btn btn-primary" onClick={onClear}>
            Clear filters
          </button>
        ) : undefined,
        data: { "data-empty-list": "" },
      };
  return (
    <ListTable
      label="Resources"
      data={{ "data-resource-table": "" }}
      className="lg:self-stretch"
      columns={columns(accountName)}
      minWidth={TABLE_MIN_WIDTH}
      rows={items}
      rowKey={(item) => item.arn}
      rowData={(item) => ({ "data-resource": item.arn })}
      sort={{ key: sort, dir, onSort: (key) => onSort(key as ResourceSort) }}
      // Another page or filter loading with no rows in hand: placeholders, never an empty verdict on the old answer.
      status={items.length === 0 && loading ? "loading" : "ready"}
      busy={loading}
      empty={empty}
      pager={
        items.length > 0 || page > 1 ? (
          <ListPager
            start={from}
            end={to}
            total={total}
            capped={totalCapped}
            page={page}
            // Past the end there is no page count: never "Page 5 of 3".
            pageCount={pastEnd ? undefined : Math.ceil(total / RESOURCES_PAGE_SIZE)}
            canPrevious={page > 1}
            canNext={hasNext}
            busy={loading}
            onPrevious={onPrev}
            onNext={onNext}
          />
        ) : undefined
      }
    />
  );
}
