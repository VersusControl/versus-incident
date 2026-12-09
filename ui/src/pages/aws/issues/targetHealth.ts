import type { AwsIssueEvidence } from "@/lib/api";
import { humanise } from "@/lib/awsEstate";

// The target-health strip's data, read from an issue's evidence: one item
// per target whose source is "target_health:<state>" (the text is the
// target's address, the reason AWS's reason code), and an optional summary
// item whose source is "target_health".

const PREFIX = "target_health:";

export type TargetTone = "bad" | "warn" | "good" | "unknown";

export interface Target {
  address: string;
  /** AWS's state, as sent: "unhealthy", "healthy", "draining" … */
  state: string;
  /** The state as a word, so the strip reads without colour. */
  word: string;
  tone: TargetTone;
  reason?: string;
}

const STATES: Record<string, { word: string; tone: TargetTone; rank: number }> = {
  unhealthy: { word: "Unhealthy", tone: "bad", rank: 0 },
  unavailable: { word: "Unavailable", tone: "bad", rank: 1 },
  "unhealthy.draining": { word: "Draining, unhealthy", tone: "warn", rank: 2 },
  initial: { word: "Starting", tone: "warn", rank: 3 },
  draining: { word: "Draining", tone: "warn", rank: 4 },
  unused: { word: "Not in use", tone: "unknown", rank: 5 },
  healthy: { word: "Healthy", tone: "good", rank: 7 },
};

/** A state the strip has no word for keeps its own text, never blank; one with no text is Unknown. */
function stateOf(state: string): { word: string; tone: TargetTone; rank: number } {
  const known = STATES[state];
  if (known) return known;
  return { word: state.trim() ? humanise(state) : "Unknown", tone: "unknown", rank: 6 };
}

export interface TargetHealth {
  /** The summary line ("2 of 2 targets unhealthy"), when the evidence has one. */
  summary?: string;
  /** Every target, problems first, in the evidence's order within a state. */
  targets: Target[];
}

/** The strip's targets, or null when the evidence names none: then no strip is drawn. */
export function targetHealthOf(evidence: AwsIssueEvidence[] | undefined): TargetHealth | null {
  const list = evidence ?? [];
  const targets = list
    .filter((e) => e.source?.startsWith(PREFIX))
    .map((e, i) => {
      const state = (e.source ?? "").slice(PREFIX.length);
      const s = stateOf(state);
      return { i, rank: s.rank, target: { address: e.text, state, word: s.word, tone: s.tone, reason: e.reason || undefined } };
    })
    .sort((a, b) => a.rank - b.rank || a.i - b.i)
    .map((x) => x.target);
  if (targets.length === 0) return null;
  return { summary: list.find((e) => e.source === "target_health")?.text, targets };
}

/** Whether an evidence item belongs to the strip rather than the evidence list. */
export function isTargetItem(e: AwsIssueEvidence): boolean {
  return Boolean(e.source?.startsWith(PREFIX));
}
