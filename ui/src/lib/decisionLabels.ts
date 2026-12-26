import type { DetectEvent } from "@/lib/api";
import { humanSignal } from "@/lib/format";
import { facetParam } from "@/lib/listFilters";
import { readableLabel } from "@/lib/plainText";

/** What the server writes today as the result of a decision. A test compares this list with the server's source. */
export const detectOutcomes = ["emitted", "cached", "emitted_basic", "emitted_basic_quota", "emitted_basic_error", "send_error"] as const;
type DetectOutcome = (typeof detectOutcomes)[number];

const outcomeLabels: Record<DetectOutcome, string> = {
  emitted: "Alert sent",
  cached: "Alert sent, answer reused",
  emitted_basic: "Alert sent, AI off or not set up",
  emitted_basic_quota: "Alert sent, AI limit reached",
  emitted_basic_error: "Alert sent, AI failed",
  send_error: "Alert not sent",
};

/** Results that only older saved decisions hold. */
const olderOutcomeLabels: Record<string, string> = {
  dry: "Test run",
  quota: "AI limit reached",
  noise_filtered: "Noise left out",
  rate_limited: "AI provider busy",
  ai_error: "AI failed",
};

const outcomeReasons: Partial<Record<DetectOutcome, string>> = {
  cached: "The same problem was explained a short time ago, so Versus used that answer again.",
  emitted_basic: "Versus wrote this alert without AI, because AI is off or not set up.",
  emitted_basic_quota: "Versus wrote this alert without AI, because AI reached its limit of requests for the hour.",
  emitted_basic_error: "Versus wrote this alert without AI, because the AI request failed.",
};

function own<T>(map: Record<string, T | undefined>, key: string): T | undefined {
  return Object.hasOwn(map, key) ? map[key] : undefined;
}

const sentOutcomes: readonly string[] = ["emitted", "cached", "emitted_basic", "emitted_basic_quota", "emitted_basic_error"] satisfies DetectOutcome[];
const withoutAIOutcomes: readonly string[] = ["emitted_basic", "emitted_basic_quota", "emitted_basic_error"] satisfies DetectOutcome[];

export type Decided = Pick<DetectEvent, "outcome" | "notification_outcome" | "episode_error">;

/** A repeat of a problem that already has an open incident. The server counts it there and sends no new alert. */
export function addedToIncident(event: Decided): boolean {
  return event.notification_outcome === "not_applicable" && !event.episode_error && (!event.outcome || sentOutcomes.includes(event.outcome));
}

/** The result of a decision in words. One the UI does not know is never shown as its code. */
export function outcomeLabel(event: Decided): string {
  if (addedToIncident(event)) return "Added to an open incident";
  const code = (event.outcome ?? "").toLowerCase();
  if (!code) return "No new alert";
  return own(outcomeLabels, code) ?? own(olderOutcomeLabels, code) ?? "Other result";
}

/** Why the result is what it is, or undefined when the label says it all. */
export function outcomeReason(event: Decided): string | undefined {
  if (addedToIncident(event)) return "This problem already has an open incident, so no new alert was sent.";
  return own(outcomeReasons, (event.outcome ?? "").toLowerCase());
}

const sent = (event: Decided) => sentOutcomes.includes(event.outcome) && !addedToIncident(event);

/** The filters of the Detect tab, and the decisions each one covers. */
export const outcomeFilters = [
  { id: "all", label: "All", covers: () => true },
  { id: "sent", label: "Alert sent", covers: sent },
  { id: "added", label: "Added to an open incident", covers: addedToIncident },
  { id: "without_ai", label: "Sent without AI", covers: (event) => sent(event) && withoutAIOutcomes.includes(event.outcome) },
  { id: "reused", label: "Earlier answer reused", covers: (event) => sent(event) && event.outcome === "cached" },
  { id: "not_sent", label: "Alert not sent", covers: (event) => event.outcome === "send_error" },
] as const satisfies readonly { id: string; label: string; covers: (event: Decided) => boolean }[];

export type OutcomeFilter = (typeof outcomeFilters)[number]["id"];

export function matchesOutcome(filter: OutcomeFilter, event: Decided): boolean {
  return outcomeFilters.find((item) => item.id === filter)?.covers(event) ?? true;
}

/** Alerts sent, with the repeats added to open incidents: the server's counters don't tell the two apart. */
export function sentOrAddedCount(stats: Record<string, number>): number {
  return sentOutcomes.reduce((sum, outcome) => sum + (stats[`outcome_${outcome}`] ?? 0), 0);
}

const verdicts: Record<string, { label: string; meaning: string }> = {
  spike: { label: "Spike", meaning: "This is far from normal." },
  known: { label: "Known", meaning: "The agent counts this as normal." },
  known_pattern: { label: "Known", meaning: "The agent counts this as normal." },
  unknown: { label: "New", meaning: "The agent has not seen this often enough to call it normal." },
  "": { label: "Still learning", meaning: "The agent has not seen this often enough to call it normal." },
};

/** A verdict in words. Any other one was set by a person, and keeps that person's word. */
export function verdictLabel(verdict: string | null | undefined): string {
  return own(verdicts, (verdict ?? "").toLowerCase())?.label ?? readableLabel(verdict ?? "");
}

export function verdictMeaning(verdict: string | null | undefined): string | undefined {
  return own(verdicts, (verdict ?? "").toLowerCase())?.meaning;
}

/** The server joins the names of a metric or trace signal with this character; a log pattern's ID has none. */
const signalNameSeparator = "\u001f";

type Measured = Pick<DetectEvent, "pattern_id" | "frequency" | "baseline" | "baseline_std">;

function isLogPattern(event: Pick<Measured, "pattern_id">): boolean {
  return !event.pattern_id.includes(signalNameSeparator);
}

/**
 * What a decision is about and the page that has it. A metric's ID holds its
 * service and signal; a trace's holds the operation between them.
 */
export function patternPlace(id: string): { name: string; to: string; isLog: boolean } {
  const parts = id.split(signalNameSeparator);
  if (parts.length === 1) return { name: id, to: `/agent/logs/${encodeURIComponent(id)}`, isLog: true };
  const page = parts.length === 2 ? "metrics" : "traces";
  const name = [...parts.slice(1, -1), humanSignal(parts[parts.length - 1])].filter(Boolean).join(" ");
  return { name, to: `/agent/${page}?${new URLSearchParams({ [facetParam("service")]: parts[0] })}`, isLog: false };
}

/** How much one check saw: matching lines for logs, readings for a metric or trace signal. */
export function seenLabel(event: Measured): string {
  const [one, many] = isLogPattern(event) ? ["time", "times"] : ["reading", "readings"];
  return `${event.frequency.toLocaleString("en-US")} ${event.frequency === 1 ? one : many}`;
}

/** What is normal: a rate for logs, a value in the signal's own unit for metrics and traces. */
export function usualLevel(event: Measured): { label: string; value: string } {
  if (isLogPattern(event)) {
    const spread = event.baseline_std === undefined ? "" : ` ± ${event.baseline_std.toFixed(1)}`;
    return { label: "Usual rate", value: `${event.baseline.toFixed(1)}/s${spread}` };
  }
  const short = (value: number) => value.toLocaleString("en-US", { maximumSignificantDigits: 4 });
  const spread = event.baseline_std === undefined ? "" : ` ± ${short(event.baseline_std)}`;
  return { label: "Usual value", value: `${short(event.baseline)}${spread}` };
}

/** How many of the agent's checks saw a pattern. */
export function checksLabel(count: number): string {
  return `${count.toLocaleString("en-US")} ${count === 1 ? "check" : "checks"}`;
}
