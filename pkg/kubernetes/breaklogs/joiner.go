package breaklogs

import (
	"strings"
	"unicode/utf8"

	"github.com/VersusControl/versus-incident/pkg/redaction"
)

// IsError reports whether Level reads text as an error line.
func IsError(text string) bool { return Level(text) == "error" }

const (
	// MaxJoinedLines is the most lines one joined entry keeps, its first
	// line included.
	MaxJoinedLines = 64
	// MaxJoinedBytes is the most bytes one joined entry keeps, the line
	// breaks between its lines included.
	MaxJoinedBytes = 16 << 10
)

// JoinedEntry is one log entry: a line and the stack-trace lines folded into
// it, joined by "\n".
type JoinedEntry struct {
	Text string
	// Lines counts the lines kept in Text.
	Lines int
	// Truncated is set when continuation lines were dropped, or the first
	// line cut, to stay within MaxJoinedLines and MaxJoinedBytes.
	Truncated bool
}

// traceState is what kind of multi-line trace the open entry is in, which
// decides the lines that continue it beyond the ones that always do.
type traceState int

const (
	traceNone traceState = iota
	// tracePython is inside a Python traceback, before its exception line.
	tracePython
	// tracePythonDone follows a traceback's exception line, where a chained
	// traceback may still follow.
	tracePythonDone
	// traceGo is inside a Go panic or goroutine dump.
	traceGo
)

// Joiner folds stack-trace continuation lines into the line before them, so a
// trace becomes one entry: indented lines, a Java exception line, "at …"
// frames, "Caused by:", "Suppressed:" and "... N more", a Python traceback through its exception
// line, and a Go panic with its goroutine headers and frames. Feed it lines in
// order with Add and call Flush at the end. The zero value is ready to use. It
// is not safe for concurrent use.
type Joiner struct {
	entry strings.Builder
	lines int
	open  bool
	cut   bool
	state traceState
	// headError is set when the entry's first line is an error line, and
	// traced once the entry has taken in a stack frame.
	headError bool
	traced    bool
	// inKey is set after a line that opens a PEM private key; key follows
	// the key's lines, which are dropped rather than joined. It outlives
	// Flush, so the rest of a key whose lines arrive after the entry was
	// flushed is still dropped.
	inKey bool
	key   redaction.PrivateKeyBody
	// keyGap counts the lines in a row, since the key's last line, that
	// were not part of it.
	keyGap int
	// encoded follows lines in a row that are base64 only, which a key's
	// PEM text encoded in base64 and logged one wrapped line at a time is.
	// lastStart is where the entry's last line starts in entry, and
	// lastEncoded is set when that line is the run's latest line.
	encoded     redaction.EncodedKeyStart
	lastStart   int
	lastEncoded bool
}

// maxKeyGap is how many lines in a row that are not part of an open key,
// such as another goroutine's lines written between the key's lines, leave
// it open. The line after them closes it.
const maxKeyGap = 3

// Add takes the next line. When the line starts a new entry, the entry before
// it is complete and returned with true.
func (joiner *Joiner) Add(line string) (JoinedEntry, bool) {
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	if joiner.inKey {
		before := joiner.key
		if joiner.key.Next(keyText(line)) {
			joiner.keyGap = 0
			joiner.encoded.Reset()
			return JoinedEntry{}, false
		}
		if joiner.keyGap < maxKeyGap {
			// Another line between the key's lines: it is kept and the key
			// stays open for the lines after it. A key whose END line came,
			// or whose body reached its most lines, takes no more lines.
			joiner.key = before
			joiner.keyGap++
		} else {
			joiner.inKey = false
		}
	}
	line, inRun, dropped := joiner.noteEncodedKey(line)
	if dropped {
		return JoinedEntry{}, false
	}
	if joiner.open && joiner.continues(line) {
		joiner.lastEncoded = joiner.append(line) && inRun
		joiner.noteKey(line)
		return JoinedEntry{}, false
	}
	previous, ok := joiner.Flush()
	joiner.start(line)
	joiner.lastEncoded = inRun
	joiner.noteKey(line)
	return previous, ok
}

// noteEncodedKey follows base64-only lines in a row. When, joined, they
// encode the BEGIN line of a private key, as a PEM file with text before
// its key does when it is encoded in base64 and each wrapped line is logged
// on its own, the encoding becomes the private key marker from the line
// where it starts, and the key's lines after it are dropped as the lines
// after a BEGIN line are. When the encoding starts on the entry's last line,
// that line becomes the marker and line is dropped; otherwise line becomes
// the marker. It returns the line to go on with, whether that line is in
// the run, and whether it was dropped.
func (joiner *Joiner) noteEncodedKey(line string) (string, bool, bool) {
	text := strings.TrimSpace(keyText(line))
	found, earlier := joiner.encoded.Next(text)
	if !found {
		return line, joiner.encoded.Lines() > 0, false
	}
	joiner.inKey, joiner.key, joiner.keyGap = true, redaction.PrivateKeyBody{}, 0
	if earlier && joiner.open && joiner.lastEncoded {
		entry := joiner.entry.String()
		last := entry[joiner.lastStart:]
		joiner.entry.Reset()
		joiner.entry.WriteString(entry[:joiner.lastStart])
		joiner.entry.WriteString(markEncoded(last))
		joiner.lastEncoded = false
		return line, false, true
	}
	return markEncoded(line), false, false
}

// markEncoded replaces the base64 text at the end of line, after any log
// prefix and indentation, with the private key marker, or the whole line
// when its base64 text is not at its end.
func markEncoded(line string) string {
	text := strings.TrimSpace(keyText(line))
	trimmed := strings.TrimRight(line, " \t")
	if text == "" || !strings.HasSuffix(trimmed, text) {
		return redaction.PrivateKeyMarker
	}
	return trimmed[:len(trimmed)-len(text)] + redaction.PrivateKeyMarker
}

// noteKey starts dropping lines after a line that opens a PEM private key,
// its BEGIN line or the marker that line became when it was scrubbed. The
// key's body lines, indented or not, and its END line belong to the entry
// but never reach its text, so no part of the key is kept even when the
// scrub of each line left the body lines alone. The line's message counts
// too: a marker inside a JSON or quoted logfmt message is followed by the
// closing quote or the next field, so it ends the message, not the line.
func (joiner *Joiner) noteKey(line string) {
	if redaction.OpensPrivateKey(line) || redaction.OpensPrivateKey(keyText(line)) {
		joiner.inKey, joiner.key, joiner.keyGap = true, redaction.PrivateKeyBody{}, 0
	}
}

// keyText is the part of line that may be a line of a private key: the
// last word of a line that starts with a log prefix, as a key logged one
// entry per line is ("2026-12-16T10:00:00Z INFO MIIEvQ…"), the message of a
// JSON or logfmt line or of a Python logging line ("INFO:root:MIIEvQ…"), or
// else the whole line.
func keyText(line string) string {
	if rest, ok := afterLogPrefix(line); ok {
		return rest
	}
	if message, ok := structuredMessage(line); ok {
		return message
	}
	return line
}

// messageKeys are the field names a structured logger writes its message
// under.
var messageKeys = []string{"msg", "message", "log"}

// structuredMessage returns the message of a JSON object line
// ({"level":"info","msg":"…"}), a logfmt line (level=info msg=… or
// msg="…") or a Python logging line (INFO:root:…).
func structuredMessage(line string) (string, bool) {
	text := strings.TrimSpace(line)
	if strings.HasPrefix(text, "{") {
		return jsonMessage(text)
	}
	if message, ok := logfmtMessage(text); ok {
		return message, true
	}
	return pythonMessage(text)
}

// jsonMessage returns the string under a message key of a JSON object line,
// without a trailing escaped line break.
func jsonMessage(text string) (string, bool) {
	for _, key := range messageKeys {
		at := strings.Index(text, `"`+key+`"`)
		if at < 0 {
			continue
		}
		rest := strings.TrimLeft(text[at+len(key)+2:], " \t")
		rest, ok := strings.CutPrefix(rest, ":")
		if !ok {
			continue
		}
		rest, ok = strings.CutPrefix(strings.TrimLeft(rest, " \t"), `"`)
		if !ok {
			continue
		}
		message, _, _ := strings.Cut(rest, `"`)
		message = strings.TrimSuffix(message, `\n`)
		return strings.TrimSuffix(message, `\r`), true
	}
	return "", false
}

// logfmtMessage returns the value of a msg= or message= pair, quoted or
// not.
func logfmtMessage(text string) (string, bool) {
	for _, key := range messageKeys[:2] {
		at := strings.Index(text, key+"=")
		for at > 0 && text[at-1] != ' ' {
			next := strings.Index(text[at+1:], key+"=")
			if next < 0 {
				at = -1
				break
			}
			at += 1 + next
		}
		if at < 0 {
			continue
		}
		rest := text[at+len(key)+1:]
		if quoted, ok := strings.CutPrefix(rest, `"`); ok {
			message, _, _ := strings.Cut(quoted, `"`)
			return message, true
		}
		message, _, _ := strings.Cut(rest, " ")
		return message, true
	}
	return "", false
}

// pythonMessage returns the message of a line in Python logging's default
// format, LEVEL:logger:message.
func pythonMessage(text string) (string, bool) {
	level, rest, ok := strings.Cut(text, ":")
	if !ok {
		return "", false
	}
	switch level {
	case "DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL":
	default:
		return "", false
	}
	name, message, ok := strings.Cut(rest, ":")
	if !ok || name == "" || strings.ContainsAny(name, " \t") {
		return "", false
	}
	return message, true
}

// maxPrefixWords bounds the words between a log prefix's timestamp or level
// and the last word of the line, as a logger name, a thread and separators.
const maxPrefixWords = 6

// afterLogPrefix returns the last word of line when the words before it are
// a log prefix: a klog header or an application timestamp, level words,
// separators and logger names ("[main]", "tls:", "app.tls"). A message
// word before the last word, as in "INFO loaded token …", makes it no
// prefix.
func afterLogPrefix(line string) (string, bool) {
	text := strings.TrimLeft(line, " \t")
	found := false
	if klogLevel(text) != "" {
		_, rest, ok := strings.Cut(text, "] ")
		if !ok {
			return "", false
		}
		text, found = rest, true
	} else if rest, _, ok := skipTimestamp(text); ok {
		text, found = rest, true
	} else if rest, ok := skipClock(text); ok {
		text, found = rest, true
	}
	stamped := found
	words := strings.Fields(text)
	if len(words) < 2 && !found || len(words) == 0 || len(words) > maxPrefixWords+1 {
		return "", false
	}
	afterLevel := false
	for _, word := range words[:len(words)-1] {
		switch {
		case normalizeLevel(strings.Trim(word, "[]:")) != "":
			found, afterLevel = true, true
			continue
		case prefixWord(word):
		case stamped && afterLevel && nameWord(word):
			// A logger name right after the level, as in
			// "10:00:00 INFO tls MIIEvQ…".
		default:
			return "", false
		}
		afterLevel = false
	}
	if !found {
		return "", false
	}
	return words[len(words)-1], true
}

// skipClock skips a time of day with no date, "10:00:00" or
// "10:00:00.123", and the spaces after it.
func skipClock(text string) (string, bool) {
	if len(text) < 9 || !clock(text[:8]) {
		return "", false
	}
	rest := text[8:]
	if len(rest) > 1 && (rest[0] == '.' || rest[0] == ',') && isDigit(rest[1]) {
		rest = strings.TrimLeft(rest[1:], "0123456789")
	}
	if rest == "" || rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	return rest, true
}

// nameWord reports a bare logger name: letters, digits, "_" and "-".
func nameWord(word string) bool {
	for index := range len(word) {
		if b := word[index]; !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-') {
			return false
		}
	}
	return word != ""
}

// prefixWord reports a word a log prefix holds besides its timestamp and
// level: a separator, a bracketed field such as a thread, a name ending
// with a colon, or a dotted logger name.
func prefixWord(word string) bool {
	switch {
	case word == "-" || word == "|" || word == ":":
		return true
	case strings.HasPrefix(word, "[") && strings.HasSuffix(word, "]"), strings.HasSuffix(word, ":"):
		return true
	}
	if !strings.Contains(word, ".") {
		return false
	}
	for index := range len(word) {
		if b := word[index]; !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '.' || b == '_' || b == '-') {
			return false
		}
	}
	return true
}

// Flush returns the open entry, if any, and leaves the joiner empty. A
// private key still open keeps dropping its lines after Flush.
func (joiner *Joiner) Flush() (JoinedEntry, bool) {
	if !joiner.open {
		return JoinedEntry{}, false
	}
	text := strings.TrimRight(joiner.entry.String(), "\n")
	entry := JoinedEntry{Text: text, Lines: strings.Count(text, "\n") + 1, Truncated: joiner.cut}
	joiner.entry.Reset()
	joiner.lines, joiner.open, joiner.cut, joiner.state = 0, false, false, traceNone
	joiner.headError, joiner.traced = false, false
	return entry, true
}

// JoinLines joins a whole block of lines at once.
func JoinLines(lines []string) []JoinedEntry {
	var joiner Joiner
	entries := []JoinedEntry{}
	for _, line := range lines {
		if entry, ok := joiner.Add(line); ok {
			entries = append(entries, entry)
		}
	}
	if entry, ok := joiner.Flush(); ok {
		entries = append(entries, entry)
	}
	return entries
}

func (joiner *Joiner) start(line string) {
	joiner.open = true
	if len(line) > MaxJoinedBytes {
		line = cutRunes(line, MaxJoinedBytes)
		joiner.cut = true
	}
	joiner.lastStart = joiner.entry.Len()
	joiner.entry.WriteString(line)
	joiner.lines = 1
	joiner.headError = IsError(line)
	trimmed := strings.TrimLeft(line, " \t")
	switch {
	case strings.HasPrefix(trimmed, "panic: ") || strings.HasPrefix(trimmed, "fatal error: ") || goroutineHeader(trimmed):
		joiner.state = traceGo
	case strings.HasPrefix(trimmed, "Traceback (most recent call last):"):
		joiner.state = tracePython
	default:
		joiner.state = traceNone
	}
}

// append adds line to the entry and reports whether it was kept.
func (joiner *Joiner) append(line string) bool {
	if joiner.lines >= MaxJoinedLines || joiner.entry.Len()+1+len(line) > MaxJoinedBytes {
		joiner.cut = true
		return false
	}
	joiner.entry.WriteByte('\n')
	joiner.lastStart = joiner.entry.Len()
	joiner.entry.WriteString(line)
	joiner.lines++
	return true
}

// continues reports whether line belongs to the open entry, and moves the
// trace state on.
func (joiner *Joiner) continues(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed != "" && len(trimmed) < len(line) {
		// An indented line: a Java, Python or Go frame, or any other
		// indented part of a multi-line entry. A line that starts with a
		// level word and a separator is a new entry whose level is padded,
		// as log4j's %5p writes " INFO", even after a Java trace, whose
		// indented lines are "at" frames. Inside a Python traceback an
		// indented line is source, such as "    error = total / count".
		if joiner.state != tracePython && paddedLevel(trimmed) {
			return false
		}
		if strings.HasPrefix(trimmed, "at ") {
			joiner.traced = true
		}
		return true
	}
	if joiner.state == tracePython && trimmed != "" && !strings.HasPrefix(trimmed, "Traceback (most recent call last):") {
		// The first line back at the margin is the exception itself.
		joiner.state = tracePythonDone
		return true
	}
	// The start of a trace folds only into an error line or a trace already
	// open; after any other line it starts an entry of its own, as an
	// uncaught exception printed after an info line does.
	traceOpen := joiner.headError || joiner.traced || joiner.state != traceNone
	switch {
	case strings.HasPrefix(trimmed, "Caused by:"), strings.HasPrefix(trimmed, "Suppressed:"), javaMore(trimmed), atFrame(trimmed):
		joiner.traced = true
		return true
	case traceOpen && javaException(trimmed):
		return true
	case traceOpen && strings.HasPrefix(trimmed, "Traceback (most recent call last):"):
		joiner.state = tracePython
		return true
	case goroutineHeader(trimmed):
		joiner.state = traceGo
		return true
	}
	switch joiner.state {
	case tracePython:
		return true
	case tracePythonDone:
		if trimmed == "During handling of the above exception, another exception occurred:" || trimmed == "The above exception was the direct cause of the following exception:" {
			joiner.state = tracePython
			return true
		}
		return trimmed == ""
	case traceGo:
		return trimmed == "" || strings.HasPrefix(trimmed, "[signal ") || strings.HasPrefix(trimmed, "created by ") || strings.HasPrefix(trimmed, "exit status ") || goFrame(trimmed)
	}
	return false
}

// paddedLevel reports a line that opens with a level word followed by a
// separator: "INFO [main] …", "WARN: …", "[ERROR] …". A word used as a name,
// as in "error = 1" or "error.go", is not one.
func paddedLevel(text string) bool {
	if strings.HasPrefix(text, "[") {
		end := strings.IndexByte(text, ']')
		return end > 0 && normalizeLevel(strings.TrimSpace(text[1:end])) != ""
	}
	end := strings.IndexAny(text, " \t:")
	if end <= 0 || normalizeLevel(text[:end]) == "" {
		return false
	}
	rest := strings.TrimLeft(text[end:], " \t")
	return !strings.HasPrefix(rest, "=")
}

// goroutineHeader matches "goroutine 1 [running]:".
func goroutineHeader(text string) bool {
	rest, ok := strings.CutPrefix(text, "goroutine ")
	if !ok {
		return false
	}
	number, state, found := strings.Cut(rest, " [")
	return found && number != "" && digits(number) && strings.HasSuffix(state, "]:")
}

// goFrame matches a Go stack function line such as "main.(*Server).run(0x1)"
// or "main.main()": a dotted name with no spaces, then its arguments.
func goFrame(text string) bool {
	open := strings.IndexByte(text, '(')
	if open <= 0 || !strings.HasSuffix(text, ")") {
		return false
	}
	name := text[:open]
	return strings.Contains(name, ".") && !strings.ContainsAny(name, " \t")
}

// atFrame matches a Java or JavaScript frame at the margin, as some loggers
// write them: "at pkg.Class.method(File.java:12)", "at fn (/app/x.js:3:9)",
// "at /app/x.js:3:9" or "at X.y(Native Method)". Ordinary text that starts
// with "at" does not have a source position.
func atFrame(text string) bool {
	rest, ok := strings.CutPrefix(text, "at ")
	if !ok || rest == "" {
		return false
	}
	if strings.HasSuffix(rest, ")") {
		open := strings.LastIndexByte(rest, '(')
		if open < 0 {
			return false
		}
		inner := rest[open+1 : len(rest)-1]
		if inner == "Native Method" || inner == "Unknown Source" {
			return true
		}
		return sourcePosition(inner) && !strings.ContainsAny(strings.TrimSuffix(rest[:open], " "), " \t")
	}
	return !strings.ContainsAny(rest, " \t") && sourcePosition(rest)
}

// sourcePosition matches a location that ends in ":<line>" or
// ":<line>:<column>".
func sourcePosition(text string) bool {
	colon := strings.LastIndexByte(text, ':')
	if colon <= 0 || !digits(text[colon+1:]) {
		return false
	}
	head := text[:colon]
	if previous := strings.LastIndexByte(head, ':'); previous > 0 && digits(head[previous+1:]) {
		head = head[:previous]
	}
	return head != "" && strings.ContainsAny(head, "./")
}

// javaException matches the exception line a Java logger writes under its
// message: "java.lang.IllegalStateException: text", a dotted class name
// ending in Exception, Error or Throwable.
func javaException(text string) bool {
	name, _, _ := strings.Cut(text, ": ")
	if !strings.Contains(name, ".") || strings.ContainsAny(name, " \t") {
		return false
	}
	return strings.HasSuffix(name, "Exception") || strings.HasSuffix(name, "Error") || strings.HasSuffix(name, "Throwable")
}

// javaMore matches "... 12 more".
func javaMore(text string) bool {
	rest, ok := strings.CutPrefix(text, "... ")
	if !ok {
		return false
	}
	number, ok := strings.CutSuffix(rest, " more")
	return ok && number != "" && digits(number)
}

func cutRunes(text string, limit int) string {
	for limit > 0 && limit < len(text) && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}
