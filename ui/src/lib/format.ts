import { format, formatDistanceToNowStrict, parseISO } from "date-fns";

export function fmtAbs(ts?: string) {
  if (!ts) return "—";
  try {
    return format(parseISO(ts), "yyyy-MM-dd HH:mm:ss");
  } catch {
    return ts;
  }
}

// fmtRel renders a past stamp as "5 minutes ago". A stamp in the future (the
// browser clock runs behind the server's) reads "just now" rather than a
// misleading "5 minutes ago" or a negative age.
export function fmtRel(ts?: string) {
  if (!ts) return "—";
  try {
    const t = parseISO(ts);
    if (t.getTime() > Date.now()) return "just now";
    return `${formatDistanceToNowStrict(t)} ago`;
  } catch {
    return ts;
  }
}

// fmtUntil renders a stamp that is meant to be in the future, such as the
// next scheduled run, as "in 5 minutes". Once that time has passed it reads
// "now", never an age.
export function fmtUntil(ts?: string) {
  if (!ts) return "—";
  try {
    const t = parseISO(ts);
    if (t.getTime() <= Date.now()) return "now";
    return `in ${formatDistanceToNowStrict(t)}`;
  } catch {
    return ts;
  }
}

// fmtWindowEnd says when a window closes: "ends in 3 minutes" while it is
// still open, "2 hours ago" once it has closed. fmtRel alone reads a future
// end as "just now".
export function fmtWindowEnd(ts?: string) {
  if (!ts) return "—";
  const end = Date.parse(ts);
  if (Number.isFinite(end) && end > Date.now()) return `ends ${fmtUntil(ts)}`;
  return fmtRel(ts);
}

export function truncate(s: string, n = 80) {
  if (!s) return "";
  return s.length <= n ? s : s.slice(0, n - 1) + "…";
}

// Untitled incidents show their short id ("#f9b0dadc") instead of a
// literal "(untitled)" — operators triaging several unnamed incidents
// need SOMETHING that tells them apart.
/**
 * How sure the model is, such as "82%", from 0..1 or from a percentage. An alert
 * written without AI has no confidence, which the server sends as 0 or omits.
 */
export function confidenceLabel(confidence?: number | null): string | undefined {
  if (typeof confidence !== "number" || !(confidence > 0)) return undefined;
  const percent = Math.round(confidence * (confidence <= 1 ? 100 : 1));
  return percent === 0 ? "<1%" : `${percent}%`;
}

export function incidentTitle(i: { title?: string; id: string }) {
  const t = i.title?.trim();
  return t ? t : `#${i.id.slice(0, 8)}`;
}

// "_unknown" is the agent's internal sentinel for unattributed signals
// (pkg/agent service matcher) — never a user-facing service name.
export function displayService(s?: string | null) {
  // Every trace that an admin's own search query returns is kept under this name.
  if (s === "_custom_") return "Your trace query";
  return s && s !== "_unknown" ? s : "No service found";
}

/**
 * The service of an alert or incident in a table cell. An alert that came
 * without a service leaves the cell empty; "No service found" is only for
 * log lines the agent searched.
 */
export function alertService(s?: string | null): string {
  return s ? displayService(s) : "";
}

/** The same where a word is needed, such as a detail row or a filter. */
export function alertServiceWords(s?: string | null): string {
  return alertService(s) || "No service";
}

// --- learned-normal value formatting (Metrics / Traces views) --------------
//
// The agent's metric/trace learners report a learned-normal value + spread per
// signal. The server already converts the raw wire value into a human unit
// (req/s, ms, %, or "" for a raw gauge) and hands us the converted numbers, so
// these helpers ONLY format — they never convert a unit. The whole point is to
// kill the old "0 ± 0 looks broken" render: a tiny value reads "< 0.01 req/s"
// and a genuinely-idle one "≈ 0 req/s (idle)", never a bare unit-less "0".

// SIGNAL_LABELS turns a raw golden-signal name into plain words for the
// "Signal" column/field. Unknown names fall back to a de-snaked version.
const SIGNAL_LABELS: Record<string, string> = {
  request_rate: "request rate",
  error_rate: "error rate",
  latency_p99: "p99 latency",
};

export function humanSignal(signal: string): string {
  const s = (signal || "").trim();
  if (!s) return "—";
  if (SIGNAL_LABELS[s]) return SIGNAL_LABELS[s];
  // "saturation:cpu" / "gauge:mem_used" → "cpu" / "mem used"
  const tail = s.includes(":") ? s.slice(s.indexOf(":") + 1) : s;
  return tail.replace(/[_:]+/g, " ").trim() || s;
}

// The smallest value step we are willing to print at 2 significant figures.
// Anything nonzero below it renders as "< 0.01 {unit}" rather than rounding
// down to a misleading zero.
const NEAR_ZERO_STEP = 0.01;

// sig2 renders a number to ~2 significant figures without scientific notation
// (180 → "180", 0.4 → "0.4", 0.456 → "0.46").
function sig2(n: number): string {
  const abs = Math.abs(n);
  if (abs === 0) return "0";
  const digits = Math.max(0, 1 - Math.floor(Math.log10(abs)));
  return n.toLocaleString(undefined, { maximumFractionDigits: digits });
}

// unitJoin attaches a unit to a number string: "%" hugs the value, every other
// unit gets a space, and an empty unit renders the bare number.
function unitJoin(num: string, unit: string): string {
  if (!unit) return num;
  if (unit === "%") return `${num}%`;
  return `${num} ${unit}`;
}

// formatNormalValue renders the learned-normal value with its unit:
//   no traffic at all            → "≈ 0 req/s (idle)"
//   any other plain zero         → "≈ 0%", such as an error rate without errors
//   tiny but non-zero            → "< 0.01 req/s"
//   everything else              → "≈ 0.4 req/s"
// It never returns a bare unit-less number, so "0 ± 0" can't happen.
export function formatNormalValue(mean: number, unit: string, kind?: string): string {
  if (!isFinite(mean)) return "—";
  if (mean === 0) return `≈ ${unitJoin("0", unit)}${kind === "traffic" ? " (idle)" : ""}`;
  if (Math.abs(mean) < NEAR_ZERO_STEP) return `< ${unitJoin("0.01", unit)}`;
  return `≈ ${unitJoin(sig2(mean), unit)}`;
}

// formatWiggle renders the spread with its unit ("± 0.1 req/s"). A spread that
// rounds below the smallest step reads "± <0.01 …", never "± 0".
export function formatWiggle(
  std: number,
  unit: string,
): string {
  if (!isFinite(std) || std < NEAR_ZERO_STEP) return `± <${unitJoin("0.01", unit)}`;
  return `± ${unitJoin(sig2(std), unit)}`;
}

// hourlyBuckets — count timestamps into `hours` hourly buckets ending at
// `now`, oldest→newest. Sparkline source: real timestamps only; invalid
// or out-of-window stamps are dropped, never interpolated. Callers inside
// React must pass a ticking `now` (useNowTick) — capturing Date.now()
// inside a data-keyed memo freezes the window when data stops changing.
export function hourlyBuckets(
  timestamps: Array<string | null | undefined>,
  hours = 24,
  now = Date.now(),
): number[] {
  const hour = 3_600_000;
  const buckets = new Array<number>(hours).fill(0);
  for (const ts of timestamps) {
    if (!ts) continue;
    const t = new Date(ts).getTime();
    if (Number.isNaN(t)) continue;
    const age = now - t;
    if (age < 0 || age >= hours * hour) continue;
    buckets[hours - 1 - Math.floor(age / hour)]++;
  }
  return buckets;
}

export function formatDuration(ms: number): string {
  if (ms < 1000) return `${ms}ms`;
  const s = ms / 1000;
  if (s < 60) return `${s.toFixed(1)}s`;
  const m = Math.floor(s / 60);
  const rem = Math.round(s - m * 60);
  return `${m}m${rem.toString().padStart(2, "0")}s`;
}

export function jsonString(v: unknown): string {
  try {
    return typeof v === "string" ? v : JSON.stringify(v, null, 2);
  } catch {
    return String(v);
  }
}

// compactCount shortens a count of 1,000 or more for a narrow badge: 1234 →
// "1.2k", 12345 → "12k", 1234567 → "1.2M". It rounds down, so a badge never
// claims more than the real count (9999 → "9.9k", 999999 → "999k"). Counts
// under 1,000 are shown as is.
export function compactCount(n: number): string {
  if (!Number.isFinite(n) || Math.abs(n) < 1000) return String(n);
  const [scale, unit] = Math.abs(n) >= 1_000_000 ? [1_000_000, "M"] : [1000, "k"];
  const v = Math.abs(n) / scale;
  const shown = v < 10 ? Math.floor(v * 10) / 10 : Math.floor(v);
  return `${n < 0 ? "-" : ""}${shown}${unit}`;
}
