import { useId, useMemo, useState } from "react";
import { Tag } from "lucide-react";
import clsx from "clsx";
import { CardPad, SettingsCard } from "@/components/settings/SettingsCard";
import { SETTINGS_INPUT } from "@/components/settings/FormControls";
import {
  MAX_TEST_LINE,
  compilePatterns,
  testServiceLine,
  type PatternOutcome,
  type ServiceTestResult,
  type SkipReason,
} from "@/lib/serviceMatcher";

const SKIP_WORDS: Record<SkipReason, string> = {
  level: "a log level",
  method: "an HTTP method",
  number: "a number",
  unit: "a number with a unit",
  thread: "a thread name",
  logger: "a logger class",
  reserved: "a reserved word",
};

// ServicePatternsCard lists the configured service patterns, one row each,
// with a tester on top: paste a log line, press "Test patterns", and every
// row shows what it finds. The test runs in the page (a port of the agent's
// matcher); the line stays in component state and is never sent or stored.
export function ServicePatternsCard({ patterns }: { patterns: readonly string[] }) {
  const inputId = useId();
  const compiled = useMemo(() => compilePatterns(patterns), [patterns]);
  const [line, setLine] = useState("");
  const [result, setResult] = useState<ServiceTestResult | null>(null);

  const count = `${patterns.length} ${patterns.length === 1 ? "pattern" : "patterns"}`;

  return (
    <SettingsCard
      icon={<Tag size={15} />}
      title="Service patterns"
      description="Tried in order on each log line; the first match names the service"
      meta={<span className="text-2xs tabular-nums text-ink-300">{count}</span>}
    >
      {patterns.length === 0 ? (
        <CardPad className="text-xs text-ink-400">
          None, so the agent looks for no service name in log lines. They show under No service found.
        </CardPad>
      ) : (
        <>
          <form
            className="bg-surface-raised/40 px-4 py-3.5"
            onSubmit={(e) => {
              e.preventDefault();
              setResult(testServiceLine(compiled, line));
            }}
          >
            <label htmlFor={inputId} className="text-xs font-medium text-ink-100">
              Try a log line
            </label>
            <div className="mt-1.5 flex flex-wrap gap-2 sm:flex-nowrap">
              <input
                id={inputId}
                type="text"
                autoComplete="off"
                spellCheck={false}
                maxLength={MAX_TEST_LINE}
                className={clsx(SETTINGS_INPUT, "min-w-0 flex-1 font-mono")}
                value={line}
                onChange={(e) => {
                  setLine(e.target.value.slice(0, MAX_TEST_LINE));
                  setResult(null);
                }}
              />
              <button type="submit" className="btn shrink-0 max-lg:h-10">
                Test patterns
              </button>
            </div>
            {result && (
              <p role="status" className="mt-2 flex flex-wrap items-center gap-2 text-2xs text-ink-300">
                {result.refused ? (
                  <>Can't test this line in the browser</>
                ) : result.usedIndex !== null ? (
                  <>
                    <span className="pill pill-good">Service: {result.service}</span>
                    found by pattern {result.usedIndex + 1}
                  </>
                ) : (
                  <>
                    <span className="pill">No service found</span>
                    No pattern matched
                  </>
                )}
              </p>
            )}
          </form>
          <ol className="m-0 list-none divide-y divide-ink-500/30 p-0">
            {compiled.map((p, i) => {
              const outcome = staticOutcome(p.status.kind) ?? result?.outcomes[i] ?? null;
              const used = outcome?.kind === "used";
              return (
                <li
                  key={i}
                  data-testid="service-pattern-row"
                  className={clsx(
                    "relative grid grid-cols-[1.5rem_minmax(0,1fr)] gap-x-3 gap-y-1 px-4 py-2.5 lg:grid-cols-[1.5rem_minmax(0,1fr)_minmax(0,14rem)] lg:items-center",
                    used &&
                      "bg-accent-subtle/40 before:absolute before:inset-y-0 before:left-0 before:w-0.5 before:bg-accent-bright",
                  )}
                >
                  <span className="text-xs tabular-nums text-ink-400">{i + 1}</span>
                  <code title={p.source} className="truncate font-mono text-xs text-ink-100">
                    {p.source}
                  </code>
                  <span className="col-start-2 flex min-w-0 items-center gap-2 text-2xs text-ink-300 lg:col-start-3">
                    {outcome && <OutcomeText outcome={outcome} />}
                  </span>
                </li>
              );
            })}
          </ol>
        </>
      )}
    </SettingsCard>
  );
}

// Rows the agent never runs read the same before and after a test.
function staticOutcome(kind: string): PatternOutcome | null {
  if (kind === "no-group") return { kind: "no-group" };
  if (kind === "invalid") return { kind: "invalid" };
  if (kind === "empty") return { kind: "empty" };
  return null;
}

function OutcomeText({ outcome }: { outcome: PatternOutcome }) {
  switch (outcome.kind) {
    case "used":
      return (
        <>
          <span className="pill pill-good font-mono">{outcome.service}</span>
          <span className="font-medium text-ink-100">Used</span>
        </>
      );
    case "also":
      return (
        <>
          <span className="pill font-mono">{outcome.service}</span>
          also matches
        </>
      );
    case "skipped":
      return (
        <>
          <span className="pill border-dashed bg-transparent font-mono">{outcome.capture}</span>
          skipped, {SKIP_WORDS[outcome.reason]}
        </>
      );
    case "no-match":
      return <>No match</>;
    case "no-group":
      return <>Skipped by the agent: no capture group</>;
    case "empty":
      return <>Skipped by the agent: empty pattern</>;
    case "invalid":
      return <>Can't test this pattern in the browser</>;
    case "line-refused":
      return <>Can't test this line in the browser</>;
  }
}
