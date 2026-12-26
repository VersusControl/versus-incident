import { useEffect, useState } from "react";
import { useNavigate, useParams, Link } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowLeft, Trash2 } from "lucide-react";
import { api } from "@/lib/api";
import { displayService, fmtAbs, fmtRel } from "@/lib/format";
import { usePermission } from "@/lib/usePermission";
import { ReadOnlyPill } from "@/components/settings/ReadOnlyValues";
import { TopBar } from "@/components/TopBar";
import { Pill, VerdictPill } from "@/components/Pill";
import { verdictLabel } from "@/lib/decisionLabels";
import { ReadinessProgress } from "@/components/ReadinessProgress";
import { PatternBaselines } from "@/components/PatternBaselines";
import { ErrorBox } from "@/components/feedback";
import { SkCard } from "@/components/Skeleton";
import { RetryableError } from "@/components/RetryableError";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { useToast } from "@/components/toastContext";
import { errorSentence } from "@/lib/plainText";

const BUILTIN_VERDICTS = ["", "known", "spike"];

export function PatternDetailPage() {
  const { id = "" } = useParams();
  const nav = useNavigate();
  const qc = useQueryClient();
  const toast = useToast();
  const canManage = usePermission("runtime:manage");

  const { data, isLoading, isError, error, refetch, isRefetching } = useQuery({
    queryKey: ["pattern", id],
    queryFn: () => api.getPattern(id),
    enabled: !!id,
  });

  const [verdict, setVerdict] = useState("");
  const [tagsText, setTagsText] = useState("");
  const [confirmDelete, setConfirmDelete] = useState(false);

  // Sync local form state when the underlying record loads or refreshes.
  useEffect(() => {
    if (data) {
      setVerdict(data.verdict || "");
      setTagsText((data.tags || []).join(", "));
    }
  }, [data]);

  const update = useMutation({
    mutationFn: () =>
      api.updatePattern(id, {
        verdict,
        tags: tagsText
          .split(",")
          .map((t) => t.trim())
          .filter(Boolean),
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["pattern", id] });
      qc.invalidateQueries({ queryKey: ["patterns"] });
      toast.push({
        tone: "ok",
        title: "Pattern updated",
        description: `Verdict: ${verdictLabel(verdict)}`,
      });
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Update failed",
        description: errorSentence(err),
        action: { label: "Retry", onClick: () => update.mutate() },
      });
    },
  });

  const del = useMutation({
    mutationFn: () => api.deletePattern(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["patterns"] });
      toast.push({ tone: "ok", title: "Pattern deleted", description: id });
      nav("/agent/logs", { replace: true });
    },
    onError: (err) => {
      toast.push({
        tone: "error",
        title: "Delete failed",
        description: errorSentence(err),
      });
    },
  });

  // Reassign the detected service for this log pattern. The regex
  // service_patterns can mis-attribute a pattern (wrong service, a log level,
  // _unknown); a log override re-points every future signal keyed to this
  // pattern id to the chosen service, applied after auto-detection.
  const services = useQuery({
    queryKey: ["services"],
    queryFn: api.listServices,
  });
  const overrides = useQuery({
    queryKey: ["service-overrides"],
    queryFn: api.listServiceOverrides,
  });
  const currentOverride = overrides.data?.find(
    (o) => o.source_type === "log" && o.match === id,
  );
  const [reassignTo, setReassignTo] = useState("");

  const reassign = useMutation({
    mutationFn: (service: string) =>
      api.createServiceOverride({ source_type: "log", match: id, service }),
    onSuccess: (_d, service) => {
      setReassignTo("");
      qc.invalidateQueries({ queryKey: ["service-overrides"] });
      qc.invalidateQueries({ queryKey: ["pattern", id] });
      qc.invalidateQueries({ queryKey: ["patterns"] });
      toast.push({ tone: "ok", title: `Service changed to ${service}` });
    },
    onError: (err) =>
      toast.push({
        tone: "error",
        title: "Couldn't change the service",
        description: errorSentence(err),
      }),
  });

  const clearReassign = useMutation({
    mutationFn: (overrideId: string) => api.deleteServiceOverride(overrideId),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["service-overrides"] });
      qc.invalidateQueries({ queryKey: ["pattern", id] });
      qc.invalidateQueries({ queryKey: ["patterns"] });
      toast.push({ tone: "ok", title: "Service change removed" });
    },
    onError: (err) =>
      toast.push({
        tone: "error",
        title: "Couldn't remove the service change",
        description: errorSentence(err),
      }),
  });

  const serviceNames = services.data
    ? Object.keys(services.data)
        .filter((n) => n !== "_unknown")
        .sort((a, b) => a.localeCompare(b))
    : [];

  return (
    <>
      <TopBar
        title="Logs"
        subtitle={id}
        actions={
          <Link to="/agent/logs" className="btn">
            <ArrowLeft size={12} /> Back
          </Link>
        }
      />

      <main className="flex-1 overflow-auto p-4 lg:p-6">
        {isLoading && (
          <div className="grid grid-cols-1 gap-6 lg:grid-cols-3">
            <SkCard lines={6} className="lg:col-span-2" />
            <SkCard lines={4} />
          </div>
        )}
        {isError && (
          <RetryableError
            error={error}
            onRetry={() => refetch()}
            retrying={isRefetching}
            context={`Couldn't load pattern ${id}`}
          />
        )}
        {data && (
          <div className="grid grid-cols-1 gap-6 lg:grid-cols-3">
            <section className="card lg:col-span-2">
              <div className="card-header">
                <h2 className="card-title">Pattern</h2>
                <VerdictPill verdict={data.verdict} />
              </div>
              <div className="card-body">
                <pre className="overflow-auto rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs leading-relaxed text-ink-100">
                  {data.template}
                </pre>
                <dl className="mt-4 grid grid-cols-2 gap-x-6 gap-y-2 text-xs sm:grid-cols-3">
                  <Fact label="Rule" value={data.rule_name || "No rule"} />
                  <Fact label="Service" value={displayService(data.service)} />
                  <Fact label="Source" value={data.source} />
                  <Fact label="Count" value={data.count.toLocaleString("en-US")} />
                  {data.readiness && !data.readiness.ready && (
                    <Fact
                      label="Learning progress"
                      value={<ReadinessProgress readiness={data.readiness} />}
                    />
                  )}
                  <Fact
                    label="First seen"
                    value={
                      <span title={fmtAbs(data.first_seen)}>
                        {fmtAbs(data.first_seen)} ({fmtRel(data.first_seen)})
                      </span>
                    }
                  />
                  <Fact
                    label="Last seen"
                    value={
                      <span title={fmtAbs(data.last_seen)}>
                        {fmtAbs(data.last_seen)} ({fmtRel(data.last_seen)})
                      </span>
                    }
                  />
                </dl>

                <div className="mt-4 border-t border-ink-700 pt-4">
                  <div className="mb-2 text-2xs uppercase tracking-wider text-ink-300">
                    What's normal
                  </div>
                  <PatternBaselines
                    frequency={data.baseline_frequency}
                    variance={data.baseline_variance}
                    avg={data.baseline_avg}
                    seasonal={data.seasonal}
                    ownMode={data.spike_baseline_mode}
                  />
                </div>

                <div className="mt-4">
                  <div className="mb-1 text-2xs uppercase tracking-wider text-ink-300">
                    Example log line
                  </div>
                  {data.samples && data.samples.length > 0 ? (
                    <pre className="overflow-auto whitespace-pre-wrap break-words rounded-md border border-ink-600 bg-surface-sunken p-3 font-mono text-2xs leading-relaxed text-ink-100">
                      {data.samples[data.samples.length - 1]}
                    </pre>
                  ) : (
                    <p className="text-xs text-ink-400">
                      No example captured yet
                    </p>
                  )}
                </div>
              </div>
            </section>

            <section className="card">
              <div className="card-header">
                <h2 className="card-title">Edit pattern</h2>
                {!canManage && <ReadOnlyPill />}
              </div>
              {canManage ? (
                <div className="card-body space-y-3">
                  <label className="block">
                    <div className="mb-1 text-2xs uppercase tracking-wider text-ink-300">
                      Verdict
                    </div>
                    <select
                      className="input"
                      value={verdict}
                      onChange={(e) => setVerdict(e.target.value)}
                    >
                      <option value="">{verdictLabel("")}</option>
                      <option value="known">{verdictLabel("known")}</option>
                      <option value="spike">{verdictLabel("spike")}</option>
                      {!BUILTIN_VERDICTS.includes(verdict) && (
                        <option value={verdict}>{verdictLabel(verdict)}</option>
                      )}
                    </select>
                  </label>
                  <label className="block">
                    <div className="mb-1 text-2xs uppercase tracking-wider text-ink-300">
                      Tags
                    </div>
                    <input
                      className="input"
                      value={tagsText}
                      onChange={(e) => setTagsText(e.target.value)}
                      placeholder="comma, separated"
                    />
                    {data.tags && data.tags.length > 0 && (
                      <div className="mt-2 flex flex-wrap gap-1">
                        {data.tags.map((t) => (
                          <Pill key={t} tone="accent">
                            {t}
                          </Pill>
                        ))}
                      </div>
                    )}
                  </label>

                  <div className="border-t border-ink-700 pt-3">
                    <div className="mb-1 text-2xs uppercase tracking-wider text-ink-300">
                      Change service
                    </div>
                    {currentOverride ? (
                      <div className="flex flex-wrap items-center gap-2 text-xs text-ink-200">
                        <span>
                          Moved to{" "}
                          <span className="font-mono text-ink-100">
                            {currentOverride.service}
                          </span>
                        </span>
                        <button
                          className="btn"
                          disabled={clearReassign.isPending}
                          onClick={() =>
                            clearReassign.mutate(currentOverride.id)
                          }
                        >
                          {clearReassign.isPending ? "Clearing…" : "Clear"}
                        </button>
                      </div>
                    ) : (
                      <div className="flex flex-wrap items-center gap-2">
                        <select
                          className="input"
                          value={reassignTo}
                          aria-label="Service for this pattern"
                          onChange={(e) => setReassignTo(e.target.value)}
                        >
                          <option value="">Select a service…</option>
                          {serviceNames.map((n) => (
                            <option key={n} value={n}>
                              {n}
                            </option>
                          ))}
                        </select>
                        <button
                          className="btn"
                          disabled={!reassignTo || reassign.isPending}
                          onClick={() => reassign.mutate(reassignTo)}
                        >
                          {reassign.isPending ? "Saving…" : "Change"}
                        </button>
                      </div>
                    )}
                    <p className="mt-1 text-2xs text-ink-400">
                      If the agent picked the wrong service, choose the right one.
                      New log lines of this pattern go there too.
                    </p>
                  </div>

                  <div className="flex flex-wrap gap-2 pt-2">
                    <button
                      className="btn btn-primary"
                      disabled={update.isPending}
                      onClick={() => update.mutate()}
                    >
                      {update.isPending ? "Saving…" : "Save"}
                    </button>
                    <button
                      className="btn btn-danger"
                      disabled={del.isPending}
                      onClick={() => setConfirmDelete(true)}
                    >
                      <Trash2 size={12} /> Delete
                    </button>
                  </div>
                  {update.isError && <ErrorBox error={update.error} />}
                </div>
              ) : (
                <dl className="card-body space-y-3">
                  <Fact label="Verdict" value={verdictLabel(data.verdict)} />
                  <Fact
                    label="Tags"
                    value={
                      data.tags && data.tags.length > 0 ? (
                        <span className="flex flex-wrap gap-1">
                          {data.tags.map((t) => (
                            <Pill key={t} tone="accent">
                              {t}
                            </Pill>
                          ))}
                        </span>
                      ) : (
                        "—"
                      )
                    }
                  />
                  <Fact
                    label="Service changed to"
                    value={currentOverride?.service ?? "Not changed"}
                  />
                </dl>
              )}
            </section>
          </div>
        )}
      </main>

      {confirmDelete && (
        <ConfirmDialog
          title="Delete pattern"
          message={
            <>
              Delete pattern <span className="font-mono">{id}</span>? The agent
              learns it again if new log lines match it.
            </>
          }
          confirmLabel="Delete"
          tone="danger"
          busy={del.isPending}
          error={del.error}
          onConfirm={() => del.mutate()}
          onClose={() => setConfirmDelete(false)}
        />
      )}
    </>
  );
}

function Fact({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-2xs uppercase tracking-wider text-ink-300">
        {label}
      </dt>
      <dd className="min-w-0 [overflow-wrap:anywhere] font-mono text-xs text-ink-100">
        {value}
      </dd>
    </div>
  );
}
