import { useState } from "react";
import clsx from "clsx";
import type { AwsIssueEvidence } from "@/lib/api";
import { fmtNumber } from "@/lib/awsEstate";
import { targetHealthOf, type TargetTone } from "./targetHealth";

// Target health on the issue page: one cell per target with its state as a
// word and a colour, its address and AWS's reason code as text. Problems
// come first; past 20 targets the rest fold into "+N more". No target in
// the evidence, no strip.

/** How many targets show before the rest fold away. */
const TARGETS_SHOWN = 20;

const TONE: Record<TargetTone, { dot: string; cell: string }> = {
  bad: { dot: "bg-sev-critical", cell: "border-sev-critical/50" },
  warn: { dot: "bg-sev-warn", cell: "border-sev-warn/50" },
  good: { dot: "bg-sev-ok", cell: "border-ink-500/60" },
  // Not known is never drawn as fine: grey and dashed.
  unknown: { dot: "bg-ink-400", cell: "border-dashed border-ink-500" },
};

export function TargetHealthStrip({ evidence }: { evidence: AwsIssueEvidence[] | undefined }) {
  const [all, setAll] = useState(false);
  const health = targetHealthOf(evidence);
  if (!health) return null;
  const shown = all ? health.targets : health.targets.slice(0, TARGETS_SHOWN);
  const more = health.targets.length - shown.length;
  return (
    <section className="card min-w-0" aria-labelledby="target-health" data-section="target-health" data-target-health>
      <div className="card-header">
        <h2 id="target-health" className="card-title">
          Target health
        </h2>
        {health.summary && (
          <span className="text-xs text-ink-200" data-target-summary>
            {health.summary}
          </span>
        )}
      </div>
      <ul className="flex flex-wrap gap-2 p-4" aria-label="Targets">
        {shown.map((t, i) => (
          <li
            key={`${t.address}-${i}`}
            className={clsx("flex min-w-0 max-w-full items-start gap-2 rounded border px-2.5 py-1.5 text-xs", TONE[t.tone].cell)}
            data-target={t.state}
          >
            <span className={clsx("mt-1 h-2 w-2 shrink-0 rounded-full", TONE[t.tone].dot)} aria-hidden="true" />
            <span className="min-w-0">
              <span className="block font-medium text-ink-50" data-target-word>
                {t.word}
              </span>
              <span className="block break-all font-mono text-ink-100" data-target-address>
                {t.address}
              </span>
              {t.reason && (
                <span className="block break-all text-2xs text-ink-300" data-target-reason>
                  {t.reason}
                </span>
              )}
            </span>
          </li>
        ))}
        {more > 0 && (
          <li>
            <button type="button" className="btn" onClick={() => setAll(true)} data-target-more>
              +{fmtNumber(more)} more
            </button>
          </li>
        )}
      </ul>
    </section>
  );
}
