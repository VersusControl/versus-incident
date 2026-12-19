import { Link } from "react-router-dom";
import type { PageWarning } from "@/components/PageWarnings";
import { CALLS_PER_DAY_SETTING } from "@/lib/awsEstate";
import { clockSkewText, lateArrivalsText, warningLine, type ChangesView, type ChangesWindow } from "@/lib/awsChanges";
import { WarningDetails } from "./SummaryCard";

/**
 * The Changes page's one warning, for the warnings icon in the top bar: the
 * first read still running, or the data missing in the window with every gap
 * listed under it, and the links that fix or explain it.
 */
export function changesWarning(view: ChangesView, window: ChangesWindow, custom: boolean): PageWarning | null {
  const warning = warningLine(view, window, custom);
  if (!warning) return null;
  const reconnect = warning.reconnect && (
    <Link to="/aws/settings" className="font-semibold text-link hover:underline" data-reconnect>
      Reconnect ›
    </Link>
  );
  const raise = warning.raiseCalls && (
    <Link to={CALLS_PER_DAY_SETTING} className="text-link hover:underline" data-raise-calls>
      Raise calls per day ›
    </Link>
  );
  // Every missing-data warning opens the coverage view, as on the other AWS pages.
  const details = !warning.reading && (
    <Link to="/aws/coverage" className="text-link hover:underline" data-details>
      Details ›
    </Link>
  );
  return {
    key: "changes",
    text: <span data-warning-text>{warning.text}</span>,
    details: warning.reading ? undefined : (
      <div data-warning-popover>
        <WarningDetails view={view} rowReconnect={!warning.reconnect} />
      </div>
    ),
    actions:
      reconnect || raise || details ? (
        <>
          {reconnect}
          {raise}
          {details}
        </>
      ) : undefined,
    attrs: { "data-warning-line": "" },
  };
}

/**
 * Collector health for the warnings icon: events CloudTrail delivered after
 * they were first read, and a server clock far off AWS time. Each says what
 * to do; none appears when there is nothing to say.
 */
export function syncWarnings(view: ChangesView): PageWarning[] {
  const out: PageWarning[] = [];
  const late = lateArrivalsText(view.sync.late_arrivals);
  if (late) {
    out.push({
      key: "sync-late",
      text: <span data-warning-text>{late}</span>,
      details: (
        <p className="text-2xs text-ink-200">
          If the count keeps growing, raise <code className="font-mono">collect.changes.overlap</code>.
        </p>
      ),
      attrs: { "data-sync-note": "late" },
    });
  }
  const skew = clockSkewText(view.sync.clock_skew_seconds);
  if (skew) {
    out.push({
      key: "sync-skew",
      text: <span data-warning-text>{skew}</span>,
      details: <p className="text-2xs text-ink-200">Sync this server's clock with NTP.</p>,
      attrs: { "data-sync-note": "skew" },
    });
  }
  return out;
}
