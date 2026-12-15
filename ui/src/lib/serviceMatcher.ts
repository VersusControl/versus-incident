// Browser port of the agent's service detection: ServiceMatcher.Extract and
// NewServiceMatcher in pkg/agent/service.go. The Settings "Try a log line"
// tester runs it on a pasted line so an operator sees which configured
// service pattern would name the service. It runs only in the page: the line
// is never sent anywhere or stored.
//
// Keep it in step with pkg/agent/service.go. When a guard is added or changed
// there, change it here and add the case to the parity table in
// serviceMatcher.test.ts and in pkg/agent/service_test.go.

// MAX_TEST_LINE caps the line the tester runs, so a huge paste cannot freeze
// the tab (JavaScript regexes backtrack; the agent's RE2 does not).
export const MAX_TEST_LINE = 4096;

// The guards below mirror the Go regexes of the same purpose.
const ESC = String.fromCharCode(27);
const ansiEscapeRe = new RegExp(`${ESC}\\[[0-9;?]*[ -/]*[@-~]`, "g");
const logLevelRe = /^(?:TRACE|DEBUG|INFO|WARN|WARNING|ERROR|FATAL)$/i;
const httpMethodRe = /^(?:GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS|CONNECT)$/i;
const abbrevLoggerRe = /^(?:[A-Za-z]\.){2,}/;
const reservedContextRe = /^(?:Nest|main)$/i;
const hasLetterRe = /[A-Za-z]/;
// A whole number-with-unit token: a duration (Go units, compound allowed) or a
// size in any ASCII case.
const NUM = "(?:\\d+(?:\\.\\d+)?|\\.\\d+)";
const measurementRe = new RegExp(
  "^[-+]?(?:" +
    `(?:${NUM}(?:ns|us|\u00b5s|\u03bcs|ms|s|m|h|d))+` + "|" +
    `${NUM}(?:[kmgtKMGT][iI]?)?[bB]` +
    ")$",
);
const threadNameRe = new RegExp(
  "^(?:" +
    "(?:[a-z]+-)*\\d+-exec-\\d+" + "|" +
    "exec-\\d+" + "|" +
    "pool-\\d+-thread-\\d+" + "|" +
    "thread-\\d+" + "|" +
    "forkjoinpool[-.].*worker[-.]?\\d*" + "|" +
    "taskexecutor-\\d+" + "|" +
    "task-\\d+" + "|" +
    "scheduling-\\d+" + "|" +
    ".*eventloopgroup-\\d+-\\d+" + "|" +
    "reactor-http-nio-\\d+" + "|" +
    "boundedelastic-\\d+" + "|" +
    "parallel-\\d+" +
    ")$",
  "i",
);

// stripANSI removes ANSI escape sequences, as the agent does before matching.
export function stripANSI(s: string): string {
  return s.includes(ESC) ? s.replace(ansiEscapeRe, "") : s;
}

export type SkipReason = "level" | "method" | "number" | "unit" | "thread" | "logger" | "reserved";

// skipReason returns why the agent refuses a capture as a service name, in
// the same order Extract checks, or null when the capture is accepted.
export function skipReason(capture: string): SkipReason | null {
  if (logLevelRe.test(capture)) return "level";
  if (httpMethodRe.test(capture)) return "method";
  if (!hasLetterRe.test(capture)) return "number";
  if (measurementRe.test(capture)) return "unit";
  if (threadNameRe.test(capture)) return "thread";
  if (abbrevLoggerRe.test(capture)) return "logger";
  if (reservedContextRe.test(capture)) return "reserved";
  return null;
}

// ---- RE2 to JavaScript ----

const POSIX_CLASSES: Record<string, string> = {
  alnum: "0-9A-Za-z",
  alpha: "A-Za-z",
  ascii: "\\x00-\\x7F",
  blank: "\\t ",
  cntrl: "\\x00-\\x1F\\x7F",
  digit: "0-9",
  graph: "!-~",
  lower: "a-z",
  print: " -~",
  punct: "!-\\/:-@\\[-`{-~",
  space: "\\t\\n\\v\\f\\r ",
  upper: "A-Z",
  word: "0-9A-Za-z_",
  xdigit: "0-9A-Fa-f",
};

// swapCase flips the case of the letters in a class body, skipping escapes,
// so a class inside a case-insensitive group can list both cases.
function swapCase(body: string): string {
  let out = "";
  for (let i = 0; i < body.length; i++) {
    if (body[i] === "\\") {
      out += body.slice(i, i + 2);
      i += 1;
      continue;
    }
    const c = body[i];
    out += c === c.toLowerCase() ? c.toUpperCase() : c.toLowerCase();
  }
  return out;
}

// RE2's \s is ASCII only; JavaScript's also matches \v and Unicode spaces.
const RE2_SPACE = "\\t\\n\\f\\r ";

// foldLiteral spells a literal with both cases of each letter, escaping the
// rest, for text inside a case-insensitive group.
function foldLiteral(literal: string, folding: boolean): string {
  let out = "";
  for (const ch of literal) {
    if (folding && /[A-Za-z]/.test(ch)) out += `[${ch.toLowerCase()}${ch.toUpperCase()}]`;
    else out += ch.replace(/[\\^$.*+?()[\]{}|/-]/g, "\\$&");
  }
  return out;
}

// translateEscape rewrites one RE2 escape (the text after the backslash
// starts at src[i]) and returns the JavaScript text and how many characters
// it used. Escapes RE2 rejects, or that JavaScript reads differently and
// cannot be rewritten exactly, throw: the row then says the browser cannot
// test the pattern instead of showing a wrong result.
function translateEscape(src: string, i: number, inClass: boolean, folding: boolean): [string, number] {
  const n = src[i] ?? "";
  if (n === "") throw new Error("trailing backslash");
  // Escaped punctuation is a literal in both engines.
  if (/[!-/:-@[-`{-~]/.test(n)) return [`\\${n}`, 1];
  if (/[0-9]/.test(n)) throw new Error("octal and back-reference escapes are not ported");
  switch (n) {
    case "a":
      return ["\\x07", 1];
    case "f":
    case "t":
    case "n":
    case "r":
    case "v":
    case "d":
    case "D":
    case "w":
    case "W":
      return [`\\${n}`, 1];
    case "s":
      return [inClass ? RE2_SPACE : `[${RE2_SPACE}]`, 1];
    case "S":
      if (inClass) throw new Error("negated class inside a class is not ported");
      return [`[^${RE2_SPACE}]`, 1];
    case "b":
    case "B":
      if (inClass) throw new Error("RE2 rejects \\b in a class");
      return [`\\${n}`, 1];
    case "A":
      if (inClass) break;
      return ["^", 1];
    case "z":
      if (inClass) break;
      return ["$", 1];
    case "x": {
      // A hex-written letter inside (?i:...) would need folding by value;
      // refuse rather than match one case only.
      if (folding) break;
      const two = /^[0-9A-Fa-f]{2}/.exec(src.slice(i + 1));
      if (two) return [`\\x${two[0]}`, 3];
      const braced = /^\{([0-9A-Fa-f]{1,6})\}/.exec(src.slice(i + 1));
      if (braced && parseInt(braced[1], 16) <= 0xffff) {
        return [`\\u${braced[1].padStart(4, "0")}`, braced[0].length + 1];
      }
      break;
    }
    case "p":
    case "P":
      if (/[A-Za-z]/.test(src[i + 1] ?? "")) return [`\\${n}{${src[i + 1]}}`, 2];
      if (src[i + 1] === "{") return [`\\${n}`, 1];
      break;
    case "Q": {
      if (inClass) break;
      const end = src.indexOf("\\E", i + 1);
      const literal = src.slice(i + 1, end < 0 ? src.length : end);
      const used = (end < 0 ? src.length : end + 2) - i;
      return [foldLiteral(literal, folding), used];
    }
  }
  throw new Error(`escape \\${n} is not ported`);
}

// translateBody rewrites RE2-only syntax inside a pattern into JavaScript:
// named groups (?P<name> become (?<name>, \z and \A become anchors, \Q...\E
// is quoted, POSIX classes [[:alpha:]] are spelled out, a one-letter Unicode
// class \pL gets braces, and an inline case-insensitive group (?i:...) has
// its letters folded by hand (older browsers do not accept inline flags).
// Anything the port cannot reproduce exactly throws (look-around and
// back-references, which RE2 rejects too; ungreedy or other inline flags;
// escapes RE2 rejects), so the tester never shows a result the agent would
// not give.
function translateBody(src: string): string {
  let out = "";
  // A stack of open groups; true marks a (?i:...) group.
  const groups: boolean[] = [];
  const folding = () => groups.includes(true);
  for (let i = 0; i < src.length; i++) {
    const c = src[i];
    if (c === "\\") {
      const [text, used] = translateEscape(src, i + 1, false, folding());
      out += text;
      i += used;
      continue;
    }
    if (c === "[") {
      let body = "";
      let j = i + 1;
      if (src[j] === "^") {
        body += "^";
        j += 1;
      }
      // A ] right after [ or [^ is a literal in RE2.
      if (src[j] === "]") {
        body += "\\]";
        j += 1;
      }
      for (; j < src.length && src[j] !== "]"; j++) {
        if (src[j] === "\\") {
          const [text, used] = translateEscape(src, j + 1, true, folding());
          body += text;
          j += used;
          continue;
        }
        if (src[j] === "[" && src[j + 1] === ":") {
          const end = src.indexOf(":]", j + 2);
          const expansion = end > 0 ? POSIX_CLASSES[src.slice(j + 2, end)] : undefined;
          if (!expansion) throw new Error("unknown character class");
          body += expansion;
          j = end + 1;
          continue;
        }
        body += src[j];
      }
      if (j >= src.length) throw new Error("unterminated character class");
      if (folding()) {
        const negated = body.startsWith("^");
        const inner = negated ? body.slice(1) : body;
        body = (negated ? "^" : "") + inner + swapCase(inner);
      }
      out += `[${body}]`;
      i = j;
      continue;
    }
    if (c === "(") {
      const rest = src.slice(i);
      // A named group: copy the name through unfolded.
      const named = /^\(\?P?<([A-Za-z_][A-Za-z0-9_]*)>/.exec(rest);
      if (named) {
        groups.push(false);
        out += `(?<${named[1]}>`;
        i += named[0].length - 1;
        continue;
      }
      if (rest.startsWith("(?:")) {
        groups.push(false);
        out += "(?:";
        i += 2;
        continue;
      }
      // (?i:...), (?s:...), (?m:...): the only inline groups ported. On one
      // line s and m change nothing; i is folded by hand. Ungreedy (U),
      // negated flags and mid-pattern (?flags) have no exact JS form.
      const inline = /^\(\?([ims]+):/.exec(rest);
      if (inline) {
        groups.push(inline[1].includes("i"));
        out += "(?:";
        i += inline[0].length - 1;
        continue;
      }
      if (rest.startsWith("(?")) throw new Error("group syntax not ported");
      groups.push(false);
      out += c;
      continue;
    }
    if (c === ")") {
      groups.pop();
      out += c;
      continue;
    }
    if (folding() && /[A-Za-z]/.test(c)) {
      out += `[${c.toLowerCase()}${c.toUpperCase()}]`;
      continue;
    }
    out += c;
  }
  return out;
}

// toJsRegExp compiles an RE2 service pattern for the browser, or returns
// null when JavaScript cannot run it.
export function toJsRegExp(pattern: string): RegExp | null {
  let body = pattern;
  let flags = "";
  const lead = /^\(\?([imsU]+)\)/.exec(body);
  if (lead) {
    if (lead[1].includes("U")) return null; // ungreedy mode has no JS form
    for (const f of lead[1]) if (!flags.includes(f)) flags += f;
    body = body.slice(lead[0].length);
  }
  try {
    const translated = translateBody(body);
    if (/\\[pP]\{/.test(translated)) flags += "u";
    return new RegExp(translated, flags);
  } catch {
    return null;
  }
}

// captureGroups counts a compiled pattern's capture groups.
function captureGroups(re: RegExp): number {
  const probe = new RegExp(`${re.source}|`, re.flags);
  const m = probe.exec("");
  return m ? m.length - 1 : 0;
}

// ---- The matcher ----

export type PatternStatus =
  | { kind: "empty" } // an empty entry; the agent ignores it
  | { kind: "invalid" } // the browser cannot run it
  | { kind: "no-group" } // the agent skips a pattern with no capture group
  // foldsCase: the pattern matches case-insensitively somewhere.
  | { kind: "ready"; re: RegExp; foldsCase: boolean };

export interface CompiledPattern {
  source: string;
  status: PatternStatus;
}

// compilePatterns mirrors NewServiceMatcher: empty entries and patterns with
// no capture group are left out of matching.
export function compilePatterns(patterns: readonly string[]): CompiledPattern[] {
  return patterns.map((source) => {
    if (source === "") return { source, status: { kind: "empty" } };
    const re = toJsRegExp(source);
    if (!re) return { source, status: { kind: "invalid" } };
    if (captureGroups(re) < 1) return { source, status: { kind: "no-group" } };
    return { source, status: { kind: "ready", re, foldsCase: /\(\?[ims]*i[ims]*[:)]/.test(source) } };
  });
}

export type PatternOutcome =
  | { kind: "used"; service: string }
  | { kind: "also"; service: string }
  | { kind: "skipped"; capture: string; reason: SkipReason }
  | { kind: "no-match" }
  | { kind: "no-group" }
  | { kind: "invalid" }
  // line-refused: this pattern folds case and the line holds a non-ASCII
  // character, which the browser may fold differently from RE2 (see
  // UNFOLDABLE).
  | { kind: "line-refused" }
  | { kind: "empty" };

export interface ServiceTestResult {
  // service is "" when no pattern names one; the agent then files the line
  // under "_unknown".
  service: string;
  // usedIndex is the 0-based index of the pattern that named the service.
  usedIndex: number | null;
  outcomes: PatternOutcome[];
  // refused is true when a row the browser could not test comes before any
  // row that named a service: a case-insensitive pattern on a non-ASCII line,
  // or a pattern the browser cannot run at all. The agent might have stopped
  // at that row, so its answer is unknown and no service is shown rather than
  // a possibly wrong one.
  refused: boolean;
}

// RE2's (?i) uses Unicode simple case folding: ſ folds with s, the Kelvin
// sign with k, É with é, ẞ with ß. JavaScript without the u flag, and the hand
// fold of (?i:...) groups, only fold reliably within ASCII, so a
// case-insensitive row refuses any line with a non-ASCII character.
// Every UTF-16 unit above ASCII, astral characters included (as surrogates).
const UNFOLDABLE = /[\u0080-\uFFFF]/;

// testServiceLine runs a log line through the patterns the way Extract does
// (ANSI stripped, first group of the first accepted match wins) and also
// reports what every other pattern would have done.
export function testServiceLine(patterns: readonly CompiledPattern[], line: string): ServiceTestResult {
  const message = stripANSI(line.slice(0, MAX_TEST_LINE));
  const unfoldable = UNFOLDABLE.test(message);
  let service = "";
  let usedIndex: number | null = null;
  let refusedBeforeUse = false;
  const outcomes = patterns.map((p, index): PatternOutcome => {
    if (p.status.kind !== "ready") {
      // The agent may load and use a pattern the browser cannot run, so a
      // result found after one is not trusted.
      if (p.status.kind === "invalid" && usedIndex === null) refusedBeforeUse = true;
      return { kind: p.status.kind };
    }
    // Only the case-insensitive rows are refused; the others run as usual.
    if (unfoldable && p.status.foldsCase) {
      if (usedIndex === null) refusedBeforeUse = true;
      return { kind: "line-refused" };
    }
    if (message === "") return { kind: "no-match" };
    const sub = p.status.re.exec(message);
    const capture = sub?.[1];
    if (!capture) return { kind: "no-match" };
    const reason = skipReason(capture);
    if (reason) return { kind: "skipped", capture, reason };
    if (usedIndex === null && !refusedBeforeUse) {
      usedIndex = index;
      service = capture;
      return { kind: "used", service: capture };
    }
    return { kind: "also", service: capture };
  });
  return { service, usedIndex, outcomes, refused: refusedBeforeUse };
}

// extractService is the plain Extract: the service name, or "".
export function extractService(patterns: readonly string[], line: string): string {
  return testServiceLine(compilePatterns(patterns), line).service;
}
