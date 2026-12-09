import { Fragment } from "react";
import { useQuery } from "@tanstack/react-query";
import clsx from "clsx";
import { AlertTriangle, Info, Shield } from "lucide-react";
import { SkCard } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { isForbidden, useRetryUnlessForbidden } from "@/lib/access";
import { api, ApiError, type AwsAccount } from "@/lib/api";
import {
  budgetRowId,
  cappedLine,
  coverageTitle,
  COST_SOURCE_HINT,
  COST_SOURCE_LABEL,
  COST_SOURCES,
  costReadLabel,
  costPlanFor,
  costPlanProjected,
  costPlanReason,
  costPlanSlowdowns,
  costSourceLabel,
  fmtNumber,
  fmtUsd,
  monthEstimate,
  monthEstimateIsLowerBound,
  type CollectionCostView,
  type CostBudget,
  type CostBudgetAccount,
  type CoverageRow,
} from "@/lib/awsEstate";
import { CountFigure } from "./shared/SummaryCard";

// Settings / Collection cost: the calls Versus made in the last 24 hours,
// what they may cost a month, the calls by account and source, each
// budget per cycle, and the billed features that are off. Cost carries no
// colour; only a budget that was reached is marked.

function Num({ label, value, spoken }: { label: string; value: string; spoken?: string }) {
  return (
    <div className="min-w-[6rem]" data-number={label}>
      <dt className="text-xs text-ink-300">{label}</dt>
      <dd className="mt-0.5 font-mono text-2xl font-semibold tabular-nums text-ink-50">
        <CountFigure words={{ value, label: spoken, state: "read" }} />
      </dd>
    </div>
  );
}

function SectionTitle({ children }: { children: React.ReactNode }) {
  return <h3 className="text-2xs font-medium uppercase tracking-widest text-ink-300">{children}</h3>;
}

function EstimateLines({ view }: { view: CollectionCostView }) {
  const e = view.estimate_month;
  const lines: Array<{ k: string; label: string; value: string; muted?: boolean }> = [
    { k: "direct", label: "Requests AWS bills directly (S3, KMS, SQS)", value: fmtUsd(e.direct_usd) },
    {
      k: "guardduty",
      label: e.guardduty_known ? "GuardDuty reading these calls as events" : "GuardDuty reading these calls as events, if on",
      value: e.guardduty_usd === null ? "not known" : fmtUsd(e.guardduty_usd),
      muted: e.guardduty_usd === null,
    },
    {
      k: "trail",
      label:
        e.extra_trail_copies === null
          ? "A second trail of yours also records our calls"
          : `A second trail of yours also records our calls (${fmtNumber(e.extra_trail_copies)} found)`,
      value: e.extra_trail_copies_usd === null ? "not read" : `${fmtUsd(e.extra_trail_copies_usd)}${e.unknown_accounts.length > 0 ? "+" : ""}`,
      muted: e.extra_trail_copies_usd === null,
    },
    {
      k: "siem",
      label: "SIEM or log pipeline",
      value: `about ${e.siem_gb < 10 ? e.siem_gb.toFixed(1) : fmtNumber(Math.round(e.siem_gb))} GB a month, priced by your vendor`,
      muted: true,
    },
  ];
  return (
    <div className="border-t border-ink-500/40 px-4 py-4">
      <SectionTitle>Estimate a month</SectionTitle>
      <dl className="mt-3 max-w-xl space-y-2 text-sm">
        {/* No second trail found: nothing to pay, so no line. Unread accounts already make the headline a lower bound. */}
        {lines.filter((l) => !(l.k === "trail" && (e.extra_trail_copies === 0 || e.extra_trail_copies_usd === 0))).map((l) => (
          <div key={l.k} className="grid grid-cols-[minmax(0,1fr)_auto] gap-x-6" data-estimate={l.k}>
            <dt className="text-ink-100">{l.label}</dt>
            <dd className={clsx("text-right", l.muted ? "text-xs text-ink-300" : "font-mono tabular-nums text-ink-100")}>{l.value}</dd>
          </div>
        ))}
      </dl>
    </div>
  );
}

/**
 * The slowed reads and the reason. Each slowed read stays on one line with the
 * separator after it, so the list wraps only between reads and a "·" never
 * starts or stands alone on a line.
 */
function PlanDetail({ slowed, reason, marked = false }: { slowed: string[]; reason: string | null; marked?: boolean }) {
  return (
    <>
      {slowed.length > 0 && (
        <span className="block font-mono tabular-nums text-ink-100" data-plan-slowed={marked ? "" : undefined}>
          {slowed.map((item, i) => (
            <Fragment key={item}>
              {i > 0 && " "}
              <span className="whitespace-nowrap" data-plan-item={marked ? "" : undefined}>
                {i < slowed.length - 1 ? `${item} ·` : item}
              </span>
            </Fragment>
          ))}
        </span>
      )}
      {reason && (
        <span className="block text-ink-300" data-plan-reason={marked ? "" : undefined}>
          {reason}
        </span>
      )}
    </>
  );
}

function BySource({ view, name }: { view: CollectionCostView; name: (id: string) => string }) {
  // An account with a plan but no calls yet still gets its row.
  const plans = Array.isArray(view.plans) ? view.plans : [];
  const accounts = [...new Set([...view.by_account_source.map((r) => r.account), ...plans.map((p) => p?.account).filter((a): a is string => !!a)])];
  if (accounts.length === 0) return null;
  const planOf = (a: string) => {
    const plan = costPlanFor(view, a);
    return { projected: costPlanProjected(plan), slowed: costPlanSlowdowns(plan?.plan), reason: costPlanReason(plan?.reason) };
  };
  // The plan column shows only when some account has a slowed read or a known reason.
  const showPlan = accounts.some((a) => {
    const p = planOf(a);
    return p.slowed.length > 0 || p.reason !== null;
  });
  // A source no account called stays off the table.
  const sources = COST_SOURCES.filter((s) => view.by_account_source.some((r) => r.source === s && r.calls > 0));
  const calls = (a: string, s: string) => view.by_account_source.filter((r) => r.account === a && r.source === s).reduce((n, r) => n + r.calls, 0);
  return (
    <div className="border-t border-ink-500/40 px-4 py-4">
      <SectionTitle>Calls by source</SectionTitle>
      <div className="mt-2 overflow-x-auto">
        <table className="w-full min-w-[36rem] text-sm" data-by-source>
          <thead>
            <tr className="text-2xs uppercase tracking-wider text-ink-300">
              <th className="py-2 pr-4 text-left font-medium">Account</th>
              {sources.map((s) => (
                <th key={s} className="px-2 py-2 text-right font-medium">
                  <span className="inline-flex items-center gap-1" title={COST_SOURCE_HINT[s]}>
                    {COST_SOURCE_LABEL[s] ?? s}
                    <Info size={11} aria-hidden="true" />
                  </span>
                </th>
              ))}
              <th className="py-2 pl-2 text-right font-medium">Total</th>
              {showPlan && <th className="hidden py-2 pl-4 text-left font-medium sm:table-cell">Read plan</th>}
            </tr>
          </thead>
          <tbody>
            {accounts.map((a) => {
              const total = sources.reduce((n, s) => n + calls(a, s), 0);
              const plan = planOf(a);
              return (
                <Fragment key={a}>
                  <tr className="border-t border-ink-500/40" data-account={a}>
                    <td className="max-w-[10rem] truncate py-2 pr-4 text-ink-50" title={a}>
                      {name(a)}
                    </td>
                    {sources.map((s) => (
                      <td key={s} className="px-2 py-2 text-right font-mono text-xs tabular-nums text-ink-100">
                        {fmtNumber(calls(a, s))}
                      </td>
                    ))}
                    <td className="py-2 pl-2 text-right font-mono text-xs font-semibold tabular-nums text-ink-50">
                      {fmtNumber(total)}
                      {plan.projected && (
                        <span className="block whitespace-nowrap font-normal text-ink-300" data-projected>
                          {plan.projected}
                        </span>
                      )}
                    </td>
                    {showPlan && (
                      <td className="hidden py-2 pl-4 text-left text-xs sm:table-cell" data-plan={a}>
                        <PlanDetail slowed={plan.slowed} reason={plan.reason} marked />
                      </td>
                    )}
                  </tr>
                  {showPlan && (plan.slowed.length > 0 || plan.reason) && (
                    // On a phone the plan gets its own line under the account, across the table.
                    <tr className="sm:hidden" data-plan-under={a}>
                      <td colSpan={sources.length + 2} className="pb-2 text-left text-xs">
                        <div className="sticky left-0 max-w-[18rem]">
                          <PlanDetail slowed={plan.slowed} reason={plan.reason} />
                        </div>
                      </td>
                    </tr>
                  )}
                </Fragment>
              );
            })}
          </tbody>
        </table>
      </div>
    </div>
  );
}

/**
 * The reads the card names on its own, under the budget source their calls
 * count in: "Certificates  prod 120 · data 40". No reads, no section.
 */
function NamedReads({ view, name }: { view: CollectionCostView; name: (id: string) => string }) {
  const reads = view.reads ?? [];
  if (reads.length === 0) return null;
  // Known budget sources in the server's order, then any other source by name.
  const known: readonly string[] = COST_SOURCES;
  const sources = [...new Set(reads.map((r) => r.source))].sort(
    (a, b) => (known.includes(a) ? known.indexOf(a) : known.length) - (known.includes(b) ? known.indexOf(b) : known.length) || a.localeCompare(b),
  );
  return (
    <div className="border-t border-ink-500/40 px-4 py-4" data-named-reads>
      <SectionTitle>Calls by read</SectionTitle>
      <div className="mt-2 space-y-3">
        {sources.map((source) => {
          const inSource = reads.filter((r) => r.source === source);
          const keys = [...new Set(inSource.map((r) => r.read))];
          return (
            <section key={source} aria-label={costSourceLabel(source)} data-read-source={source}>
              <h4 className="text-xs font-medium text-ink-200">{costSourceLabel(source)}</h4>
              <ul className="mt-1 space-y-1">
                {keys.map((key) => {
                  const byAccount = inSource.filter((r) => r.read === key);
                  return (
                    <li key={key} className="grid grid-cols-[minmax(0,12rem)_minmax(0,1fr)] gap-x-4 pl-3 text-sm" data-read={key}>
                      <span className="truncate text-ink-100">{costReadLabel(key)}</span>
                      <span className="flex flex-wrap gap-x-4 gap-y-0.5 text-xs text-ink-300">
                        {byAccount.map((r) => (
                          <span key={r.account} data-read-account={r.account}>
                            {name(r.account)} <span className="font-mono tabular-nums text-ink-100">{fmtNumber(r.calls)}</span>
                          </span>
                        ))}
                      </span>
                    </li>
                  );
                })}
              </ul>
            </section>
          );
        })}
      </div>
    </div>
  );
}

/** "Inspector in platform: 3,000+ read", from the Capped coverage row a reached budget covers. */
function reachedLine(sources: string[], capped: CoverageRow[], name: (id: string) => string): string | null {
  const row = capped.find((r) => sources.includes(r.source));
  if (!row) return null;
  const where = row.accounts.length === 1 ? ` in ${name(row.accounts[0])}` : "";
  return `${coverageTitle(row, name)}${where}: ${cappedLine(row).replace(/^N/, "n")}`;
}

const BUDGET_GRID = "grid grid-cols-[minmax(0,8rem)_minmax(3rem,1fr)_auto] items-center gap-x-3";

/** A budget's label, its bar and "used of limit": the three cells of a budget row. */
function BudgetCells({ label, used, limit, unit, reached, indent = false }: { label: string; used: number; limit: number; unit: string; reached: boolean; indent?: boolean }) {
  const pct = limit > 0 ? Math.min(100, Math.round((used / limit) * 100)) : 0;
  return (
    <>
      <span className={clsx("flex min-w-0 items-center gap-1.5 text-ink-100", indent && "pl-3")}>
        {reached && <AlertTriangle size={13} aria-label="Budget reached" className="shrink-0 text-sev-warn" />}
        <span className="truncate" title={label}>
          {label}
        </span>
      </span>
      <span className="h-1.5 rounded-full bg-ink-600" aria-hidden="true">
        <span className="block h-1.5 rounded-full bg-ink-300" style={{ width: `${pct}%` }} />
      </span>
      <span className="font-mono text-xs tabular-nums text-ink-100" data-budget-value>
        {fmtNumber(used)} of {fmtNumber(limit)}
        {unit === "pages" ? " pages" : ""}
      </span>
    </>
  );
}

/** Said under an account whose calls-a-day target is below its floor reads. */
const FLOORS_NOTE = "Too low for health and change-feed reads";

/** Said under an account whose reads the calls-a-day budget is slowing before it is reached. */
const LIMITS_NOTE = "Slowing reads to stay under it";

/**
 * Calls a day: each account against its own target, never a sum. One
 * account reads as a single row; several get a short row each under the
 * label. Carries the anchor the "Raise calls per day" links land on.
 */
function CallsPerDayBudget({ b, name }: { b: CostBudget; name: (id: string) => string }) {
  const accounts = b.accounts ?? [];
  const single = accounts.length <= 1;
  const one = accounts[0];
  const reached = single ? (one?.reached ?? b.reached) : accounts.some((a) => a.reached);
  // One account: one first-read line for the row. Several: each account's own count under it, never their total.
  const notCounted = b.not_counted ?? one?.not_counted ?? 0;
  const notCountedLine = (n: number) =>
    n > 0 && (
      <span className="col-span-3 pl-5 text-xs text-ink-300" data-not-counted>
        First read: {fmtNumber(n)} calls, not counted
      </span>
    );
  const label = COST_SOURCE_LABEL[b.source] ?? b.source;
  // Slowed but not yet held: a quiet line, no warning. A reached budget says so with its warning instead.
  const slowing = (limits: boolean | undefined, isReached: boolean) =>
    limits === true &&
    !isReached && (
      <span className="col-span-3 pl-5 text-xs text-ink-300" data-limits-note>
        {LIMITS_NOTE}
      </span>
    );
  const floors = (a: CostBudgetAccount | undefined) =>
    a?.budget === "daily_call_budget_floors" && (
      <span className="col-span-3 pl-5 text-xs text-ink-300" data-floors-note>
        {FLOORS_NOTE}
      </span>
    );
  return (
    <li
      id="calls-per-day"
      className={clsx(BUDGET_GRID, "gap-y-0.5 rounded px-2 py-1 text-sm", reached && "bg-ink-600/40")}
      data-budget={b.source}
      data-reached={reached || undefined}
    >
      {single ? (
        <>
          <BudgetCells label={label} used={one?.used ?? b.used} limit={one?.limit ?? b.limit} unit={b.unit} reached={reached} />
          {slowing(one ? one.limits : b.limits, reached)}
          {floors(one)}
        </>
      ) : (
        <>
          <span className="col-span-3 text-ink-100">{label}</span>
          {accounts.map((a) => (
            <div key={a.account} className={clsx("col-span-3", BUDGET_GRID, "gap-y-0.5")} data-calls-account={a.account} data-reached={a.reached || undefined}>
              <BudgetCells label={name(a.account)} used={a.used} limit={a.limit} unit={b.unit} reached={a.reached} indent />
              {slowing(a.limits, a.reached)}
              {floors(a)}
              {notCountedLine(a.not_counted ?? 0)}
            </div>
          ))}
        </>
      )}
      {single && notCountedLine(notCounted)}
    </li>
  );
}

function Budgets({ view, capped, name }: { view: CollectionCostView; capped: CoverageRow[]; name: (id: string) => string }) {
  return (
    <div className="min-w-0">
      <SectionTitle>Budget per cycle</SectionTitle>
      <ul className="mt-3 space-y-1">
        {view.budgets.map((b) => {
          if (b.source === "calls_per_day") return <CallsPerDayBudget key={b.source} b={b} name={name} />;
          const reached = b.reached;
          const line = reached ? reachedLine(b.coverage_sources ?? [], capped, name) : null;
          return (
            <li
              key={b.source}
              id={budgetRowId(b.source)}
              className={clsx(BUDGET_GRID, "rounded px-2 py-1 text-sm", reached && "bg-ink-600/40")}
              data-budget={b.source}
              data-reached={reached || undefined}
            >
              <BudgetCells label={COST_SOURCE_LABEL[b.source] ?? b.source} used={b.used} limit={b.limit} unit={b.unit} reached={reached} />
              {line && (
                <span className="col-span-3 pl-5 text-xs text-ink-300" data-reached-line>
                  {line}
                </span>
              )}
            </li>
          );
        })}
      </ul>
    </div>
  );
}

function OptionalOff({ view }: { view: CollectionCostView }) {
  return (
    <div className="min-w-0">
      <SectionTitle>Optional sources that are off</SectionTitle>
      <p className="mt-3 flex items-center gap-2 border-b border-ink-500/40 pb-3 text-sm text-ink-50">
        <Shield size={14} aria-hidden="true" className="text-ink-300" />
        Versus never turns on a billed AWS service
      </p>
      <ul>
        {view.optional_off.map((o) => (
          <li key={o.id} className="grid grid-cols-[minmax(0,1fr)_auto] gap-x-4 border-b border-ink-500/40 py-3 last:border-b-0" data-optional={o.id}>
            <span className="min-w-0">
              <span className="block text-sm text-ink-50">{o.name}</span>
              <span className="block text-xs text-ink-300">{o.what}</span>
            </span>
            <span className="max-w-[14rem] text-right text-xs text-ink-200">{o.price}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

export function CollectionCostCard({ accounts }: { accounts: AwsAccount[] }) {
  const retry = useRetryUnlessForbidden();
  const cost = useQuery({
    queryKey: ["aws-collection-cost"],
    queryFn: () => api.awsCollectionCost(),
    retry,
    refetchInterval: 5 * 60_000,
    refetchIntervalInBackground: false,
  });
  // The Capped rows of coverage name what a reached budget left unread.
  const coverage = useQuery({ queryKey: ["aws-coverage", "", ""], queryFn: () => api.awsCoverage(), retry });
  const byId = new Map(accounts.map((a) => [a.account_id, a.display_name || a.account_id]));
  const name = (id: string) => byId.get(id) ?? id;
  let body: React.ReactNode;
  if (cost.isPending) body = <SkCard lines={4} />;
  else if (cost.isError) {
    if (isForbidden(cost.error) || (cost.error instanceof ApiError && cost.error.status === 404)) return null;
    body = (
      <div className="p-4">
        <RetryableError error={cost.error} onRetry={() => void cost.refetch()} retrying={cost.isFetching} context="Couldn't load the collection cost" />
      </div>
    );
  } else if (!cost.data.enabled) return null;
  else {
    const v = cost.data;
    const stretchedAccounts = v.stretched_accounts;
    body = (
      <>
        <dl className="flex flex-wrap items-end gap-x-12 gap-y-3 px-4 py-4" data-numbers>
          <Num label="Calls 24 h" value={fmtNumber(v.calls_24h)} />
          <Num
            label="Estimate a month"
            // A lower bound reads "$N+" (spoken "at least $N"); a whole estimate "~$N". Never both.
            spoken={monthEstimateIsLowerBound(v.estimate_month) ? `at least ${fmtUsd(monthEstimate(v.estimate_month))}` : undefined}
            value={monthEstimateIsLowerBound(v.estimate_month) ? `${fmtUsd(monthEstimate(v.estimate_month))}+` : `~${fmtUsd(monthEstimate(v.estimate_month))}`}
          />
          <Num label="Sources capped" value={fmtNumber(v.sources_capped)} />
          <Num label="Stretched" value={fmtNumber(stretchedAccounts)} />
        </dl>
        {v.ledger_incomplete && (
          <p className="px-4 pb-3 text-xs text-ink-300" data-ledger-incomplete>
            Some calls of the last 24 hours are not counted yet
          </p>
        )}
        <EstimateLines view={v} />
        <BySource view={v} name={name} />
        <NamedReads view={v} name={name} />
        <div className="grid gap-8 border-t border-ink-500/40 px-4 py-4 lg:grid-cols-2">
          <Budgets view={v} capped={coverage.data?.enabled ? (coverage.data.capped ?? []) : []} name={name} />
          {v.optional_off.length > 0 && <OptionalOff view={v} />}
        </div>
      </>
    );
  }
  return (
    <section className="card min-w-0" id="collection-cost" aria-labelledby="collection-cost-title" data-collection-cost>
      <div className="card-header">
        <h2 id="collection-cost-title" className="card-title">
          Collection cost
        </h2>
      </div>
      {body}
    </section>
  );
}
