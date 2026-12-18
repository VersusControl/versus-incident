import { Link } from "react-router-dom";
import type { PageWarning } from "@/components/PageWarnings";
import { coverageWarningText, type CoverageWarning } from "@/lib/awsEstate";

/** "Data not complete: 3 sources not read" with Details › to the coverage view, or null when data is complete. */
export function coverageWarning(warning: CoverageWarning | null | undefined): PageWarning | null {
  const text = coverageWarningText(warning);
  if (!text) return null;
  return {
    key: "coverage",
    text: <span data-warning-text>{text}</span>,
    actions: (
      <Link to="/aws/coverage" className="text-link hover:underline" data-details>
        Details ›
      </Link>
    ),
    attrs: { "data-warning-line": "" },
  };
}

/** The warnings that are set, in order. */
export function pageWarnings(...items: Array<PageWarning | null | false | undefined>): PageWarning[] {
  return items.filter((w): w is PageWarning => Boolean(w));
}
