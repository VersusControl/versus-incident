import type { ToastInput } from "@/components/toastContext";
import { ApiError } from "@/lib/api";
import { errorSentence } from "@/lib/plainText";

/** The label of the review switch on the Alert fatigue page, for texts that name it. */
export const REVIEW_LABEL = "Review alerts before they are marked as spam";

/**
 * What to show after a save. Versus then starts over: for a short time it holds
 * nothing back, not even spam. While alert fatigue is off, all is sent anyway.
 */
export function savedToast(title: string, enabled = true): ToastInput {
  return {
    title,
    description: enabled ? "Ongoing alerts may be sent again, even if marked as spam." : undefined,
    tone: "ok",
    duration: 8000,
  };
}

/** A change whose answer didn't arrive may be saved all the same. */
export const UNCONFIRMED_CHANGE =
  "Versus couldn't confirm your change. It may still take effect. " +
  "Reload the page to check before you try again.";

/** Why the settings were not saved, or may not be. */
export function saveError(err: unknown): string {
  if (!(err instanceof ApiError) || [408, 502, 503, 504].includes(err.status)) return UNCONFIRMED_CHANGE;
  if (err.status === 409)
    return "Your change wasn't saved, because someone else changed these settings at the same time. Reload the page, then try again.";
  return errorSentence(err, UNCONFIRMED_CHANGE);
}
