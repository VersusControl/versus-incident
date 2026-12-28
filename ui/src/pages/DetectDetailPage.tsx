import { Link, useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { ArrowLeft } from "lucide-react";
import { api, type AIFinding } from "@/lib/api";
import { alertServiceWords, confidenceLabel, fmtAbs, formatDuration } from "@/lib/format";
import { TopBar } from "@/components/TopBar";
import { Pill, VerdictPill } from "@/components/Pill";
import { SeverityBadge } from "@/components/SeverityBadge";
import { SkCard } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { PatternLink } from "@/components/PatternLink";
import { OutcomePill } from "./DecisionsPage";
import { outcomeReason, seenLabel, usualLevel } from "@/lib/decisionLabels";
import { categoryLabel, serverError } from "@/lib/plainText";
import { incidentSourceLabel } from "@/lib/incidentPresentation";

export function DetectDetailPage() {
  const { id = "" } = useParams();
  const event = useQuery({
    queryKey: ["detect", id],
    queryFn: () => api.getDetect(id),
    enabled: !!id,
  });
  const confidence = confidenceLabel(event.data?.finding?.Confidence);

  return (
    <>
      <TopBar
        title="Detect event"
        subtitle={id}
        actions={
          <Link to="/agent/decisions?tab=detect" className="btn">
            <ArrowLeft size={12} aria-hidden /> Back
          </Link>
        }
      />

      <main className="flex-1 overflow-auto p-6">
        {event.isLoading && (
          <div className="space-y-4">
            <SkCard lines={4} />
            <SkCard lines={2} />
            <SkCard lines={6} />
          </div>
        )}
        {event.isError && (
          <RetryableError
            error={event.error}
            onRetry={() => event.refetch()}
            retrying={event.isRefetching}
            context="Couldn't load this Detect event"
          />
        )}
        {event.data && (
          <div className="space-y-4">
            {/* Summary card */}
            <div className="card">
              <div className="card-header">
                <div className="card-title">Summary</div>
              </div>
              <div className="card-body">
                <dl className="grid grid-cols-2 gap-x-6 gap-y-2 text-xs md:grid-cols-4">
                  <Field
                    label="When"
                    valueNode={
                      <span title={fmtAbs(event.data.timestamp)}>
                        {fmtAbs(event.data.timestamp)}
                      </span>
                    }
                  />
                  <Field
                    label="Outcome"
                    valueNode={<OutcomePill event={event.data} />}
                  />
                  <Field
                    label="Verdict"
                    valueNode={<VerdictPill verdict={event.data.verdict} />}
                  />
                  <Field
                    label="Severity"
                    valueNode={
                      <SeverityBadge severity={event.data.finding?.Severity} />
                    }
                  />
                  <Field label="Source" value={incidentSourceLabel(event.data.source)} />
                  <Field label="Service" value={alertServiceWords(event.data.service)} />
                  <Field label="Seen" value={seenLabel(event.data)} />
                  <Field
                    label={usualLevel(event.data).label}
                    value={usualLevel(event.data).value}
                  />
                  {event.data.explanation && (
                    <div className="col-span-full"><Field label="Why it tripped" value={event.data.explanation} /></div>
                  )}
                  <Field label="Model" value={event.data.model === "heuristic" ? "No AI used" : event.data.model || "—"} />
                  <Field
                    label="AI time"
                    value={
                      event.data.duration_ms != null
                        ? formatDuration(event.data.duration_ms)
                        : "—"
                    }
                  />
                  <Field
                    label="Pattern"
                    valueNode={
                      <PatternLink id={event.data.pattern_id} />
                    }
                  />
                  {confidence && <Field label="Confidence" value={confidence} />}
                </dl>
                {outcomeReason(event.data) && (
                  <p className="mt-3 text-xs text-ink-300">{outcomeReason(event.data)}</p>
                )}
                {event.data.error && (
                  <div className="mt-3 rounded-md border border-sev-critical/40 bg-sev-critical/10 px-3 py-2 text-xs text-sev-critical">
                    <span className="font-medium">Error:</span> {serverError(event.data.error)}
                  </div>
                )}
              </div>
            </div>

            {/* Pattern */}
            <Card title="Pattern">
              <pre className="whitespace-pre-wrap break-words font-mono text-2xs text-ink-200">
                {event.data.template || "—"}
              </pre>
            </Card>

            {/* Samples */}
            {event.data.samples && event.data.samples.length > 0 && (
              <Card title={`Samples (${event.data.samples.length})`}>
                <ul className="space-y-2">
                  {event.data.samples.map((s, i) => (
                    <li
                      key={i}
                      className="rounded-md border border-ink-600 bg-surface-sunken p-2 font-mono text-2xs text-ink-200"
                    >
                      {s}
                    </li>
                  ))}
                </ul>
              </Card>
            )}

            {/* Finding */}
            {event.data.finding && (
              <Card title="Finding">
                <FindingBlock f={event.data.finding} />
              </Card>
            )}

            {/* Full prompt: system + user, exactly as the model receives it */}
            <Card
              title="Prompt"
              subtitle="Full system + user prompt sent to the model on this call."
            >
              {event.data.user_prompt ? (
                <FullPrompt userPrompt={event.data.user_prompt} />
              ) : (
                <EmptyHint text="The model was not called for this decision, so there is no prompt." />
              )}
            </Card>

            {/* Raw response */}
            <Card
              title="Raw response"
              subtitle="The answer exactly as the model sent it."
            >
              {event.data.raw_response ? (
                <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-words rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs text-ink-100">
                  {event.data.raw_response}
                </pre>
              ) : (
                <EmptyHint text="No model response recorded for this outcome." />
              )}
            </Card>
          </div>
        )}
      </main>
    </>
  );
}

function Card({
  title,
  subtitle,
  children,
}: {
  title: string;
  subtitle?: string;
  children: React.ReactNode;
}) {
  return (
    <div className="card">
      <div className="card-header">
        <div>
          <div className="card-title">{title}</div>
          {subtitle && <div className="text-2xs text-ink-300">{subtitle}</div>}
        </div>
      </div>
      <div className="card-body">{children}</div>
    </div>
  );
}

function Field({
  label,
  value,
  valueNode,
}: {
  label: string;
  value?: string;
  valueNode?: React.ReactNode;
}) {
  return (
    <div className="min-w-0">
      <dt className="text-2xs uppercase tracking-wider text-ink-300">{label}</dt>
      <dd className="mt-0.5 min-w-0 [overflow-wrap:anywhere] text-xs text-ink-100">
        {valueNode ?? value ?? "—"}
      </dd>
    </div>
  );
}

function FindingBlock({ f }: { f: AIFinding }) {
  if (!f) return <EmptyHint text="No finding parsed." />;
  return (
    <div className="space-y-3 text-xs">
      {f.Title && (
        <div>
          <div className="text-2xs uppercase tracking-wider text-ink-300">
            Title
          </div>
          <div className="mt-0.5 text-sm font-medium text-ink-50">
            {f.Title}
          </div>
        </div>
      )}
      {f.Summary && (
        <div>
          <div className="text-2xs uppercase tracking-wider text-ink-300">
            Summary
          </div>
          <p className="mt-0.5 whitespace-pre-wrap text-ink-200">{f.Summary}</p>
        </div>
      )}
      <div className="flex flex-wrap gap-2">
        {f.Category && <Pill tone="accent">{categoryLabel(f.Category)}</Pill>}
        {f.SampleIDs?.map((s) => (
          <Pill key={s}>{s}</Pill>
        ))}
      </div>
      {f.Suggestions && f.Suggestions.length > 0 && (
        <div>
          <div className="text-2xs uppercase tracking-wider text-ink-300">
            Suggestions
          </div>
          <ol className="mt-1 list-decimal space-y-1 pl-5 text-ink-200">
            {f.Suggestions.map((s, i) => (
              <li key={i}>{s}</li>
            ))}
          </ol>
        </div>
      )}
    </div>
  );
}

function EmptyHint({ text }: { text: string }) {
  return <div className="text-2xs italic text-ink-400">{text}</div>;
}

// FullPrompt fetches the constant system prompt once and shows it
// concatenated with the per-call user prompt so the operator sees the
// exact payload delivered to the model.
function FullPrompt({ userPrompt }: { userPrompt: string }) {
  const sys = useQuery({
    queryKey: ["system-prompt"],
    queryFn: api.getSystemPrompt,
    staleTime: 60_000,
    refetchInterval: false,
  });

  return (
    <div className="space-y-2">
      <div>
        <div className="mb-1 text-2xs uppercase tracking-wider text-ink-300">
          System
        </div>
        {sys.isLoading && <div aria-hidden className="sk h-24" />}
        {sys.isError && (
          <RetryableError
            error={sys.error}
            onRetry={() => sys.refetch()}
            retrying={sys.isRefetching}
            context="Couldn't load the system prompt"
          />
        )}
        {sys.isSuccess && (
          <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs text-ink-100">
            {sys.data}
          </pre>
        )}
      </div>
      <div>
        <div className="mb-1 text-2xs uppercase tracking-wider text-ink-300">
          User
        </div>
        <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-words rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs text-ink-100">
          {userPrompt}
        </pre>
      </div>
    </div>
  );
}
