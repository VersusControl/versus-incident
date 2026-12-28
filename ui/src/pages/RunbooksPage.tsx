import { useMemo, useRef, useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Eye,
  FileText,
  Trash2,
  Upload,
} from "lucide-react";
import {
  api,
  ApiError,
  type Runbook,
  type RunbookDetail,
} from "@/lib/api";
import { CoverageMarker } from "@/components/CoverageMarker";
import { TopBar } from "@/components/TopBar";
import { EmptyState, Spinner } from "@/components/feedback";
import { Pill } from "@/components/Pill";
import { Modal } from "@/components/Modal";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Pagination } from "@/components/Pagination";
import { RetryableError } from "@/components/RetryableError";
import { SkRows } from "@/components/Skeleton";
import { FilterBar } from "@/components/FilterBar";
import { SearchInput } from "@/components/SearchInput";
import { useToast } from "@/components/toastContext";
import { usePagination } from "@/lib/pagination";
import { usePermission } from "@/lib/usePermission";
import { codedSentence, errorSentence } from "@/lib/plainText";
import { AIOffText } from "@/components/AIOffText";
import { useAIOffHelp } from "@/lib/useAIOffHelp";

const RUNBOOK_DOCS_URL = "https://docs.versusincident.com/#/agent/tools/find-runbook?id=what-you-need";

// RunbooksPage lets operators manage the runbook corpus that backs the
// find_runbook tool. Runbooks are managed by UPLOADING `.md` files
// (multiple at once) — there is no free-text editor. To change a runbook,
// re-upload a file with the same name; to remove one, delete it. The
// boot-time auto-ingest of the runbooks/ folder and these uploads share
// the same corpus, so files dropped into the folder and files uploaded
// here appear in the same list.
export function RunbooksPage() {
  const qc = useQueryClient();
  const toast = useToast();
  const canAct = usePermission("incidents:act");
  const listQ = useQuery({
    queryKey: ["runbooks"],
    queryFn: api.listRunbooks,
    retry: (count, error) => {
      // Don't retry on 503 (feature not configured) — it won't self-heal.
      if (error instanceof ApiError && error.status === 503) return false;
      return count < 3;
    },
  });

  // Feature not configured — show a clean disabled state, not an error.
  // The sidebar keeps the Runbooks entry visible with a dim hint; this page
  // is where that hint resolves into an explanation.
  const unavailable =
    listQ.isError &&
    listQ.error instanceof ApiError &&
    listQ.error.status === 503;

  const [q, setQ] = useState("");
  const [viewing, setViewing] = useState<RunbookDetail | null>(null);
  const [toDelete, setToDelete] = useState<Runbook | null>(null);
  const fileInput = useRef<HTMLInputElement | null>(null);

  const runbooks = useMemo(
    () => listQ.data?.runbooks ?? [],
    [listQ.data],
  );
  const embeddings = listQ.data?.embeddings ?? false;
  const agentConfig = useQuery({ queryKey: ["agent-config"], queryFn: api.getAgentConfig, retry: false });
  const aiOff = agentConfig.data?.ai?.enable === false;
  const aiOffHelp = useAIOffHelp(aiOff);
  const searchable = (r: Runbook) => embeddings && !aiOff && r.has_vector;
  const notSearchable = runbooks.length > 0 ? notSearchableReason({ aiOff, aiOffHelp, embeddings, waiting: runbooks.some((r) => !r.has_vector) }) : null;

  const filtered = useMemo(() => {
    const needle = q.trim().toLowerCase();
    if (!needle) return runbooks;
    return runbooks.filter(
      (r) =>
        r.id.toLowerCase().includes(needle) ||
        r.title.toLowerCase().includes(needle) ||
        (r.services ?? []).some((s) => s.toLowerCase().includes(needle)) ||
        (r.tags ?? []).some((t) => t.toLowerCase().includes(needle)),
    );
  }, [runbooks, q]);

  // Paginate at 100/page AFTER search; reset to page 1 when the search changes.
  const pg = usePagination(filtered, { resetKey: q });

  const upload = useMutation({
    mutationFn: (files: File[]) => api.uploadRunbooks(files),
    onSuccess: (result) => {
      qc.invalidateQueries({ queryKey: ["runbooks"] });
      toast.push({
        tone: "ok",
        title: `Uploaded ${result.ingested} runbook${result.ingested === 1 ? "" : "s"}`,
        description: !result.embeddings
          ? "Set an embedding model so the agent can search it."
          : aiOff
            ? "The agent can search it once AI works."
            : undefined,
      });
    },
    onError: (err, files) => {
      toast.push({
        tone: "error",
        title: "Upload failed",
        description: errorSentence(err),
        action: { label: "Retry", onClick: () => upload.mutate(files) },
      });
    },
  });

  const del = useMutation({
    mutationFn: (rb: Runbook) => api.deleteRunbook(rb.id),
    onSuccess: (_data, rb) => {
      qc.invalidateQueries({ queryKey: ["runbooks"] });
      setToDelete(null);
      toast.push({ tone: "ok", title: `Deleted "${rb.title}"` });
    },
    onError: (err, rb) => {
      // The confirm dialog stays open with the inline error (its Delete
      // button doubles as Retry); the toast makes the failure unmissable.
      toast.push({
        tone: "error",
        title: `Couldn't delete "${rb.title}"`,
        description: errorSentence(err),
      });
    },
  });

  const view = useMutation({
    mutationFn: (rb: Runbook) => api.getRunbook(rb.id),
    onSuccess: (rb) => setViewing(rb),
    onError: (err, rb) => {
      toast.push({
        tone: "error",
        title: `Couldn't open "${rb.title}"`,
        description: errorSentence(err),
        action: { label: "Retry", onClick: () => view.mutate(rb) },
      });
    },
  });

  function onPickFiles(e: React.ChangeEvent<HTMLInputElement>) {
    const picked = e.target.files;
    if (!picked || picked.length === 0) return;
    const files = Array.from(picked);
    upload.mutate(files);
    // Reset so re-uploading the same file fires onChange again.
    if (fileInput.current) fileInput.current.value = "";
  }

  if (unavailable) {
    return (
      <>
        <TopBar title="Runbooks" />
        <main className="flex-1 overflow-auto p-6">
          <EmptyState
            title="Runbooks are off"
            hint={codedSentence(listQ.error, "Turn on the agent and its AI in the Versus configuration, then restart Versus. If they are on, check the server log.")}
          />
        </main>
      </>
    );
  }

  return (
    <>
      <TopBar
        title="Runbooks"
        subtitle={listQ.data ? `${runbooks.length} ${runbooks.length === 1 ? "runbook" : "runbooks"}` : undefined}
        actions={
          <>
            <CoverageMarker reasons={[notSearchable]} label="Not searchable" heading={null} regionLabel="Why runbooks are not searchable" listLabel="Reasons" />
            {canAct && <button
              className="btn"
              onClick={() => fileInput.current?.click()}
              disabled={upload.isPending}
            >
              <Upload size={12} /> {upload.isPending ? "Uploading…" : "Upload .md"}
            </button>}
          </>
        }
      />

      {canAct && (
        <input
          ref={fileInput}
          type="file"
          accept=".md,text/markdown"
          multiple
          className="hidden"
          onChange={onPickFiles}
        />
      )}

      <main className="flex-1 overflow-auto p-6">
        <FilterBar
          search={
            <SearchInput
              value={q}
              onChange={setQ}
              ariaLabel="Search runbooks"
              placeholder="Search by name, title, service, or tag…"
            />
          }
        />

        {listQ.isError && (
          <div className="mb-3">
            <RetryableError
              error={listQ.error}
              onRetry={() => listQ.refetch()}
              retrying={listQ.isRefetching}
              context="Couldn't load runbooks"
            />
          </div>
        )}

        {(!listQ.isError || listQ.data) && (
          <div className="card overflow-hidden">
            <div className="max-h-[calc(100vh-220px)] overflow-auto">
              <table className="ddt">
                <thead>
                  <tr>
                    <th className={canAct ? "w-28" : "w-14"} />
                    <th>Title</th>
                    <th className="w-48">Services</th>
                    <th className="w-28">Searchable</th>
                  </tr>
                </thead>
                <tbody>
                  {listQ.isLoading && <SkRows rows={6} cols={4} />}
                  {listQ.isSuccess && filtered.length === 0 && (
                    <tr>
                      <td colSpan={4}>
                        {runbooks.length > 0 ? (
                          <EmptyState
                            title="No runbooks match your search."
                            hint="Try clearing the search."
                          />
                        ) : (
                          <EmptyState
                            title="No runbooks yet"
                            hint={
                              canAct
                                ? embeddings
                                  ? "Upload one or more .md files. Or add them to the runbooks folder on the server, then restart Versus."
                                  : "Upload one or more .md files."
                                : undefined
                            }
                          />
                        )}
                      </td>
                    </tr>
                  )}
                  {pg.pageItems.map((r) => {
                    const viewPending =
                      view.isPending && view.variables?.id === r.id;
                    return (
                      <tr key={r.id}>
                        <td>
                          <div className="flex items-center justify-end gap-1">
                            <button
                              className="btn"
                              title="View"
                              aria-label={`View runbook "${r.title}"`}
                              disabled={viewPending}
                              onClick={() => view.mutate(r)}
                            >
                              {viewPending ? <Spinner /> : <Eye size={11} />}
                            </button>
                            {canAct && (
                              <button
                                className="btn"
                                title="Delete"
                                aria-label={`Delete runbook "${r.title}"`}
                                onClick={() => {
                                  del.reset();
                                  setToDelete(r);
                                }}
                              >
                                <Trash2 size={11} />
                              </button>
                            )}
                          </div>
                        </td>
                        <td>
                          <div className="flex items-center gap-2">
                            <FileText
                              size={13}
                              className="shrink-0 text-ink-400"
                            />
                            <div>
                              <div className="font-medium text-ink-50">
                                {r.title}
                              </div>
                              <div className="text-2xs text-ink-400">
                                {r.id}
                              </div>
                            </div>
                          </div>
                        </td>
                        <td>
                          <div className="flex flex-wrap gap-1">
                            {(r.services ?? []).map((s) => (
                              <Pill key={s}>{s}</Pill>
                            ))}
                          </div>
                        </td>
                        <td>
                          {searchable(r) ? (
                            <span className="text-2xs font-medium text-sev-ok">
                              Yes
                            </span>
                          ) : (
                            <span className="text-2xs text-ink-400">
                              Not yet
                            </span>
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
            <Pagination state={pg} />
          </div>
        )}
      </main>

      {viewing && (
        <Modal title={viewing.title} size="lg" onClose={() => setViewing(null)}>
          <RunbookView rb={viewing} />
        </Modal>
      )}

      {toDelete && (
        <ConfirmDialog
          title="Delete runbook"
          message={
            <>
              Delete runbook{" "}
              <span className="font-medium text-ink-50">
                "{toDelete.title}"
              </span>
              ? The agent will no longer find it.
              {embeddings && " If its file is in the runbooks folder on the server, delete the file too, or the runbook comes back when Versus restarts."}
            </>
          }
          confirmLabel="Delete"
          tone="danger"
          busy={del.isPending}
          error={del.isError ? del.error : null}
          onConfirm={() => del.mutate(toDelete)}
          onClose={() => {
            setToDelete(null);
            del.reset();
          }}
        />
      )}
    </>
  );
}

/** Why the agent can't search some or all runbooks, and what to do. The first thing to fix comes first. */
function notSearchableReason({ aiOff, aiOffHelp, embeddings, waiting }: { aiOff: boolean; aiOffHelp?: string; embeddings: boolean; waiting: boolean }): ReactNode {
  if (!embeddings) return <>Runbook search needs an embedding model. Set <code>embedding_model</code> under <code>tools.find_runbook</code> in <code>tools.yaml</code>, then restart Versus. If it is set, check the server log. <a href={RUNBOOK_DOCS_URL} target="_blank" rel="noreferrer" className="text-link hover:underline">How to set it up</a></>;
  if (aiOff) return <>The agent needs AI to search runbooks. {aiOffHelp && <AIOffText text={aiOffHelp} />}</>;
  if (waiting) return "Some runbooks are waiting for the agent's next runbook search. To make one searchable now, upload it again.";
  return null;
}

function RunbookView({ rb }: { rb: RunbookDetail }) {
  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center gap-2 text-2xs text-ink-300">
        <span className="font-mono">{rb.id}</span>
        {(rb.services ?? []).map((s) => (
          <Pill key={`svc-${s}`}>{s}</Pill>
        ))}
        {(rb.tags ?? []).map((t) => (
          <Pill key={`tag-${t}`}>#{t}</Pill>
        ))}
      </div>
      <pre className="max-h-[60vh] overflow-auto whitespace-pre-wrap break-words rounded-card bg-surface-sunken p-3 font-mono text-xs leading-snug text-ink-100">
        {rb.body}
      </pre>
    </div>
  );
}
