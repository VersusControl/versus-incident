import { incidentSourceLabel, isLearningFinding, isSloIncident } from "@/lib/incidentPresentation";
import { verdictLabel, verdictMeaning } from "@/lib/decisionLabels";
import clsx from "clsx";
import { Bot } from "lucide-react";

interface Props {
  children: React.ReactNode;
  tone?: "default" | "good" | "warn" | "bad" | "accent";
  className?: string;
  title?: string;
}

export function Pill({ children, tone = "default", className, title }: Props) {
  return (
    <span
      title={title}
      className={clsx(
        "pill",
        tone === "good" && "pill-good",
        tone === "warn" && "pill-warn",
        tone === "bad" && "pill-bad",
        tone === "accent" && "pill-accent",
        className,
      )}
    >
      {children}
    </span>
  );
}

function verdictTone(verdict: string): Props["tone"] {
  switch ((verdict || "").toLowerCase()) {
    case "spike": return "bad";
    case "known":
    case "known_pattern": return "good";
    case "unknown": return "warn";
    case "": return "default";
    default: return "accent";
  }
}

// VerdictPill shows what the agent decided about a pattern, in words, with
// the meaning on hover. An empty verdict is a pattern still being learned.
export function VerdictPill({ verdict }: { verdict: string }) {
  return <Pill tone={verdictTone(verdict)} title={verdictMeaning(verdict)}>{verdictLabel(verdict)}</Pill>;
}

// SourceBadge surfaces where an incident came from so operators can tell
// AI-originated incidents apart from external ones at a glance.
// Agent-originated incidents carry a "agent:<source>:<service>" Source —
// these render an "AI" badge with a bot icon and the full provenance in
// the tooltip. External transports (http/sns/sqs/...) render a plain
// neutral pill with the transport name. An empty source renders nothing.
export function SourceBadge({ source }: { source?: string }) {
  const s = source ?? "";
  if (!s.trim()) return null;
  if (isSloIncident(s)) return <Pill>{incidentSourceLabel(s)}</Pill>;
  if (s === "agent" || s.startsWith("agent:")) {
    return (
      <Pill tone="accent" className="inline-flex items-center gap-1">
        <Bot size={11} />
        <span title={s}>AI</span>
      </Pill>
    );
  }
  return <Pill title={isLearningFinding(s) ? undefined : s}>{incidentSourceLabel(s)}</Pill>;
}

