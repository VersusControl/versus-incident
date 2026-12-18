import { Fragment, useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import { Link, Navigate, useSearchParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import clsx from "clsx";
import { ChevronLeft, ChevronRight, Copy, Search, X } from "lucide-react";
import { SkCard } from "@/components/Skeleton";
import { Dropdown } from "@/components/Dropdown";
import { useToast } from "@/components/toastContext";
import { useRetryUnlessForbidden } from "@/lib/access";
import { copyText } from "@/lib/clipboard";
import { api, AWS_ISSUES_BULK_MAX, type AwsIssue, type AwsIssuesPage as IssuesPageData, type AwsIssuesQuery } from "@/lib/api";
import { countWords, fixStatement, fmtNumber, type CountWords } from "@/lib/awsEstate";
import { AwsOff, AwsPage, NoAccounts, PageError, ScopeBar } from "../shared/AwsPage";
import { useAwsAccounts } from "../shared/useAwsAccounts";
import { useHeldRegions } from "../shared/useHeldRegions";
import { MetaParts } from "../shared/MetaParts";
import { SummaryCard, SummaryNumber } from "../shared/SummaryCard";
import { coverageWarning, pageWarnings } from "../shared/coverageWarning";
import { RejectDialog } from "./RejectDialog";
import {
  ISSUE_PAGE_SIZES,
  firstPage,
  headRefresh,
  isIssuePageSize,
  nextPage,
  pageCursor,
  pageIndex,
  pageRange,
  previousPage,
  readIssuePageSize,
  saveIssuePageSize,
  stackFor,
  type IssuePageSize,
  type PageStack,
} from "./issuePaging";
import { Breakable, IssuesExportMenu, RegionList, SeverityPill, StateBadge } from "./parts";
import { useIssuesWrite } from "./useIssuesWrite";
import {
  KIND_OPTIONS,
  OPEN_STATE_OPTIONS,
  SEVERITY_OPTIONS,
  TIER_LABEL,
  bulkResultText,
  groupNotAssessed,
  SEARCH_MAX,
  causeFound,
  invalidCursor,
  invalidFilter,
  invalidOwner,
  ownerShortId,
  notAssessedParts,
  rejectedParts,
  ruleWords,
  reportHref,
  scopeFromParams,
  scopeQuery,
  staleWrite,
  whenWords,
  whereParts,
  type IssuesScope,
} from "./issueWords";

// AWS / Issues: the queue. Two tabs share the scope bar and the filters:
// Open (the default) and Rejected (n). The summary card holds every number
// once, with the one coverage warning line. Rows show one page at a time
// (20, 50 or 100, as the viewer last chose) on the server's keyset cursor;
// Previous walks back the cursors that led here, and no next_cursor is the
// last page. Every 60 s page 1 is read again (it carries the summary). On
// page 1 the rows are replaced in place. On a later page the rows never
// change under the reader: the counts update, and a changed page 1 offers
// "Show latest", which goes back to page 1. Any filter, tab, search, scope
// or page size change starts again from page 1.
// Acknowledge, Reject and Reopen show only with the issues write permission.

/** How often the first page and its summary are read again. */
const HEAD_REFRESH_MS = 60_000;
/** How long a page just read counts as current, so moving to it does not read it again. */
const PAGE_FRESH_MS = 30_000;
/** How long the search waits for typing to stop. */
const SEARCH_DEBOUNCE_MS = 300;

function Summary({ page }: { page: IssuesPageData }) {
  const s = page.summary;
  // With no account read, every count is not read: a dash, never a zero.
  const read = (s?.accounts_read ?? 0) > 0;
  const words = (n: number | undefined): CountWords => countWords(read ? n : null, read ? "read" : "not_read");
  return (
    <SummaryCard>
      <dl className="flex flex-wrap items-end gap-x-10 gap-y-3 px-4 pt-3" data-numbers aria-live="polite">
        <SummaryNumber k="open" label="Open" words={words(s?.open)} />
        <SummaryNumber k="critical" label="Critical" words={words(s?.critical)} bad={read && (s?.critical ?? 0) > 0} />
        <SummaryNumber k="high" label="High" words={words(s?.high)} />
        <SummaryNumber k="worth_a_look" label="Worth a look" words={words(s?.worth_a_look)} />
        <SummaryNumber k="accounts" label="Accounts" value={`${s?.accounts_read ?? 0}/${s?.accounts_total ?? 0}`} to="/aws/coverage" />
      </dl>
    </SummaryCard>
  );
}

function Filters({ scope, set }: { scope: IssuesScope; set: (k: string, v: string) => void }) {
  return (
    <div className="flex flex-wrap items-center gap-x-5 gap-y-2 text-xs text-ink-300" data-filters>
      <div role="group" aria-label="Kind" className="inline-flex rounded-control border border-ink-500 bg-surface-raised p-0.5">
        {KIND_OPTIONS.map((o) => (
          <button
            key={o.value}
            type="button"
            aria-pressed={scope.kind === o.value}
            onClick={() => set("kind", o.value)}
            className={clsx(
              "min-h-6 rounded px-2.5 text-xs font-medium",
              scope.kind === o.value ? "bg-accent-subtle text-ink-50" : "text-ink-300 hover:text-ink-100",
            )}
          >
            {o.label}
          </button>
        ))}
      </div>
      <span className="inline-flex items-center gap-1.5">
        <span aria-hidden="true">Severity</span>
        <Dropdown value={scope.severity} options={SEVERITY_OPTIONS} onChange={(v) => set("severity", v)} aria-label="Severity" className="min-w-[7rem]" />
      </span>
      {scope.tab === "open" && (
        <span className="inline-flex items-center gap-1.5">
          <span aria-hidden="true">State</span>
          <Dropdown value={scope.state} options={OPEN_STATE_OPTIONS} onChange={(v) => set("state", v)} aria-label="State" className="min-w-[8rem]" />
        </span>
      )}
      {scope.tier && (
        <span className="inline-flex items-center gap-1 rounded-full border border-ink-500 px-2 py-0.5 text-ink-100" data-tier-filter>
          {TIER_LABEL[scope.tier]}
          <button type="button" aria-label={`Clear ${TIER_LABEL[scope.tier]}`} onClick={() => set("tier", "")} className="text-ink-300 hover:text-ink-100">
            <X size={12} aria-hidden="true" />
          </button>
        </span>
      )}
      {scope.group && (
        <span className="inline-flex items-center gap-1 rounded-full border border-ink-500 px-2 py-0.5 text-ink-100" data-group-filter>
          Group {scope.group}
          <button type="button" aria-label="Clear group" onClick={() => set("group", "")} className="text-ink-300 hover:text-ink-100">
            <X size={12} aria-hidden="true" />
          </button>
        </span>
      )}
    </div>
  );
}

function CauseCell({ issue }: { issue: AwsIssue }) {
  const c = issue.cause;
  if (!causeFound(c)) return null;
  const by = [c.actor, whenWords(c.at)].filter(Boolean).join(", ");
  return (
    <>
      <span className="block truncate text-xs text-ink-100" title={c.text}>
        {c.text}
      </span>
      {by && <span className="block truncate text-2xs text-ink-300">{by}</span>}
    </>
  );
}

/**
 * The Open tab's columns on a wide screen, shared by the header and every
 * row so the severity badges line up: the tick box (with the write
 * permission), severity, the issue, the likely cause and the state.
 */
function openGrid(selectable: boolean): string {
  return selectable
    ? "sm:grid-cols-[1rem_4rem_minmax(0,1fr)_14rem_6.5rem]"
    : "sm:grid-cols-[4rem_minmax(0,1fr)_14rem_6.5rem]";
}

function OpenRow({
  issue,
  accountName,
  selectable,
  checked,
  onCheck,
}: {
  issue: AwsIssue;
  accountName: (id: string) => string;
  selectable: boolean;
  checked: boolean;
  onCheck: (v: boolean) => void;
}) {
  return (
    <li
      className={clsx(
        "grid grid-cols-[auto_minmax(0,1fr)] items-center gap-x-3 gap-y-1 border-b border-ink-500/40 px-4 py-2 last:border-b-0 sm:min-h-[3.25rem]",
        openGrid(selectable),
      )}
      data-issue={issue.id}
    >
      {/* On a phone the tick box and the badge share the first cell; on a wide screen each has its column. */}
      <span className="flex items-center gap-3 self-start sm:contents">
        {selectable && (
          <input
            type="checkbox"
            className="h-4 w-4 accent-link"
            aria-label={`Select ${issue.title}`}
            checked={checked}
            onChange={(e) => onCheck(e.target.checked)}
            data-select
          />
        )}
        <SeverityPill severity={issue.severity} />
      </span>
      <span className="min-w-0">
        <Link
          to={`/aws/issues/${encodeURIComponent(issue.id)}`}
          title={issue.title}
          className="block break-words text-sm text-ink-50 hover:underline sm:truncate"
        >
          {issue.title}
        </Link>
        <span className="mt-0.5 block" data-where>
          <MetaParts parts={whereParts(issue, accountName)} className="text-2xs" />
        </span>
      </span>
      {/* With no likely cause the cell keeps its desktop column but takes no row on a phone. */}
      <span className={clsx("col-start-2 min-w-0 sm:col-start-auto", !causeFound(issue.cause) && "hidden sm:block")} data-cause>
        <CauseCell issue={issue} />
      </span>
      <span className="col-start-2 sm:col-start-auto sm:text-right">
        <StateBadge state={issue.state} />
      </span>
    </li>
  );
}

function RejectedRow({
  issue,
  accountName,
  canWrite,
  onReopen,
  reopening,
}: {
  issue: AwsIssue;
  accountName: (id: string) => string;
  canWrite: boolean;
  onReopen: () => void;
  reopening: boolean;
}) {
  const review = issue.rejection?.review_on;
  return (
    <li className="flex flex-wrap items-start gap-x-3 gap-y-1.5 border-b border-ink-500/40 px-4 py-2.5 last:border-b-0" data-issue={issue.id} data-rejected>
      {/* On a phone the title and the rejected-by line keep the whole row; the review date and Reopen wrap below. */}
      <span className="flex min-w-0 basis-full items-start gap-3 sm:flex-1 sm:basis-0" data-title-row>
        <SeverityPill severity={issue.severity} />
        <span className="min-w-0 flex-1">
          <Link to={`/aws/issues/${encodeURIComponent(issue.id)}`} className="block break-words text-sm text-ink-50 hover:underline">
            {issue.title}
          </Link>
          <span className="mt-0.5 block" title={issue.rejection?.reason} data-rejected-line>
            <MetaParts parts={rejectedParts(issue, accountName)} className="text-2xs" />
          </span>
        </span>
      </span>
      <span className="ml-auto flex shrink-0 items-center gap-3" data-row-actions>
        {review && (
          <span className="text-xs text-ink-300" data-review-on>
            Review on {review}
          </span>
        )}
        {canWrite && (
          <button type="button" className="btn" onClick={onReopen} disabled={reopening} data-reopen>
            Reopen
          </button>
        )}
      </span>
    </li>
  );
}

function NotAssessedList({ page, accountName }: { page: IssuesPageData; accountName: (id: string) => string }) {
  const toast = useToast();
  const [open, setOpen] = useState(false);
  const panelId = useId();
  // One line per account, rule and permission; the Regions of a per-Region gap are named once.
  const rows = groupNotAssessed(page.not_assessed);
  // Rules that ran but left some items unjudged on purpose: a quiet line each, with nothing to add or copy.
  const notes = (page.not_assessed ?? []).flatMap((a) => (a.notes ?? []).map((n) => ({ account: a.account, ...n })));
  if (rows.length === 0 && notes.length === 0) return null;
  const copy = async (actions: string[]) => {
    const ok = await copyText(fixStatement(actions));
    toast.push(
      ok
        ? { tone: "ok", title: "Permission copied" }
        : {
            tone: "error",
            title: "Copy failed",
            description: "Select the actions and copy them manually.",
          },
    );
  };
  return (
    <section className="card" aria-labelledby="issues-not-assessed" data-not-assessed>
      <div className="card-header">
        <h2 id="issues-not-assessed" className="card-title">
          Not assessed
        </h2>
        <Link to="/aws/coverage" className="text-xs text-link hover:underline">
          Coverage ›
        </Link>
      </div>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2.5 text-xs text-ink-300" data-not-assessed-summary>
        {notAssessedParts(rows.length, notes.length).map((part) => (
          <span key={part}>{part}</span>
        ))}
        <button
          type="button"
          className="text-link hover:underline"
          aria-expanded={open}
          aria-controls={panelId}
          onClick={() => setOpen((v) => !v)}
          data-not-assessed-toggle
        >
          {open ? "Hide" : "Show"}
        </button>
      </div>
      <div id={panelId} hidden={!open} data-not-assessed-panel>
        {rows.length > 0 && (
          <ul className="mx-4 mb-4 space-y-2 rounded border border-dashed border-ink-500 px-3 py-2 text-xs text-ink-300">
            {rows.map((r) => {
              const add = r.add;
              return (
                <li key={`${r.account}:${r.rule}:${add.join(",")}:${r.missing.join(",")}`} className="flex flex-wrap items-start gap-x-3 gap-y-1" data-not-assessed-row>
                  <span className="min-w-0 flex-1">
                    {accountName(r.account)}
                    {r.regions.length > 0 && (
                      <span className="ml-3">
                        <RegionList regions={r.regions} />
                      </span>
                    )}
                    : {ruleWords(r.rule)}, needs {r.missing.join(", ")}
                    {r.fix ? (
                      <span className="block text-ink-200" data-fix>
                        <Breakable text={r.fix} />
                      </span>
                    ) : (
                      add.length > 0 && (
                        <span className="block">
                          Add this permission:{" "}
                          <span className="font-mono text-ink-100" data-add>
                            {add.map((action, i) => (
                              <Fragment key={action}>
                                {i > 0 && ", "}
                                <Breakable text={action} />
                              </Fragment>
                            ))}
                          </span>
                        </span>
                      )
                    )}
                  </span>
                  {add.length > 0 && (
                    <button
                      type="button"
                      className="btn shrink-0"
                      onClick={() => void copy(add)}
                      aria-label={`Copy the permission for ${ruleWords(r.rule)}`}
                      data-copy-add
                    >
                      <Copy size={12} aria-hidden="true" />
                      Copy
                    </button>
                  )}
                </li>
              );
            })}
          </ul>
        )}
        {notes.length > 0 && (
          <ul className="mx-4 mb-4 space-y-1 text-xs text-ink-300" data-rule-notes>
            {notes.map((n, i) => (
              <li key={`${n.account}:${n.rule}:${i}`} data-rule-note={n.rule}>
                {accountName(n.account)}: {ruleWords(n.rule)}. {n.note}
              </li>
            ))}
          </ul>
        )}
      </div>
    </section>
  );
}

/** The search box: types freely, and sets the URL's q once typing stops. */
function SearchBox({ value, onSearch }: { value: string; onSearch: (q: string) => void }) {
  const [text, setText] = useState(value);
  const [synced, setSynced] = useState(value);
  // The URL changed under the box (back, a link): show what it says.
  if (value !== synced) {
    setSynced(value);
    setText(value);
  }
  useEffect(() => {
    if (text === value) return;
    const t = window.setTimeout(() => onSearch(text), SEARCH_DEBOUNCE_MS);
    return () => window.clearTimeout(t);
  }, [text, value, onSearch]);
  return (
    <label className="relative flex items-center">
      <span className="sr-only">Search issues</span>
      <Search size={12} aria-hidden="true" className="pointer-events-none absolute left-2 text-ink-300" />
      <input
        type="search"
        value={text}
        maxLength={SEARCH_MAX}
        onChange={(e) => setText(e.target.value)}
        placeholder="Search issues"
        className="input h-7 w-52 pl-6 text-xs"
        data-search
      />
    </label>
  );
}

/** The footer under the rows: the range, Previous and Next, and the page size. */
function PageFooter({
  range,
  canPrevious,
  canNext,
  busy,
  size,
  onPrevious,
  onNext,
  onSize,
}: {
  range: string;
  canPrevious: boolean;
  canNext: boolean;
  busy: boolean;
  size: IssuePageSize;
  onPrevious: () => void;
  onNext: () => void;
  onSize: (size: IssuePageSize) => void;
}) {
  return (
    <nav
      aria-label="Issue pages"
      className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 border-t border-ink-500/40 px-4 py-2.5 text-xs text-ink-300"
      data-paging
    >
      <span className="tabular-nums" aria-live="polite" data-range>
        {range}
      </span>
      <span className="flex flex-wrap items-center gap-x-4 gap-y-2">
        <span className="inline-flex items-center gap-1.5">
          <span aria-hidden="true">Rows per page</span>
          <Dropdown
            value={String(size)}
            options={ISSUE_PAGE_SIZES.map((n) => ({ value: String(n), label: String(n) }))}
            onChange={(v) => {
              const n = Number(v);
              if (isIssuePageSize(n)) onSize(n);
            }}
            aria-label="Rows per page"
            className="min-w-[4.5rem]"
          />
        </span>
        <span className="inline-flex items-center gap-1.5">
          {/* aria-disabled, not disabled: the button keeps focus while the next page loads or on the last page. */}
          <button
            type="button"
            className="btn aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
            onClick={() => !(busy || !canPrevious) && onPrevious()}
            aria-disabled={busy || !canPrevious}
            data-previous
          >
            <ChevronLeft size={12} aria-hidden="true" />
            Previous
          </button>
          <button
            type="button"
            className="btn aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
            onClick={() => !(busy || !canNext) && onNext()}
            aria-disabled={busy || !canNext}
            data-next
          >
            Next
            <ChevronRight size={12} aria-hidden="true" />
          </button>
        </span>
      </span>
    </nav>
  );
}

export function AwsIssuesPage() {
  const [params, setParams] = useSearchParams();
  const scope = scopeFromParams(params);
  const legacyId = params.get("id");
  const set = (k: string, v: string) => {
    const next = new URLSearchParams(params);
    if (v) next.set(k, v);
    else next.delete(k);
    setParams(next, { replace: true });
  };
  const setTab = (tab: "open" | "rejected") => {
    const next = new URLSearchParams(params);
    if (tab === "rejected") next.set("tab", "rejected");
    else next.delete("tab");
    setParams(next, { replace: true });
  };
  const onSearch = useCallback(
    (v: string) =>
      setParams(
        (prev) => {
          const next = new URLSearchParams(prev);
          if (v.trim()) next.set("q", v.slice(0, SEARCH_MAX));
          else next.delete("q");
          return next;
        },
        { replace: true },
      ),
    [setParams],
  );
  const known = useAwsAccounts();
  const canWrite = useIssuesWrite();
  const retry = useRetryUnlessForbidden();
  const toast = useToast();
  const qc = useQueryClient();
  const scopeKey = JSON.stringify(scopeQuery(scope));
  const q = useMemo(() => JSON.parse(scopeKey) as AwsIssuesQuery, [scopeKey]);
  const tab = scope.tab;

  // The page size this viewer chose; any scope or size change starts again from page 1.
  const [pageSize, setPageSize] = useState<IssuePageSize>(() => readIssuePageSize());
  const pagingKey = `${scopeKey}|${pageSize}`;
  const [stackState, setStack] = useState<PageStack>(() => firstPage(pagingKey));
  if (stackState.key !== pagingKey) setStack(firstPage(pagingKey));
  const stack = stackFor(stackState, pagingKey);
  const index = pageIndex(stack);
  const cursor = pageCursor(stack);
  const headKey = useMemo(() => ["aws-issues", q, pageSize, ""] as const, [q, pageSize]);

  const pageQuery = (at: string) => ({
    queryKey: ["aws-issues", q, pageSize, at],
    queryFn: () => api.awsIssues({ ...q, limit: pageSize, cursor: at || undefined }),
    retry: (n: number, e: unknown) => !invalidCursor(e) && !invalidFilter(e) && !invalidOwner(e) && retry(n, e),
  });
  const list = useQuery({
    ...pageQuery(cursor),
    // A page Next has just read is shown as read, not read a second time.
    staleTime: PAGE_FRESH_MS,
    // While the next page loads, the shown rows stay; another scope or size shows the loading state.
    placeholderData: (prev, prevQuery) =>
      prevQuery && JSON.stringify(prevQuery.queryKey[1]) === scopeKey && prevQuery.queryKey[2] === pageSize ? prev : undefined,
    // Page 1 is read again every minute and replaced in place; a later page never moves under the reader.
    refetchInterval: index === 0 ? HEAD_REFRESH_MS : false,
    refetchOnWindowFocus: false,
    enabled: !legacyId,
  });
  const data = list.data;
  // The selector lists the Regions with at least one issue, whatever the other filters.
  const { regions, known: regionsKnown } = useHeldRegions(data?.regions, scope.region);
  const settled = list.isSuccess && !list.isPlaceholderData;

  // Page 1 as it was when the reader left it: a later page's minute read is compared with it.
  const [baseline, setBaseline] = useState<{ key: string; page: IssuesPageData } | null>(null);
  const base = baseline?.key === pagingKey ? baseline.page : undefined;
  // The latest read of page 1 while a later page shows, and whether it differs from the baseline.
  const [latest, setLatest] = useState<{ key: string; head: IssuesPageData | null; changed: boolean }>({
    key: pagingKey,
    head: null,
    changed: false,
  });
  const latestKey = `${pagingKey}|${index > 0 ? "later" : "first"}`;
  if (latest.key !== latestKey) setLatest({ key: latestKey, head: null, changed: false });
  const fresh = latest.key === latestKey ? latest : { head: null, changed: false };

  // Counts the reader's own writes: a minute's read that started before one
  // compares with a page 1 the write has already moved, so its answer is dropped.
  const writes = useRef(0);
  useEffect(() => {
    if (index === 0 || !settled) return;
    const timer = window.setInterval(() => {
      if (document.visibilityState === "hidden") return;
      const started = writes.current;
      api.awsIssues({ ...q, limit: pageSize }).then(
        (head) => {
          if (started !== writes.current) return;
          const { changed } = headRefresh(index, base, head, tab);
          if (!base) setBaseline({ key: pagingKey, page: head });
          setLatest((prev) => ({ key: latestKey, head, changed: changed || (prev.key === latestKey && prev.changed) }));
        },
        () => undefined, // Keep what is shown; the next minute tries again.
      );
    }, HEAD_REFRESH_MS);
    return () => window.clearInterval(timer);
  }, [index, settled, q, pageSize, base, tab, pagingKey, latestKey]);

  // Next reads the next page before it moves, so a page that fails to load leaves the shown rows in place.
  const [moving, setMoving] = useState(false);
  const [nextFailed, setNextFailed] = useState<string | null>(null);
  const goNext = () => {
    const next = data?.next_cursor;
    if (!data || !next || moving || list.isPlaceholderData) return;
    const from = stack;
    const leaving = data;
    setMoving(true);
    setNextFailed(null);
    qc.fetchQuery(pageQuery(next)).then(
      () => {
        setMoving(false);
        if (pageIndex(from) === 0) setBaseline({ key: from.key, page: leaving });
        setStack((now) => (now === from ? nextPage(from, next) : now));
      },
      (e: unknown) => {
        setMoving(false);
        // A cursor the server no longer takes: start again from page 1, without a word.
        if (invalidCursor(e)) {
          setStack(firstPage(from.key));
          void qc.resetQueries({ queryKey: headKey, exact: true });
        } else setNextFailed(`${from.key}|${pageIndex(from)}`);
      },
    );
  };
  const nextError = nextFailed === `${pagingKey}|${index}`;
  const goPrevious = () => {
    if (index === 0 || moving || list.isPlaceholderData) return;
    setNextFailed(null);
    setStack(previousPage(stack));
  };
  const changeSize = (size: IssuePageSize) => {
    saveIssuePageSize(size);
    setPageSize(size);
  };

  // After Show latest the button is gone; once page 1 is back, focus goes to the queue, not the page body.
  const queueRef = useRef<HTMLElement>(null);
  const [focusQueue, setFocusQueue] = useState(false);
  const showLatest = () => {
    // The latest page 1 shows at once and is read again behind it.
    if (fresh.head) qc.setQueryData(headKey, fresh.head);
    void qc.invalidateQueries({ queryKey: headKey, exact: true, refetchType: "none" });
    setStack(firstPage(pagingKey));
    setFocusQueue(true);
  };
  useEffect(() => {
    if (!focusQueue || !list.isSuccess || list.isFetching) return;
    queueRef.current?.focus();
    setFocusQueue(false);
  }, [focusQueue, list.isSuccess, list.isFetching]);

  // A cursor the server no longer takes: start again from page 1, without a word.
  const cursorRefused = invalidCursor(list.error);

  // An owner the server cannot use is dropped from the URL, with one plain line saying so.
  const ownerRefused = Boolean(scope.owner) && invalidOwner(list.error);
  const [ownerDropped, setOwnerDropped] = useState(false);
  useEffect(() => {
    if (!ownerRefused) return;
    setOwnerDropped(true);
    set("owner", "");
    // eslint-disable-next-line react-hooks/exhaustive-deps -- reacts to the refusal only
  }, [ownerRefused]);
  useEffect(() => {
    if (!cursorRefused) return;
    setStack(firstPage(pagingKey));
    void qc.resetQueries({ queryKey: headKey, exact: true });
  }, [cursorRefused, pagingKey, headKey, qc]);

  const shown = useMemo(() => data?.items ?? [], [data]);
  const accountName = known.name;

  // Ticked rows belong to one scope and page; another starts with none.
  const tickKey = `${pagingKey}|${index}`;
  const [ticked, setTicked] = useState<{ key: string; ids: Set<string> }>({ key: tickKey, ids: new Set() });
  if (ticked.key !== tickKey) setTicked({ key: tickKey, ids: new Set() });
  // Only ticked rows that are listed now count: a row gone after a refresh is never rejected unseen.
  const listedIds = new Set(shown.map((i) => i.id));
  const selected = ticked.key === tickKey && scope.tab === "open" ? new Set([...ticked.ids].filter((id) => listedIds.has(id))) : new Set<string>();
  const setSelected = (ids: Set<string>) => setTicked({ key: tickKey, ids });
  const [rejecting, setRejecting] = useState(false);

  const refresh = () => {
    writes.current += 1;
    // The shown page is read again, so it is current: no "changed" bar.
    setLatest({ key: latestKey, head: null, changed: false });
    void qc.invalidateQueries({ queryKey: ["aws-issues"] });
    void qc.invalidateQueries({ queryKey: ["aws-overview"] });
    // On a later page the reader's own write moved page 1 too: that read is the new baseline.
    if (index > 0) {
      const key = pagingKey;
      const at = latestKey;
      qc.fetchQuery({ queryKey: headKey, queryFn: () => api.awsIssues({ ...q, limit: pageSize }) }).then(
        (page) => {
          setBaseline({ key, page });
          // A new baseline is current by definition: any bar raised meanwhile is cleared.
          setLatest((prev) => (prev.key === at ? { key: at, head: null, changed: false } : prev));
        },
        () => undefined,
      );
    }
  };
  const bulk = useMutation({
    mutationFn: (body: { reason: string; review_on?: string }) => api.awsIssuesReject({ ids: [...selected], ...body }),
    onSuccess: (res) => {
      const words = bulkResultText(res.results ?? []);
      toast.push({
        tone: words.ok ? "ok" : "info",
        title: words.title,
        description: words.description,
      });
      setSelected(new Set());
      setRejecting(false);
      refresh();
    },
    onError: (e) => {
      if (staleWrite(e)) refresh();
    },
  });
  const reopen = useMutation({
    mutationFn: (id: string) => api.awsIssueReopen(id),
    onSuccess: () => {
      toast.push({ tone: "ok", title: "Issue reopened" });
      refresh();
    },
    onError: (e) => {
      toast.push({
        tone: "error",
        title: "The issue could not be reopened",
        description: staleWrite(e) ? "It changed; the list now shows it as it is." : "Try again.",
      });
      if (staleWrite(e)) refresh();
    },
  });

  if (legacyId) return <Navigate to={`/aws/issues/${encodeURIComponent(legacyId)}`} replace />;

  // Counts are the server's for the whole filter, so the latest read of page 1 may update them.
  const counts = fresh.head ?? data;
  const rejectedCount = counts?.rejected_count ?? counts?.summary?.rejected_count;
  const anyRead = (counts?.summary?.accounts_read ?? 0) > 0;
  const selectable = canWrite && scope.tab === "open";
  const visibleIds = shown.map((i) => i.id);
  const allTicked = visibleIds.length > 0 && visibleIds.every((id) => selected.has(id));
  const tooMany = selected.size > AWS_ISSUES_BULK_MAX;
  const filtered = Boolean(scope.kind || scope.severity || scope.state || scope.tier || scope.group || scope.q || scope.region || scope.owner);
  // The server counts the whole filter in the same read as the shown page.
  const total = data?.total ?? null;
  const busy = moving || list.isPlaceholderData;
  // Partial data is said once, behind the warnings icon in the top bar.
  const warnings = data?.enabled && (data.summary?.accounts_total ?? 0) > 0 ? pageWarnings(coverageWarning((counts ?? data).warning)) : [];

  let body: React.ReactNode;
  if (list.isPending || ((cursorRefused || ownerRefused) && !data)) {
    body = (
      <div className="space-y-4" data-loading>
        <SkCard lines={2} />
        <SkCard lines={6} />
      </div>
    );
  } else if (list.isError && !data) {
    body = <PageError error={list.error} onRetry={() => void list.refetch()} retrying={list.isFetching} what="Issues" />;
  } else if (!data?.enabled) {
    body = <AwsOff />;
  } else if ((data.summary?.accounts_total ?? 0) === 0) {
    body = <NoAccounts />;
  } else {
    body = (
      <>
        <Summary page={counts ?? data} />
        <Filters scope={scope} set={set} />
        {ownerDropped && !scope.owner && (
          <p className="text-xs text-ink-300" data-owner-dropped>
            That resource filter could not be used. Showing all issues.
          </p>
        )}
        {scope.owner && (
          <div className="flex flex-wrap items-center gap-2 text-xs text-ink-300" data-owner-filter>
            <span>Resource</span>
            <span className="inline-flex max-w-full items-center gap-1 rounded-full border border-accent/60 bg-accent/10 py-0.5 pl-2.5 pr-1 font-mono text-link">
              <span className="truncate" title={scope.owner}>
                {ownerShortId(scope.owner)}
              </span>
              <button
                type="button"
                className="rounded-full p-0.5 hover:bg-accent/20"
                aria-label={`Remove filter ${scope.owner}`}
                onClick={() => set("owner", "")}
              >
                <X size={11} aria-hidden="true" />
              </button>
            </span>
          </div>
        )}
        <section ref={queueRef} tabIndex={-1} aria-label="Issue list" aria-busy={busy} className="card min-w-0 focus:outline-none" data-queue>
          <div role="tablist" aria-label="Issues" className="flex gap-4 border-b border-ink-500/40 px-4 text-sm">
            {(["open", "rejected"] as const).map((tab) => (
              <button
                key={tab}
                type="button"
                role="tab"
                id={`issues-tab-${tab}`}
                aria-selected={scope.tab === tab}
                aria-controls="issues-tabpanel"
                onClick={() => setTab(tab)}
                className={clsx(
                  "-mb-px border-b-2 py-2.5",
                  scope.tab === tab ? "border-accent text-ink-50" : "border-transparent text-ink-300 hover:text-ink-100",
                )}
                data-tab={tab}
              >
                {tab === "open" ? "Open" : "Rejected"}
                {tab === "rejected" && (
                  <span className="ml-1.5 rounded-full bg-ink-600 px-1.5 text-2xs tabular-nums text-ink-100" data-rejected-count>
                    {fmtNumber(rejectedCount)}
                  </span>
                )}
              </button>
            ))}
          </div>
          <div aria-live="polite" data-list-changed-live>
            {fresh.changed && index > 0 && (
              <div className="flex flex-wrap items-center gap-3 border-b border-ink-500/40 px-4 py-2 text-xs text-ink-200" data-list-changed>
                <span>The list has changed.</span>
                <button type="button" className="btn" onClick={showLatest}>
                  Show latest
                </button>
              </div>
            )}
          </div>
          <div role="tabpanel" id="issues-tabpanel" aria-labelledby={`issues-tab-${scope.tab}`}>
            {scope.tab === "open" &&
              (selected.size > 0 ? (
                <div className="flex flex-wrap items-center gap-3 border-b border-ink-500/40 bg-accent-subtle/40 px-4 py-2 text-xs" data-bulk-bar>
                  <input
                    type="checkbox"
                    className="h-4 w-4 accent-link"
                    aria-label="Select all listed issues"
                    checked={allTicked}
                    onChange={(e) => setSelected(new Set(e.target.checked ? visibleIds : []))}
                  />
                  <span className="font-medium text-ink-50" aria-live="polite">
                    {fmtNumber(selected.size)} selected
                  </span>
                  <button type="button" className="btn" onClick={() => setRejecting(true)} disabled={tooMany} data-bulk-reject>
                    Reject…
                  </button>
                  {tooMany && <span className="text-sev-warn">Reject at most {AWS_ISSUES_BULK_MAX} at a time</span>}
                  <button type="button" className="ml-auto text-ink-300 hover:text-ink-100" onClick={() => setSelected(new Set())}>
                    Clear
                  </button>
                </div>
              ) : (
                <div className={clsx("hidden items-center gap-x-3 border-b border-ink-500/40 px-4 py-2 text-2xs uppercase tracking-wider text-ink-300 sm:grid", openGrid(selectable))}>
                  {selectable && (
                    <span className="flex items-center">
                      <input
                        type="checkbox"
                        className="h-4 w-4 accent-link"
                        aria-label="Select all listed issues"
                        checked={false}
                        disabled={visibleIds.length === 0}
                        onChange={(e) => setSelected(new Set(e.target.checked ? visibleIds : []))}
                      />
                    </span>
                  )}
                  <span>Severity</span>
                  <span>Issue</span>
                  <span>Likely cause</span>
                  <span className="text-right">State</span>
                </div>
              ))}
            {shown.length > 0 ? (
              <ul>
                {shown.map((issue) =>
                  scope.tab === "open" ? (
                    <OpenRow
                      key={issue.id}
                      issue={issue}
                      accountName={accountName}
                      selectable={selectable}
                      checked={selected.has(issue.id)}
                      onCheck={(v) => {
                        const next = new Set(selected);
                        if (v) next.add(issue.id);
                        else next.delete(issue.id);
                        setSelected(next);
                      }}
                    />
                  ) : (
                    <RejectedRow
                      key={issue.id}
                      issue={issue}
                      accountName={accountName}
                      canWrite={canWrite}
                      onReopen={() => reopen.mutate(issue.id)}
                      reopening={reopen.isPending && reopen.variables === issue.id}
                    />
                  ),
                )}
              </ul>
            ) : !anyRead ? (
              <p className="m-4 rounded border border-dashed border-ink-500 px-3 py-2 text-xs text-ink-300" data-not-read>
                Not assessed: no account was read
              </p>
            ) : index > 0 ? (
              <p className="px-4 py-4 text-sm text-ink-200" data-empty-list>
                No more issues on this page
              </p>
            ) : (
              <p className="px-4 py-4 text-sm text-ink-200" data-empty-list>
                {scope.tab === "rejected"
                  ? filtered
                    ? "No rejected issues match these filters"
                    : "No rejected issues"
                  : filtered
                    ? "No open issues match these filters"
                    : "No open issues"}
              </p>
            )}
            {(shown.length > 0 || index > 0) && (
              <PageFooter
                range={pageRange(index, pageSize, shown.length, total)}
                canPrevious={index > 0}
                canNext={Boolean(data.next_cursor)}
                busy={busy}
                size={pageSize}
                onPrevious={goPrevious}
                onNext={goNext}
                onSize={changeSize}
              />
            )}
            {nextError && (
              <p className="px-4 pb-3 text-xs text-sev-critical" role="alert" data-next-error>
                The next issues could not be loaded. Try again.
              </p>
            )}
          </div>
        </section>
        <NotAssessedList page={data} accountName={accountName} />
      </>
    );
  }

  return (
    <AwsPage title="Issues" crumbs={[{ label: "Issues" }]} warnings={warnings}>
      <ScopeBar
        accounts={known.accounts.map((a) => ({
          id: a.account_id,
          name: a.display_name || a.account_id,
        }))}
        regions={regions}
        regionsKnown={regionsKnown}
        account={scope.account}
        region={scope.region}
        onAccount={(v) => set("account", v)}
        onRegion={(v) => set("region", v)}
      >
        <SearchBox value={scope.q} onSearch={onSearch} />
        <IssuesExportMenu pdfHref={reportHref(scope)} disabled={!data?.enabled} />
      </ScopeBar>
      {body}
      {rejecting && (
        <RejectDialog
          count={selected.size}
          onCancel={() => {
            setRejecting(false);
            bulk.reset();
          }}
          onReject={(b) => bulk.mutate(b)}
          pending={bulk.isPending}
          error={bulk.error}
        />
      )}
    </AwsPage>
  );
}
