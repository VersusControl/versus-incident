import clsx from "clsx";
import { Loader2 } from "lucide-react";
import { errorSentence } from "@/lib/plainText";

export function Spinner({ className }: { className?: string }) {
  return (
    <Loader2
      size={14}
      className={clsx("animate-spin text-ink-300", className)}
    />
  );
}

export function EmptyState({
  title,
  hint,
  action,
}: {
  title: string;
  hint?: string;
  /** Optional CTA (button/Link) so empty surfaces lead somewhere. */
  action?: React.ReactNode;
}) {
  return (
    <div className="flex flex-col items-center justify-center gap-1 py-12 text-ink-400">
      {/* Title gets an explicit readable tier — inherited ink-400 measures
          3.7:1 on dark cards, under AA for 14px text. */}
      <div className="text-sm font-medium text-ink-200">{title}</div>
      {hint && <div className="text-xs text-ink-300">{hint}</div>}
      {action && <div className="mt-3">{action}</div>}
    </div>
  );
}

export function ErrorBox({ error }: { error: unknown }) {
  const msg = errorSentence(error);
  return (
    <div className="rounded-md border border-bad/40 bg-bad/5 p-3 text-xs text-bad">
      {msg}
    </div>
  );
}

// EmptyValue is the ONE shared treatment for a null / empty / unknown cell
// value across every table (severity, service, rule, duration, …): a quiet,
// muted em dash. Using a single component keeps "no value here" reading the
// same everywhere instead of drifting between a bare dot, a plain "—", and
// differently-toned dashes. The dash is decorative — screen readers read
// `label` ("Not set" unless the cell means something more specific) instead
// of an ambiguous punctuation glyph. The words are hidden text, not an
// aria-label: a label on a span with no role is not allowed.
export function EmptyValue({ className, label = "Not set" }: { className?: string; label?: string }) {
  return (
    <span data-empty-value className={clsx("text-ink-400", className)}>
      <span aria-hidden>—</span>
      <span className="sr-only">{label}</span>
    </span>
  );
}
