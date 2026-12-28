import type { ReactNode } from "react";
import { ExternalLink, Lock } from "lucide-react";
import clsx from "clsx";

// Shared building blocks for read-only configuration sections. Secret-bearing
// fields only ever render as configured / not set; values never reach the UI.

// YamlHint is the footnote under a read-only section's last card: where the
// values come from, and the reference docs.
export function YamlHint({ docsUrl }: { docsUrl?: string }) {
  return (
    <p className="mt-3 flex flex-wrap items-center gap-x-2 gap-y-1 text-2xs text-ink-400">
      <span className="inline-flex items-center gap-1.5">
        <Lock size={11} aria-hidden className="shrink-0" />
        Values on this page are set in
      </span>
      <code className="rounded-control bg-ink-700 px-1.5 py-0.5 font-mono text-ink-200">config/config.yaml</code>
      {docsUrl && (
        <>
          <span aria-hidden="true" className="text-ink-500">|</span>
          <a
            href={docsUrl}
            target="_blank"
            rel="noreferrer"
            className="inline-flex items-center gap-1 text-link hover:underline"
          >
            Configuration reference <ExternalLink size={11} aria-hidden />
          </a>
        </>
      )}
    </p>
  );
}

// ReadOnlyPill marks a card or a switch the signed-in user can't change.
export function ReadOnlyPill() {
  return (
    <span className="pill">
      <Lock size={10} aria-hidden />
      Read only
    </span>
  );
}

// ValueList holds read-only rows. It lines up with FormRow, so read-only and
// editable sections share one grid.
export function ValueList({ children }: { children: ReactNode }) {
  return <dl className="m-0 divide-y divide-ink-500/30">{children}</dl>;
}

// ValueRow is one read-only setting. `mono` is for paths, hosts, regexes,
// names and ids; words and numbers stay in the body font.
export function ValueRow({
  k,
  children,
  mono = false,
}: {
  k: ReactNode;
  children: ReactNode;
  mono?: boolean;
}) {
  return (
    <div className="grid gap-x-6 gap-y-0.5 px-4 py-2.5 lg:grid-cols-[minmax(0,15rem)_minmax(0,1fr)]">
      <dt className="text-xs text-ink-300">{k}</dt>
      <dd className={clsx("m-0 min-w-0 break-words text-xs text-ink-100", mono ? "font-mono" : "tabular-nums")}>
        {children}
      </dd>
    </div>
  );
}

// EmptyValue is an unset value.
export function EmptyValue() {
  return (
    <span className="text-ink-400" aria-label="Not set">
      —
    </span>
  );
}

// SecretValue shows only whether a secret is set, never its value.
export function SecretValue({ configured }: { configured: boolean }) {
  return (
    <span className="inline-flex items-center gap-1.5">
      <Lock size={12} className="shrink-0 text-ink-400" aria-hidden />
      {configured ? (
        <>
          <span aria-hidden="true" className="font-mono tracking-widest text-ink-300">
            ••••••
          </span>
          <span className="pill pill-good">Configured</span>
        </>
      ) : (
        <span className="pill">Not set</span>
      )}
    </span>
  );
}

// ChipList shows a list of keys or names as mono chips.
export function ChipList({ values }: { values: string[] }) {
  if (values.length === 0) return <EmptyValue />;
  return (
    <span className="flex flex-wrap gap-1.5">
      {values.map((v) => (
        <span key={v} className="pill font-mono">
          {v}
        </span>
      ))}
    </span>
  );
}

export function EnablePill({ enabled }: { enabled: boolean }) {
  return <span className={`pill ${enabled ? "pill-good" : ""}`}>{enabled ? "Enabled" : "Disabled"}</span>;
}

