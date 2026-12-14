package agent

import (
	"regexp"
	"testing"
)

// The two REAL log samples reported by the user, drain-masked (`<*>`). Line 1
// is a Spring Boot / Logback console line with RAW ANSI colour escapes around
// the application name; line 2 is a Logback %X MDC layout. Both are kept
// byte-for-byte (ANSI escapes included) so the tests exercise exactly what the
// matcher sees at runtime.
const (
	// The application name "lead-service" is wrapped in a blue SGR
	// ("\x1b[34m…\x1b[m"); the Kafka consumer thread "[mRegister-0-C-1]" is
	// wrapped in a bold-yellow SGR ("\x1b[33;1m…\x1b[m").
	springConsoleLine = "2026-07-01 05:08:14.502  \x1b[34mlead-service\x1b[m  " +
		"\x1b[33;1m[mRegister-0-C-1]\x1b[m  <*> WARN <*>  " +
		"k.c.NetworkClient$DefaultMetadataUpdater : [Consumer clientId=<*>, " +
		"groupId=sit-loan-register-group] Error while fetching metadata with " +
		"correlation id <*> : {<*>=UNKNOWN_TOPIC_OR_PARTITION}"

	mdcBracketLine = "[ 2026-07-01 05:08:04:661 ] [ DEBUG ] [ account-service , " +
		"requestID = , traceID = <*> , spanID = <*> ] [ DEBUG ] [ <*> ] <*> - " +
		"Parsing json error. [ accountNumber = <*> ]"
)

// servicePatterns mirrors the shipped `agent.service_patterns` list (see
// pkg/config/default_config.yaml / config/config.yaml) AFTER this fix. Kept in
// lockstep so the tests prove the shipped defaults extract the right service.
var servicePatterns = []string{
	`(?i)\bservice[._-]?name["\s:=]+"?([A-Za-z0-9._-]+)`,
	`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
	`(?i)"(?:service|svc|app|component)"\s*:\s*"([A-Za-z0-9._-]+)"`,
	`^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?\s+([A-Za-z][A-Za-z0-9._-]*)\s+\[`,
	`\[\s*([A-Za-z][A-Za-z0-9._-]*)\s*,\s*(?i:request[_-]?id|trace[_-]?id|span[_-]?id)\b`,
	`\[[^\]]+\]\s+\[([A-Za-z0-9._-]+)\]`,
	`---\s+\[[^\]]*\]\s+\[([A-Za-z0-9._-]+)\]`,
	`---\s+\[[^\]]*\]\s+([A-Za-z][A-Za-z0-9._-]*)\s*:`,
	`([A-Za-z0-9._-]+)\[\d+\]:`,
	`\[([A-Za-z0-9._-]+)\]`,
}

// preFixPatterns is the pattern set as it behaved BEFORE this fix: the three
// key=value/JSON rules plus the bracket/syslog rules, plus the looser
// space-tolerant bracket rule an operator would add to catch Java "[ svc ]"
// lines. This is the "looser/other configured pattern" the falling-through
// matcher landed on.
var preFixPatterns = []string{
	`(?i)\bservice[._-]?name["\s:=]+"?([A-Za-z0-9._-]+)`,
	`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
	`(?i)"(?:service|svc|app|component)"\s*:\s*"([A-Za-z0-9._-]+)"`,
	`\[[^\]]+\]\s+\[([A-Za-z0-9._-]+)\]`,
	`---\s+\[[^\]]*\]\s+\[([A-Za-z0-9._-]+)\]`,
	`([A-Za-z0-9._-]+)\[\d+\]:`,
	`\[([A-Za-z0-9._-]+)\]`,
	`\[\s*([A-Za-z][A-Za-z0-9._-]*)`, // looser, space-tolerant bracket rule
}

// firstGroupNoGuards mimics the PRE-FIX Extract: first-match-wins over the
// patterns, first capture group, WITHOUT ANSI stripping or the level guard.
func firstGroupNoGuards(t *testing.T, patterns []string, msg string) string {
	t.Helper()
	for _, p := range patterns {
		re := regexp.MustCompile(p)
		if s := re.FindStringSubmatch(msg); len(s) >= 2 && s[1] != "" {
			return s[1]
		}
	}
	return ""
}

// TestServiceMatcher_RootCause pins WHY the agent returned the wrong token for
// both real lines before the fix, and proves the exact mechanism for line 1
// (raw ANSI bytes defeat the positional anchor).
func TestServiceMatcher_RootCause(t *testing.T) {
	// Line 1: no rule targets the positional service, and the ANSI escapes hide
	// "lead-service", so the loop falls through to the single-bracket rule which
	// grabs the Kafka consumer thread id.
	if got := firstGroupNoGuards(t, preFixPatterns, springConsoleLine); got != "mRegister-0-C-1" {
		t.Fatalf("repro line1: got %q, expected the (wrong) thread id %q", got, "mRegister-0-C-1")
	}
	// Line 2: the space-padded brackets defeat every shipped rule; the looser
	// bracket rule then grabs the LEVEL from "[ DEBUG ]".
	if got := firstGroupNoGuards(t, preFixPatterns, mdcBracketLine); got != "DEBUG" {
		t.Fatalf("repro line2: got %q, expected the (wrong) level %q", got, "DEBUG")
	}

	// Mechanism for line 1: with the ANSI escapes present a positional
	// "first token after the timestamp" pattern CANNOT match (the byte after
	// the timestamp whitespace is ESC, not a letter). Stripping the escapes
	// restores "lead-service" as the leading token.
	positional := regexp.MustCompile(`^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?\s+([A-Za-z][A-Za-z0-9._-]*)`)
	if positional.FindStringSubmatch(springConsoleLine) != nil {
		t.Fatalf("positional pattern must NOT match while ANSI escapes wrap the token")
	}
	if s := positional.FindStringSubmatch(stripANSI(springConsoleLine)); len(s) < 2 || s[1] != "lead-service" {
		t.Fatalf("after stripANSI the positional pattern must capture lead-service, got %v", s)
	}
}

// TestServiceMatcher_SpringConsoleAndMDCFixed is the reproduction turned GREEN:
// the shipped patterns + the Extract guards now yield the correct service for
// both real lines.
func TestServiceMatcher_SpringConsoleAndMDCFixed(t *testing.T) {
	m, errs := NewServiceMatcher(servicePatterns)
	if len(errs) != 0 {
		t.Fatalf("shipped patterns must compile cleanly, got %v", errs)
	}
	if got := m.Extract(springConsoleLine); got != "lead-service" {
		t.Errorf("Spring console line: Extract = %q, want %q", got, "lead-service")
	}
	if got := m.Extract(mdcBracketLine); got != "account-service" {
		t.Errorf("MDC bracket line: Extract = %q, want %q", got, "account-service")
	}
}

// TestServiceMatcher_LevelGuard proves the level guard never attributes a
// signal to a bare log level, and that a greedy positional pattern that
// captured a level falls through to the real service — with no regression to
// the existing key=value rule.
func TestServiceMatcher_LevelGuard(t *testing.T) {
	m, errs := NewServiceMatcher([]string{
		// A greedy positional rule that grabs the first token after the timestamp.
		`^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?\s+([A-Za-z][A-Za-z0-9._-]*)`,
		// A real service, later in the line, as a key=value pair.
		`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
	})
	if len(errs) != 0 {
		t.Fatalf("compile errs: %v", errs)
	}

	// First token is the LEVEL: the guard skips it and the service= rule wins.
	if got := m.Extract(`2026-07-01 05:08:04.661 DEBUG service=account-service parsing`); got != "account-service" {
		t.Errorf("level guard: Extract = %q, want %q", got, "account-service")
	}
	// A non-level first token is still returned by the positional rule.
	if got := m.Extract(`2026-07-01 05:08:04.661 account-service is up`); got != "account-service" {
		t.Errorf("non-level positional: Extract = %q, want %q", got, "account-service")
	}
	// Every level word is refused.
	for _, lvl := range []string{"TRACE", "DEBUG", "INFO", "WARN", "WARNING", "ERROR", "FATAL", "warn", "Error"} {
		if logLevelRe.MatchString(lvl) != true {
			t.Errorf("logLevelRe should match level %q", lvl)
		}
	}
	// A service that merely CONTAINS a level substring is NOT a level.
	if logLevelRe.MatchString("error-service") {
		t.Errorf("logLevelRe must only match a BARE level, not %q", "error-service")
	}

	// No regression: a plain service=foo line still extracts foo.
	m2, _ := NewServiceMatcher([]string{`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`})
	if got := m2.Extract(`time=... level=info service=foo msg="hi"`); got != "foo" {
		t.Errorf("key=value regression: Extract = %q, want %q", got, "foo")
	}
}

// TestStripANSI covers the escape-stripping helper directly, including the
// no-ESC fast path.
func TestStripANSI(t *testing.T) {
	cases := []struct{ in, want string }{
		{"\x1b[34mlead-service\x1b[m", "lead-service"},
		{"\x1b[33;1m[thread]\x1b[0m rest", "[thread] rest"},
		{"plain text, no escapes", "plain text, no escapes"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := stripANSI(tc.in); got != tc.want {
			t.Errorf("stripANSI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestServiceMatcher_NumericGuard proves the number guard: a bracketed thread
// id / PID / port (a token with NO ASCII letter) is never returned as a
// service — it is skipped and the loop falls through, exactly like the level
// guard — while a real service name that merely CONTAINS digits still passes.
func TestServiceMatcher_NumericGuard(t *testing.T) {
	m, errs := NewServiceMatcher(servicePatterns)
	if len(errs) != 0 {
		t.Fatalf("shipped patterns must compile cleanly, got %v", errs)
	}

	// Shipped patterns: a bracketed pure number must NEVER surface. Where no
	// later pattern finds a real service the guard falls through to "" (the
	// worker attributes such a signal to "_unknown"); where a real service is
	// present later on the line it wins.
	shipped := []struct{ name, line, want string }{
		{"single-bracket thread id", "WARN [1210] error while fetching metadata", ""},
		{"single-bracket pid", "[1431] application starting up", ""},
		{"two-bracket, real service in 2nd bracket", "ERROR [1210] [account-service] boom", "account-service"},
		{"syslog keeps app name, not pid", "myapp[1210]: connection refused", "myapp"},
	}
	for _, tc := range shipped {
		got := m.Extract(tc.line)
		if got == "1210" || got == "1431" || got == "8080" {
			t.Errorf("%s: Extract(%q) = %q — a numeric thread id/PID/port must never be a service", tc.name, tc.line, got)
		}
		if got != tc.want {
			t.Errorf("%s: Extract(%q) = %q, want %q", tc.name, tc.line, got, tc.want)
		}
	}

	// The guard is generic: it also protects an operator-custom, space-tolerant
	// bracket pattern whose class permits pure numbers. A purely
	// numeric/separator token is skipped; a real name with a digit is kept.
	custom, cerrs := NewServiceMatcher([]string{`\[\s*([A-Za-z0-9._-]+)\s*\]`})
	if len(cerrs) != 0 {
		t.Fatalf("custom pattern must compile, got %v", cerrs)
	}
	customCases := []struct{ name, line, want string }{
		{"padded port", "listening on [ 8080 ]", ""},
		{"padded ip", "peer [ 10.0.0.1 ]", ""},
		{"padded dashed number", "job [ 12-34 ]", ""},
		{"padded real service with digit", "worker [ api2 ]", "api2"},
	}
	for _, tc := range customCases {
		if got := custom.Extract(tc.line); got != tc.want {
			t.Errorf("%s: Extract(%q) = %q, want %q", tc.name, tc.line, got, tc.want)
		}
	}

	// Real service names that merely CONTAIN digits must still be extracted by
	// the shipped key=value / service.name rules — the guard only rejects
	// tokens with NO letter at all.
	digitNames := []struct{ line, want string }{
		{"service.name=s3", "s3"},
		{"service=api2", "api2"},
		{"service=api-v2", "api-v2"},
		{"service=service1", "service1"},
		{"service=auth-service-2", "auth-service-2"},
		{"service.name=svc7 handling request", "svc7"},
		{"svc=v2-gateway ready", "v2-gateway"},
	}
	for _, tc := range digitNames {
		if got := m.Extract(tc.line); got != tc.want {
			t.Errorf("digit-in-name: Extract(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

// TestHasLetterGuard exercises the numeric-capture guard helper directly: a
// token with at least one ASCII letter is kept; a token made only of digits
// and separators is rejected.
func TestHasLetterGuard(t *testing.T) {
	keep := []string{"s3", "api2", "api-v2", "service1", "v2-gateway", "auth-service-2", "svc7", "lead-service", "account-service", "myapp", "nginx"}
	for _, s := range keep {
		if !hasLetterRe.MatchString(s) {
			t.Errorf("hasLetterRe should match %q (contains a letter → kept as a service)", s)
		}
	}
	skip := []string{"1210", "1431", "8080", "10.0.0.1", "12-34", "0", "1.2.3", "9:9", "80-443", "127.0.0.1"}
	for _, s := range skip {
		if hasLetterRe.MatchString(s) {
			t.Errorf("hasLetterRe should NOT match %q (no letter → skipped as numeric-like)", s)
		}
	}
}

// springDefaultLine is the vanilla Spring Boot / Logback DEFAULT console
// layout: "<ts> <LEVEL> <PID> --- [<thread>] <logger> : <msg>". The ONE bracket
// is the Tomcat NIO connector worker thread ([nio-8080-exec-8]); the real
// service-ish token is the logger (c.example.OrderController) right after it.
const springDefaultLine = "2026-07-03 09:15:02.114  INFO 1210 --- " +
	"[nio-8080-exec-8] c.example.OrderController : handled request"

// TestServiceMatcher_ThreadNameGuard proves the third-class guard: a JVM /
// servlet-container / reactor THREAD name (which CONTAINS letters, so the
// numeric guard cannot catch it) is never returned as a service. It is skipped
// and the loop falls through to the logger / real service (or "_unknown"),
// exactly like the level and numeric guards — and it benefits every pattern,
// including operator-custom ones.
func TestServiceMatcher_ThreadNameGuard(t *testing.T) {
	m, errs := NewServiceMatcher(servicePatterns)
	if len(errs) != 0 {
		t.Fatalf("shipped patterns must compile cleanly, got %v", errs)
	}

	// A bracketed thread name must NEVER surface. With no later real service on
	// the line the guard falls through to "" (attributed to "_unknown").
	threadOnly := []struct{ name, line string }{
		{"tomcat nio exec", "WARN [nio-8080-exec-8] handling request"},
		{"tomcat http-nio exec", "ERROR [http-nio-8080-exec-3] boom"},
		{"tomcat https jsse exec", "INFO [https-jsse-nio-8443-exec-1] tls handshake"},
		{"ajp nio exec", "DEBUG [ajp-nio-8009-exec-2] proxied"},
		{"jUC pool thread", "WARN [pool-2-thread-1] task ran"},
		{"bare Thread-N", "INFO [Thread-5] started"},
		{"fork/join worker", "DEBUG [ForkJoinPool-1-worker-3] split"},
		{"spring scheduler", "INFO [scheduling-1] tick"},
		{"reactor http nio", "WARN [reactor-http-nio-4] request"},
	}
	for _, tc := range threadOnly {
		got := m.Extract(tc.line)
		if got != "" {
			t.Errorf("%s: Extract(%q) = %q — a thread name must never surface as a service (want \"\")", tc.name, tc.line, got)
		}
	}

	// The reported bug line, end to end: the thread bracket must NOT win; the
	// logger after it is the service-ish token the tightened Spring rule prefers.
	if got := m.Extract(springDefaultLine); got != "c.example.OrderController" {
		t.Errorf("Spring default line: Extract = %q, want the logger %q (never the thread nio-8080-exec-8)", got, "c.example.OrderController")
	}
	if got := m.Extract(springDefaultLine); got == "nio-8080-exec-8" {
		t.Fatalf("Spring default line: Extract returned the Tomcat worker thread — the regression is NOT fixed")
	}

	// Real services with digits/dashes — including the tricky nio-* / *-N shapes
	// the guard must NOT swallow — still resolve via the shipped rules.
	realServices := []struct{ line, want string }{
		{"service.name=order-service handled", "order-service"},
		{"service=order-service-2 ready", "order-service-2"},
		{"svc=auth-service-2 ok", "auth-service-2"},
		{"service=api2 up", "api2"},
		{"service.name=nio-gateway routing", "nio-gateway"}, // nio- prefix, NOT a thread
		{"[ order-service , requestId = abc ] parsing", "order-service"},
	}
	for _, tc := range realServices {
		if got := m.Extract(tc.line); got != tc.want {
			t.Errorf("real service: Extract(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}

	// The guard is generic: it also protects an operator-custom bracket pattern
	// whose class would otherwise grab a Tomcat worker thread.
	custom, cerrs := NewServiceMatcher([]string{`\[([A-Za-z0-9._-]+)\]`})
	if len(cerrs) != 0 {
		t.Fatalf("custom pattern must compile, got %v", cerrs)
	}
	if got := custom.Extract("[nio-8080-exec-8] handling request"); got != "" {
		t.Errorf("custom bracket pattern: Extract = %q, want \"\" (thread-name guard must apply to operator patterns too)", got)
	}
	if got := custom.Extract("[order-service] cache miss"); got != "order-service" {
		t.Errorf("custom bracket pattern: Extract = %q, want %q (a real service must still pass)", got, "order-service")
	}
}

// TestThreadNameGuard exercises the threadNameRe helper directly: every common
// JVM / Tomcat / Netty thread-name shape is recognised (→ skipped), while a
// legitimate service that merely contains digits/dashes is NOT.
func TestThreadNameGuard(t *testing.T) {
	threads := []string{
		"nio-8080-exec-8", "http-nio-8080-exec-3", "https-jsse-nio-8443-exec-1",
		"ajp-nio-8009-exec-2", "exec-4",
		"pool-2-thread-1", "Thread-5", "thread-12",
		"ForkJoinPool-1-worker-3", "ForkJoinPool.commonPool-worker-3",
		"taskExecutor-1", "task-3", "scheduling-1",
		"nioEventLoopGroup-2-1", "reactor-http-nio-4", "boundedElastic-1", "parallel-2",
	}
	for _, s := range threads {
		if !threadNameRe.MatchString(s) {
			t.Errorf("threadNameRe should match thread name %q (→ skipped as a thread)", s)
		}
	}
	// Legitimate service names — must NOT be mistaken for threads.
	services := []string{
		"order-service", "order-service-2", "auth-service", "auth-service-2",
		"api2", "nio-gateway", "lead-service", "account-service",
		"c.example.OrderController", "nginx", "s3", "task-runner", "exec-worker",
	}
	for _, s := range services {
		if threadNameRe.MatchString(s) {
			t.Errorf("threadNameRe must NOT match service name %q (only clear thread shapes are rejected)", s)
		}
	}
}

// TestServiceMatcher_ReportedGarbageRejected drives the exact garbage service
// names customers saw leaking through operator-configured patterns and proves
// the tightened guards reject every one while the legitimate names still pass.
// Each bad line pairs the garbage token with a real service later on the line
// so the guard's fall-through is observable end to end.
func TestServiceMatcher_ReportedGarbageRejected(t *testing.T) {
	// A permissive operator pattern: "first token, then anything". It happily
	// captures a logger, an HTTP method, a thread name, or the bare "main" —
	// exactly the misconfiguration the generic guards exist to backstop. A
	// second key=value rule carries the REAL service later on the line.
	m, errs := NewServiceMatcher([]string{
		`(?m)^([A-Za-z][A-Za-z0-9._-]*)\b`,
		`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
	})
	if len(errs) != 0 {
		t.Fatalf("patterns must compile cleanly, got %v", errs)
	}

	rejected := []struct{ name, line string }{
		{"abbreviated logger", "o.s.boot.SpringApplication started service=order-service"},
		{"abbreviated logger short", "c.e.demo.Foo booting service=order-service"},
		{"http method POST", "POST /api/orders 200 service=order-service"},
		{"http method GET", "GET /health 200 service=order-service"},
		{"connector exec no nio prefix", "io-8080-exec-10 handling service=order-service"},
		{"bare port exec", "8080-exec-10 handling service=order-service"},
		{"nestjs context", "Nest starting up service=order-service"},
		{"jvm main thread", "main bootstrapping service=order-service"},
	}
	for _, tc := range rejected {
		got := m.Extract(tc.line)
		if got != "order-service" {
			t.Errorf("%s: Extract(%q) = %q — garbage token must be rejected and fall through to %q",
				tc.name, tc.line, got, "order-service")
		}
	}

	// The same permissive first-token pattern must STILL return a legitimate
	// leading service name (no over-rejection).
	kept := []struct{ line, want string }{
		{"order-service-2 is up", "order-service-2"},
		{"api.prod healthy", "api.prod"},
		{"auth.internal ready", "auth.internal"},
		{"nio-gateway routing traffic", "nio-gateway"},
		{"s3 uploader connected", "s3"},
	}
	for _, tc := range kept {
		if got := m.Extract(tc.line); got != tc.want {
			t.Errorf("legit leading service: Extract(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

// TestHTTPMethodGuard exercises the HTTP-method guard directly: an exact method
// token is rejected; TRACE is intentionally left to the log-level guard; a real
// service that merely starts with a method word is kept.
func TestHTTPMethodGuard(t *testing.T) {
	methods := []string{"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS", "CONNECT", "get", "Post"}
	for _, s := range methods {
		if !httpMethodRe.MatchString(s) {
			t.Errorf("httpMethodRe should match method %q", s)
		}
	}
	// TRACE is a log level, covered elsewhere — not by the method guard.
	if httpMethodRe.MatchString("TRACE") {
		t.Errorf("httpMethodRe must NOT match TRACE (owned by logLevelRe)")
	}
	// A real service that only CONTAINS a method word is not a bare method.
	for _, s := range []string{"get-service", "post-office", "options-api", "postgres"} {
		if httpMethodRe.MatchString(s) {
			t.Errorf("httpMethodRe must only match a BARE method, not %q", s)
		}
	}
}

// TestAbbrevLoggerGuard exercises the abbreviated-logger guard directly: an
// SLF4J/Logback abbreviated class name (two+ single-letter dotted segments) is
// rejected, while a legitimate dotted service/host with multi-letter labels —
// and a logger whose FIRST segment alone is single-letter ("c.example.Foo") —
// is kept.
func TestAbbrevLoggerGuard(t *testing.T) {
	abbrev := []string{
		"o.s.boot.SpringApplication", "c.e.demo.Foo", "o.a.c.h.Http11Processor",
		"a.b.C", "x.y.z.Service",
	}
	for _, s := range abbrev {
		if !abbrevLoggerRe.MatchString(s) {
			t.Errorf("abbrevLoggerRe should match abbreviated logger %q", s)
		}
	}
	kept := []string{
		"api.prod", "auth.internal", "order-service", "s3",
		"c.example.OrderController", // only ONE single-letter segment → kept
		"payments.gateway.internal",
	}
	for _, s := range kept {
		if abbrevLoggerRe.MatchString(s) {
			t.Errorf("abbrevLoggerRe must NOT match legitimate name %q", s)
		}
	}
}

// TestReservedContextGuard exercises the reserved framework/thread context
// guard: "Nest" (NestJS logger context) and "main" (bare JVM thread) are
// rejected; everything that merely contains them is kept. See the report note
// on the "Nest" trade-off.
func TestReservedContextGuard(t *testing.T) {
	for _, s := range []string{"Nest", "nest", "main", "MAIN"} {
		if !reservedContextRe.MatchString(s) {
			t.Errorf("reservedContextRe should match reserved word %q", s)
		}
	}
	for _, s := range []string{"nest-service", "mainframe", "main-api", "nestjs-app", "domain"} {
		if reservedContextRe.MatchString(s) {
			t.Errorf("reservedContextRe must only match a BARE reserved word, not %q", s)
		}
	}
}

// TestThreadNameGuard_ConnectorExec covers the broadened connector-exec shapes:
// the prefix-less "io-8080-exec-10" and the bare "<port>-exec-<n>" form are now
// recognised as threads, while real services with digits/dashes are not.
func TestThreadNameGuard_ConnectorExec(t *testing.T) {
	threads := []string{"io-8080-exec-10", "8080-exec-10", "ajp-8009-exec-2", "http-nio-8080-exec-1"}
	for _, s := range threads {
		if !threadNameRe.MatchString(s) {
			t.Errorf("threadNameRe should match connector-exec thread %q", s)
		}
	}
	for _, s := range []string{"order-service-2", "nio-gateway", "exec-worker", "api2-service"} {
		if threadNameRe.MatchString(s) {
			t.Errorf("threadNameRe must NOT match service name %q", s)
		}
	}
}

// TestServiceMatcherBrowserParity runs the case table that the Settings page's
// browser port of Extract (ui/src/lib/serviceMatcher.ts) runs in
// ui/src/lib/serviceMatcher.test.ts. Both tables hold the same patterns, lines
// and expected services; a guard added to either side needs a case in both.
func TestServiceMatcherBrowserParity(t *testing.T) {
	permissive := []string{
		`(?m)^([A-Za-z][A-Za-z0-9._-]*)\b`,
		`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
	}
	paddedBracket := []string{`\[\s*([A-Za-z0-9._-]+)\s*\]`}
	anyBracket := []string{`\[([^\] ]+)\]`}
	bracketThenKey := []string{anyBracket[0], permissive[1]}
	levelFirst := []string{
		`^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d{1,9})?\s+([A-Za-z][A-Za-z0-9._-]*)`,
		`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
	}
	const springDefault = "2026-07-03 09:15:02.114  INFO 1210 --- [nio-8080-exec-8] c.example.OrderController : handled request"

	cases := []struct {
		name     string
		patterns []string
		line     string
		want     string
	}{
		{"ANSI-wrapped Spring console app name", servicePatterns, springConsoleLine, "lead-service"},
		{"MDC bracket context", servicePatterns, mdcBracketLine, "account-service"},
		{"bracketed thread id only", servicePatterns, "WARN [1210] error while fetching metadata", ""},
		{"bracketed pid only", servicePatterns, "[1431] application starting up", ""},
		{"second bracket holds the service", servicePatterns, "ERROR [1210] [account-service] boom", "account-service"},
		{"syslog tag, not the pid", servicePatterns, "myapp[1210]: connection refused", "myapp"},
		{"service.name with a digit", servicePatterns, "service.name=s3", "s3"},
		{"service= with a dash and digit", servicePatterns, "service=api-v2", "api-v2"},
		{"svc= key", servicePatterns, "svc=v2-gateway ready", "v2-gateway"},
		{"upper-case key under (?i)", servicePatterns, "SERVICE=Billing started", "Billing"},
		{"JSON service key", servicePatterns, `{"level":"error","service":"payments","msg":"boom"}`, "payments"},
		{"Django two brackets", servicePatterns, "ERROR [django.request] [orders] boom", "orders"},
		{"Tomcat exec thread only", servicePatterns, "WARN [nio-8080-exec-8] handling request", ""},
		{"pool thread only", servicePatterns, "WARN [pool-2-thread-1] task ran", ""},
		{"fork/join worker only", servicePatterns, "DEBUG [ForkJoinPool-1-worker-3] split", ""},
		{"reactor event loop only", servicePatterns, "WARN [reactor-http-nio-4] request", ""},
		{"Spring default layout names the logger", servicePatterns, springDefault, "c.example.OrderController"},
		{"nio- prefix that is a service", servicePatterns, "service.name=nio-gateway routing", "nio-gateway"},
		{"padded MDC with requestId", servicePatterns, "[ order-service , requestId = abc ] parsing", "order-service"},
		{"syslog line with svc= (the Settings mockup)", servicePatterns, `2026-12-08T09:14:03Z node-7 checkout[4127]: level=error svc=checkout msg="payment timeout"`, "checkout"},
		{"empty line", servicePatterns, "", ""},
		{"level word falls through", levelFirst, "2026-07-01 05:08:04.661 DEBUG service=account-service parsing", "account-service"},
		{"abbreviated logger falls through", permissive, "o.s.boot.SpringApplication started service=order-service", "order-service"},
		{"HTTP method falls through", permissive, "POST /api/orders 200 service=order-service", "order-service"},
		{"connector exec falls through", permissive, "io-8080-exec-10 handling service=order-service", "order-service"},
		{"Nest context falls through", permissive, "Nest starting up service=order-service", "order-service"},
		{"main thread falls through", permissive, "main bootstrapping service=order-service", "order-service"},
		{"dotted host kept", permissive, "api.prod healthy", "api.prod"},
		{"padded ip skipped", paddedBracket, "peer [ 10.0.0.1 ]", ""},
		{"padded name with digit kept", paddedBracket, "worker [ api2 ]", "api2"},
		{"bracketed duration in seconds", servicePatterns, "GET /orders 200 [0.011s]", ""},
		{"duration bracket before the service", servicePatterns, "[0.008s] [payments] handled", "payments"},
		{"milliseconds", anyBracket, "took [250ms]", ""},
		{"nanoseconds", anyBracket, "took [120ns]", ""},
		{"microseconds, ASCII u", anyBracket, "took [15us]", ""},
		{"microseconds, micro sign", anyBracket, "took [15µs]", ""},
		{"microseconds, Greek mu", anyBracket, "took [15μs]", ""},
		{"minutes", anyBracket, "uptime [5m]", ""},
		{"hours", anyBracket, "uptime [2h]", ""},
		{"days", anyBracket, "uptime [3d]", ""},
		{"compound duration", anyBracket, "uptime [1m30s]", ""},
		{"compound duration with fraction", anyBracket, "uptime [1h2m3.5s]", ""},
		{"bytes", anyBracket, "body [512B]", ""},
		{"lower-case kilobytes", anyBracket, "body [10kb]", ""},
		{"megabytes", anyBracket, "heap [256MB]", ""},
		{"gigabytes", anyBracket, "disk [2GB]", ""},
		{"terabytes", anyBracket, "disk [4TB]", ""},
		{"kibibytes", anyBracket, "body [64KiB]", ""},
		{"mebibytes", anyBracket, "heap [3MiB]", ""},
		{"gibibytes, mixed case", anyBracket, "heap [1.5gib]", ""},
		{"whole percentage skipped by the number check", anyBracket, "cpu [12%]", ""},
		{"fractional percentage skipped by the number check", anyBracket, "loss [0.5%]", ""},
		{"Kelvin sign is not a size unit", anyBracket, "body [10\u212Ab]", "10\u212Ab"},
		{"measurement falls through to the key", bracketThenKey, "[0.011s] service=order-service", "order-service"},
		{"name s3 kept", anyBracket, "[s3] put object", "s3"},
		{"name k8s kept", anyBracket, "[k8s] watch", "k8s"},
		{"name api-v2 kept", anyBracket, "[api-v2] ready", "api-v2"},
		{"name 2fa kept", anyBracket, "[2fa] code sent", "2fa"},
		{"name web-1 kept", anyBracket, "[web-1] ready", "web-1"},
		{"name v2 kept", anyBracket, "[v2] ready", "v2"},
		{"name log4j kept", anyBracket, "[log4j] config", "log4j"},
		{"name 5g-core kept", anyBracket, "[5g-core] attach", "5g-core"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, errs := NewServiceMatcher(tc.patterns)
			if len(errs) > 0 {
				t.Fatalf("patterns did not compile: %v", errs)
			}
			if got := m.Extract(tc.line); got != tc.want {
				t.Errorf("Extract(%q) = %q, want %q", tc.line, got, tc.want)
			}
		})
	}
}
