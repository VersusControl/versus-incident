import { RefreshCw } from "lucide-react";
import { ApiError } from "@/lib/api";
import { historyStoreDownMessage, kubernetesHistoryStoreDown, kubernetesReconnecting, reconnectingMessage } from "@/lib/kubernetesLiveFailure";
import { kubernetesFailureCode } from "@/lib/kubernetesContinuity";
import { kubernetesConnectorRetrySoon } from "@/lib/kubernetesFailureBackoff";
import { busyButtonProps } from "@/lib/busyButton";
import { connectorAction, errorSentence } from "@/lib/plainText";

/** What a busy read says where the reader set no filter to narrow. */
export const busyReadMessage = "The cluster read is busy right now. Trying again shortly.";

/** What a read says while the cluster missed a short check and is asked again soon. */
export const unreachableRetryMessage = "The cluster did not respond. Trying again…";

// RetryableError replaces every bare ErrorBox on query failures — the audit
// found zero retry affordances in the entire app. Message + cause + a Retry
// button wired to react-query's refetch.
export function RetryableError({
  error,
  onRetry,
  retrying,
  context,
  narrowingApplies = true,
}: {
  error: unknown;
  onRetry: () => void;
  retrying?: boolean;
  /** Optional "what failed" lead-in, e.g. "Couldn't load incidents". */
  context?: string;
  /**
   * Whether the reader can narrow this read (a namespace, a kind, a search).
   * Where they cannot, as on the Overview, a read that ran out of its safety
   * budget is a passing state: it reads calmly and carries no advice to
   * narrow filters the reader never set.
   */
  narrowingApplies?: boolean;
}) {
  // Two Kubernetes answers are passing states, not faults: a reconnect in
  // progress and a history store that is briefly away. They read calmly and
  // never carry the "Couldn't load" lead-in or the server's remedy, which
  // are written for a real failure.
  const calm = kubernetesReconnecting(error) ? reconnectingMessage : kubernetesHistoryStoreDown(error) ? `${historyStoreDownMessage}.`
    : !narrowingApplies && kubernetesFailureCode(error) === "operation_budget_exhausted" ? busyReadMessage
      : !narrowingApplies && kubernetesConnectorRetrySoon(error) ? unreachableRetryMessage : undefined;
  if (calm) return (
    <div role="status" data-calm-failure className="flex items-center justify-between gap-3 rounded-card border border-ink-600 bg-ink-800/60 p-3 text-xs text-ink-300">
      <div className="min-w-0 break-words">{calm}</div>
      <button type="button" className="btn shrink-0" {...busyButtonProps(Boolean(retrying), onRetry)}>
        <RefreshCw size={12} className={retrying ? "animate-spin" : undefined} />
        {retrying ? "Retrying…" : "Retry"}
      </button>
    </div>
  );
  const msg = errorSentence(error);
  const sent = error instanceof ApiError && error.body && typeof error.body === "object" && "action" in error.body && typeof error.body.action === "string"
    ? error.body.action
    : "";
  const action = connectorAction(kubernetesFailureCode(error), sent);
  return (
    <div
      role="alert"
      className="flex items-start justify-between gap-3 rounded-card border border-sev-critical/40 bg-sev-critical/5 p-3"
    >
      <div className="min-w-0 text-xs">
        {context && <div className="font-medium text-ink-50">{context}</div>}
        <div className="mt-0.5 break-words text-sev-critical-text">{msg}</div>
        {action && <div className="mt-1 break-words text-ink-200">{action}</div>}
      </div>
      <button type="button" className="btn shrink-0" {...busyButtonProps(Boolean(retrying), onRetry)}>
        <RefreshCw size={12} className={retrying ? "animate-spin" : undefined} />
        {retrying ? "Retrying…" : "Retry"}
      </button>
    </div>
  );
}
