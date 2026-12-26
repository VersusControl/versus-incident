import {
  ApiError,
  type SLOAdoptedSLO,
  type SLOAdoptResponse,
  type SLOBurnAlert,
  type SLOEvidence,
  type SLORecommendation,
  type SLORecommendationSLI,
} from "@/lib/api";

// sloAdvisor.ts — pure presentation logic for the SLI/SLO auto-define page,
// extracted so it is unit-testable in isolation (the project's
// lib/*.ts + lib/*.test.ts convention).

// isLockedStatus reports whether an error is the terminal Enterprise-locked
// state: 403 (unlicensed) or 404 (OSS binary — endpoint absent). Both render
// the locked upsell, never a retry.
export function isLockedStatus(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 403 || err.status === 404);
}

// SLI_TYPE_LATENCY is the one indicator family whose objective is a compliance
// RATIO measured against a millisecond threshold rather than a bare ratio.
export const SLI_TYPE_LATENCY = "latency";

// isRatio reports whether a number is a usable success/compliance ratio.
function isRatio(v: number | undefined): v is number {
  return typeof v === "number" && Number.isFinite(v) && v > 0 && v < 1;
}

// latencyThresholdMs is the millisecond ceiling a latency objective's
// compliance ratio is measured against. The platform sends the discovered
// bucket boundary in `threshold_ms`; an older server carried its millisecond
// target in `objective` instead, which is the only reading a value above 1 can
// have. Null when the SLI states no threshold at all.
export function latencyThresholdMs(s: SLORecommendationSLI): number | null {
  if (
    typeof s.threshold_ms === "number" &&
    Number.isFinite(s.threshold_ms) &&
    s.threshold_ms > 0
  ) {
    return s.threshold_ms;
  }
  if (
    s.type === SLI_TYPE_LATENCY &&
    typeof s.objective === "number" &&
    Number.isFinite(s.objective) &&
    s.objective > 1
  ) {
    return s.objective;
  }
  return null;
}

// latencyObjectiveRatio is the fraction of requests a latency objective
// requires under its threshold — what the error budget and burn rungs are
// actually derived from. Null when the SLI carries no ratio (an older server
// that only ever sent a millisecond target).
export function latencyObjectiveRatio(
  s: SLORecommendationSLI,
): number | null {
  if (isRatio(s.objective_ratio)) return s.objective_ratio;
  if (isRatio(s.objective)) return s.objective;
  return null;
}

// formatObjective renders an SLI target as the percentage it is: the
// compliance ratio for latency, the success ratio for every other family. A
// latency SLI from an older server, which had only a millisecond target, still
// renders as milliseconds rather than as a nonsense percentage.
export function formatObjective(s: SLORecommendationSLI): string {
  if (s.type === SLI_TYPE_LATENCY) {
    const ratio = latencyObjectiveRatio(s);
    if (ratio !== null) return formatPct(ratio);
    const ms = latencyThresholdMs(s);
    if (ms !== null) return formatMs(ms);
  }
  return formatPct(s.objective);
}

// formatPct renders a ratio in (0,1) as a percentage carrying just enough
// decimals to keep the nines apart: 0.999 -> "99.90%", 0.99 -> "99%".
function formatPct(objective: number): string {
  const pct = objective * 100;
  const digits = objective >= 0.999 ? 2 : pct % 1 === 0 ? 0 : 1;
  return `${pct.toFixed(digits)}%`;
}

// formatConfidence renders a 0–1 confidence as a whole percentage.
export function formatConfidence(c: number | undefined): string {
  return `${Math.round((c ?? 0) * 100)}%`;
}

// --- enriched-SLI presentation ---------------------------------------------
// Everything below renders the OPTIONAL, platform-computed enrichment on an
// SLI. Each helper returns null when the field it needs is absent so the page
// can drop the whole line rather than render "—" noise against an older
// server that only sends name/target/rationale/confidence.

// trimNum renders a number with at most `digits` decimals and no trailing
// zeros: 14.4 -> "14.4", 6.0 -> "6", 0.375 -> "0.38".
function trimNum(n: number, digits = 2): string {
  const s = n.toFixed(digits);
  return s.includes(".") ? s.replace(/0+$/, "").replace(/\.$/, "") : s;
}

// formatRatioPct renders a ratio in 0..1 as a trimmed percentage: 0.9987 ->
// "99.87%", 0.9 -> "90%".
export function formatRatioPct(ratio: number): string {
  return `${trimNum(ratio * 100)}%`;
}

// formatWindowDays renders the accounting window in words: "30 days".
export function formatWindowDays(days: number): string {
  return `${days} ${days === 1 ? "day" : "days"}`;
}

// formatMs renders a millisecond number: whole milliseconds from 10 up, and
// trimmed decimals below it so a 2.5 ms bucket boundary is not rounded away.
function formatMs(ms: number): string {
  return `${trimNum(ms, ms < 10 ? 2 : 0)} ms`;
}

// formatObjectiveHuman renders the objective the way an SRE says it out loud:
// "99.5% over 30 days", or "99% of requests under 250 ms over 30 days" for a
// latency objective, which is a compliance ratio against a threshold.
export function formatObjectiveHuman(s: SLORecommendationSLI): string {
  const window = `over ${formatWindowDays(s.window_days)}`;
  if (s.type === SLI_TYPE_LATENCY) {
    const ratio = latencyObjectiveRatio(s);
    const ms = latencyThresholdMs(s);
    if (ratio !== null && ms !== null) {
      return `${formatPct(ratio)} of requests under ${formatMs(ms)} ${window}`;
    }
    if (ms !== null) return `under ${formatMs(ms)} ${window}`;
  }
  return `${formatObjective(s)} ${window}`;
}

// eventsFor names what an objective counts and what it means for one to miss.
function eventsFor(s: SLORecommendationSLI): { noun: string; pass: string; miss: string } {
  if (s.type === SLI_TYPE_LATENCY) {
    const ms = latencyThresholdMs(s);
    return ms === null
      ? { noun: "requests", pass: "are fast enough", miss: "take too long" }
      : { noun: "requests", pass: `finish within ${formatMs(ms)}`, miss: `take longer than ${formatMs(ms)}` };
  }
  if (s.type === "availability" || s.type === "error_rate") {
    return { noun: "requests", pass: "succeed", miss: "fail" };
  }
  return { noun: "readings", pass: "meet the target", miss: "miss the target" };
}

// formatObserved says how the service does right now. A value above 1 on a
// latency SLI can only be an older server's observed milliseconds, so it keeps
// its own unit. Null when the server sent no observation.
export function formatObserved(s: SLORecommendationSLI): string | null {
  if (typeof s.observed !== "number" || !Number.isFinite(s.observed)) {
    return null;
  }
  if (s.type === SLI_TYPE_LATENCY && s.observed > 1) {
    return `Requests take ${formatMs(s.observed)}.`;
  }
  const { noun, pass } = eventsFor(s);
  return `${formatRatioPct(s.observed)} of ${noun} ${pass}.`;
}

// formatObservedP99 renders the measured p99 as the supporting evidence it is:
// "P99 latency: 312 ms.". It never stands in for the objective — the objective
// is the compliance ratio. Null when the server sent no p99.
export function formatObservedP99(s: SLORecommendationSLI): string | null {
  const v = s.observed_p99_ms;
  if (typeof v !== "number" || !Number.isFinite(v) || v <= 0) return null;
  return `P99 latency: ${formatMs(v)}.`;
}

// formatHeadroom says whether the target is met, by how much, and where to
// look when it is not.
export function formatHeadroom(s: SLORecommendationSLI): string | null {
  const pp = s.headroom_pp;
  if (typeof pp !== "number" || !Number.isFinite(pp)) return null;
  if (pp === 0) return "The target is just met, with nothing to spare.";
  const size = Math.abs(pp) < 0.01 ? "less than 0.01" : trimNum(Math.abs(pp));
  const points = `${size} percentage ${size === "1" ? "point" : "points"}`;
  if (pp > 0) return `The target is met, with ${points} to spare.`;
  const look = s.type === SLI_TYPE_LATENCY
    ? "Check what slows this service down."
    : "Check this service's errors and recent incidents.";
  return `The target is missed by ${points}. ${look}`;
}

// formatBudgetMinutes turns an error-budget allowance in minutes into human
// time: 219 -> "3h 39m", 2880 -> "2d", 45 -> "45m".
export function formatBudgetMinutes(minutes: number | undefined): string | null {
  if (typeof minutes !== "number" || !Number.isFinite(minutes)) return null;
  const total = Math.round(minutes);
  if (total <= 0) return "0m";
  const days = Math.floor(total / 1440);
  const hours = Math.floor((total % 1440) / 60);
  const mins = total % 60;
  if (days > 0) return hours > 0 ? `${days}d ${hours}h` : `${days}d`;
  if (hours > 0) return mins > 0 ? `${hours}h ${mins}m` : `${hours}h`;
  return `${mins}m`;
}

// formatErrorBudget says how much may go wrong before the target is missed. The
// time is what the same share would be as a full outage, so only an objective
// that counts failed requests carries it.
export function formatErrorBudget(s: SLORecommendationSLI): string | null {
  const ratio = s.error_budget?.ratio;
  if (typeof ratio !== "number" || !Number.isFinite(ratio)) return null;
  const { noun, miss } = eventsFor(s);
  const time = miss === "fail" ? formatBudgetMinutes(s.error_budget?.minutes) : null;
  const outage = time === null ? "" : `, the same as a full outage of ${time}`;
  return `Up to ${formatRatioPct(ratio)} of ${noun} may ${miss} in ${formatWindowDays(s.window_days)}${outage}.`;
}

// formatConsumed says how much of that allowance the current rate uses. A
// small use never reads as none, and an overspent one says it runs out.
export function formatConsumed(s: SLORecommendationSLI): string | null {
  const ratio = s.error_budget?.consumed_ratio;
  if (typeof ratio !== "number" || !Number.isFinite(ratio)) return null;
  if (ratio > 1) return `At the current rate, it runs out before the ${formatWindowDays(s.window_days)} end.`;
  const pct = Math.round(ratio * 100);
  const used = ratio === 0 ? "none" : pct < 1 ? "less than 1%" : `${pct}%`;
  return `At the current rate, ${used} of it gets used.`;
}

// budgetTone maps budget consumption to a severity tone for the meter: fine
// below half, warn past it, critical once the budget is nearly gone.
export function budgetTone(ratio: number | undefined): "ok" | "warn" | "bad" {
  const r = typeof ratio === "number" && Number.isFinite(ratio) ? ratio : 0;
  if (r >= 0.9) return "bad";
  if (r >= 0.5) return "warn";
  return "ok";
}

// clampPercent turns a 0..1 ratio into a 0..100 bar width.
export function clampPercent(ratio: number | undefined): number {
  const r = typeof ratio === "number" && Number.isFinite(ratio) ? ratio : 0;
  return Math.max(0, Math.min(100, Math.round(r * 100)));
}

// formatGoDuration renders a Go duration string the way a human says it:
// "1h0m0s" -> "1h", "5m0s" -> "5m", "1h30m0s" -> "1h 30m". An already-clean
// value passes through, and anything the Go grammar doesn't produce is
// returned untouched rather than mangled.
export function formatGoDuration(d: string): string {
  const raw = typeof d === "string" ? d.trim() : "";
  if (raw === "") return "";
  const unit = "ns|us|µs|μs|ms|s|m|h";
  if (!new RegExp(`^(\\d+(?:\\.\\d+)?(?:${unit}))+$`).test(raw)) return d;
  const parts: string[] = [];
  for (const m of raw.matchAll(new RegExp(`(\\d+(?:\\.\\d+)?)(${unit})`, "g"))) {
    if (Number(m[1]) !== 0) parts.push(`${m[1]}${m[2]}`);
  }
  return parts.length > 0 ? parts.join(" ") : "0s";
}

// durationWords spells out a window of whole hours or minutes: "1h0m0s" -> "1 hour".
function durationWords(d: string): string {
  const short = formatGoDuration(d);
  const match = /^(\d+)([hm])$/.exec(short);
  if (!match) return short;
  const unit = match[2] === "h" ? "hour" : "minute";
  return `${match[1]} ${unit}${match[1] === "1" ? "" : "s"}`;
}

// formatBurnAlert says what has to happen for one alert to go off. A loose
// target can put the limit at or above 100%, which no failure rate can pass.
export function formatBurnAlert(s: SLORecommendationSLI, a: SLOBurnAlert): string {
  const name = a.name ? `${a.name.charAt(0).toUpperCase()}${a.name.slice(1)} alert: ` : "";
  const { noun, miss } = eventsFor(s);
  if (a.bad_ratio_threshold >= 1) {
    return `${name}never goes off, because this target allows too many ${noun} to ${miss}.`;
  }
  return `${name}more than ${formatRatioPct(a.bad_ratio_threshold)} of ${noun} ${miss} over ${durationWords(a.long_window)}, and also over the last ${durationWords(a.short_window)}. That uses up the error budget ${trimNum(a.burn_rate)} times too fast.`;
}

// formatNotAdoptable says why Versus doesn't track an SLI and what to do instead.
export function formatNotAdoptable(s: SLORecommendationSLI): string {
  const own = s.query
    ? "To follow this target, copy the query into your own alerting tool."
    : "To follow this target, set it up in your own alerting tool.";
  if (s.type !== "availability" && s.type !== SLI_TYPE_LATENCY) {
    return `Versus tracks only availability and latency targets. ${own}`;
  }
  if (!s.query) {
    return s.type === SLI_TYPE_LATENCY
      ? `Versus found no histogram of request durations in this service's metrics, so it can't track this target. ${own}`
      : `Versus found no metric that counts this service's failed requests, so it can't track this target. ${own}`;
  }
  return `Versus can't track this target. ${own}`;
}

// AdoptionType names which of a service's two INDEPENDENT objectives an SLI
// occupies. Adopting one never clears the other, so both can be live at once.
export type AdoptionType = "availability" | "latency";

// adoptionTypeOf maps an SLI to the objective slot it is adopted into.
export function adoptionTypeOf(s: SLORecommendationSLI): AdoptionType {
  return s.type === SLI_TYPE_LATENCY ? "latency" : "availability";
}

// adoptedObjectiveFor is the objective adopted for this SLI's indicator, whether
// or not it is this SLI.
export function adoptedObjectiveFor(
  s: SLORecommendationSLI,
  rec: Pick<SLORecommendation, "adopted" | "latency_adopted"> | undefined,
): SLOAdoptedSLO | undefined {
  return adoptionTypeOf(s) === "latency" ? rec?.latency_adopted : rec?.adopted;
}

// adoptedDetailFor picks the recommendation-level adoption record belonging to
// this SLI: `latency_adopted` for a latency indicator, `adopted` for every
// other one. Undefined when that slot is empty or names a different indicator
// (the recommendation was regenerated after the adoption).
export function adoptedDetailFor(
  s: SLORecommendationSLI,
  rec: Pick<SLORecommendation, "adopted" | "latency_adopted"> | undefined,
): SLOAdoptedSLO | undefined {
  const slot = adoptedObjectiveFor(s, rec);
  return slot && slot.sli === s.name ? slot : undefined;
}

// formatAdoptAdjustment reports, honestly, what the adopt boundary changed
// from what was recommended: the latency threshold is enforced at the
// histogram bucket boundary the compliance ratio can actually be measured
// against, which may differ from the millisecond figure the model proposed.
// Null when nothing moved.
export function formatAdoptAdjustment(
  res: SLOAdoptResponse | undefined,
): string | null {
  const to = res?.adjusted?.threshold_ms?.to;
  if (typeof to !== "number" || !Number.isFinite(to) || to <= 0) return null;
  return `The limit is ${formatMs(to)}, a value the metric can measure.`;
}

// formatThresholdResync reports that the platform moved an adopted latency
// threshold on its own, so the operator is not left comparing the number they
// adopted against a different one being enforced. Null when the server records
// no re-sync (older build, or the threshold never moved).
export function formatThresholdResync(
  adopted: SLOAdoptedSLO | undefined,
): string | null {
  const resync = adopted?.threshold_resync;
  if (!resync) return null;
  const to = resync.to_ms;
  if (typeof to !== "number" || !Number.isFinite(to) || to <= 0) return null;
  const from = resync.from_ms;
  return typeof from === "number" && Number.isFinite(from) && from > 0
    ? `Versus moved the limit from ${formatMs(from)} to ${formatMs(to)} to match the metric.`
    : `Versus moved the limit to ${formatMs(to)} to match the metric.`;
}

// pickConfidence prefers the platform's deterministic evidence score over the
// model's self-reported confidence, falling back when evidence is absent.
export function pickConfidence(s: SLORecommendationSLI): number {
  const score = s.evidence?.score;
  return typeof score === "number" && Number.isFinite(score)
    ? score
    : s.confidence;
}

// formatEvidence says what data the proposal is built on.
export function formatEvidence(e: SLOEvidence | undefined): string | null {
  if (!e) return null;
  const parts: string[] = [];
  if (e.observations > 0) {
    parts.push(`Based on ${e.observations.toLocaleString("en-US")} ${e.observations === 1 ? "reading" : "readings"}.`);
  }
  if (!e.confident) parts.push("The agent is still learning this service, so the target can change.");
  if (e.window_days > 0) {
    const count = e.incident_count === 0 ? "No" : e.incident_count.toLocaleString("en-US");
    parts.push(`${count} ${e.incident_count === 1 ? "incident" : "incidents"} in the last ${formatWindowDays(e.window_days)}.`);
  }
  return parts.join(" ") || null;
}

// sortByPriority orders services so "adopt these first" floats to the top.
// The server's priority is 0.45·incidents + 0.35·breaching + 0.20·traffic, so
// HIGHER wins and the list is sorted DESCENDING. A service without a priority
// keeps its server order behind every prioritised service. Returns a new array
// — never mutates the input.
export function sortByPriority(
  list: SLORecommendation[],
): SLORecommendation[] {
  const unranked = Number.NEGATIVE_INFINITY;
  return list
    .map((rec, i) => ({ rec, i }))
    .sort((a, b) => {
      const pa =
        typeof a.rec.priority === "number" && Number.isFinite(a.rec.priority)
          ? a.rec.priority
          : unranked;
      const pb =
        typeof b.rec.priority === "number" && Number.isFinite(b.rec.priority)
          ? b.rec.priority
          : unranked;
      return pa === pb ? a.i - b.i : pb - pa;
    })
    .map((x) => x.rec);
}

// PRIORITY_TITLE explains what the ranking is built on and which end of it is
// urgent, so nobody has to guess the direction of a raw score.
export const PRIORITY_TITLE =
  "Services with recent incidents, missed targets and more traffic come first. Start with the ones at the top.";

// PriorityBand buckets the raw 0–1 priority score into the three levels an SRE
// actually acts on.
export type PriorityBand = "high" | "medium" | "low";

// priorityBand maps the server's priority score to a band. Null when the
// server sent no usable score, so the page can drop the pill entirely.
export function priorityBand(p: number | undefined): PriorityBand | null {
  if (typeof p !== "number" || !Number.isFinite(p)) return null;
  if (p >= 0.6) return "high";
  if (p >= 0.3) return "medium";
  return "low";
}

// PriorityLabel is the rendered priority pill: never a raw number, because a
// bare score tells an operator nothing about which way is urgent.
export interface PriorityLabel {
  band: PriorityBand;
  text: string;
  tone: "accent" | "bad" | "warn" | "default";
  title: string;
}

// priorityLabel renders the priority as a rank/band rather than a score. The
// top-ranked service is called out as "Adopt first"; everything else reads as
// a High/Medium/Low band.
export function priorityLabel(
  p: number | undefined,
  topRanked: boolean,
): PriorityLabel | null {
  const band = priorityBand(p);
  if (band === null) return null;
  if (topRanked) {
    return { band, text: "Adopt first", tone: "accent", title: PRIORITY_TITLE };
  }
  const tone = band === "high" ? "bad" : band === "medium" ? "warn" : "default";
  const text =
    band === "high"
      ? "High priority"
      : band === "medium"
        ? "Medium priority"
        : "Low priority";
  return { band, text, tone, title: PRIORITY_TITLE };
}

// BurnEnforcement says who acts on an SLI's burn-rate alerts:
//   enforced — the platform is tracking this objective and will page.
//   on-adopt — the platform can enforce it once it is adopted. Until then it
//              alerts on another target for the same indicator: the one adopted
//              before, or else the one it derives from the last 24 hours.
//   manual   — the platform never measures it; the thresholds are advice.
export type BurnEnforcement = "enforced" | "on-adopt" | "manual";

// burnEnforcement resolves which of the three the SLI is in. The
// server's `enforced` flag says only that the platform can enforce the alert,
// so the adoption state decides whether it does now.
export function burnEnforcement(
  sli: SLORecommendationSLI,
  isAdopted: boolean,
): BurnEnforcement {
  const flags = (sli.burn_alerts ?? [])
    .map((a) => a.enforced)
    .filter((v): v is boolean => typeof v === "boolean");
  if (flags.length > 0 && !flags.some(Boolean)) return "manual";
  if (isAdopted || sli.adopted) return "enforced";
  return sli.adoptable === true || flags.length > 0 ? "on-adopt" : "manual";
}

// BurnFraming is the text that introduces the burn alerts.
export interface BurnFraming {
  mode: BurnEnforcement;
  note: string;
}

// burnAlertFraming words the burn-alert block for what happens now. `current`
// is the objective adopted for the same indicator, if there is one. Alerts go
// out in Detect mode only, so without `alertsOn` the text claims none.
export function burnAlertFraming(
  sli: SLORecommendationSLI,
  isAdopted: boolean,
  alertsOn: boolean,
  current?: SLOAdoptedSLO,
): BurnFraming {
  const mode = burnEnforcement(sli, isAdopted);
  const now = current
    ? `the target adopted before, ${formatObjectiveHuman({ ...sli, objective: current.objective, objective_ratio: current.objective, threshold_ms: current.threshold_ms, window_days: current.window_days })}`
    : "its automatic target, worked out from the last 24 hours";
  const note = {
    enforced: alertsOn ? "Versus raises an incident when one of these is true:" : "The error budget goes too fast when one of these is true:",
    "on-adopt": alertsOn
      ? `Versus already alerts on ${now}. Once this target is adopted, it raises an incident when one of these is true:`
      : `Versus now uses ${now}. For this target, the error budget goes too fast when one of these is true:`,
    manual: "Versus doesn't measure this target. Set these alerts in your own alerting tool:",
  }[mode];
  return { mode, note };
}

// normalizeCadence turns an edited cadence back into a valid Go duration:
// the humanized display renders a compound value as "36h 30m", and Go's parser
// rejects the space. Stripping ALL whitespace is safe because no Go duration
// literal contains any.
export function normalizeCadence(v: string): string {
  return typeof v === "string" ? v.replace(/\s+/g, "") : "";
}

// cadenceDirty reports whether the edited cadence differs from the current one,
// so the Save button can stay disabled when nothing changed. A value that only
// differs in formatting ("36h 30m" against the server's "36h30m0s") is not a
// change.
export function cadenceDirty(draft: string, current: string): boolean {
  const d = normalizeCadence(draft);
  if (d === "") return false;
  if (d === normalizeCadence(current)) return false;
  return formatGoDuration(d) !== formatGoDuration(current);
}

// DEFAULT_OFF_REASON is the fallback shown when the AI gate is closed but the
// server supplied no reason (kept in sync with the Go offReasonAI).
export const DEFAULT_OFF_REASON =
  "To define SLOs automatically, turn on AI and add an API key.";

// EnableToggleState is the resolved state of the "Enable SLI/SLO auto-define"
// toggle. `checked` reflects the persisted per-org feature flag; `disabled` is
// true (with a `reason`) when the AI hard gate is closed, so a user cannot turn
// the feature on until AI is enabled and an API key is configured.
export interface EnableToggleState {
  checked: boolean;
  disabled: boolean;
  reason?: string;
}

// enableToggleState gates the feature toggle on the AI hard gate: when AI is OFF
// the toggle is DISABLED and shows the off-reason (the user must configure AI
// first); when AI is ON the toggle is interactive. `checked` always reflects the
// persisted feature flag (which may be true even while AI is off, e.g. AI was
// later turned off) so the UI never misrepresents stored state.
export function enableToggleState(
  aiEnabled: boolean,
  featureEnabled: boolean,
  offReason?: string,
): EnableToggleState {
  if (!aiEnabled) {
    return {
      checked: featureEnabled,
      disabled: true,
      reason: offReason || DEFAULT_OFF_REASON,
    };
  }
  return { checked: featureEnabled, disabled: false };
}
