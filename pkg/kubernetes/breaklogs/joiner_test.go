package breaklogs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/redaction"
)

func TestIsErrorFollowsLevel(t *testing.T) {
	for text, want := range map[string]bool{
		`{"level":"error","msg":"x"}`:                      true,
		"E1121 08:44:15.976000 1 foo.go:12] boom":          true,
		"2026-11-21T08:44:15Z fatal out of memory":         true,
		"panic: runtime error: index out of range":         true,
		"WARN slow request":                                false,
		"an error later in the line":                       false,
		"I1121 08:44:15.976000 1 foo.go:12] error count=0": false,
		"": false,
	} {
		if got := IsError(text); got != want {
			t.Errorf("IsError(%q) = %v, want %v (Level %q)", text, got, want, Level(text))
		}
	}
}

func javaTrace(frames int) []string {
	lines := []string{
		"2026-11-21 08:44:20,879 ERROR [main] c.e.OrderService - order failed",
		"java.lang.IllegalStateException: order 42 has no lines",
	}
	for index := range frames {
		lines = append(lines, fmt.Sprintf("\tat com.example.orders.Step%d.run(Step%d.java:%d)", index, index, 10+index))
	}
	return append(lines,
		"Caused by: java.sql.SQLException: connection reset",
		"\tat org.postgresql.core.PGStream.receive(PGStream.java:120)",
		"\t... 38 more",
	)
}

func TestJoinLinesFoldsStackTraces(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		// want is the line count of each joined entry.
		want []int
		// heads are the first lines of each entry.
		heads []string
	}{
		{
			name:  "a 40-frame Java trace with a cause",
			lines: append(javaTrace(40), "2026-11-21 08:44:21,001 INFO [main] c.e.OrderService - next order"),
			want:  []int{45, 1},
			heads: []string{"2026-11-21 08:44:20,879 ERROR [main] c.e.OrderService - order failed", "2026-11-21 08:44:21,001 INFO [main] c.e.OrderService - next order"},
		},
		{
			name: "Java frames written at the margin",
			lines: []string{
				"ERROR request failed",
				"at com.example.Api.handle(Api.java:88)",
				"at java.base/java.lang.Thread.run(Thread.java:833)",
				"at jdk.internal.reflect.NativeMethodAccessorImpl.invoke0(Native Method)",
				"... 3 more",
				"INFO recovered",
			},
			want: []int{5, 1},
		},
		{
			name: "JavaScript frames",
			lines: []string{
				"TypeError: Cannot read properties of undefined (reading 'id')",
				"    at Object.handler (/app/src/index.js:10:15)",
				"    at async Promise.all (index 0)",
				"at /app/node_modules/express/lib/router.js:284:7",
				"listening on 8080",
			},
			want: []int{4, 1},
		},
		{
			name: "a Python traceback with a chained cause",
			lines: []string{
				"2026-11-21 08:44:15,976 - worker - ERROR - task failed",
				"Traceback (most recent call last):",
				`  File "/app/worker.py", line 12, in run`,
				"    result = compute(payload)",
				`  File "/app/compute.py", line 4, in compute`,
				"    return payload['value'] / 0",
				"KeyError: 'value'",
				"",
				"During handling of the above exception, another exception occurred:",
				"",
				"Traceback (most recent call last):",
				`  File "/app/worker.py", line 14, in run`,
				"    raise TaskError('compute failed')",
				"worker.TaskError: compute failed",
				"2026-11-21 08:44:16,002 - worker - INFO - next task",
			},
			want:  []int{14, 1},
			heads: []string{"2026-11-21 08:44:15,976 - worker - ERROR - task failed", "2026-11-21 08:44:16,002 - worker - INFO - next task"},
		},
		{
			name: "a Python traceback whose source line starts with a level word",
			lines: []string{
				"ERROR worker failed",
				"Traceback (most recent call last):",
				`  File "/app/stats.py", line 7, in mean`,
				"    error = total / count",
				"ZeroDivisionError: division by zero",
			},
			want: []int{5},
		},
		{
			name: "a Go panic",
			lines: []string{
				"level=info msg=\"serving\"",
				"panic: runtime error: invalid memory address or nil pointer dereference",
				"[signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x4a2b1c]",
				"",
				"goroutine 1 [running]:",
				"main.(*Server).handle(0x0, 0xc000123456)",
				"\t/app/server.go:42 +0x1c",
				"main.main()",
				"\t/app/main.go:17 +0x25",
				"",
				"goroutine 18 [chan receive]:",
				"net/http.(*conn).serve(0xc0001a2000)",
				"\t/usr/local/go/src/net/http/server.go:2009 +0x5f4",
				"created by net/http.(*Server).Serve in goroutine 1",
				"\t/usr/local/go/src/net/http/server.go:3086 +0x5cb",
				"exit status 2",
				"level=info msg=\"restarted\"",
			},
			want:  []int{1, 15, 1},
			heads: []string{`level=info msg="serving"`, "panic: runtime error: invalid memory address or nil pointer dereference", `level=info msg="restarted"`},
		},
		{
			name: "text that only looks like a frame",
			lines: []string{
				"ERROR replica check failed",
				"at least one replica is unavailable (2/3 ready)",
				"at 10:42 the job restarted",
				"Caused by an operator, see the runbook",
				"goroutine count is 42",
				"main.go(42) looked fine",
				"... and more to come",
				"Traceback written to /tmp/trace.txt",
				"KeyError: 'value'",
			},
			want: []int{1, 1, 1, 1, 1, 1, 1, 1, 1},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			entries := JoinLines(test.lines)
			counts := make([]int, len(entries))
			for index, entry := range entries {
				counts[index] = entry.Lines
				if entry.Truncated {
					t.Errorf("entry %d truncated", index)
				}
				if got := strings.Count(entry.Text, "\n") + 1; got != entry.Lines {
					t.Errorf("entry %d reports %d lines and holds %d", index, entry.Lines, got)
				}
			}
			if fmt.Sprint(counts) != fmt.Sprint(test.want) {
				t.Fatalf("entry line counts = %v, want %v\n%+v", counts, test.want, entries)
			}
			for index, head := range test.heads {
				if first, _, _ := strings.Cut(entries[index].Text, "\n"); first != head {
					t.Fatalf("entry %d starts %q, want %q", index, first, head)
				}
			}
		})
	}
}

func TestJoinerBoundsAnEntry(t *testing.T) {
	t.Run("at most 64 lines", func(t *testing.T) {
		entries := JoinLines(append(javaTrace(200), "INFO next"))
		if len(entries) != 2 || entries[0].Lines != MaxJoinedLines || !entries[0].Truncated || entries[1].Text != "INFO next" {
			t.Fatalf("entries = %d, first has %d lines truncated=%v", len(entries), entries[0].Lines, entries[0].Truncated)
		}
	})
	t.Run("at most 16 KiB", func(t *testing.T) {
		lines := []string{"ERROR big"}
		for range 40 {
			lines = append(lines, "\tat "+strings.Repeat("x", 1000)+".run(X.java:1)")
		}
		entries := JoinLines(lines)
		if len(entries) != 1 || len(entries[0].Text) > MaxJoinedBytes || !entries[0].Truncated {
			t.Fatalf("entry is %d bytes, truncated=%v", len(entries[0].Text), entries[0].Truncated)
		}
	})
	t.Run("a first line over 16 KiB is cut", func(t *testing.T) {
		entries := JoinLines([]string{strings.Repeat("é", MaxJoinedBytes)})
		if len(entries) != 1 || len(entries[0].Text) > MaxJoinedBytes || !entries[0].Truncated || !strings.HasSuffix(entries[0].Text, "é") {
			t.Fatalf("entry is %d bytes, truncated=%v", len(entries[0].Text), entries[0].Truncated)
		}
	})
}

func TestJoinerStreamsEntriesAsTheyComplete(t *testing.T) {
	var joiner Joiner
	if _, ok := joiner.Flush(); ok {
		t.Fatal("an empty joiner flushed an entry")
	}
	if _, ok := joiner.Add("ERROR first\n"); ok {
		t.Fatal("the first line completed an entry")
	}
	if _, ok := joiner.Add("\tat a.B.c(B.java:1)\r\n"); ok {
		t.Fatal("a frame completed an entry")
	}
	entry, ok := joiner.Add("INFO second")
	if !ok || entry.Text != "ERROR first\n\tat a.B.c(B.java:1)" || entry.Lines != 2 {
		t.Fatalf("entry = %+v, %v", entry, ok)
	}
	last, ok := joiner.Flush()
	if !ok || last.Text != "INFO second" {
		t.Fatalf("last = %+v, %v", last, ok)
	}
	if _, ok := joiner.Flush(); ok {
		t.Fatal("a second flush returned an entry")
	}
	if _, ok := joiner.Add("  indented first line"); ok {
		t.Fatal("an indented first line completed an entry")
	}
	if first, _ := joiner.Flush(); first.Text != "  indented first line" {
		t.Fatalf("an indented first line = %q", first.Text)
	}
}

// The start of a trace folds only into an error line or an open trace; after
// an info line it starts its own entry, and a level padded with a space is a
// new entry, not an indented frame.
func TestJoinerDoesNotFoldATraceIntoAnInfoLine(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		want  []int
		heads []string
	}{
		{
			name: "an uncaught Python exception after an info line",
			lines: []string{
				"2026-11-21 08:44:15,976 - worker - INFO - task started",
				"Traceback (most recent call last):",
				`  File "/app/worker.py", line 12, in run`,
				"ZeroDivisionError: division by zero",
			},
			want:  []int{1, 3},
			heads: []string{"2026-11-21 08:44:15,976 - worker - INFO - task started", "Traceback (most recent call last):"},
		},
		{
			name: "a Java printStackTrace after an info line",
			lines: []string{
				"INFO request received",
				"java.net.ConnectException: Connection refused",
				"\tat java.base/sun.nio.ch.Net.connect0(Native Method)",
				"\tat java.base/sun.nio.ch.Net.connect(Net.java:579)",
				"Caused by: java.io.IOException: reset",
			},
			want:  []int{1, 4},
			heads: []string{"INFO request received", "java.net.ConnectException: Connection refused"},
		},
		{
			name: "log4j levels padded to five characters",
			lines: []string{
				"ERROR [main] - payment failed",
				"java.lang.IllegalStateException: no card",
				"\tat com.example.Pay.run(Pay.java:9)",
				" INFO [main] - next request",
				" WARN [main] - slow",
				"DEBUG [main] - detail",
			},
			want:  []int{3, 1, 1, 1},
			heads: []string{"ERROR [main] - payment failed", " INFO [main] - next request", " WARN [main] - slow", "DEBUG [main] - detail"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			entries := JoinLines(test.lines)
			counts := make([]int, len(entries))
			for index, entry := range entries {
				counts[index] = entry.Lines
			}
			if fmt.Sprint(counts) != fmt.Sprint(test.want) {
				t.Fatalf("entry line counts = %v, want %v\n%+v", counts, test.want, entries)
			}
			for index, head := range test.heads {
				if first, _, _ := strings.Cut(entries[index].Text, "\n"); first != head {
					t.Fatalf("entry %d starts %q, want %q", index, first, head)
				}
			}
		})
	}
}

func TestPaddedLevelNeedsASeparator(t *testing.T) {
	for text, want := range map[string]bool{
		"INFO [main] - next":  true,
		"WARN: slow":          true,
		"[ERROR] failed":      true,
		"error = total / one": false,
		"error.go:12 failed":  false,
		"errors were counted": false,
	} {
		if got := paddedLevel(text); got != want {
			t.Errorf("paddedLevel(%q) = %v, want %v", text, got, want)
		}
	}
	entries := JoinLines([]string{"INFO config loaded", "    error = 1", "    warn: true"})
	if len(entries) != 2 || entries[0].Lines != 2 {
		t.Fatalf("entries = %+v", entries)
	}
}

// printedKey is a PEM private key as a program prints it: its lines, and
// the base64 body lines among them.
type printedKey struct {
	name        string
	lines, body []string
}

// printedKeys builds an EC P-256 PKCS#8 key, an RSA 2048 PKCS#1 key and an
// OpenSSH key, whose body is wrapped at 70 characters.
func printedKeys(t *testing.T) []printedKey {
	t.Helper()
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaDER := x509.MarshalPKCS1PrivateKey(rsaKey)
	split := func(name, kind string, body []string) printedKey {
		lines := append([]string{"-----BEGIN " + kind + "-----"}, body...)
		return printedKey{name: name, lines: append(lines, "-----END "+kind+"-----"), body: body}
	}
	pemBody := func(kind string, der []byte) []string {
		lines := strings.Split(strings.TrimSuffix(string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})), "\n"), "\n")
		return lines[1 : len(lines)-1]
	}
	var openSSH []string
	for text := base64.StdEncoding.EncodeToString(append(ecDER, rsaDER[:280]...)); text != ""; {
		width := min(70, len(text))
		openSSH, text = append(openSSH, text[:width]), text[width:]
	}
	return []printedKey{
		split("EC P-256 PKCS#8", "PRIVATE KEY", pemBody("PRIVATE KEY", ecDER)),
		split("RSA 2048", "RSA PRIVATE KEY", pemBody("RSA PRIVATE KEY", rsaDER)),
		split("OpenSSH", "OPENSSH PRIVATE KEY", openSSH),
	}
}

// keyLeak returns the first piece of body found in text: 12 characters in a
// row of a body line, or a whole shorter line standing on a line of its own.
func keyLeak(text string, body []string) string {
	for _, line := range body {
		if len(line) < 12 {
			for _, own := range strings.Split(text, "\n") {
				if strings.TrimSpace(own) == line {
					return line
				}
			}
			continue
		}
		for start := 0; start+12 <= len(line); start++ {
			if strings.Contains(text, line[start:start+12]) {
				return line[start : start+12]
			}
		}
	}
	return ""
}

// TestJoinerDropsPrivateKeyLines scrubs each line as the log reads do, joins
// the lines and scrubs each joined entry again. A key printed under an error
// line, indented or not, with LF or CRLF line ends, leaves no body byte in
// the joined entry, before or after the second scrub, and the lines after
// the key still form their own entries.
func TestJoinerDropsPrivateKeyLines(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, key := range printedKeys(t) {
		for _, indent := range []string{"  ", "\t", ""} {
			for _, eol := range []string{"", "\r"} {
				lines := []string{"ERROR failed to load TLS config:" + eol}
				for _, line := range key.lines {
					lines = append(lines, redactor.Scrub(indent+line)+eol)
				}
				lines = append(lines, "INFO retrying"+eol)
				entries := JoinLines(lines)
				var texts []string
				for _, entry := range entries {
					if leak := keyLeak(entry.Text, key.body); leak != "" {
						t.Errorf("%s indent=%q eol=%q: joined entry %q keeps %q of the key body", key.name, indent, eol, entry.Text, leak)
					}
					scrubbed := redactor.Scrub(entry.Text)
					if leak := keyLeak(scrubbed, key.body); leak != "" {
						t.Errorf("%s indent=%q eol=%q: scrubbed entry %q keeps %q of the key body", key.name, indent, eol, scrubbed, leak)
					}
					texts = append(texts, scrubbed)
				}
				want := []string{"ERROR failed to load TLS config:\n" + indent + redaction.PrivateKeyMarker, "INFO retrying"}
				if indent == "" {
					// A BEGIN line at the margin starts an entry of its own.
					want = []string{"ERROR failed to load TLS config:", redaction.PrivateKeyMarker, "INFO retrying"}
				}
				if fmt.Sprint(texts) != fmt.Sprint(want) {
					t.Errorf("%s indent=%q eol=%q: entries = %q, want %q", key.name, indent, eol, texts, want)
				}
				if first := entries[0]; !IsError(first.Text) || first.Truncated {
					t.Errorf("%s indent=%q eol=%q: first entry = %+v, want an error entry, not truncated", key.name, indent, eol, first)
				}
			}
		}
	}
}

// TestJoinerDropsPrivateKeyLinesInATraceback covers a key printed in the
// exception line of a Python traceback, its body at the margin after it.
func TestJoinerDropsPrivateKeyLinesInATraceback(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	key := printedKeys(t)[0]
	lines := []string{
		"Traceback (most recent call last):",
		`  File "/app/tls.py", line 8, in load`,
		"    return parse(text)",
		"ValueError: bad key " + key.lines[0],
	}
	lines = append(lines, key.lines[1:]...)
	lines = append(lines, "", "INFO retrying")
	var texts []string
	for _, entry := range JoinLines(scrubEach(redactor, lines)) {
		if leak := keyLeak(entry.Text, key.body); leak != "" {
			t.Errorf("joined entry %q keeps %q of the key body", entry.Text, leak)
		}
		texts = append(texts, entry.Text)
	}
	want := []string{
		"Traceback (most recent call last):\n  File \"/app/tls.py\", line 8, in load\n    return parse(text)\nValueError: bad key " + redaction.PrivateKeyMarker,
		"INFO retrying",
	}
	if fmt.Sprint(texts) != fmt.Sprint(want) {
		t.Errorf("entries = %q, want %q", texts, want)
	}
}

// TestJoinerKeepsBase64LinesOutsideAKey: a trace that holds a 64-character
// base64 or hex line, with no key before it, is joined as it always was.
func TestJoinerKeepsBase64LinesOutsideAKey(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	lines := []string{
		"ERROR upload failed",
		"  MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj",
		"\tat com.example.Upload.run(Upload.java:41)",
		"  " + strings.Repeat("0123456789abcdef", 4),
		"MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj",
	}
	var texts []string
	for _, entry := range JoinLines(scrubEach(redactor, lines)) {
		texts = append(texts, redactor.Scrub(entry.Text))
	}
	want := []string{strings.Join(lines[:4], "\n"), lines[4]}
	if fmt.Sprint(texts) != fmt.Sprint(want) {
		t.Errorf("entries = %q, want %q", texts, want)
	}
}

func scrubEach(redactor *redaction.Redactor, lines []string) []string {
	scrubbed := make([]string, len(lines))
	for index, line := range lines {
		scrubbed[index] = redactor.Scrub(line)
	}
	return scrubbed
}

// wrappedKey prints a fresh EC P-256 PKCS#8 key with its body wrapped at
// width, or on one line when width is 0.
func wrappedKey(t *testing.T, width int) printedKey {
	t.Helper()
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	var body []string
	for text := base64.StdEncoding.EncodeToString(der); text != ""; {
		cut := len(text)
		if width > 0 {
			cut = min(width, cut)
		}
		body, text = append(body, text[:cut]), text[cut:]
	}
	lines := append([]string{"-----BEGIN " + "PRIVATE KEY-----"}, body...)
	return printedKey{name: fmt.Sprintf("width %d", width), lines: append(lines, "-----END PRIVATE KEY-----"), body: body}
}

// TestJoinerDropsKeyBodyWrappedAtAnyWidth covers keys wrapped at 60, 72 and
// 80 characters and a key whose whole body is one line: no body byte is
// left in the joined entries, before or after their second scrub.
func TestJoinerDropsKeyBodyWrappedAtAnyWidth(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, width := range []int{60, 72, 80, 0} {
		key := wrappedKey(t, width)
		for _, indent := range []string{"  ", "\t", ""} {
			lines := []string{"ERROR failed to load TLS config:"}
			for _, line := range key.lines {
				lines = append(lines, redactor.Scrub(indent+line))
			}
			lines = append(lines, "INFO retrying")
			var texts []string
			for _, entry := range JoinLines(lines) {
				scrubbed := redactor.Scrub(entry.Text)
				for _, text := range []string{entry.Text, scrubbed} {
					if leak := keyLeak(text, key.body); leak != "" {
						t.Errorf("%s indent=%q: entry %q keeps %q of the key body", key.name, indent, text, leak)
					}
				}
				texts = append(texts, scrubbed)
			}
			want := []string{"ERROR failed to load TLS config:\n" + indent + redaction.PrivateKeyMarker, "INFO retrying"}
			if indent == "" {
				want = []string{"ERROR failed to load TLS config:", redaction.PrivateKeyMarker, "INFO retrying"}
			}
			if fmt.Sprint(texts) != fmt.Sprint(want) {
				t.Errorf("%s indent=%q: entries = %q, want %q", key.name, indent, texts, want)
			}
		}
	}
}

// keyLinePrefixes are the log prefixes a logger writes before each line of
// a key it logs one entry per line.
var keyLinePrefixes = []string{
	"INFO ",
	"2026-12-16T10:00:00.123Z INFO ",
	"[2026-12-16 10:00:00,123] [ERROR] tls: ",
	"2026-12-16 10:00:00,123 - app.tls - ERROR - ",
	"E1216 10:00:00.123456       1 tls.go:42] ",
}

// TestJoinerDropsPrefixedKeyLines covers a key logged one entry per line,
// each line behind the logger's prefix: the BEGIN entry keeps the marker,
// the body and END entries are dropped, and the next normal entry is kept.
func TestJoinerDropsPrefixedKeyLines(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	keys := append(printedKeys(t), wrappedKey(t, 72))
	for _, key := range keys {
		for _, prefix := range keyLinePrefixes {
			var lines []string
			for _, line := range key.lines {
				lines = append(lines, redactor.Scrub(prefix+line))
			}
			lines = append(lines, prefix+"retrying the handshake in 5s")
			var texts []string
			for _, entry := range JoinLines(lines) {
				if leak := keyLeak(redactor.Scrub(entry.Text), key.body); leak != "" {
					t.Errorf("%s prefix=%q: entry %q keeps %q of the key body", key.name, prefix, entry.Text, leak)
				}
				texts = append(texts, entry.Text)
			}
			want := []string{prefix + redaction.PrivateKeyMarker, prefix + "retrying the handshake in 5s"}
			if fmt.Sprint(texts) != fmt.Sprint(want) {
				t.Errorf("%s prefix=%q: entries = %q, want %q", key.name, prefix, texts, want)
			}
		}
	}
	// A message whose words are not a log prefix is kept, even when its
	// last word is base64 and it follows a key.
	lines := []string{"INFO " + redaction.PrivateKeyMarker, "INFO loaded token MIIEvQIBADANBgkqhkiG9w0BAQEF"}
	if entries := JoinLines(lines); len(entries) != 2 || entries[1].Text != lines[1] {
		t.Errorf("entries = %+v, want the message after the key kept", entries)
	}
}

// TestJoinerDropsKeyBodyAcrossFlush: a reader that flushes the open entry
// while a key is printed, as a drain at the end of a delivery does, still
// drops the key lines that arrive after the flush, plain or behind a log
// prefix, and the next normal entry closes the key.
func TestJoinerDropsKeyBodyAcrossFlush(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	key := printedKeys(t)[1]
	for _, prefix := range []string{"  ", "", "2026-12-16T10:00:00.123Z INFO "} {
		var joiner Joiner
		var texts []string
		add := func(line string) {
			if entry, ok := joiner.Add(redactor.Scrub(line)); ok {
				texts = append(texts, entry.Text)
			}
		}
		add("ERROR failed to load TLS config:")
		for _, line := range key.lines[:3] {
			add(prefix + line)
		}
		if entry, ok := joiner.Flush(); ok {
			texts = append(texts, entry.Text)
		}
		for _, line := range key.lines[3:] {
			add(prefix + line)
		}
		add("INFO retrying")
		if entry, ok := joiner.Flush(); ok {
			texts = append(texts, entry.Text)
		}
		for _, text := range texts {
			if leak := keyLeak(redactor.Scrub(text), key.body); leak != "" {
				t.Errorf("prefix=%q: entry %q keeps %q of the key body", prefix, text, leak)
			}
		}
		if last := texts[len(texts)-1]; last != "INFO retrying" {
			t.Errorf("prefix=%q: entries = %q, want the normal entry after the key last and kept", prefix, texts)
		}
	}
}

// TestPrivateKeyResidualsNotCovered names the key shape the redaction does
// not cover.
func TestPrivateKeyResidualsNotCovered(t *testing.T) {
	t.Run("bare key body logged one entry per line", func(t *testing.T) {
		t.Skip("known not covered: with no BEGIN line and one body line per entry, no entry holds two body lines to recognise")
	})
}

// joinScrubbed scrubs each line, joins the lines and scrubs each joined
// entry, as the log reads and the learning worker do, and returns the
// entries.
func joinScrubbed(redactor *redaction.Redactor, lines []string) []string {
	var texts []string
	for _, entry := range JoinLines(scrubEach(redactor, lines)) {
		texts = append(texts, redactor.Scrub(entry.Text))
	}
	return texts
}

// structuredKeyLines wrap each line of a key the way a structured logger
// writes one entry per line.
var structuredKeyLines = []struct {
	name string
	wrap func(string) string
}{
	{"JSON", func(line string) string { return `{"level":"info","ts":"2026-12-16T10:00:00Z","msg":"` + line + `"}` }},
	{"JSON with line break", func(line string) string {
		return `{"time":"2026-12-16T10:00:00Z","message":"` + line + `\n","level":"INFO"}`
	}},
	{"logfmt", func(line string) string { return "time=2026-12-16T10:00:00Z level=info msg=" + line }},
	{"logfmt quoted", func(line string) string { return `time=2026-12-16T10:00:00Z level=info msg="` + line + `"` }},
	{"Python", func(line string) string { return "INFO:root:" + line }},
	{"time of day and logger", func(line string) string { return "10:00:00 INFO  tls  " + line }},
}

// TestJoinerDropsStructuredKeyLines covers a key logged one entry per line
// by a JSON, logfmt or Python logger, or behind a time of day and a logger
// name: no body line is kept and the next normal entry is.
func TestJoinerDropsStructuredKeyLines(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, key := range append(printedKeys(t), wrappedKey(t, 72)) {
		for _, format := range structuredKeyLines {
			var lines []string
			for _, line := range key.lines {
				lines = append(lines, format.wrap(line))
			}
			next := format.wrap("retrying the handshake in 5s")
			texts := joinScrubbed(redactor, append(lines, next))
			for _, text := range texts {
				if leak := keyLeak(text, key.body); leak != "" {
					t.Errorf("%s %s: entry %q keeps %q of the key body", key.name, format.name, text, leak)
				}
			}
			if len(texts) == 0 || texts[len(texts)-1] != next {
				t.Errorf("%s %s: entries = %q, want the next normal entry last and kept", key.name, format.name, texts)
			}
		}
	}
	// A message that is not a key line after a key is kept.
	lines := []string{`{"msg":"` + redaction.PrivateKeyMarker + `"}`, `{"msg":"loaded token MIIEvQIBADANBgkqhkiG9w0BAQEF"}`}
	if entries := JoinLines(lines); len(entries) != 2 || entries[1].Text != lines[1] {
		t.Errorf("entries = %+v, want the message after the key kept", entries)
	}
}

// TestJoinerDropsKeyLinesBetweenOtherLines: lines another goroutine writes
// between a key's lines do not end the key, at the margin, under an error
// line or behind a log prefix; they are kept as entries of their own.
func TestJoinerDropsKeyLinesBetweenOtherLines(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	key := printedKeys(t)[1]
	other := "INFO GET /healthz 200"
	for _, prefix := range []string{"", "2026-12-16T10:00:00.123Z INFO "} {
		lines := []string{"ERROR failed to load TLS config:"}
		for index, line := range key.lines {
			lines = append(lines, prefix+line)
			if index%3 == 2 {
				lines = append(lines, other)
			}
		}
		lines = append(lines, "INFO retrying")
		kept := 0
		for _, text := range joinScrubbed(redactor, lines) {
			if leak := keyLeak(text, key.body); leak != "" {
				t.Errorf("prefix=%q: entry %q keeps %q of the key body", prefix, text, leak)
			}
			if text == other {
				kept++
			}
		}
		if want := strings.Count(strings.Join(lines, "\n"), other); kept != want {
			t.Errorf("prefix=%q: %d of the %d other lines kept as entries", prefix, kept, want)
		}
	}
}

// TestJoinerClosesKeyAfterOtherLines: three other lines in a row leave a key
// open, the fourth closes it, so a base64 line after them is kept.
func TestJoinerClosesKeyAfterOtherLines(t *testing.T) {
	key := printedKeys(t)[0]
	for gap, wantKept := range map[int]bool{3: false, 4: true} {
		lines := []string{redaction.PrivateKeyMarker, key.body[0]}
		for index := range gap {
			lines = append(lines, fmt.Sprintf("INFO request %d done", index))
		}
		lines = append(lines, key.body[1])
		kept := false
		for _, entry := range JoinLines(lines) {
			kept = kept || entry.Text == key.body[1]
		}
		if kept != wantKept {
			t.Errorf("gap=%d: body line kept=%v, want %v", gap, kept, wantKept)
		}
	}
	// A key whose END line came is closed: a base64 line right after it is
	// kept.
	lines := []string{redaction.PrivateKeyMarker, key.body[0], redaction.PrivateKeyMarker, "INFO request done", key.body[1]}
	if entries := JoinLines(lines); entries[len(entries)-1].Text != key.body[1] {
		t.Errorf("entries = %+v, want the base64 line after the END line kept", entries)
	}
}

// TestJoinerDropsPGPKeyWithArmorHeaders covers a PGP private key with the
// Version header BouncyCastle writes and the blank line after it, logged one
// entry per line, plain or behind a log prefix.
func TestJoinerDropsPGPKeyWithArmorHeaders(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	data := make([]byte, 400)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	var body []string
	for text := base64.StdEncoding.EncodeToString(data); text != ""; {
		cut := min(64, len(text))
		body, text = append(body, text[:cut]), text[cut:]
	}
	key := append([]string{"-----BEGIN PGP PRIVATE KEY BLOCK-----", "Version: BCPG v1.70", ""}, body...)
	key = append(key, "=Xq1T", "-----END PGP PRIVATE KEY BLOCK-----")
	for _, prefix := range []string{"", "  ", "2026-12-16T10:00:00.123Z INFO "} {
		lines := []string{"ERROR failed to import the signing key:"}
		for _, line := range key {
			lines = append(lines, prefix+line)
		}
		lines = append(lines, "INFO retrying")
		texts := joinScrubbed(redactor, lines)
		for _, text := range texts {
			if leak := keyLeak(text, body); leak != "" {
				t.Errorf("prefix=%q: entry %q keeps %q of the key body", prefix, text, leak)
			}
		}
		if texts[len(texts)-1] != "INFO retrying" {
			t.Errorf("prefix=%q: entries = %q, want the normal entry last", prefix, texts)
		}
	}
}

// TestJoinerDropsWrappedBase64KeyInSecretYAML covers a Secret dumped as YAML
// whose tls.key holds a whole PEM key encoded in base64 and wrapped at 76:
// nothing of the encoded key is kept and the certificate next to it is.
func TestJoinerDropsWrappedBase64KeyInSecretYAML(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	key := printedKeys(t)[1]
	encoded := base64.StdEncoding.EncodeToString([]byte(strings.Join(key.lines, "\n") + "\n"))
	var wrapped []string
	for text := encoded; text != ""; {
		cut := min(76, len(text))
		wrapped, text = append(wrapped, text[:cut]), text[cut:]
	}
	certificate := "  ca.crt: " + base64.StdEncoding.EncodeToString([]byte("-----BEGIN CERTIFICATE-----\nMIIBszCCAVmgAwIBAgIBATAKBggqhkjOPQQDAjAZ\n-----END CERTIFICATE-----\n"))
	lines := []string{"ERROR invalid secret default/web-tls:", "data:", "  tls.key: |"}
	for _, line := range wrapped {
		lines = append(lines, "    "+line)
	}
	lines = append(lines, certificate, "INFO retrying")
	texts := joinScrubbed(redactor, lines)
	for _, text := range texts {
		// The first line starts as every encoded PEM block does.
		if leak := keyLeak(text, append([]string{wrapped[0][len("LS0tLS1CRUdJTi"):]}, wrapped[1:]...)); leak != "" {
			t.Errorf("entry %q keeps %q of the encoded key", text, leak)
		}
	}
	if joined := strings.Join(texts, "\n"); !strings.Contains(joined, certificate) {
		t.Errorf("entries = %q, want the certificate kept", texts)
	}
}

// TestJoinerDropsBase64KeyWhoseEncodedBeginLineIsWrapped encodes in base64 a
// PEM file with text before its key (a comment of any length, a certificate
// chain, the Bag Attributes openssl pkcs12 writes), wraps it at 64 or 76 and
// logs each wrapped line on its own. The prefix lengths put the line break
// inside the encoded "-----BEGIN ", inside the label and after it, at each
// of the three alignments. Each line is scrubbed, the lines are joined and
// each entry is scrubbed again: no piece of the encoded key is kept, and the
// line logged after it is an entry of its own.
func TestJoinerDropsBase64KeyWhoseEncodedBeginLineIsWrapped(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	keys := printedKeys(t)
	chain := strings.Join(certificateChain(t), "\n") + "\n"
	prefixes := map[string]func(int) string{
		"comment": func(n int) string { return "#" + strings.Repeat("x", n) + "\n" },
		"chain":   func(n int) string { return chain + strings.Repeat("x", n) + "\n" },
		"bag attrs": func(n int) string {
			return "Bag Attributes\n    localKeyID: " + strings.Repeat("A", n) + "\nKey Attributes: <No Attributes>\n"
		},
	}
	encodings := map[string]*base64.Encoding{"std": base64.StdEncoding, "url": base64.URLEncoding}
	for _, key := range keys {
		file := strings.Join(key.lines, "\n") + "\n"
		for prefixName, prefix := range prefixes {
			for encodingName, encoding := range encodings {
				for _, width := range []int{64, 76} {
					for n := 0; n < 48; n++ {
						head := prefix(n)
						encoded := encoding.EncodeToString([]byte(head + file))
						// The key's body is encoded from the first group
						// after its BEGIN line; the BEGIN line encodes the
						// same text as in any other key.
						keyAt := (len(head) + len(key.lines[0]) + 1 + 2) / 3 * 4
						var lines, region []string
						for at := 0; at < len(encoded); at += width {
							piece := encoded[at:min(at+width, len(encoded))]
							lines = append(lines, piece)
							if end := at + len(piece); end > keyAt {
								region = append(region, encoded[max(at, keyAt):end])
							}
						}
						lines = append(lines, "INFO retrying in 5s")
						texts := joinScrubbed(redactor, lines)
						name := fmt.Sprintf("%s %s %s w%d n=%d", key.name, prefixName, encodingName, width, n)
						for _, text := range texts {
							if leak := encodedKeyLeak(text, region, encoded[:keyAt]); leak != "" {
								t.Fatalf("%s: entry %q keeps %q of the encoded key", name, text, leak)
							}
						}
						// The line where the encoded BEGIN line starts
						// becomes the marker too.
						beginLine := lines[len(head)/3*4/width]
						for _, text := range texts {
							for _, own := range strings.Split(text, "\n") {
								if own == beginLine {
									t.Fatalf("%s: entries = %q keep the line where the key's encoding starts", name, texts)
								}
							}
						}
						if !strings.Contains(strings.Join(texts, "\n"), redaction.PrivateKeyMarker) {
							t.Fatalf("%s: entries = %q, want the private key marker", name, texts)
						}
						if len(texts) == 0 || texts[len(texts)-1] != "INFO retrying in 5s" {
							t.Fatalf("%s: entries = %q, want the next entry last and kept", name, texts)
						}
					}
				}
			}
		}
	}
}

// encodedKeyLeak returns the first 12 characters in a row of a line of
// region that text holds, leaving out pieces the encoded text before the
// key holds too, as a certificate and a key of the same curve share.
func encodedKeyLeak(text string, region []string, before string) string {
	for _, line := range region {
		for start := 0; start+12 <= len(line); start++ {
			if piece := line[start : start+12]; strings.Contains(text, piece) && !strings.Contains(before, piece) {
				return piece
			}
		}
	}
	return ""
}

// TestJoinerKeepsBase64LinesThatEncodeNoKey: base64 lines in a row that
// encode a certificate after text, wrapped and logged one line at a time,
// are kept as written.
func TestJoinerKeepsBase64LinesThatEncodeNoKey(t *testing.T) {
	chain := strings.Join(certificateChain(t), "\n") + "\n"
	for n := 0; n < 48; n++ {
		encoded := base64.StdEncoding.EncodeToString([]byte("#" + strings.Repeat("x", n) + "\n" + chain))
		var lines []string
		for at := 0; at < len(encoded); at += 64 {
			lines = append(lines, encoded[at:min(at+64, len(encoded))])
		}
		var texts []string
		for _, entry := range JoinLines(lines) {
			texts = append(texts, entry.Text)
		}
		if strings.Join(texts, "\n") != strings.Join(lines, "\n") {
			t.Fatalf("n=%d: an encoded certificate was changed: %q", n, texts)
		}
	}
}

// TestJoinerDropsBase64KeyLoggedInStructuredMessages encodes in base64 a
// PEM key, alone or after a certificate chain, wraps it at 64 or 76 and logs
// each wrapped line as the message of a JSON line, of a JSON line with a
// field after the message, or of a quoted logfmt value. The encoded BEGIN
// line fits on one line, so its scrub leaves the marker before the closing
// quote: the key's lines after it are dropped all the same.
func TestJoinerDropsBase64KeyLoggedInStructuredMessages(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	chain := strings.Join(certificateChain(t), "\n") + "\n"
	shapes := map[string]func(string) string{
		"json":        func(line string) string { return `{"level":"info","msg":"` + line + `"}` },
		"json field":  func(line string) string { return `{"level":"info","msg":"` + line + `","ts":1}` },
		"logfmt":      func(line string) string { return `level=info msg="` + line + `" ts=1` },
		"logfmt last": func(line string) string { return `level=info msg="` + line + `"` },
	}
	for _, key := range printedKeys(t) {
		file := strings.Join(key.lines, "\n") + "\n"
		for headName, head := range map[string]string{"alone": "", "after chain": chain} {
			for _, width := range []int{64, 76} {
				encoded := base64.StdEncoding.EncodeToString([]byte(head + file))
				keyAt := (len(head) + len(key.lines[0]) + 1 + 2) / 3 * 4
				var pieces, region []string
				for at := 0; at < len(encoded); at += width {
					piece := encoded[at:min(at+width, len(encoded))]
					pieces = append(pieces, piece)
					if end := at + len(piece); end > keyAt {
						region = append(region, encoded[max(at, keyAt):end])
					}
				}
				for shapeName, shape := range shapes {
					name := fmt.Sprintf("%s %s %s w%d", key.name, headName, shapeName, width)
					// Keep only cases where the encoded BEGIN line sits on
					// one wrapped line.
					beginStart, beginEnd := len(head)/3*4, keyAt
					if beginStart/width != (beginEnd-1)/width {
						continue
					}
					var lines []string
					for _, piece := range pieces {
						lines = append(lines, shape(piece))
					}
					next := shape("retrying in 5s")
					lines = append(lines, next)
					texts := joinScrubbed(redactor, lines)
					for _, text := range texts {
						if leak := encodedKeyLeak(text, region, encoded[:keyAt]); leak != "" {
							t.Fatalf("%s: entry %q keeps %q of the encoded key", name, text, leak)
						}
					}
					if !strings.Contains(strings.Join(texts, "\n"), redaction.PrivateKeyMarker) {
						t.Fatalf("%s: entries = %q, want the private key marker", name, texts)
					}
					if len(texts) == 0 || texts[len(texts)-1] != next {
						t.Fatalf("%s: entries = %q, want the next entry last and kept", name, texts)
					}
				}
			}
		}
	}
}
