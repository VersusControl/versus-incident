import { Link, useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { ArrowLeft } from "lucide-react";
import { api, ApiError } from "@/lib/api";
import { alertServiceWords, fmtAbs, fmtRel } from "@/lib/format";
import { TopBar } from "@/components/TopBar";
import { PatternLink } from "@/components/PatternLink";
import { Pill, VerdictPill } from "@/components/Pill";
import { checksLabel, patternPlace } from "@/lib/decisionLabels";
import { SkCard } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { readableLabel } from "@/lib/plainText";
import { incidentSourceLabel } from "@/lib/incidentPresentation";

// ShadowDetailPage shows a single shadow event picked out of the list
// returned by /api/agent/shadow. The server doesn't expose a per-event
// GET, so we filter the cached list by pattern_id (latest match wins).
//
// Linked from the Decisions › Shadow tab and the agent overview's
// recent-shadow card.
export function ShadowDetailPage() {
  const { patternId = "" } = useParams<{ patternId: string }>();
  const id = decodeURIComponent(patternId);

  const events = useQuery({
    queryKey: ["shadow"],
    queryFn: api.listShadow,
  });
  const pattern = useQuery({
    queryKey: ["pattern", id],
    queryFn: () => api.getPattern(id),
    enabled: !!id && patternPlace(id).isLog,
    retry: 0,
  });

  const event = (events.data ?? []).find((e) => e.pattern_id === id);

  // The catalog entry is optional context — a 404 just means the pattern
  // was pruned from the catalog, which is normal, not an error to retry.
  const patternLoadFailed =
    pattern.isError &&
    !(pattern.error instanceof ApiError && pattern.error.status === 404);

  return (
    <>
      <TopBar
        title="Shadow event"
        subtitle={patternPlace(id).name}
        actions={
          <Link to="/agent/decisions?tab=shadow" className="btn">
            <ArrowLeft size={12} aria-hidden />
            Back
          </Link>
        }
      />

      <main className="flex-1 overflow-auto p-6">
        {events.isLoading && (
          <div className="grid gap-4 lg:grid-cols-[2fr,1fr]">
            <div className="min-w-0 space-y-4">
              <SkCard lines={3} />
              <SkCard lines={3} />
            </div>
            <div className="min-w-0 space-y-4">
              <SkCard lines={4} />
              <SkCard lines={3} />
            </div>
          </div>
        )}
        {events.isError && (
          <RetryableError
            error={events.error}
            onRetry={() => events.refetch()}
            retrying={events.isRefetching}
            context="Couldn't load Shadow events"
          />
        )}

        {events.isSuccess && !event && (
          <div className="card">
            <div className="card-body py-12 text-center text-sm text-ink-300">
              No Shadow event found for pattern{" "}
              <code className="font-mono text-ink-100">{id}</code>.
              <div className="mt-2 text-xs text-ink-400">
                The shadow log may have been cleared. Try{" "}
                <Link
                  to="/agent/decisions?tab=shadow"
                  className="text-link hover:underline"
                >
                  the shadow list
                </Link>
                .
              </div>
            </div>
          </div>
        )}

        {event && (
          <div className="grid gap-4 lg:grid-cols-[2fr,1fr]">
            <div className="min-w-0 space-y-4">
              <div className="card">
                <div className="card-header">
                  <span className="card-title">Sample message</span>
                </div>
                <div className="card-body">
                  <pre className="max-w-full overflow-auto whitespace-pre-wrap break-all rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-xs leading-snug text-ink-100">
                    {event.sample_message}
                  </pre>
                </div>
              </div>

              <div className="card">
                <div className="card-header">
                  <span className="card-title">Template</span>
                </div>
                <div className="card-body">
                  <pre className="max-w-full overflow-auto whitespace-pre-wrap break-all rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-xs leading-snug text-ink-100">
                    {event.template}
                  </pre>
                  <p className="mt-2 text-2xs text-ink-300">
                    The text these log lines share.
                    Variable parts are replaced with{" "}
                    <code className="rounded bg-ink-700 px-1">{"<*>"}</code>.
                  </p>
                </div>
              </div>

              {pattern.isLoading && <SkCard lines={4} />}
              {patternLoadFailed && (
                <RetryableError
                  error={pattern.error}
                  onRetry={() => pattern.refetch()}
                  retrying={pattern.isRefetching}
                  context="Couldn't load the learned pattern"
                />
              )}
              {pattern.data && (
                <div className="card">
                  <div className="card-header flex items-center justify-between">
                    <span className="card-title">Learned pattern</span>
                    <Link
                      to={`/agent/logs/${encodeURIComponent(event.pattern_id)}`}
                      className="text-2xs text-link hover:underline"
                    >
                      Open pattern →
                    </Link>
                  </div>
                  <div className="card-body grid grid-cols-2 gap-x-4 gap-y-3 text-xs">
                    <Fact
                      k="Total sightings"
                      v={
                        <span className="tabular-nums">
                          {pattern.data.count}
                        </span>
                      }
                    />
                    <Fact
                      k="Baseline rate"
                      v={
                        <span className="tabular-nums">
                          {pattern.data.baseline_frequency.toFixed(2)}/s
                        </span>
                      }
                    />
                    <Fact
                      k="Verdict"
                      v={<VerdictPill verdict={pattern.data.verdict} />}
                    />
                    <Fact
                      k="Service"
                      v={alertServiceWords(pattern.data.service)}
                    />
                    <Fact
                      k="First seen"
                      v={
                        <span title={fmtAbs(pattern.data.first_seen)}>
                          {fmtRel(pattern.data.first_seen)}
                        </span>
                      }
                    />
                    <Fact
                      k="Last seen"
                      v={
                        <span title={fmtAbs(pattern.data.last_seen)}>
                          {fmtRel(pattern.data.last_seen)}
                        </span>
                      }
                    />
                    {pattern.data.tags && pattern.data.tags.length > 0 && (
                      <div className="col-span-2">
                        <div className="text-2xs uppercase tracking-wider text-ink-400">
                          Tags
                        </div>
                        <div className="mt-1 flex flex-wrap gap-1">
                          {pattern.data.tags.map((t) => (
                            <Pill key={t}>{t}</Pill>
                          ))}
                        </div>
                      </div>
                    )}
                  </div>
                </div>
              )}
            </div>

            <div className="min-w-0 space-y-4">
              <div className="card">
                <div className="card-header">
                  <span className="card-title">Facts</span>
                </div>
                <div className="card-body grid grid-cols-2 gap-x-4 gap-y-3 text-xs">
                  <Fact
                    k="Verdict"
                    v={<VerdictPill verdict={event.verdict} />}
                  />
                  <Fact k="Source" v={incidentSourceLabel(event.source)} />
                  <Fact k="Rule" v={event.rule_name || "—"} />
                  <Fact
                    k="Pattern"
                    v={
                      <PatternLink id={event.pattern_id} />
                    }
                  />
                  <Fact
                    k="Signals"
                    v={
                      <span className="tabular-nums">{event.count}</span>
                    }
                  />
                  <Fact
                    k="Seen in"
                    v={
                      <span className="tabular-nums">
                        {checksLabel(event.occurrences)}
                      </span>
                    }
                  />
                  <Fact
                    k="First seen"
                    v={
                      <span title={fmtAbs(event.first_seen)}>
                        {fmtRel(event.first_seen)}
                      </span>
                    }
                  />
                  <Fact
                    k="Last seen"
                    v={
                      <span title={fmtAbs(event.last_seen)}>
                        {fmtRel(event.last_seen)}
                      </span>
                    }
                  />
                </div>
              </div>

              <div className="card">
                <div className="card-header">
                  <span className="card-title">What this means</span>
                </div>
                <div className="card-body space-y-2 text-xs leading-relaxed text-ink-300">
                  {event.verdict === "spike" && (
                    <p>
                      These log lines came much more often than usual. In Detect mode this would have opened an incident.
                    </p>
                  )}
                  {event.verdict === "unknown" && (
                    <p>
                      The agent has not seen these log lines often enough to call them normal. In Detect mode this would have opened an incident.
                    </p>
                  )}
                  {event.verdict !== "spike" &&
                    event.verdict !== "unknown" && (
                      <p>Someone marked this pattern as {readableLabel(event.verdict).toLowerCase()}.</p>
                    )}
                </div>
              </div>
            </div>
          </div>
        )}
      </main>
    </>
  );
}

function Fact({ k, v }: { k: string; v: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <div className="text-2xs uppercase tracking-wider text-ink-400">
        {k}
      </div>
      <div className="min-w-0 [overflow-wrap:anywhere] text-ink-100">{v}</div>
    </div>
  );
}
