import { useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import clsx from "clsx";
import { AlertTriangle, ArrowUpToLine, ChevronDown, ChevronRight, Copy } from "lucide-react";
import { SkCard } from "@/components/Skeleton";
import { useToast } from "@/components/toastContext";
import { copyText } from "@/lib/clipboard";
import { useRetryUnlessForbidden } from "@/lib/access";
import { api } from "@/lib/api";
import {
  accountListText,
  ACCOUNT_SOURCE,
  budgetSettingLink,
  CALLS_PER_DAY_SETTING,
  cappedLine,
  coverageTitle,
  dailyBudgetHolds,
  dailyBudgetLimits,
  fixStatement,
  fmtNumber,
  notGapsText,
  notReadLine,
  offRegions,
  slowedByAccount,
  sourceWords,
  type CostBudget,
  type CoverageNote,
  type CoverageRow,
  type CoverageView,
  type SlowedRead,
} from "@/lib/awsEstate";
import { AwsOff, AwsPage, NoAccounts, PageError, ScopeBar } from "../shared/AwsPage";
import { useAwsAccounts } from "../shared/useAwsAccounts";
import { useHeldRegions } from "../shared/useHeldRegions";
import { SummaryCard, SummaryNumber } from "../shared/SummaryCard";
import { RegionList, RegionWords } from "../issues/parts";

// AWS / Coverage: what the stored reads could not cover and why. Every read
// ends in one of five outcomes; only Not read and Capped are gaps. Off in
// AWS is the account's choice and names the check that can't run. Not set
// and not offered are answers, folded away.

type Names = (id: string) => string;

function rowKey(r: CoverageRow): string {
  return `${r.source}:${r.operation ?? ""}:${r.reason}:${r.accounts.join(",")}`;
}

/**
 * Kept judgements, as quiet lines: the server's sentence as text and the
 * accounts by name. Muted, with no warning colour or icon: a note is not
 * a gap.
 */
function NoteLines({ notes, names, total }: { notes: CoverageNote[]; names: Names; total: number }) {
  if (notes.length === 0) return null;
  return (
    <>
      {notes.map((n, i) => (
        <p key={`${n.source}:${n.kept_from}:${i}`} className="mt-0.5 text-xs italic text-ink-300" data-note={n.because}>
          <RegionWords text={n.note} />
          {n.accounts.length > 0 && <span className="ml-3 not-italic">{accountListText(n.accounts.map(names), total)}</span>}
        </p>
      ))}
    </>
  );
}

/** Cause sentences shown on a row; the rest fold into "+N". */
const CAUSES_SHOWN = 2;

/**
 * What kept a capped or too-busy row from reading it all: the server's
 * sentences as plain text, the first two and "+N" for the rest.
 */
function CauseLines({ causes }: { causes?: string[] }) {
  const all = (causes ?? []).filter((c) => c.trim() !== "");
  if (all.length === 0) return null;
  const shown = all.slice(0, CAUSES_SHOWN);
  const more = all.length - shown.length;
  return (
    <>
      {shown.map((cause, i) => (
        <p key={`${i}:${cause}`} className="break-words text-xs text-ink-300">
          <span data-cause>{cause}</span>
          {more > 0 && i === shown.length - 1 && (
            <span className="ml-1.5 text-ink-200" title={all.slice(CAUSES_SHOWN).join("\n")} data-cause-more>
              +{more}
            </span>
          )}
        </p>
      ))}
    </>
  );
}

const LINK = "text-xs text-link hover:underline focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent";

/** The fix for reads the daily call budget holds: a link to the calls-a-day setting. */
function RaiseCallsLink({ where }: { where: string }) {
  return (
    <Link to={CALLS_PER_DAY_SETTING} aria-label={where ? `Raise calls per day for ${where}` : undefined} className={LINK} data-raise-calls>
      Raise calls per day ›
    </Link>
  );
}

/** The calls-a-day link on a line of its own, under a row's text. */
function RaiseCallsPerDay({ where }: { where: string }) {
  return (
    <p className="break-words text-xs">
      <RaiseCallsLink where={where} />
    </p>
  );
}

/** Each note on the first row of its source, in page order; the rest have no row. */
function placeNotes(view: CoverageView): { byRow: Map<string, CoverageNote[]>; loose: CoverageNote[] } {
  const byRow = new Map<string, CoverageNote[]>();
  const loose: CoverageNote[] = [];
  const rows = [...view.not_read, ...view.capped, ...view.off_in_aws];
  for (const note of view.notes ?? []) {
    const row = rows.find((r) => r.source === note.source);
    if (!row) {
      loose.push(note);
      continue;
    }
    const k = rowKey(row);
    byRow.set(k, [...(byRow.get(k) ?? []), note]);
  }
  return { byRow, loose };
}

function NotReadRow({ row, names, total, notes = [] }: { row: CoverageRow; names: Names; total: number; notes?: CoverageNote[] }) {
  const toast = useToast();
  const [open, setOpen] = useState(false);
  const fix = row.fix ?? [];
  const canExpand = fix.length > 0;
  const copyFix = async () => {
    const ok = await copyText(fixStatement(fix));
    toast.push({ tone: ok ? "ok" : "error", title: ok ? "Fix copied" : "Copy failed" });
  };
  const title = coverageTitle(row, names);
  const line = notReadLine(row, row.accounts.map(names), total);
  let action: React.ReactNode = null;
  if (fix.length > 0) {
    action = (
      <button type="button" className="text-xs text-link hover:underline" onClick={() => void copyFix()} data-copy-fix>
        Copy fix
      </button>
    );
  } else if (row.source === ACCOUNT_SOURCE) {
    action = (
      <Link to="/aws/settings" className="text-xs text-link hover:underline">
        Settings ›
      </Link>
    );
  } else if (row.source.startsWith("organizations")) {
    action = (
      <Link to="/aws/topology" className="text-xs text-link hover:underline">
        Label accounts ›
      </Link>
    );
  } else if (row.reason === "not_on_plan") {
    action = <span className="text-xs text-ink-300">Plan</span>;
  }
  return (
    <li className="border-t border-ink-500/40" data-row={row.source} data-outcome="not_read">
      <div className="grid min-w-0 grid-cols-[1.25rem_minmax(0,1fr)] items-start gap-x-2 px-4 py-2.5 md:grid-cols-[1.25rem_minmax(0,1fr)_minmax(0,1fr)_auto] md:gap-x-6">
        {canExpand ? (
          <button
            type="button"
            className="mt-0.5 text-ink-300 hover:text-ink-100"
            aria-expanded={open}
            aria-label={`${open ? "Hide" : "Show"} the fix for ${title}`}
            onClick={() => setOpen((o) => !o)}
          >
            {open ? <ChevronDown size={14} aria-hidden="true" /> : <ChevronRight size={14} aria-hidden="true" />}
          </button>
        ) : (
          <span aria-hidden="true" />
        )}
        <div className="min-w-0">
          <p className="truncate text-sm font-medium text-ink-50" title={title}>
            {title}
          </p>
          <p className="text-xs text-ink-300" data-line>
            {line}
          </p>
          <CauseLines causes={row.causes} />
          {dailyBudgetLimits(row) && <RaiseCallsPerDay where={accountListText(row.accounts.map(names))} />}
          <NoteLines notes={notes} names={names} total={total} />
        </div>
        <p className="col-start-2 text-xs text-ink-300 md:col-start-auto md:self-center" data-hides>
          {row.hides ? `Hides: ${row.hides}` : ""}
        </p>
        <div className="col-start-2 md:col-start-auto md:self-center md:text-right">{action}</div>
      </div>
      {open && canExpand && (
        <div className="px-4 pb-3 pl-11" data-fix>
          <p className="mb-2 text-xs text-ink-300">Add this to the read role in each account, then read again</p>
          <div className="relative max-w-xl rounded border border-ink-500/60 bg-surface-sunken">
            <button type="button" className="btn absolute right-2 top-2 px-2 py-0.5 text-2xs" onClick={() => void copyFix()}>
              <Copy size={11} aria-hidden="true" />
              Copy fix
            </button>
            <pre className="overflow-x-auto p-3 pr-24 font-mono text-xs text-ink-100">{fixStatement(fix)}</pre>
          </div>
        </div>
      )}
    </li>
  );
}

function CappedRow({
  row,
  names,
  total,
  notes = [],
  budgets,
}: {
  row: CoverageRow;
  names: Names;
  total: number;
  notes?: CoverageNote[];
  budgets?: readonly CostBudget[];
}) {
  const where = row.accounts.map(names);
  const title = `${coverageTitle(row, names)}${where.length > 0 && where.length <= 2 ? ` in ${accountListText(where)}` : ""}`;
  // One Settings link per row, always in the same column: the calls-a-day
  // setting when the daily call budget holds the row, else the cycle budget.
  return (
    <li
      className="grid min-w-0 gap-x-6 gap-y-1 border-t border-ink-500/40 px-4 py-2.5 pl-11 md:grid-cols-[minmax(0,1fr)_auto]"
      data-row={row.source}
      data-outcome="capped"
    >
      <div className="min-w-0">
        <p className="truncate text-sm font-medium text-ink-50" title={title}>
          {title}
        </p>
        <p className="text-xs text-ink-300" data-line>
          {cappedLine(row)}
        </p>
        <CauseLines causes={row.causes} />
        <NoteLines notes={notes} names={names} total={total} />
      </div>
      <div className="md:pt-0.5 md:text-right" data-row-link>
        {dailyBudgetLimits(row) ? (
          <RaiseCallsLink where={accountListText(where)} />
        ) : (
          <Link to={budgetSettingLink(row.source, budgets)} className={LINK}>
            Budget in Settings ›
          </Link>
        )}
      </div>
    </li>
  );
}

/** Region lists longer than this show their first few and "+N more". */
const REGIONS_SHOWN = 4;
const REGIONS_FOLDED = 3;

/**
 * A Region list that folds when long: its first few names and "+N more",
 * which opens the rest and turns into "Show fewer".
 */
function FoldedRegions({ regions }: { regions: string[] }) {
  const [open, setOpen] = useState(false);
  const long = regions.length > REGIONS_SHOWN;
  const shown = long && !open ? regions.slice(0, REGIONS_FOLDED) : regions;
  return (
    <>
      <RegionList regions={shown} />
      {long && (
        <>
          {" "}
          <button
            type="button"
            className="whitespace-nowrap rounded text-ink-100 underline decoration-ink-400 underline-offset-2 hover:text-ink-50 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent"
            aria-expanded={open}
            onClick={() => setOpen((v) => !v)}
            data-regions-toggle
          >
            {open ? "Show fewer" : `+${fmtNumber(regions.length - REGIONS_FOLDED)} more`}
          </button>
        </>
      )}
    </>
  );
}

/**
 * Where an Off in AWS service is off and on, by Region: "Off in 16 of 18
 * Regions, on in ap-southeast-1, ap-southeast-5". A long on list folds to
 * its first few with a button to show the rest.
 */
function OffRegionsLine({ row }: { row: CoverageRow }) {
  const where = offRegions(row);
  if (!where) return null;
  return (
    <p className="text-xs text-ink-300" data-regions>
      {where.lead}
      {where.onIn.length > 0 && (
        <>
          {", on in "}
          <FoldedRegions regions={where.onIn} />
        </>
      )}
    </p>
  );
}

function OffRow({ row, names, total, notes = [] }: { row: CoverageRow; names: Names; total: number; notes?: CoverageNote[] }) {
  const title = coverageTitle(row, names);
  const counted = row.total && row.total > 0 && row.seen !== undefined ? `${fmtNumber(row.seen)} of ${fmtNumber(row.total)}` : "";
  const where = accountListText(row.accounts.map(names), total);
  // Account names keep their own case; only "all 4 accounts" opens a line with a capital.
  const line = counted ? `${counted}, ${where}` : where.startsWith("all ") ? `A${where.slice(1)}` : where;
  return (
    <li className="grid min-w-0 gap-x-6 gap-y-1 border-t border-ink-500/40 px-4 py-2.5 pl-11 md:grid-cols-2" data-row={row.source} data-outcome="off_in_aws">
      <div className="min-w-0">
        <p className="truncate text-sm font-medium text-ink-50" title={title}>
          {title}
        </p>
        <p className="text-xs text-ink-300" data-line>
          {line}
        </p>
        <OffRegionsLine row={row} />
        <NoteLines notes={notes} names={names} total={total} />
      </div>
      <p className="self-center text-xs text-ink-300">{row.cant_run ? `Can't run: ${row.cant_run}` : ""}</p>
    </li>
  );
}

function Section({
  id,
  title,
  icon,
  children,
  footer,
}: {
  id: string;
  title: string;
  icon?: React.ReactNode;
  children: React.ReactNode;
  footer?: React.ReactNode;
}) {
  return (
    <section className="card min-w-0" aria-labelledby={`coverage-${id}`} data-section={id}>
      <h2 id={`coverage-${id}`} className="flex items-center gap-2 px-4 py-3 text-sm font-semibold text-ink-50">
        {icon}
        {title}
      </h2>
      <ul>{children}</ul>
      {footer && <div className="border-t border-ink-500/40 px-4 py-3">{footer}</div>}
    </section>
  );
}

function NotGaps({ view }: { view: CoverageView }) {
  const [open, setOpen] = useState(false);
  const { text, parts } = notGapsText(view.not_gaps);
  if (parts === 0) return null;
  return (
    <section className="card min-w-0" data-section="not-gaps">
      <button
        type="button"
        className="flex w-full min-w-0 items-center gap-3 px-4 py-3 text-left"
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
      >
        {open ? <ChevronDown size={14} aria-hidden="true" className="text-ink-300" /> : <ChevronRight size={14} aria-hidden="true" className="text-ink-300" />}
        <span className="shrink-0 text-sm text-ink-100">Not gaps ({parts})</span>
        {!open && <span className="truncate text-xs text-ink-300">{text}</span>}
      </button>
      {open && (
        <ul className="space-y-1 px-4 pb-3 pl-11 text-xs text-ink-200">
          {text.split(", ").map((t) => (
            <li key={t}>{t}</li>
          ))}
        </ul>
      )}
    </section>
  );
}

/** More slowed lines than this and the section starts folded. */
const SLOWED_OPEN_UP_TO = 4;

/**
 * Reads running slower than normal, by account: quiet Regions read less
 * often, and reads slowed to keep the daily call target. Not a gap: every
 * source still reads, only less often. Folded when the list is long.
 */
function SlowedReads({ reads, names }: { reads: SlowedRead[]; names: Names }) {
  const groups = slowedByAccount(reads);
  const lineCount = groups.reduce((n, g) => n + g.lines.length, 0);
  const [open, setOpen] = useState(lineCount <= SLOWED_OPEN_UP_TO);
  if (lineCount === 0) return null;
  return (
    <section className="card min-w-0" data-section="slowed">
      <h2 className="text-sm">
        <button
          type="button"
          className="flex w-full min-w-0 items-center gap-3 px-4 py-3 text-left focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent"
          aria-expanded={open}
          onClick={() => setOpen((o) => !o)}
        >
          {open ? <ChevronDown size={14} aria-hidden="true" className="text-ink-300" /> : <ChevronRight size={14} aria-hidden="true" className="text-ink-300" />}
          <span className="shrink-0 font-semibold text-ink-50">Slower reads ({fmtNumber(lineCount)})</span>
        </button>
      </h2>
      {open && (
        <ul className="px-4 pb-3 pl-11">
          {groups.map((g) => (
            <li key={g.account} className="min-w-0 py-1" data-slowed-account={g.account}>
              <p className="text-xs font-medium text-ink-100">{names(g.account)}</p>
              {/* A marker and a gap per line, so a line that wraps on a phone still reads as one. */}
              <ul className="mt-0.5 list-disc space-y-1 pl-4 text-xs text-ink-300 marker:text-ink-400">
                {g.lines.map((l) => (
                  <li key={l.key} data-slowed-line>
                    {l.regions.length > 0 && (
                      <>
                        <FoldedRegions regions={l.regions} />
                        {": "}
                      </>
                    )}
                    {l.text}
                  </li>
                ))}
              </ul>
              {dailyBudgetHolds(reads, g.account) && <RaiseCallsPerDay where={names(g.account)} />}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function Body({
  view,
  names,
  onReadAgain,
  canWrite,
  reading,
  budgets,
}: {
  view: CoverageView;
  names: Names;
  onReadAgain: () => void;
  canWrite: boolean;
  reading: boolean;
  budgets?: readonly CostBudget[];
}) {
  const s = view.summary;
  const total = s.accounts_total;
  const { byRow, loose } = placeNotes(view);
  return (
    <>
      <SummaryCard>
        <div className="flex flex-wrap items-start justify-between gap-3 px-4 pt-3">
          <dl className="flex flex-wrap items-end gap-x-10 gap-y-3" data-numbers>
            <SummaryNumber k="accounts" label="Accounts" value={`${s.accounts_read}/${s.accounts_total}`} />
            <SummaryNumber k="not_read" label="Not read" value={fmtNumber(s.not_read)} />
            <SummaryNumber k="capped" label="Capped" value={fmtNumber(s.capped)} />
            <SummaryNumber k="off_in_aws" label="Off in AWS" value={fmtNumber(s.off_in_aws)} />
          </dl>
          <button
            type="button"
            className="btn"
            onClick={onReadAgain}
            disabled={!canWrite || reading}
            title={canWrite ? undefined : "Your role can't start a read"}
            data-read-again
          >
            {reading ? "Reading…" : "Read again"}
          </button>
        </div>
      </SummaryCard>
      {view.not_read.length > 0 && (
        <Section id="not-read" title="Not read" icon={<AlertTriangle size={14} aria-hidden="true" className="text-sev-warn" />}>
          {view.not_read.map((r) => (
            <NotReadRow key={rowKey(r)} row={r} names={names} total={total} notes={byRow.get(rowKey(r))} />
          ))}
        </Section>
      )}
      {view.capped.length > 0 && (
        <Section id="capped" title="Capped" icon={<ArrowUpToLine size={14} aria-hidden="true" className="text-sev-warn" />}>
          {view.capped.map((r) => (
            <CappedRow key={rowKey(r)} row={r} names={names} total={total} notes={byRow.get(rowKey(r))} budgets={budgets} />
          ))}
        </Section>
      )}
      {view.off_in_aws.length > 0 && (
        <Section
          id="off-in-aws"
          title="Off in AWS"
          footer={
            <Link to="/aws/settings#collection-cost" className="text-xs text-link hover:underline">
              What each costs, in Settings ›
            </Link>
          }
        >
          {view.off_in_aws.map((r) => (
            <OffRow key={rowKey(r)} row={r} names={names} total={total} notes={byRow.get(rowKey(r))} />
          ))}
        </Section>
      )}
      {view.not_read.length === 0 && view.capped.length === 0 && view.off_in_aws.length === 0 && (
        <p className={clsx("card px-4 py-3 text-sm text-ink-200")} data-complete>
          Every source was read
        </p>
      )}
      <NotGaps view={view} />
      {view.slowed_reads && view.slowed_reads.length > 0 && <SlowedReads reads={view.slowed_reads} names={names} />}
      {loose.length > 0 && (
        <Section id="notes" title="Notes">
          {loose.map((n, i) => (
            <li key={`${n.source}:${n.kept_from}:${i}`} className="border-t border-ink-500/40 px-4 py-2.5 pl-11" data-loose-note={n.source}>
              <p className="text-sm text-ink-100">{sourceWords(n.source)}</p>
              <NoteLines notes={[n]} names={names} total={total} />
            </li>
          ))}
        </Section>
      )}
    </>
  );
}

export function AwsCoveragePage() {
  const [params, setParams] = useSearchParams();
  const account = params.get("account") ?? "";
  const region = params.get("region") ?? "";
  const known = useAwsAccounts();
  const qc = useQueryClient();
  const toast = useToast();
  const retry = useRetryUnlessForbidden();
  const coverage = useQuery({
    queryKey: ["aws-coverage", account, region],
    queryFn: () => api.awsCoverage({ account: account || undefined, region: region || undefined }),
    retry,
    refetchInterval: 60_000,
    refetchIntervalInBackground: false,
  });
  // Which cycle budget capped a row, so "Budget in Settings ›" lands on that budget's row. Optional: without it the link opens the card.
  const cost = useQuery({
    queryKey: ["aws-collection-cost"],
    queryFn: () => api.awsCollectionCost(),
    retry: false,
    enabled: (coverage.data?.capped.length ?? 0) > 0,
  });
  const readAgain = useMutation({
    mutationFn: async () => {
      const ids = account ? [account] : known.accounts.map((a) => a.account_id);
      await Promise.all(ids.map((id) => api.recheckAwsAccount(id)));
    },
    onSuccess: () => {
      toast.push({ tone: "ok", title: "Reading again" });
      void qc.invalidateQueries({ queryKey: ["aws-coverage"] });
    },
    onError: () => toast.push({ tone: "error", title: "Couldn't start a read" }),
  });
  const set = (k: string, v: string) => {
    const next = new URLSearchParams(params);
    if (v) next.set(k, v);
    else next.delete(k);
    setParams(next, { replace: true });
  };
  const view = coverage.data;
  // The selector lists the Regions with resources or a gap, not every Region Settings reads.
  const { regions, known: regionsKnown } = useHeldRegions(view?.regions, region, { buckets: false });
  let body: React.ReactNode;
  if (coverage.isPending) body = <SkCard lines={6} />;
  else if (coverage.isError) body = <PageError error={coverage.error} onRetry={() => void coverage.refetch()} retrying={coverage.isFetching} what="Coverage" />;
  else if (!view?.enabled) body = <AwsOff />;
  else if (view.summary.accounts_total === 0) body = <NoAccounts />;
  else body = <Body view={view} names={known.name} onReadAgain={() => readAgain.mutate()} canWrite={known.canWrite} reading={readAgain.isPending} budgets={cost.data?.enabled ? cost.data.budgets : undefined} />;
  return (
    <AwsPage title="Coverage" crumbs={[{ label: "Overview", to: "/aws/overview" }, { label: "Coverage" }]}>
      <ScopeBar
        accounts={known.accounts.map((a) => ({ id: a.account_id, name: a.display_name || a.account_id }))}
        regions={regions}
        regionsKnown={regionsKnown}
        account={account}
        region={region}
        onAccount={(v) => set("account", v)}
        onRegion={(v) => set("region", v)}
      />
      {body}
    </AwsPage>
  );
}
