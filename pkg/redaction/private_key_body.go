package redaction

import (
	"regexp"
	"strings"
)

// PrivateKeyMarker is what a private key, or any line of one, becomes.
const PrivateKeyMarker = "<REDACTED:private_key>"

// privateKeyEndPattern matches the END line of a PEM private key on its
// own. A key printed one log line at a time leaves the END line in a value
// that holds no BEGIN line.
const privateKeyEndPattern = `-----END (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`

var (
	privateKeyBeginLine = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----$`)
	privateKeyEndLine   = regexp.MustCompile(`^` + privateKeyEndPattern + `$`)
	// pemBeginLine and pemEndLine match the BEGIN and END lines of any PEM
	// block; pemBeginLine captures its label.
	pemBeginLine = regexp.MustCompile(`-----BEGIN ([A-Z0-9]+(?: [A-Z0-9]+)*)-----$`)
	pemEndLine   = regexp.MustCompile(`^-----END ([A-Z0-9]+(?: [A-Z0-9]+)*)-----$`)
)

// PEM encoders wrap the base64 body of a key at a fixed width: 64 (PEM,
// PKCS#1, PKCS#8, SEC1), 70 (OpenSSH) or 76 (MIME encoders), though others
// wrap at 60, 72 or 80 or not at all. Every line but the last has that
// width; the last is shorter or the same.
const maxKeyBodyLines = 256

// minKeyBodyWidth is the shortest first body line taken after a line that
// opens a key. The body of the smallest private key is longer, so a short
// word after the marker, such as "Done", is kept.
const minKeyBodyWidth = 16

func keyBodyWidth(width int) bool { return width == 64 || width == 70 || width == 76 }

// OpensPrivateKey reports whether line is where a PEM private key body
// starts: it ends with a BEGIN line or with the marker that line became.
func OpensPrivateKey(line string) bool {
	trimmed := strings.TrimRight(line, " \t\r")
	return strings.HasSuffix(trimmed, PrivateKeyMarker) || privateKeyBeginLine.MatchString(trimmed)
}

// PrivateKeyBody follows the lines after a line that opens a private key
// (OpensPrivateKey) and tells which of them still belong to the key: the
// legacy Proc-Type and DEK-Info headers or a PGP armor header (Version:,
// Comment:, ...) and the blank line after them, the base64 body, a PGP
// checksum line ("=AbCd"), and the END line or the marker it became. The zero value is
// ready for the line after the opening line, and takes a body wrapped at any
// width, or not wrapped at all.
type PrivateKeyBody struct {
	// bare is set for a body with no opening line before it, which must be
	// wrapped at a width a key encoder uses (keyBodyWidth).
	bare   bool
	width  int  // width of the first body line, the wrap width
	lines  int  // body lines taken
	tail   bool // a line shorter than the wrap width, or padded, was taken
	header bool // a Proc-Type or DEK-Info header was taken
	done   bool // the END line was taken
}

// Next reports whether line belongs to the key. After the first line it
// rejects, or after the END line, it rejects every line.
func (body *PrivateKeyBody) Next(line string) bool {
	if body.done {
		return false
	}
	trimmed := strings.TrimSpace(line)
	switch {
	case trimmed == PrivateKeyMarker && body.lines == 0 && !body.header:
		// The BEGIN line again, after a value whose whole key already
		// became the marker.
		return true
	case trimmed == PrivateKeyMarker || privateKeyEndLine.MatchString(trimmed):
		body.done = true
		return true
	case body.lines == 0 && (strings.HasPrefix(trimmed, "Proc-Type:") || strings.HasPrefix(trimmed, "DEK-Info:")):
		body.header = true
		return true
	case body.lines == 0 && !body.bare && armorHeader(trimmed):
		body.header = true
		return true
	case body.lines == 0 && body.header && trimmed == "":
		return true
	case body.lines > 0 && pgpChecksum(trimmed):
		body.tail = true
		return true
	}
	width, padded := base64Line(trimmed)
	if width == 0 || body.tail || body.lines >= maxKeyBodyLines {
		body.done = true
		return false
	}
	if body.lines == 0 {
		if body.bare && !keyBodyWidth(width) || !body.bare && width < minKeyBodyWidth {
			body.done = true
			return false
		}
		body.width = width
	} else if width > body.width {
		body.done = true
		return false
	}
	body.tail = padded || width < body.width
	body.lines++
	return true
}

// armorHeader matches an OpenPGP armor header line, as the line after
// "-----BEGIN PGP PRIVATE KEY BLOCK-----" may be ("Version: BCPG v1.70").
func armorHeader(text string) bool {
	for _, name := range []string{"Version: ", "Comment: ", "Hash: ", "Charset: ", "MessageID: "} {
		if strings.HasPrefix(text, name) {
			return true
		}
	}
	return false
}

// pgpChecksum matches the checksum line that ends the body of an OpenPGP
// armored block: "=" and four base64 characters.
func pgpChecksum(text string) bool {
	if len(text) != 5 || text[0] != '=' {
		return false
	}
	for index := 1; index < 5; index++ {
		if !base64Byte(text[index]) {
			return false
		}
	}
	return true
}

// base64Line returns the length of text when it is base64 only, with at most
// two padding characters at its end, and whether it is padded; 0 otherwise.
func base64Line(text string) (int, bool) {
	data := strings.TrimRight(text, "=")
	padding := len(text) - len(data)
	if data == "" || padding > 2 {
		return 0, false
	}
	for index := range len(data) {
		if !base64Byte(data[index]) {
			return 0, false
		}
	}
	return len(text), padding > 0
}

func base64Byte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '+' || b == '/'
}

// mixedBase64 reports whether text holds an upper-case letter, a lower-case
// letter and a digit, as a 64-character line of key material does but a hex
// digest or a word does not.
func mixedBase64(text string) bool {
	var upper, lower, digit bool
	for index := range len(text) {
		switch b := text[index]; {
		case b >= 'A' && b <= 'Z':
			upper = true
		case b >= 'a' && b <= 'z':
			lower = true
		case b >= '0' && b <= '9':
			digit = true
		}
	}
	return upper && lower && digit
}

// line is one line of a value: text[start:end] without its line break,
// next is where the following line starts.
type line struct{ start, end, next int }

func splitLines(value string) []line {
	var lines []line
	for start := 0; start <= len(value); {
		end := strings.IndexByte(value[start:], '\n')
		if end < 0 {
			lines = append(lines, line{start, len(value), len(value)})
			break
		}
		lines = append(lines, line{start, start + end, start + end + 1})
		start += end + 1
		if start == len(value) {
			break
		}
	}
	return lines
}

// scrubPrivateKeyBody removes the body of a PEM private key from a value of
// several lines, as a log entry joined from its lines is:
//
//   - After a line that ends with the private key marker, the lines of the
//     key (PrivateKeyBody) are dropped up to and including its END line or
//     marker, so the marker stands for the whole key.
//   - A PEM block that is not a private key, such as a certificate, a
//     public key or a certificate request, is kept as written from its
//     BEGIN line to its END line: its base64 lines are public data.
//   - A whole PEM block encoded in base64 and wrapped over several lines,
//     as a YAML block scalar holds a certificate, is kept: the rule before
//     this one has already replaced the encoding of a private key.
//   - Elsewhere, two or more lines in a row that are base64 only, have the
//     same wrap width (64, 70 or 76) and each hold an upper-case letter, a
//     lower-case letter and a digit, with the shorter last line and END line
//     that may follow them, become one marker line.
//
// It runs after the private key rule, which has already replaced a key
// whose BEGIN line is in the value, and after the END line rule. Each line
// is looked at a bounded number of times, so the cost is linear in the value.
func scrubPrivateKeyBody(value string) string {
	return scrubPrivateKeyBodyCounting(value, nil)
}

// scrubPrivateKeyBodyCounting is scrubPrivateKeyBody that adds to work, when
// it is not nil, the lines it visits and the characters its token scans walk,
// so a test can tell that the work grows linearly with the value.
func scrubPrivateKeyBodyCounting(value string, work *int) string {
	lines := splitLines(value)
	var out strings.Builder
	copied := 0  // value[:copied] is decided
	scanned := 0 // value[:scanned] lies in a token that is no encoded block
	for index := 0; index < len(lines); {
		current := lines[index]
		text := value[current.start:current.end]
		if work != nil {
			*work++
		}
		if OpensPrivateKey(text) {
			taken := keyLines(value, lines[index+1:])
			if taken > 0 {
				last := lines[index+taken]
				cut := current.end
				if last.next > last.end {
					// The key's last line had a line break; keep the
					// marker line's own.
					cut = current.next
				} else if strings.HasSuffix(text, "\r") {
					cut--
				}
				out.WriteString(value[copied:cut])
				copied = last.next
			}
			index += 1 + taken
			continue
		}
		if label, ok := opensPublicBlock(text); ok {
			index += 1 + publicBlockLines(value, lines[index+1:], label)
			continue
		}
		skip, end := encodedBlockLines(value, lines[index:], scanned)
		if work != nil {
			*work += end - max(scanned, current.start)
		}
		if skip > 0 {
			index += skip
			continue
		}
		scanned = max(scanned, end)
		if run := bareKeyLines(value, lines[index:]); run > 0 {
			last := lines[index+run-1]
			out.WriteString(value[copied:current.start])
			out.WriteString(text[:len(text)-len(strings.TrimLeft(text, " \t"))])
			out.WriteString(PrivateKeyMarker)
			if strings.HasSuffix(value[last.start:last.end], "\r") {
				out.WriteByte('\r')
			}
			copied = last.end
			index += run
			continue
		}
		index++
	}
	if copied == 0 {
		return value
	}
	out.WriteString(value[copied:])
	return out.String()
}

// keyLines counts the lines at the start of lines that belong to a key
// opened by the line before them.
func keyLines(value string, lines []line) int {
	var body PrivateKeyBody
	taken := 0
	for _, next := range lines {
		if !body.Next(value[next.start:next.end]) {
			break
		}
		taken++
	}
	return taken
}

// opensPublicBlock reports whether line ends with the BEGIN line of a PEM
// block that holds no private or secret key, and returns its label.
func opensPublicBlock(line string) (string, bool) {
	trimmed := strings.TrimRight(line, " \t\r")
	if !strings.Contains(trimmed, "-----BEGIN ") {
		return "", false
	}
	match := pemBeginLine.FindStringSubmatch(trimmed)
	if match == nil || strings.Contains(match[1], "PRIVATE") || strings.Contains(match[1], "SECRET") {
		return "", false
	}
	return match[1], true
}

// publicBlockLines counts the lines at the start of lines that belong to a
// public PEM block with label opened by the line before them: its base64
// lines and its END line. The first other line ends the block, so a block
// whose END line never comes stops being passed through there. A block
// that ends with the private key marker, or with an END line whose label is
// not its own, is a key under a public label: it passes nothing through, so
// its lines are judged as a bare key body.
func publicBlockLines(value string, lines []line, label string) int {
	taken := 0
	for _, next := range lines {
		text := strings.TrimSpace(value[next.start:next.end])
		if match := pemEndLine.FindStringSubmatch(text); match != nil {
			if match[1] != label {
				return 0
			}
			return taken + 1
		}
		if text == PrivateKeyMarker {
			return 0
		}
		if width, _ := base64Line(text); width == 0 {
			break
		}
		taken++
	}
	return taken
}

// encodedBlockLines counts the lines at the start of lines that a base64
// token holding a PEM block spans, when it starts on the first of them and
// goes on to the next line; 0 otherwise. The whole token must decode to PEM
// text, so key body lines written after a token are never skipped with it.
// It also returns where the token it looked at ends. The search for the
// token starts at scanned, when that is further on than the first line: a
// token that was already walked and is no encoded block is not walked again
// from each of its lines, so the cost stays linear in the value.
func encodedBlockLines(value string, lines []line, scanned int) (int, int) {
	first := lines[0]
	from := max(first.start, scanned)
	if from >= first.end {
		return 0, from
	}
	at := strings.Index(value[from:first.end], base64PEMBegin)
	if at < 0 {
		return 0, from
	}
	end, data := base64Token(value, from+at)
	if len(data) >= maxBase64KeyDecode || !decodesToPEMText(data) {
		return 0, end
	}
	spanned := 0
	for spanned < len(lines) && lines[spanned].start < end {
		spanned++
	}
	if spanned < 2 {
		return 0, end
	}
	return spanned, end
}

// bareKeyLines counts the lines at the start of lines that form a key body
// with no opening line before it, or returns 0 when they do not form one.
func bareKeyLines(value string, lines []line) int {
	body := PrivateKeyBody{bare: true}
	taken, full := 0, 0
	for _, next := range lines {
		text := strings.TrimSpace(value[next.start:next.end])
		if !body.Next(text) {
			break
		}
		if !body.tail && !body.done && !mixedBase64(text) {
			// A full-width line that does not look like key material ends
			// the run before it, so a failed run never costs more than the
			// few lines before its second full-width line.
			break
		}
		taken++
		if !body.tail && !body.done {
			full++
		}
		if body.done {
			break
		}
	}
	if full < 2 {
		return 0
	}
	return taken
}
