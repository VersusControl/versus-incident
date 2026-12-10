import type { ReactNode } from "react";

export type IconChipTone = "accent" | "ok" | "warn" | "critical" | "muted";

const TONES: Record<IconChipTone, string> = {
  accent: "bg-accent/10 text-link",
  ok: "bg-sev-ok/10 text-sev-ok-text",
  warn: "bg-sev-warn/10 text-sev-warning-text",
  critical: "bg-sev-critical/10 text-sev-critical",
  muted: "bg-ink-600 text-ink-300",
};

// IconChip is the small tinted square that leads a card header. It is
// decoration: the title beside it names the card.
export function IconChip({
  icon,
  tone = "accent",
  size = 8,
}: {
  icon: ReactNode;
  tone?: IconChipTone;
  size?: 7 | 8;
}) {
  return (
    <span
      aria-hidden="true"
      className={`inline-flex ${size === 7 ? "size-7" : "size-8"} shrink-0 items-center justify-center rounded-control ${TONES[tone]}`}
    >
      {icon}
    </span>
  );
}
