import { Link } from "react-router-dom";
import type { PageWarning } from "@/components/PageWarnings";
import { CALLS_PER_DAY_SETTING } from "@/lib/awsEstate";
import { warningLine, type ChangesView, type ChangesWindow } from "@/lib/awsChanges";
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
