import type { KubernetesChangesPage, KubernetesIssue } from "@/lib/api";
import { readableLabel } from "@/lib/plainText";

type Evidence = NonNullable<KubernetesIssue["evidence"]>;
type Termination = NonNullable<Evidence["terminations"]>[number];
export type EvidencePill = { key: string; text: string; tone: "bad" | "warn" };

/** A noun's regular plural: the sibilants take -es (crash → crashes). */
function pluralSuffix(noun: string): string {
  return /(?:s|x|z|ch|sh)$/i.test(noun) ? "es" : "s";
}

export const historyCount = (count: number, capped = false) => capped ? `${Math.min(count, 1000)}+` : String(count);
/**
 * Text tones for severity pills in these cards. The shared pill colors sit
 * below 4.5:1 on their tinted fills at this size, so the text takes a tone
 * that clears it in both themes: primary text on the dark critical fill, the
 * darker critical text tone on the light one, and the warning text tone.
 */
export const criticalPillText = "text-ink-100 [[data-theme=light]_&]:text-sev-critical-text";
export const warningPillText = "text-sev-warning-text";
export const pillToneText = (tone: string) => tone === "bad" ? criticalPillText : tone === "warn" ? warningPillText : "";

/** The primary row action: white on the primary blue (5.2:1 in both themes). */
export const primaryRowButton = "btn-primary";

/** A count on the Overview: grouped digits, and a capped count as "1,000+". */
export const overviewCount = (count: number, capped = false) => capped ? `${Math.min(count, 1000).toLocaleString("en-US")}+` : count.toLocaleString("en-US");
/**
 * The change count a changes page states for its window, as the Overview's
 * change card writes it: the server's total, or the rows on a page that ends
 * there. Undefined when the server did not count the window.
 */
export function changePageCount(page: Pick<KubernetesChangesPage, "count_unknown" | "total" | "count_capped" | "items" | "next" | "truncated">): { count: number; text: string } | undefined {
  if (page.count_unknown) return undefined;
  const count = page.total ?? page.items.length;
  const capped = page.total !== undefined ? Boolean(page.count_capped) : Boolean(page.count_capped || page.next || page.truncated);
  return { count, text: overviewCount(count, capped) };
}
export const counted = (count: number, noun: string, capped = false) => `${historyCount(count, capped)} ${noun}${count === 1 ? "" : pluralSuffix(noun)}`;
/** What an issue is, from its rule. Kubernetes' own names stay where they are what an operator searches for. */
const ruleNames: Record<string, string> = {
  "pod.crash_loop": "CrashLoopBackOff", "pod.image_pull": "ImagePullBackOff", "pod.config_error": "Container config error", "pod.evicted": "Evicted",
  "pod.unschedulable": "Unschedulable", "pod.failed": "Pod failed", "pod.pending": "Pod waiting to start", "workload.rollout_stalled": "Rollout is stuck",
  "workload.unavailable": "Pods unavailable", "job.failed": "Job failed", "node.not_ready": "Node not ready", "node.pressure": "Node is low on resources",
  "event.warning": "Warning events", "container.termination": "Container stopped",
};
export const ruleText = (rule: string) => Object.hasOwn(ruleNames, rule) ? ruleNames[rule] : readableLabel(rule);
/** The same with the reason Kubernetes gives, for a tooltip. */
export const ruleDetail = (rule: string) => rule === "workload.rollout_stalled" ? `${ruleText(rule)}. Kubernetes reports ProgressDeadlineExceeded.` : ruleText(rule);

/** What a recorded change is, for one that lists no fields. */
export function changeText(type: string): string {
  return type === "warning_burst" ? "more warning events than usual" : type === "config_ref_changed" ? "uses a different ConfigMap or Secret" : type === "rollout_stalled" ? "rollout is stuck" : type.replaceAll("_", " ");
}

/** Restart counts are kept by Kubernetes from the creation of each Pod, not for the time shown. */
export const restartsText = (count: number, podCount = 1) => `${counted(count, "restart")} since the ${podCount === 1 ? "Pod was" : "Pods were"} created`;
const pods = (count: number) => `on ${counted(count, "pod")}`;
const hintLabels: Record<string, string> = { not_executable: "not executable", not_found: "command not found" };

export function terminationKey(item: Termination): string {
  return JSON.stringify([item.reason, item.exit_code, Boolean(item.init), item.signal ?? "", item.exit_hint ?? ""]);
}

export function terminationDescription(item: Termination, includeExit = false): string {
  const exit = includeExit || item.reason !== "OOMKilled" ? ` exit ${item.exit_code}` : "";
  const signal = item.signal ? ` signal ${item.signal}` : "";
  const hint = !item.signal && item.exit_hint ? ` (${hintLabels[item.exit_hint] ?? (/_/.test(item.exit_hint) ? readableLabel(item.exit_hint).toLowerCase() : item.exit_hint)})` : "";
  return `${item.init ? "Init " : ""}${item.reason}${exit}${signal}${hint} ${pods(item.count)}`;
}

export function crashDetail(item: Termination): string {
  const restarts = item.restarts === undefined ? "" : `, ${restartsText(item.restarts, item.count)}`;
  return `Crash: ${terminationDescription(item, true)}${restarts} (last occurrence)`;
}

export function evidencePills(evidence: Evidence): EvidencePill[] {
  return [
    ...(evidence.terminations ?? []).map((item): EvidencePill => ({ key: `t:${terminationKey(item)}`, text: terminationDescription(item), tone: "bad" })),
    ...(evidence.waiting ?? []).map((item): EvidencePill => ({ key: `w:${JSON.stringify([item.reason, Boolean(item.init)])}`, text: `${item.init ? "Init " : ""}${item.reason} ${pods(item.count)}`, tone: "warn" })),
    ...(evidence.pod_reasons ?? []).map((item): EvidencePill => ({ key: `p:${item.reason}`, text: `${item.reason} ${pods(item.count)}`, tone: item.reason === "Unschedulable" ? "warn" : "bad" })),
    ...(evidence.conditions ?? []).map((item): EvidencePill => ({ key: `c:${JSON.stringify([item.type, item.reason])}`, text: item.reason, tone: "bad" })),
    ...(evidence.nodes ?? []).map((item): EvidencePill => ({ key: `n:${item.reason}`, text: `Node ${item.reason} ${pods(item.count)}`, tone: "warn" })),
  ];
}

export function warningSummary(evidence: Evidence): string {
  const reasons = (evidence.warning_reasons ?? []).map((item) => `${item.reason} ${item.count}`).join(", ");
  return `${counted(evidence.warning_events, "warning event")}${reasons ? `: ${reasons}` : ""}`;
}