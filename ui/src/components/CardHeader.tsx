import type { ReactNode } from "react";
import { IconChip, type IconChipTone } from "@/components/IconChip";

export interface CardHeaderProps {
  icon: ReactNode;
  title: ReactNode;
  description?: ReactNode;
  trailing?: ReactNode;
  // controlRow stacks the trailing controls under the title on a phone.
  controlRow?: boolean;
  as?: "h2" | "h3";
  titleId?: string;
  tone?: IconChipTone;
}

// CardHeader is the shared card heading: an icon chip, the title with an
// optional one-line description, and trailing meta (pills, counts, controls)
// on the right. The Kubernetes explorer cards and the Settings cards use it.
export function CardHeader({
  icon,
  title,
  description,
  trailing,
  controlRow = false,
  as: Heading = "h2",
  titleId,
  tone = "accent",
}: CardHeaderProps) {
  return <header className={`card-header gap-3 ${controlRow ? "flex-col items-stretch sm:flex-row sm:items-center sm:flex-nowrap" : "flex-wrap"}`}>
    <div className="flex min-w-0 items-center gap-3">
      <IconChip icon={icon} tone={tone} />
      <div className="min-w-0"><Heading id={titleId} className="card-title">{title}</Heading>{description && <p className="mt-1 text-2xs text-ink-300">{description}</p>}</div>
    </div>
    {trailing}
  </header>;
}
