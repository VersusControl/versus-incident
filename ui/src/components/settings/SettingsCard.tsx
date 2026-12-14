import { useId, type ReactNode } from "react";
import { AlertTriangle, Loader2, RefreshCw } from "lucide-react";
import clsx from "clsx";
import { CardHeader } from "@/components/CardHeader";
import type { IconChipTone } from "@/components/IconChip";
import { RetryableError } from "@/components/RetryableError";

type CardTone = "default" | "danger" | "editing";

interface SettingsCardProps {
  children: ReactNode;
  id?: string;
  testId?: string;
  icon: ReactNode;
  title: ReactNode;
  description?: ReactNode;
  // meta sits on the right of the header: pills or a count.
  meta?: ReactNode;
  // footer renders after the body, normally a SettingsFooter.
  footer?: ReactNode;
  tone?: CardTone;
  // label names the card region when the visible title is not the name
  // users and tests know it by.
  label?: string;
  // muted greys the icon chip and drops the top rail (a locked card).
  muted?: boolean;
}

const TONE_BORDER: Record<CardTone, string> = {
  default: "",
  danger: "border-sev-critical/40",
  editing: "border-link/40",
};

const TONE_CHIP: Record<CardTone, IconChipTone> = {
  default: "accent",
  danger: "critical",
  editing: "accent",
};

// SettingsCard is one group of settings: a header (icon, title, description,
// meta), a body of rows, and an optional footer.
export function SettingsCard({
  children,
  id,
  testId,
  icon,
  title,
  description,
  meta,
  footer,
  tone = "default",
  label,
  muted = false,
}: SettingsCardProps) {
  const titleId = useId();
  return (
    <section
      id={id}
      data-testid={testId}
      aria-label={label}
      aria-labelledby={label ? undefined : titleId}
      // overflow-clip, not overflow-hidden: hidden makes the card a scroll
      // container and the sticky footer would stop following the page.
      className={clsx("card relative overflow-clip", TONE_BORDER[tone])}
    >
      {tone !== "danger" && !muted && (
        <span
          aria-hidden="true"
          className="pointer-events-none absolute inset-x-0 top-0 h-0.5 bg-gradient-to-r from-accent-bright/80 to-transparent"
        />
      )}
      <CardHeader
        as="h3"
        titleId={titleId}
        icon={icon}
        tone={muted ? "muted" : TONE_CHIP[tone]}
        title={title}
        description={description}
        trailing={meta && <div className="flex shrink-0 items-center gap-2">{meta}</div>}
      />
      <div className="min-w-0 divide-y divide-ink-500/30">{children}</div>
      {footer}
    </section>
  );
}

// CardPad holds free content (an error, an empty state, a notice) inside a
// card body with the same inset as the rows.
export function CardPad({ children, className }: { children: ReactNode; className?: string }) {
  return <div className={clsx("px-4 py-3.5", className)}>{children}</div>;
}

// SettingsFooter is a card's action row: the "Unsaved changes" cue or a hint
// on the left, the actions on the right. It sticks to the bottom of the page
// on a desktop; on a phone it sits at the end of the card so it never covers
// the last field.
export function SettingsFooter({
  children,
  dirty = false,
  hint,
}: {
  children: ReactNode;
  dirty?: boolean;
  hint?: ReactNode;
}) {
  return (
    <div className="flex flex-wrap items-center justify-end gap-2 rounded-b-card border-t border-ink-500/40 bg-surface/95 px-4 py-3 backdrop-blur lg:sticky lg:bottom-0 lg:z-sticky">
      <div className="mr-auto min-w-0 text-2xs text-ink-300">
        {dirty ? (
          <span data-testid="settings-unsaved" className="inline-flex items-center gap-1.5">
            <span aria-hidden="true" className="size-1.5 rounded-full bg-sev-warn-solid" />
            Unsaved changes
          </span>
        ) : (
          hint
        )}
      </div>
      {children}
    </div>
  );
}

// SaveButton is the primary Save action. While saving it keeps its colour and
// shows a spinner.
export function SaveButton({
  saving,
  disabled,
  onClick,
  testId,
}: {
  saving: boolean;
  disabled?: boolean;
  onClick: () => void;
  testId?: string;
}) {
  return (
    <button
      type="button"
      className={clsx("btn btn-primary max-lg:h-10", saving && "disabled:opacity-100")}
      data-testid={testId}
      onClick={onClick}
      disabled={disabled || saving}
      aria-busy={saving || undefined}
    >
      {saving ? (
        <>
          <Loader2 size={12} className="animate-spin" aria-hidden /> Saving…
        </>
      ) : (
        "Save"
      )}
    </button>
  );
}

// ConflictNotice is the strip above the footer when a save hit a newer
// version (HTTP 409). Reload brings the stored values back.
export function ConflictNotice({ onReload, reloading = false }: { onReload: () => void; reloading?: boolean }) {
  return (
    <div
      role="alert"
      data-testid="settings-conflict"
      className="flex items-center justify-between gap-3 border-t border-sev-warn/40 bg-sev-warn/10 px-4 py-2.5 text-xs text-ink-100"
    >
      <span className="inline-flex items-center gap-2">
        <AlertTriangle size={14} aria-hidden className="shrink-0 text-sev-warning-text" />
        Changed in another session.
      </span>
      <button type="button" className="btn shrink-0" onClick={onReload} disabled={reloading}>
        <RefreshCw size={12} aria-hidden className={reloading ? "animate-spin" : undefined} />
        Reload
      </button>
    </div>
  );
}

// SaveErrorNotice is the strip for a save error a control shows inline rather
// than as a toast.
export function SaveErrorNotice({ message }: { message: string }) {
  return (
    <div
      role="alert"
      className="flex items-center gap-2 border-t border-sev-critical/40 bg-sev-critical/10 px-4 py-2.5 text-xs text-sev-critical-text"
    >
      <AlertTriangle size={14} aria-hidden className="shrink-0" />
      <span className="min-w-0 break-words">{message}</span>
    </div>
  );
}

// SettingsSkeleton is a card-shaped placeholder announced as loading.
export function SettingsSkeleton({ label, rows = 3 }: { label: string; rows?: number }) {
  return (
    <div role="status" aria-label={label} className="card overflow-clip">
      <div className="card-header justify-start gap-3">
        <div className="sk size-8 rounded-control" />
        <div className="sk h-3.5 w-32" />
      </div>
      <div className="divide-y divide-ink-500/30">
        {Array.from({ length: rows }, (_, i) => (
          <div key={i} className="grid gap-x-6 gap-y-2 px-4 py-3.5 lg:grid-cols-[minmax(0,15rem)_minmax(0,1fr)]">
            <div className="sk h-3 w-28" />
            <div className="sk h-8 w-48 rounded-control" />
          </div>
        ))}
      </div>
    </div>
  );
}

// SettingsError is a load failure with Retry, shown inside a card body.
export function SettingsError({
  error,
  onRetry,
  retrying,
  context,
}: {
  error: unknown;
  onRetry: () => void;
  retrying?: boolean;
  context: string;
}) {
  return (
    <CardPad>
      <RetryableError error={error} onRetry={onRetry} retrying={retrying} context={context} />
    </CardPad>
  );
}
