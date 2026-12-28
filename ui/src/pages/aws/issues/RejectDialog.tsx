import { useCallback, useEffect, useId, useRef, useState } from "react";
import clsx from "clsx";
import { Modal } from "@/components/Modal";
import { ApiError } from "@/lib/api";
import { REASON_MAX, REASON_MIN, firstReviewDay, reasonLength, reasonProblem, reviewProblem } from "./issueWords";

// Reject one issue or the ticked ones: a required reason (3 to 500
// characters of plain text) and an optional review date. The dialog checks
// what the server checks, so a refusal names the field. A refusal the server
// still sends is explained by its code in the user's words; the server's own
// text is never shown.

const refusal: Record<string, string> = {
  // Only the Admin and Owner roles may acknowledge, reject and reopen issues.
  permission_required: "Your role can't reject issues. Ask an Admin or Owner to reject it, or to give you a role that can.",
  invalid_reason: `The reason was not accepted. Use ${REASON_MIN} to ${REASON_MAX} characters of plain text, then try again.`,
  invalid_review_date: "The review date was not accepted. Pick a day after today, then try again.",
  already_rejected: "This issue is already rejected. Reload the page to see it.",
  not_found: "This issue no longer exists. Reload the page.",
  too_many: "Reject at most 200 issues at a time. Tick fewer, then try again.",
};

function serverMessage(error: unknown): string {
  if (error instanceof ApiError) {
    const body = error.body as { code?: unknown } | undefined;
    const code = body && typeof body.code === "string" ? body.code : "";
    if (Object.hasOwn(refusal, code)) return refusal[code];
    if (error.status === 403) return refusal.permission_required;
  }
  return "The issue could not be rejected. Try again.";
}

export function RejectDialog({
  count,
  onCancel,
  onReject,
  pending,
  error,
}: {
  /** How many issues the reject applies to; 1 reads "this issue". */
  count: number;
  onCancel: () => void;
  onReject: (body: { reason: string; review_on?: string }) => void;
  pending: boolean;
  error: unknown;
}) {
  const reasonId = useId();
  const reviewId = useId();
  const reasonHelp = useId();
  const reviewHelp = useId();
  // The dialog base re-runs its focus setup when onClose changes; a stable
  // close keeps the caret in the reason while the user types.
  const cancelRef = useRef(onCancel);
  useEffect(() => {
    cancelRef.current = onCancel;
  }, [onCancel]);
  const close = useCallback(() => cancelRef.current(), []);
  // Open with the caret in the reason. The dialog base focuses its first control (Close)
  // when it mounts; this runs after it, as the base is a child of this dialog.
  const reasonRef = useRef<HTMLTextAreaElement>(null);
  useEffect(() => {
    reasonRef.current?.focus();
  }, []);
  const [reason, setReason] = useState("");
  const [review, setReview] = useState("");
  const [tried, setTried] = useState(false);
  const reasonError = reasonProblem(reason);
  const reviewError = reviewProblem(review);
  const n = reasonLength(reason);
  const title = count === 1 ? "Reject this issue" : `Reject ${count} issues`;

  const submit = () => {
    setTried(true);
    if (reasonError || reviewError || pending) return;
    onReject({ reason: reason.trim(), review_on: review || undefined });
  };

  return (
    <Modal
      title={title}
      onClose={close}
      closeDisabled={pending}
      footer={
        <>
          <button type="button" className="btn" onClick={onCancel} disabled={pending}>
            Cancel
          </button>
          <button type="button" className="btn btn-primary" onClick={submit} disabled={pending} data-reject-submit>
            {pending ? "Rejecting…" : "Reject"}
          </button>
        </>
      }
    >
      <form
        className="space-y-4"
        onSubmit={(e) => {
          e.preventDefault();
          submit();
        }}
        noValidate
      >
        <div>
          <div className="mb-1 flex items-baseline justify-between text-xs">
            <label htmlFor={reasonId} className="font-medium text-ink-100">
              Why doesn’t this apply?
            </label>
            <span className="text-ink-300">Required</span>
          </div>
          <textarea
            ref={reasonRef}
            id={reasonId}
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            rows={3}
            required
            aria-invalid={tried && reasonError ? true : undefined}
            aria-describedby={reasonHelp}
            className={clsx("input w-full resize-y text-sm", tried && reasonError && "border-sev-critical")}
            data-reason
          />
          <div id={reasonHelp} className="mt-1 flex justify-between gap-3 text-2xs">
            <span className="text-sev-critical" role={tried && reasonError ? "alert" : undefined} data-reason-error>
              {tried && reasonError ? reasonError : ""}
            </span>
            <span className={clsx("tabular-nums", n > REASON_MAX ? "text-sev-critical" : "text-ink-300")} data-reason-count>
              {n}/{REASON_MAX}
            </span>
          </div>
        </div>
        <div>
          <div className="mb-1 flex items-baseline justify-between text-xs">
            <label htmlFor={reviewId} className="font-medium text-ink-100">
              Review on
            </label>
            <span className="text-ink-300">Optional</span>
          </div>
          <input
            id={reviewId}
            type="date"
            value={review}
            min={firstReviewDay()}
            onChange={(e) => setReview(e.target.value)}
            aria-invalid={tried && reviewError ? true : undefined}
            aria-describedby={reviewHelp}
            className={clsx("input w-44 text-sm", tried && reviewError && "border-sev-critical")}
            data-review
          />
          <p id={reviewHelp} className="mt-1 text-2xs text-ink-300">
            {tried && reviewError ? (
              <span className="text-sev-critical" role="alert">
                {reviewError}
              </span>
            ) : review === "" ? (
              "Without a date it stays rejected until its evidence changes or its severity rises."
            ) : null}
          </p>
        </div>
        <p className="text-xs text-ink-200">
          {count === 1 ? "It leaves" : "They leave"} the counts and alerts. {count === 1 ? "It comes" : "They come"} back if{" "}
          {count === 1 ? "its" : "their"} evidence changes.
        </p>
        {error != null && (
          <p className="rounded border border-sev-critical/50 px-3 py-2 text-xs text-sev-critical" role="alert" data-reject-error>
            {serverMessage(error)}
          </p>
        )}
      </form>
    </Modal>
  );
}
