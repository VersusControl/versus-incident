import { describe, expect, it } from "vitest";
import {
  MAX_TEST_LINE,
  compilePatterns,
  extractService,
  testServiceLine,
  toJsRegExp,
} from "@/lib/serviceMatcher";

// The shipped `agent.service_patterns` from config/config.yaml, copied here
// as code (the same list pkg/agent/service_test.go keeps as servicePatterns).
const DEFAULT_PATTERNS = [
  String.raw`(?i)\bservice[._-]?name["\s:=]+"?([A-Za-z0-9._-]+)`,
  String.raw`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
  String.raw`(?i)"(?:service|svc|app|component)"\s*:\s*"([A-Za-z0-9._-]+)"`,
  String.raw`^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?\s+([A-Za-z][A-Za-z0-9._-]*)\s+\[`,
  String.raw`\[\s*([A-Za-z][A-Za-z0-9._-]*)\s*,\s*(?i:request[_-]?id|trace[_-]?id|span[_-]?id)\b`,
  String.raw`\[[^\]]+\]\s+\[([A-Za-z0-9._-]+)\]`,
  String.raw`---\s+\[[^\]]*\]\s+\[([A-Za-z0-9._-]+)\]`,
  String.raw`---\s+\[[^\]]*\]\s+([A-Za-z][A-Za-z0-9._-]*)\s*:`,
  String.raw`([A-Za-z0-9._-]+)\[\d+\]:`,
  String.raw`\[([A-Za-z0-9._-]+)\]`,
];

// A permissive "first token" rule plus a key=value rule, the operator
// misconfiguration the agent's guards backstop.
const PERMISSIVE = [
  String.raw`(?m)^([A-Za-z][A-Za-z0-9._-]*)\b`,
  String.raw`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
];
const PADDED_BRACKET = [String.raw`\[\s*([A-Za-z0-9._-]+)\s*\]`];
const ANY_BRACKET = [String.raw`\[([^\] ]+)\]`];
const BRACKET_THEN_KEY = [ANY_BRACKET[0], PERMISSIVE[1]];
const LEVEL_FIRST = [
  String.raw`^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?\s+([A-Za-z][A-Za-z0-9._-]*)`,
  String.raw`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
];

const SPRING_CONSOLE =
  "2026-07-01 05:08:14.502  \x1b[34mlead-service\x1b[m  \x1b[33;1m[mRegister-0-C-1]\x1b[m  <*> WARN <*>  " +
  "k.c.NetworkClient$DefaultMetadataUpdater : [Consumer clientId=<*>, groupId=sit-loan-register-group] " +
  "Error while fetching metadata with correlation id <*> : {<*>=UNKNOWN_TOPIC_OR_PARTITION}";
const MDC_BRACKET =
  "[ 2026-07-01 05:08:04:661 ] [ DEBUG ] [ account-service , requestID = , traceID = <*> , spanID = <*> ] " +
  "[ DEBUG ] [ <*> ] <*> - Parsing json error. [ accountNumber = <*> ]";
const SPRING_DEFAULT =
  "2026-07-03 09:15:02.114  INFO 1210 --- [nio-8080-exec-8] c.example.OrderController : handled request";

// PARITY_CASES is the shared case table. pkg/agent/service_test.go runs the
// same cases through ServiceMatcher.Extract and expects the same service, so a
// guard added on one side must be added on the other.
const PARITY_CASES: Array<{ name: string; patterns: readonly string[]; line: string; want: string }> = [
  { name: "ANSI-wrapped Spring console app name", patterns: DEFAULT_PATTERNS, line: SPRING_CONSOLE, want: "lead-service" },
  { name: "MDC bracket context", patterns: DEFAULT_PATTERNS, line: MDC_BRACKET, want: "account-service" },
  { name: "bracketed thread id only", patterns: DEFAULT_PATTERNS, line: "WARN [1210] error while fetching metadata", want: "" },
  { name: "bracketed pid only", patterns: DEFAULT_PATTERNS, line: "[1431] application starting up", want: "" },
  { name: "second bracket holds the service", patterns: DEFAULT_PATTERNS, line: "ERROR [1210] [account-service] boom", want: "account-service" },
  { name: "syslog tag, not the pid", patterns: DEFAULT_PATTERNS, line: "myapp[1210]: connection refused", want: "myapp" },
  { name: "service.name with a digit", patterns: DEFAULT_PATTERNS, line: "service.name=s3", want: "s3" },
  { name: "service= with a dash and digit", patterns: DEFAULT_PATTERNS, line: "service=api-v2", want: "api-v2" },
  { name: "svc= key", patterns: DEFAULT_PATTERNS, line: "svc=v2-gateway ready", want: "v2-gateway" },
  { name: "upper-case key under (?i)", patterns: DEFAULT_PATTERNS, line: "SERVICE=Billing started", want: "Billing" },
  { name: "JSON service key", patterns: DEFAULT_PATTERNS, line: `{"level":"error","service":"payments","msg":"boom"}`, want: "payments" },
  { name: "Django two brackets", patterns: DEFAULT_PATTERNS, line: "ERROR [django.request] [orders] boom", want: "orders" },
  { name: "Tomcat exec thread only", patterns: DEFAULT_PATTERNS, line: "WARN [nio-8080-exec-8] handling request", want: "" },
  { name: "pool thread only", patterns: DEFAULT_PATTERNS, line: "WARN [pool-2-thread-1] task ran", want: "" },
  { name: "fork/join worker only", patterns: DEFAULT_PATTERNS, line: "DEBUG [ForkJoinPool-1-worker-3] split", want: "" },
  { name: "reactor event loop only", patterns: DEFAULT_PATTERNS, line: "WARN [reactor-http-nio-4] request", want: "" },
  { name: "Spring default layout names the logger", patterns: DEFAULT_PATTERNS, line: SPRING_DEFAULT, want: "c.example.OrderController" },
  { name: "nio- prefix that is a service", patterns: DEFAULT_PATTERNS, line: "service.name=nio-gateway routing", want: "nio-gateway" },
  { name: "padded MDC with requestId", patterns: DEFAULT_PATTERNS, line: "[ order-service , requestId = abc ] parsing", want: "order-service" },
  {
    name: "syslog line with svc= (the Settings mockup)",
    patterns: DEFAULT_PATTERNS,
    line: `2026-12-08T09:14:03Z node-7 checkout[4127]: level=error svc=checkout msg="payment timeout"`,
    want: "checkout",
  },
  { name: "empty line", patterns: DEFAULT_PATTERNS, line: "", want: "" },
  { name: "level word falls through", patterns: LEVEL_FIRST, line: "2026-07-01 05:08:04.661 DEBUG service=account-service parsing", want: "account-service" },
  { name: "abbreviated logger falls through", patterns: PERMISSIVE, line: "o.s.boot.SpringApplication started service=order-service", want: "order-service" },
  { name: "HTTP method falls through", patterns: PERMISSIVE, line: "POST /api/orders 200 service=order-service", want: "order-service" },
  { name: "connector exec falls through", patterns: PERMISSIVE, line: "io-8080-exec-10 handling service=order-service", want: "order-service" },
  { name: "Nest context falls through", patterns: PERMISSIVE, line: "Nest starting up service=order-service", want: "order-service" },
  { name: "main thread falls through", patterns: PERMISSIVE, line: "main bootstrapping service=order-service", want: "order-service" },
  { name: "dotted host kept", patterns: PERMISSIVE, line: "api.prod healthy", want: "api.prod" },
  { name: "padded ip skipped", patterns: PADDED_BRACKET, line: "peer [ 10.0.0.1 ]", want: "" },
  { name: "padded name with digit kept", patterns: PADDED_BRACKET, line: "worker [ api2 ]", want: "api2" },
  { name: "bracketed duration in seconds", patterns: DEFAULT_PATTERNS, line: "GET /orders 200 [0.011s]", want: "" },
  { name: "duration bracket before the service", patterns: DEFAULT_PATTERNS, line: "[0.008s] [payments] handled", want: "payments" },
  { name: "milliseconds", patterns: ANY_BRACKET, line: "took [250ms]", want: "" },
  { name: "nanoseconds", patterns: ANY_BRACKET, line: "took [120ns]", want: "" },
  { name: "microseconds, ASCII u", patterns: ANY_BRACKET, line: "took [15us]", want: "" },
  { name: "microseconds, micro sign", patterns: ANY_BRACKET, line: "took [15µs]", want: "" },
  { name: "microseconds, Greek mu", patterns: ANY_BRACKET, line: "took [15μs]", want: "" },
  { name: "minutes", patterns: ANY_BRACKET, line: "uptime [5m]", want: "" },
  { name: "hours", patterns: ANY_BRACKET, line: "uptime [2h]", want: "" },
  { name: "days", patterns: ANY_BRACKET, line: "uptime [3d]", want: "" },
  { name: "compound duration", patterns: ANY_BRACKET, line: "uptime [1m30s]", want: "" },
  { name: "compound duration with fraction", patterns: ANY_BRACKET, line: "uptime [1h2m3.5s]", want: "" },
  { name: "bytes", patterns: ANY_BRACKET, line: "body [512B]", want: "" },
  { name: "lower-case kilobytes", patterns: ANY_BRACKET, line: "body [10kb]", want: "" },
  { name: "megabytes", patterns: ANY_BRACKET, line: "heap [256MB]", want: "" },
  { name: "gigabytes", patterns: ANY_BRACKET, line: "disk [2GB]", want: "" },
  { name: "terabytes", patterns: ANY_BRACKET, line: "disk [4TB]", want: "" },
  { name: "kibibytes", patterns: ANY_BRACKET, line: "body [64KiB]", want: "" },
  { name: "mebibytes", patterns: ANY_BRACKET, line: "heap [3MiB]", want: "" },
  { name: "gibibytes, mixed case", patterns: ANY_BRACKET, line: "heap [1.5gib]", want: "" },
  { name: "whole percentage skipped by the number check", patterns: ANY_BRACKET, line: "cpu [12%]", want: "" },
  { name: "fractional percentage skipped by the number check", patterns: ANY_BRACKET, line: "loss [0.5%]", want: "" },
  { name: "Kelvin sign is not a size unit", patterns: ANY_BRACKET, line: "body [10\u212Ab]", want: "10\u212Ab" },
  { name: "measurement falls through to the key", patterns: BRACKET_THEN_KEY, line: "[0.011s] service=order-service", want: "order-service" },
  { name: "name s3 kept", patterns: ANY_BRACKET, line: "[s3] put object", want: "s3" },
  { name: "name k8s kept", patterns: ANY_BRACKET, line: "[k8s] watch", want: "k8s" },
  { name: "name api-v2 kept", patterns: ANY_BRACKET, line: "[api-v2] ready", want: "api-v2" },
  { name: "name 2fa kept", patterns: ANY_BRACKET, line: "[2fa] code sent", want: "2fa" },
  { name: "name web-1 kept", patterns: ANY_BRACKET, line: "[web-1] ready", want: "web-1" },
  { name: "name v2 kept", patterns: ANY_BRACKET, line: "[v2] ready", want: "v2" },
  { name: "name log4j kept", patterns: ANY_BRACKET, line: "[log4j] config", want: "log4j" },
  { name: "name 5g-core kept", patterns: ANY_BRACKET, line: "[5g-core] attach", want: "5g-core" },
];

describe("service detection parity with the agent", () => {
  it.each(PARITY_CASES)("$name", ({ patterns, line, want }) => {
    expect(extractService(patterns, line)).toBe(want);
  });
});

describe("RE2 patterns in the browser", () => {
  it("runs every shipped default pattern", () => {
    const compiled = compilePatterns(DEFAULT_PATTERNS);
    expect(compiled.map((p) => p.status.kind)).toEqual(DEFAULT_PATTERNS.map(() => "ready"));
  });

  it("turns leading RE2 flags into JavaScript flags", () => {
    expect(toJsRegExp("(?i)svc=(\\w+)")?.flags).toBe("i");
    expect(toJsRegExp("(?is)svc=(\\w+)")?.flags).toBe("is");
    expect(toJsRegExp("(?m)^(\\w+)")?.flags).toBe("m");
  });

  it("folds case inside an inline (?i:...) group only", () => {
    const re = toJsRegExp("(?i:trace)-([a-z]+)");
    expect(re?.exec("TRACE-abc")?.[1]).toBe("abc");
    expect(re?.exec("TRACE-ABC")).toBeNull();
    expect(toJsRegExp("(?i:[a-c]+)=(x)")?.test("CaB=x")).toBe(true);
  });

  it("translates named groups, \\z, \\A, \\Q...\\E and POSIX classes", () => {
    expect(toJsRegExp("(?P<svc>[a-z]+)=")?.exec("api=1")?.groups?.svc).toBe("api");
    expect(toJsRegExp("svc=(\\w+)\\z")?.exec("svc=api")?.[1]).toBe("api");
    expect(toJsRegExp("svc=(\\w+)\\z")?.test("svc=api\n")).toBe(false);
    expect(toJsRegExp("\\Asvc=(\\w+)")?.test("x svc=api")).toBe(false);
    expect(toJsRegExp("\\Qa.b\\E=(\\w+)")?.exec("a.b=api")?.[1]).toBe("api");
    expect(toJsRegExp("\\Qa.b\\E=(\\w+)")?.test("axb=api")).toBe(false);
    expect(toJsRegExp("([[:alpha:]]+)[[:digit:]]")?.exec("api7")?.[1]).toBe("api");
    expect(toJsRegExp("(\\pL+)=")?.exec("café=1")?.[1]).toBe("café");
  });

  it("reports syntax it cannot run without throwing", () => {
    for (const pattern of [
      "svc=(\\w*+)", // possessive
      "(?U)svc=(\\w+)", // ungreedy mode
      "svc=(?=x)(\\w+)", // look-ahead, which RE2 rejects
      "(\\w+)\\1", // back-reference, which RE2 rejects
      "svc=([[:nope:]]+)", // unknown class
      "svc=([a-z", // unterminated
      "svc=(\\C)", // any byte
    ]) {
      expect(() => compilePatterns([pattern])).not.toThrow();
      expect(compilePatterns([pattern])[0].status.kind).toBe("invalid");
    }
  });

  it("refuses constructs it cannot reproduce exactly rather than show a wrong result", () => {
    for (const pattern of [
      String.raw`(?U:\[(.+)\])`, // inline ungreedy: Go returns "a" on "[a] [b]"
      String.raw`svc(?i)=(\w+)`, // mid-pattern flags
      String.raw`(?-i:svc)=(\w+)`, // negated flag
      String.raw`(?U)\[(.+)\]`, // leading ungreedy
      String.raw`svc=(\w+)\Z`, // Go: invalid escape
      String.raw`svc=(\w+)\y`, // Go: invalid escape
      String.raw`svc\x{1F600}=(\w+)`, // outside the BMP
      String.raw`svc=([\S]+)`, // negated class inside a class
      String.raw`(\w+)\12`, // octal
    ]) {
      expect(compilePatterns([pattern])[0].status.kind).toBe("invalid");
    }
    // Go returns "a" here; the browser withholds the result rather than name
    // a service from a later row.
    expect(extractService([String.raw`(?U:\[(.+)\])`, String.raw`\[([a-z]+)\]`], "[a] [b]")).toBe("");
    expect(testServiceLine(compilePatterns([String.raw`(?U:\[(.+)\])`]), "[a] [b]").outcomes[0]).toEqual({ kind: "invalid" });
  });

  it("folds a \\Q...\\E literal and keeps a group name inside (?i:...)", () => {
    expect(extractService([String.raw`(?i:\Qsvc\E)=(\w+)`], "SVC=api")).toBe("api");
    expect(extractService([String.raw`(?i:\Qa.b\E)=(\w+)`], "AxB=api")).toBe("");
    expect(toJsRegExp(String.raw`(?i:svc=(?P<Name>\w+))`)?.exec("SVC=api")?.groups?.Name).toBe("api");
    expect(toJsRegExp(String.raw`(?i:svc=(?<Name>\w+))`)?.exec("Svc=api")?.groups?.Name).toBe("api");
  });

  it("refuses a hex-written letter inside (?i:...), in or out of a class", () => {
    for (const pattern of [String.raw`svc=((?i:\x61)pi)`, String.raw`svc=((?i:\x{61})pi)`, String.raw`svc=((?i:[\x61-\x7a]+))`]) {
      expect(compilePatterns([pattern])[0].status.kind).toBe("invalid");
    }
    // Outside a folding group the escape still works.
    expect(extractService([String.raw`svc=(\x61pi)`], "svc=api")).toBe("api");
  });

  it("refuses only the case-insensitive rows on a line with ſ or the Kelvin sign", () => {
    for (const line of ["svc=ſ", "svc=\u212Aube"]) {
      const result = testServiceLine(compilePatterns([String.raw`(?i)svc=(\S+)`, String.raw`svc=(\S+)`]), line);
      expect(result.refused).toBe(true);
      expect(result.service).toBe("");
      expect(result.outcomes[0]).toEqual({ kind: "line-refused" });
      // The plain pattern still runs; it is not used, because the agent may
      // have stopped at the refused one first.
      expect(result.outcomes[1].kind).not.toBe("line-refused");
    }
    expect(testServiceLine(compilePatterns([String.raw`svc=((?i:s)+)`]), "svc=ſ").refused).toBe(true);
    // Without a case-insensitive pattern the line is tested as usual.
    expect(testServiceLine(compilePatterns([String.raw`svc=(\S+)`]), "svc=aſ").service).toBe("aſ");
  });

  it("withholds the service when a row the browser cannot run comes first", () => {
    const result = testServiceLine(
      compilePatterns([String.raw`(?i:\x73vc)=(\w+)`, String.raw`host=(\w+)`]),
      "SVC=checkout host=node1",
    );
    expect(result.outcomes[0]).toEqual({ kind: "invalid" });
    expect(result.outcomes[1]).toEqual({ kind: "also", service: "node1" });
    expect(result.refused).toBe(true);
    expect(result.service).toBe("");
    expect(result.usedIndex).toBeNull();
    // After the service is named, a later unrunnable row changes nothing.
    const later = testServiceLine(compilePatterns([String.raw`host=(\w+)`, String.raw`(?i:\x73vc)=(\w+)`]), "SVC=checkout host=node1");
    expect(later.refused).toBe(false);
    expect(later.service).toBe("node1");
  });

  it.each([
    ["(?i:café)", String.raw`(?i:café)=(\w+)`, "CAFÉ=checkout host=node1"],
    ["(?i)straße", String.raw`(?i)straße=(\w+)`, "STRAẞE=checkout host=node1"],
  ])("a case-insensitive row %s refuses a non-ASCII line", (_name, pattern, line) => {
    const result = testServiceLine(compilePatterns([pattern, String.raw`host=(\w+)`]), line);
    expect(result.outcomes[0]).toEqual({ kind: "line-refused" });
    expect(result.refused).toBe(true);
    expect(result.service).toBe("");
    // A pattern that is not case-insensitive still runs on the same line.
    expect(result.outcomes[1]).toEqual({ kind: "also", service: "node1" });
    expect(extractService([String.raw`host=(\w+)`], line)).toBe("node1");
  });

  it("refuses none of the default rows on the parity lines", () => {
    const compiled = compilePatterns(DEFAULT_PATTERNS);
    for (const { patterns, line } of PARITY_CASES) {
      if (patterns !== DEFAULT_PATTERNS) continue;
      const result = testServiceLine(compiled, line);
      expect({ line, refused: result.refused }).toEqual({ line, refused: false });
      expect(result.outcomes.filter((o) => o.kind === "line-refused" || o.kind === "invalid")).toEqual([]);
    }
  });

  it("keeps a service named before any refused row", () => {
    const result = testServiceLine(
      compilePatterns([String.raw`app=(\w+)`, String.raw`(?i)svc=(\S+)`, String.raw`\[(\w+)\]`]),
      "app=checkout svc=ſ [web]",
    );
    expect(result.refused).toBe(false);
    expect(result.service).toBe("checkout");
    expect(result.outcomes).toEqual([
      { kind: "used", service: "checkout" },
      { kind: "line-refused" },
      { kind: "also", service: "web" },
    ]);
  });

  it("reads escapes the way RE2 does", () => {
    expect(toJsRegExp(String.raw`svc\x{3d}(\w+)`)?.exec("svc=api")?.[1]).toBe("api");
    expect(toJsRegExp(String.raw`svc\x3d(\w+)`)?.exec("svc=api")?.[1]).toBe("api");
    // RE2's \s is ASCII only: a vertical tab and a no-break space are not spaces.
    expect(toJsRegExp(String.raw`svc\s(\w+)`)?.test("svc\u000bapi")).toBe(false);
    expect(toJsRegExp(String.raw`svc[\s=](\w+)`)?.test("svc\u00a0api")).toBe(false);
    expect(toJsRegExp(String.raw`svc\s(\w+)`)?.test("svc api")).toBe(true);
    expect(toJsRegExp(String.raw`svc\a(\w+)`)?.test("svc\u0007api")).toBe(true);
  });

  it("skips a pattern with no capture group, as the agent does at load", () => {
    const compiled = compilePatterns(["service=\\w+", "(?:svc)=\\w+", "svc=(\\w+)"]);
    expect(compiled.map((p) => p.status.kind)).toEqual(["no-group", "no-group", "ready"]);
    const result = testServiceLine(compiled, "service=api svc=web");
    expect(result.outcomes[0]).toEqual({ kind: "no-group" });
    expect(result.service).toBe("web");
    expect(result.usedIndex).toBe(2);
  });
});

describe("testServiceLine", () => {
  it("names the pattern used and what every other pattern finds", () => {
    const result = testServiceLine(
      compilePatterns(DEFAULT_PATTERNS),
      `2026-12-08T09:14:03Z node-7 checkout[4127]: level=error svc=checkout msg="payment timeout"`,
    );
    expect(result.usedIndex).toBe(1);
    expect(result.outcomes[1]).toEqual({ kind: "used", service: "checkout" });
    expect(result.outcomes[8]).toEqual({ kind: "also", service: "checkout" });
    expect(result.outcomes[9]).toEqual({ kind: "skipped", capture: "4127", reason: "number" });
    expect(result.outcomes[0]).toEqual({ kind: "no-match" });
  });

  it("reports a number with a unit as skipped for its unit", () => {
    const result = testServiceLine(compilePatterns(BRACKET_THEN_KEY), "[0.011s] service=order-service");
    expect(result.outcomes[0]).toEqual({ kind: "skipped", capture: "0.011s", reason: "unit" });
    expect(result.outcomes[1]).toEqual({ kind: "used", service: "order-service" });
  });

  it("only reads the first 4 KB of a line", () => {
    const line = "x".repeat(MAX_TEST_LINE) + " svc=late";
    expect(extractService(DEFAULT_PATTERNS, line)).toBe("");
    expect(extractService(DEFAULT_PATTERNS, "x".repeat(MAX_TEST_LINE - 9) + " svc=fit")).toBe("fit");
  });
});
