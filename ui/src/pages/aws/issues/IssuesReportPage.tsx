import { Fragment, useEffect, useRef } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { Printer } from "lucide-react";
import { RetryableError } from "@/components/RetryableError";
import { SkCard } from "@/components/Skeleton";
import { useDeploymentOrg } from "@/lib/useDeploymentOrg";
import { api, type AwsIssueReport, type AwsIssueReportRow, type AwsIssueStep } from "@/lib/api";
import { coverageTitle, coverageWarningText, fmtNumber, notReadLine } from "@/lib/awsEstate";
import { useAwsAccounts } from "../shared/useAwsAccounts";
import { AwsOff, NoAccounts } from "../shared/AwsPage";
import { useAwsConnector } from "../shared/useAwsConnector";
import { actorWords, KIND_OPTIONS, SEVERITY_WORD, STATE_LABEL, TIER_LABEL, dayOf, placeOf, scopeFromParams, scopeQuery } from "./issueWords";
import "./issues-print.css";

// The Issues report as a print layout (/aws/issues/report?print=1 with the
// queue's filters): light only, and readable in grey, so severity and state
// are words, not colours. It prints the filters in use, each number once
// in the summary, the warning line with every source not read, the capped
// wording when the report holds fewer rows than the filters select, and
// three sections: Act now, Worth a look, Rejected. With ?print=1 the
// browser's print dialog opens once the report has rendered.

/** The most rows one report holds; the server's cap. */
const MAX_REPORT_ROWS = 1000;

function stamp(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${d.toISOString().slice(0, 16).replace("T", " ")} UTC`;
}

/** A step: its words, then the command on its own line in mono, or the console path. */
function StepLine({ s }: { s: AwsIssueStep }) {
  if (s.command) {
    return (
      <>
        {s.text}:{" "}
        <code className="issues-command block font-mono" data-report-command>
          {s.command}
        </code>
      </>
    );
  }
  return <>{s.console ? `${s.text} (Console: ${s.console})` : s.text}</>;
}

function Labelled({ k, v }: { k: string; v: string }) {
  return (
    <span className="mr-4 inline-block">
      <span className="font-semibold text-ink-100">{k}</span> {v}
    </span>
  );
}

function Row({ row, accountName }: { row: AwsIssueReportRow; accountName: (id: string) => string }) {
  const where = placeOf(row, accountName);
  const r = row.rejection;
  const muted = r
    ? [...where, `rejected by ${actorWords(r.by)} on ${dayOf(r.at)}`, r.review_on && `review on ${r.review_on}`]
    : [...where, row.since_text];
  return (
    <li className="issues-block grid grid-cols-[4.5rem_minmax(0,1fr)_6.5rem] gap-x-3 border-b border-ink-300/40 py-1.5 text-2xs" data-row={row.id}>
      <span className="font-semibold uppercase tracking-wide text-ink-50" data-severity-word>
        {SEVERITY_WORD[row.severity] ?? row.severity}
      </span>
      <span className="min-w-0">
        <span className="block break-words text-xs font-medium text-ink-50">{row.title}</span>
        {/* Parts sit apart by a gap; the spaces between them keep copied text readable. */}
        <span className="flex flex-wrap gap-x-3 break-words text-ink-300" data-row-where>
          {muted.filter(Boolean).map((part, i) => (
            <Fragment key={i}>
              {i > 0 && " "}
              <span>{part}</span>
            </Fragment>
          ))}
        </span>
        {row.likely_cause && (
          <span className="block break-words text-ink-200">
            <span className="font-semibold">Likely cause:</span> {row.likely_cause}
          </span>
        )}
        {(row.steps ?? []).map((s, i) => (
          <span key={i} className="block break-words text-ink-200">
            {i === 0 && <span className="font-semibold">What to do: </span>}
            <StepLine s={s} />
          </span>
        ))}
        {r && (
          <span className="block whitespace-pre-line break-words text-ink-200" data-reason>
            <span className="font-semibold">Reason:</span> {r.reason}
          </span>
        )}
      </span>
      <span className="text-right text-ink-100">{STATE_LABEL[row.state] ?? row.state}</span>
    </li>
  );
}

function Section({ title, rows, accountName, empty }: { title: string; rows: AwsIssueReportRow[]; accountName: (id: string) => string; empty: string }) {
  return (
    <section aria-label={title} data-report-section={title}>
      <h2 className="issues-section-title mb-1 mt-4 border-b border-ink-300 pb-1 text-sm font-semibold text-ink-50">{title}</h2>
      {rows.length > 0 ? (
        <ul>
          {rows.map((r) => (
            <Row key={r.id} row={r} accountName={accountName} />
          ))}
        </ul>
      ) : (
        <p className="py-1 text-2xs text-ink-300">{empty}</p>
      )}
    </section>
  );
}

function Report({
  report,
  deployment,
  accountName,
  accountNames,
}: {
  report: AwsIssueReport;
  deployment: string;
  accountName: (id: string) => string;
  accountNames: string[];
}) {
  const f = report.filters ?? {};
  const s = report.summary;
  const read = s.accounts_read > 0;
  const n = (v: number) => (read ? fmtNumber(v) : "—");
  const warning = coverageWarningText(report.warning);
  const known = accountNames.length > 0 && accountNames.length === s.accounts_total ? ` (${accountNames.join(", ")})` : "";
  const accounts = f.account ? accountName(f.account) : `All ${s.accounts_total}${known}`;
  const kind = KIND_OPTIONS.find((o) => o.value === (f.kind ?? ""))?.label ?? f.kind ?? "All";
  const severity = f.severity ? SEVERITY_WORD[f.severity as keyof typeof SEVERITY_WORD] ?? f.severity : "All";
  const state = f.state ? STATE_LABEL[f.state as keyof typeof STATE_LABEL] ?? f.state : "All";
  // A capped report never says "None": the section may only have been cut.
  const cut = `Not in this report: it is capped at ${fmtNumber(MAX_REPORT_ROWS)} issues`;
  const empty = report.capped ? cut : read ? "None" : "Not assessed: no account was read";
  const showOpen = !f.state || f.state !== "rejected";
  const showRejected = !f.state || f.state === "rejected";
  return (
    <section className="issues-page" aria-label="Report" data-page>
      <header className="border-b border-ink-300 pb-3">
        <h1 className="text-xl font-semibold text-ink-50">{deployment && deployment !== "default" ? `AWS issues — ${deployment}` : "AWS issues"}</h1>
        <p className="mt-0.5 text-xs text-ink-300">As of {stamp(report.as_of)}</p>
        <p className="mt-2 text-2xs text-ink-200" data-scope>
          <Labelled k="Accounts:" v={accounts} />
          <Labelled k="Regions:" v={f.region || "All"} />
        </p>
        <p className="text-2xs text-ink-200" data-filters>
          <span className="font-semibold text-ink-100">Filters:</span> <Labelled k="Kind" v={kind} />
          <Labelled k="Severity" v={severity} />
          <Labelled k="Account" v={f.account ? accountName(f.account) : "All"} />
          <Labelled k="State" v={state} />
          {f.group && <Labelled k="Group" v={f.group} />}
          {f.tier && <Labelled k="Tier" v={TIER_LABEL[f.tier] ?? f.tier} />}
          <Labelled k="Search" v={f.q ? `“${f.q}”` : "none"} />
        </p>
      </header>
      <dl className="issues-block mt-3 flex flex-wrap gap-x-8 gap-y-2" data-summary>
        {(
          [
            ["Open", n(s.open)],
            ["Critical", n(s.critical)],
            ["High", n(s.high)],
            ["Worth a look", n(s.worth_a_look)],
            // Rejections are stored decisions, not AWS reads: their number is known even when no account was read.
            ["Rejected", fmtNumber(s.rejected_count)],
            ["Accounts", `${s.accounts_read}/${s.accounts_total}`],
          ] as const
        ).map(([k, v]) => (
          <div key={k} data-number={k}>
            <dt className="text-2xs text-ink-300">{k}</dt>
            <dd className="font-mono text-lg font-semibold tabular-nums text-ink-50">{v}</dd>
          </div>
        ))}
      </dl>
      {(warning || report.not_read.length > 0) && (
        <div className="issues-block mt-2 border-t border-ink-300/60 pt-2 text-2xs text-ink-100" data-warning-line>
          <p className="font-semibold">{warning ?? `Data not complete: ${fmtNumber(report.not_read.length)} sources not read`}</p>
          <ul className="mt-0.5 space-y-0.5" data-not-read-list>
            {report.not_read.map((row, i) => (
              <li key={i}>
                {coverageTitle(row, accountName)}: {notReadLine(row, row.accounts.map(accountName), s.accounts_total)}
              </li>
            ))}
          </ul>
        </div>
      )}
      {report.capped && (
        <p className="issues-block mt-2 rounded border border-ink-300 px-2 py-1 text-2xs font-semibold text-ink-50" data-capped>
          Issues: {report.capped_text || "not all included"}. This report holds {fmtNumber(report.included)} of {fmtNumber(report.rows)}.
        </p>
      )}
      {showOpen && (
        <>
          <Section title={TIER_LABEL.act_now} rows={report.sections.act_now} accountName={accountName} empty={empty} />
          <Section title={TIER_LABEL.worth_a_look} rows={report.sections.worth_a_look} accountName={accountName} empty={empty} />
        </>
      )}
      {showRejected && <Section title="Rejected" rows={report.sections.rejected} accountName={accountName} empty={report.capped ? cut : "None"} />}
      <footer className="issues-page-footer mt-6 flex justify-between border-t border-ink-300 pt-2 text-2xs text-ink-300">
        <span>Versus Incident</span>
        <span>{stamp(report.as_of)}</span>
      </footer>
    </section>
  );
}

export function IssuesReportPage() {
  const [params] = useSearchParams();
  const scope = scopeFromParams(params);
  const state = params.get("state") === "rejected" ? "rejected" : scope.state;
  const q = scopeQuery({ ...scope, tab: "open", state });
  const wantPrint = params.get("print") === "1";
  const org = useDeploymentOrg();
  const known = useAwsAccounts();
  // With the connector off or no account connected there is nothing to
  // report: one card says so, never a report of zeros.
  const connector = useAwsConnector();
  const report = useQuery({
    queryKey: ["aws-issues-report", q],
    queryFn: () => api.awsIssuesReport(q),
    enabled: connector === "on",
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  });
  const printed = useRef(false);
  const data = report.data;
  const on = data != null && data.enabled !== false && data.summary != null;

  useEffect(() => {
    if (!wantPrint || !on || printed.current) return;
    printed.current = true;
    const id = window.requestAnimationFrame(() => window.print());
    return () => window.cancelAnimationFrame(id);
  }, [wantPrint, on]);

  const back = new URLSearchParams(params);
  back.delete("print");
  if (back.get("state") === "rejected") {
    back.delete("state");
    back.set("tab", "rejected");
  }
  const backQs = back.toString();

  return (
    <div data-theme="light" className="issues-report text-ink-100">
      <div className="issues-no-print mx-auto mb-4 flex w-[210mm] max-w-full items-center justify-between px-1 text-xs">
        <Link to={`/aws/issues${backQs ? `?${backQs}` : ""}`} className="text-link hover:underline">
          ‹ Issues
        </Link>
        <button type="button" className="btn" onClick={() => window.print()} disabled={!on}>
          <Printer size={12} aria-hidden="true" />
          Print
        </button>
      </div>
      {connector === "off" || connector === "no-accounts" ? (
        <div className="issues-page">{connector === "off" ? <AwsOff /> : <NoAccounts />}</div>
      ) : report.isPending ? (
        <div className="issues-page">
          <SkCard lines={8} />
        </div>
      ) : report.isError ? (
        <div className="issues-page">
          <RetryableError error={report.error} onRetry={() => void report.refetch()} retrying={report.isFetching} context="Couldn't load the report" />
        </div>
      ) : !on ? (
        <div className="issues-page">
          <AwsOff />
        </div>
      ) : (
        <Report
          report={data}
          deployment={org.data?.org ?? ""}
          accountName={known.name}
          accountNames={known.accounts.map((a) => a.display_name || a.account_id)}
        />
      )}
    </div>
  );
}
