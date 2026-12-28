import type { AlertFatigueFinding } from "@/lib/api";
import { customChannelLabel } from "@/lib/alertFatigueChannel";

/** What Versus says about an alert's priority: how important it is, what moved it, and what the user can change. */
export interface PriorityWords {
  level: string;
  reasons: string[];
  advice: string;
}

type PriorityRow = Pick<
  AlertFatigueFinding,
  "severity" | "status" | "priority_reason" | "detection_occurrence_count" | "unreachable"
>;

interface PriorityParts {
  score: number;
  alwaysSent: boolean;
  severity: number;
  novelty: number;
  service?: number;
  errorBudget?: number;
}

const share = /^(?:0(?:\.\d+)?|1(?:\.0+)?|\d(?:\.\d+)?e-\d+)$/;

/** Reads the server's one-line breakdown. Null for any form this page doesn't know, so nothing wrong is shown. */
function priorityParts(reason: string | undefined): PriorityParts | null {
  if (!reason) return null;
  const values = new Map<string, number>();
  let alwaysSent = false;
  for (const part of reason.trim().split(/\s+/)) {
    if (part === "floor=page-now") {
      alwaysSent = true;
      continue;
    }
    const [name, value, ...rest] = part.split("=");
    const known = ["score", "severity", "novelty", "service_tier", "slo_burn"].includes(name);
    if (!known || rest.length > 0 || values.has(name) || !share.test(value ?? "")) return null;
    values.set(name, Number(value));
  }
  const score = values.get("score");
  const severity = values.get("severity");
  const novelty = values.get("novelty");
  if (score === undefined || severity === undefined || novelty === undefined) return null;
  return {
    score,
    alwaysSent,
    severity,
    novelty,
    service: values.get("service_tier"),
    errorBudget: values.get("slo_burn"),
  };
}

const alwaysSentSeverities = ["critical", "crit", "high"];
const ratedSeverities = [...alwaysSentSeverities, "medium", "low"];

export function priorityWords(row: PriorityRow): PriorityWords | null {
  const parts = priorityParts(row.priority_reason);
  if (!parts) return null;
  const severity = row.severity.trim().toLowerCase();
  const bySeverity = alwaysSentSeverities.includes(severity);

  const reasons: string[] = [];
  if (parts.alwaysSent && bySeverity) reasons.push("High and critical alerts are always sent.");
  if (!severity) reasons.push("It has no severity, so it counts as medium.");
  else if (!ratedSeverities.includes(severity)) reasons.push(`The severity "${row.severity.trim()}" counts as medium.`);
  else if (parts.severity > 0.5) reasons.push(`Raised by its ${severity === "high" ? "high" : "critical"} severity.`);
  else if (parts.severity < 0.5) reasons.push("Lowered by its low severity.");
  if (parts.novelty === 1) reasons.push("Raised because it is new.");
  else if (parts.novelty < 0.5) reasons.push("Lowered because it keeps repeating.");
  if (parts.service !== undefined && parts.service !== 0.5) {
    reasons.push(parts.service > 0.5 ? "Raised because the service is important." : "Lowered because the service is less important.");
  }
  if (parts.errorBudget !== undefined && parts.errorBudget !== 0.5) {
    reasons.push(
      parts.errorBudget > 0.5
        ? "Raised because the service uses up its error budget fast."
        : "Lowered because the service uses little of its error budget.",
    );
  }

  const rated = parts.alwaysSent || parts.score >= 0.8 ? "High" : parts.score >= 0.5 ? "Medium" : "Low";
  return {
    level: parts.alwaysSent ? `${rated} importance, always sent` : `${rated} importance`,
    reasons,
    advice: adviceFor(row, parts.alwaysSent, bySeverity),
  };
}

function adviceFor(row: PriorityRow, alwaysSent: boolean, bySeverity: boolean): string {
  if (row.unreachable) return "";
  // Versus sets the severity of its own findings; only an alert from another tool has one the user can edit.
  const ownRule = !row.detection_occurrence_count;
  if (alwaysSent) {
    return ownRule && bySeverity ? "To let Versus hold back repeats, lower the severity in the tool that sends this alert." : "";
  }
  const status = row.status.toLowerCase();
  if (status === "reclaimed") return "You marked it as not spam, so it is always sent.";
  const raise = "set its severity to high or critical in the tool that sends it";
  if (status === "fatigued" || status === "pending_review") {
    return ownRule ? `To always get this alert, click Not spam, or ${raise}.` : "To always get this alert, click Not spam.";
  }
  return ownRule ? `To always get this alert, ${raise}.` : "";
}

/** Where a held-back alert went, from the server's routing value. Empty when it was sent as usual. */
export function sentToWords(routed: string | undefined): string {
  if (!routed) return "";
  if (routed === "suppressed") return "Not sent";
  const [prefix, channel, result] = routed.split(":");
  if (prefix !== "custom" || !channel) return customChannelLabel(routed);
  const label = customChannelLabel(channel);
  return result === "failed" ? `Sending to ${label} failed` : label;
}
