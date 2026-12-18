import type { PageWarning } from "@/components/PageWarnings";
import { savingsGapText } from "@/lib/finops";

type SavingsGap = { check: string; reason: string };

/**
 * The savings checks that did not run, as one warning for the page's
 * top-bar icon: a count with every check listed under it. A gap the user
 * can fix (usage detail, AWS recommendations) comes first.
 */
export function savingsGapsWarning(gaps: readonly SavingsGap[] | null | undefined): PageWarning | null {
  const all = gaps ?? [];
  if (all.length === 0) return null;
  const ordered = [...all.filter((g) => g.reason !== "not_collected"), ...all.filter((g) => g.reason === "not_collected")];
  return {
    key: "savings-gaps",
    text: all.length === 1 ? "1 savings check not run" : `${all.length} savings checks not run`,
    details: (
      <ul aria-label="Savings checks not run" className="space-y-1 text-ink-300">
        {ordered.map((g) => (
          <li key={`${g.check}-${g.reason}`}>{savingsGapText(g)}</li>
        ))}
      </ul>
    ),
    attrs: { "data-warning": "savings-gaps" },
  };
}
