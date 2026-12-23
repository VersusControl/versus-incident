package redaction

import (
	"bytes"
	"encoding/base64"
	"regexp"
	"strings"
)

// base64PEMBegin is how "-----BEGIN" starts when a whole PEM block is
// encoded in base64, as the data of a Kubernetes Secret holds a key
// ("tls.key: LS0tLS1CRUdJTi…"). base64url spells it the same way.
const base64PEMBegin = "LS0tLS1CRUdJTi"

// base64PEMBeginShifted are the encodings of "-----BEGIN " after 1 and 2
// bytes of other text: the characters that hold only bits of those 11
// bytes, and where the first of them stands in its 4-character group. With
// base64PEMBegin at place 0 they find the start of a PEM block at any place
// in a token. No character of them differs between base64 and base64url.
var base64PEMBeginShifted = []struct {
	text  string
	place int
}{{base64PEMBegin, 0}, {"0tLS0tQkVHSU4g", 2}, {"tLS0tLUJFR0lOI", 3}}

// base64PEMBeginHalves are the two halves of each encoding of
// "-----BEGIN ". A token wraps only after a piece of minWrappedSegment
// characters or more, so a break falls at most once inside an encoding
// and one of its halves is always written whole.
var base64PEMBeginHalves = []string{
	"LS0tLS1", "CRUdJTi",
	"0tLS0tQ", "kVHSU4g",
	"tLS0tLU", "JFR0lOI",
}

// maxBase64KeyDecode bounds the characters of one token that base64Token
// returns, for the callers that decode a token whole.
const maxBase64KeyDecode = 16 << 10

// beginWindow is how many base64 characters are decoded from the
// 4-character group that holds an encoded BEGIN: enough for a BEGIN line
// with a long label after up to 2 bytes of other text. The work per place
// is fixed, and a token has at most one place per character, so the cost of
// the rule stays linear in the value.
const beginWindow = 128

// minWrappedSegment is the shortest piece of a token, on its line, after
// which the token may go on at the start of the next line, as a base64 tool
// or a YAML block scalar wraps it.
const minWrappedSegment = 16

var privateKeyBeginText = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`)

// escapedLineBreaks are the line breaks a JSON string or an env dump writes
// as text, longest first: CRLF escaped twice, CRLF, LF escaped twice, LF.
var escapedLineBreaks = []string{`\\r\\n`, `\r\n`, `\\n`, `\n`}

// scrubBase64PrivateKey replaces a base64 or base64url token that encodes a
// PEM private key, an OpenSSH private key or a PGP private key block with
// the private key marker. The key's BEGIN line may stand anywhere in the
// token, after a certificate chain or other text of any length, and the
// token may be wrapped over several lines or at escaped line breaks. A
// token in which every BEGIN line is a certificate, a public key or
// anything else is kept as written.
func scrubBase64PrivateKey(value string) string {
	var out strings.Builder
	var chars []byte
	copied, position := 0, 0
	for position < len(value) {
		b := value[position]
		if b == '\\' {
			position = skipEscape(value, position)
			continue
		}
		if !base64TokenByte(b) || b == '=' {
			position++
			continue
		}
		start := position
		var end int
		end, chars = scanBase64Token(value, start, chars[:0], -1)
		position = end
		if !holdsPrivateKeyBegin(chars) {
			continue
		}
		out.WriteString(value[copied:start])
		out.WriteString(PrivateKeyMarker)
		copied = end
	}
	if copied == 0 {
		return value
	}
	out.WriteString(value[copied:])
	return out.String()
}

// skipEscape returns where the text after a run of backslashes at position
// goes on, past the letter of an escape such as \n, so that letter is not
// read as the start of a token.
func skipEscape(value string, position int) int {
	for position < len(value) && value[position] == '\\' {
		position++
	}
	if position < len(value) && strings.IndexByte("nrt", value[position]) >= 0 {
		position++
	}
	return position
}

// holdsPrivateKeyBegin reports whether the base64 characters chars encode,
// at any place, the BEGIN line of a private key.
func holdsPrivateKeyBegin(chars []byte) bool { return privateKeyBeginAt(chars) >= 0 }

// privateKeyBeginAt returns where in chars the 4-character group that
// starts the encoding of a private key's BEGIN line stands, 0 when it starts
// before chars, or -1 when chars encode no such line. Each place that
// encodes "-----BEGIN " is decoded from the start of its 4-character group
// over beginWindow characters.
func privateKeyBeginAt(chars []byte) int {
	window := make([]byte, 0, beginWindow)
	for _, shifted := range base64PEMBeginShifted {
		pattern := []byte(shifted.text)
		for from := 0; from < len(chars); {
			found := bytes.Index(chars[from:], pattern)
			if found < 0 {
				break
			}
			at := from + found
			from = at + 1
			group := at - shifted.place
			start := max(group, 0)
			window = window[:0]
			for ; group < 0; group++ {
				window = append(window, 'A')
			}
			window = append(window, chars[group:min(len(chars), group+beginWindow-len(window))]...)
			decoded, _ := decodeBase64Token(window)
			if privateKeyBeginText.Match(decoded) {
				return start
			}
		}
	}
	return -1
}

// EncodedKeyStart follows log lines in a row that are base64 only, as a
// base64 tool that wraps one token writes them when each of its lines is
// logged on its own, and finds the line at which they encode the BEGIN line
// of a private key whose encoding crosses a line break, which no line shows
// whole. It keeps only the last characters of the lines before, so the work
// per line is bounded by the line. The zero value is ready to use.
type EncodedKeyStart struct {
	tail  []byte
	lines int
}

// Lines counts the lines in the current run.
func (run *EncodedKeyStart) Lines() int { return run.lines }

// Reset ends the run.
func (run *EncodedKeyStart) Reset() { run.tail, run.lines = run.tail[:0], 0 }

// Next takes the text of the next line. It reports whether the run, with the
// line, encodes a private key's BEGIN line, and whether that encoding starts
// on an earlier line of the run. A line that is not base64 only ends the
// run, and so does a line after which a wrapped token cannot go on: one
// shorter than minWrappedSegment or one that ends with padding.
func (run *EncodedKeyStart) Next(text string) (found, earlier bool) {
	data := strings.TrimRight(text, "=")
	if len(text)-len(data) > 2 || data == "" || !base64Data(data) {
		run.Reset()
		return false, false
	}
	before := len(run.tail)
	run.tail = append(run.tail, data...)
	run.lines++
	at := privateKeyBeginAt(run.tail)
	if at >= 0 {
		run.Reset()
		return true, at < before
	}
	if len(data) < minWrappedSegment || len(data) < len(text) {
		run.Reset()
		return false, false
	}
	if keep := beginWindow; len(run.tail) > keep {
		run.tail = append(run.tail[:0], run.tail[len(run.tail)-keep:]...)
	}
	return false, false
}

// base64Data reports whether data holds base64 or base64url characters only.
func base64Data(data string) bool {
	for index := range len(data) {
		if b := data[index]; !base64Byte(b) && b != '-' && b != '_' {
			return false
		}
	}
	return true
}

// base64Token returns where the token that starts at start ends, and its
// first base64 characters, at most maxBase64KeyDecode of them.
func base64Token(value string, start int) (int, []byte) {
	return scanBase64Token(value, start, make([]byte, 0, 256), maxBase64KeyDecode)
}

// scanBase64Token returns where the token that starts at start ends, and
// appends its base64 characters to chars, at most limit of them when limit
// is not negative. Padding ends the token. The token goes on past the end
// of its piece when the piece holds at least minWrappedSegment characters
// and either ends its line, with the next line, after its indentation,
// token characters only, or ends at an escaped line break followed by more
// token characters. A piece after an escaped break must be as long as the
// first piece for the token to go on past it again, as a tool that wraps
// at a fixed width writes it, so the word after the token's last, shorter
// piece is not taken with it.
func scanBase64Token(value string, start int, chars []byte, limit int) (int, []byte) {
	position, width := start, 0
	for {
		segment := position
		for position < len(value) && base64TokenByte(value[position]) && value[position] != '=' {
			if limit < 0 || len(chars) < limit {
				chars = append(chars, value[position])
			}
			position++
		}
		length := position - segment
		if width == 0 {
			width = length
		}
		if position < len(value) && value[position] == '=' {
			for position < len(value) && value[position] == '=' {
				position++
			}
			return position, chars
		}
		if length < minWrappedSegment {
			return position, chars
		}
		if next, ok := wrappedTokenLine(value, position); ok {
			position = next
			continue
		}
		next, ok := escapedTokenBreak(value, position)
		if !ok || length != width {
			return position, chars
		}
		position = next
	}
}

// escapedTokenBreak reports whether an escaped line break stands at end
// with token characters after it, after any indentation, and where they
// start.
func escapedTokenBreak(value string, end int) (int, bool) {
	position := end
	for _, escape := range escapedLineBreaks {
		if strings.HasPrefix(value[position:], escape) {
			position += len(escape)
			break
		}
	}
	if position == end {
		return 0, false
	}
	for position < len(value) && (value[position] == ' ' || value[position] == '\t') {
		position++
	}
	if position == len(value) || !base64TokenByte(value[position]) || value[position] == '=' {
		return 0, false
	}
	return position, true
}

// wrappedTokenLine reports whether the token whose piece ends at end goes on
// at the next line, and where its next piece starts.
func wrappedTokenLine(value string, end int) (int, bool) {
	position := end
	if position < len(value) && value[position] == '\r' {
		position++
	}
	if position >= len(value) || value[position] != '\n' {
		return 0, false
	}
	position++
	for position < len(value) && (value[position] == ' ' || value[position] == '\t') {
		position++
	}
	piece := position
	for position < len(value) && base64TokenByte(value[position]) {
		position++
	}
	if position == piece {
		return 0, false
	}
	switch {
	case position == len(value), value[position] == '\n', value[position] == '\r', value[position] == '"', value[position] == '\'':
		return piece, true
	}
	return 0, false
}

func base64TokenByte(b byte) bool {
	return base64Byte(b) || b == '-' || b == '_' || b == '='
}

// decodesToPEMText reports whether the base64 or base64url text data
// decodes, whole, to text that starts with a PEM BEGIN line: printable
// ASCII and line breaks only.
func decodesToPEMText(data []byte) bool {
	decoded, ok := decodeBase64Token(data)
	if !ok || !bytes.HasPrefix(decoded, []byte("-----BEGIN ")) {
		return false
	}
	for _, b := range decoded {
		if (b < ' ' || b > '~') && b != '\n' && b != '\r' {
			return false
		}
	}
	return true
}

// decodeBase64Token decodes base64 or base64url data with its padding
// removed, dropping a last incomplete group.
func decodeBase64Token(data []byte) ([]byte, bool) {
	normal := make([]byte, len(data)-len(data)%4)
	for index := range normal {
		switch b := data[index]; b {
		case '-':
			normal[index] = '+'
		case '_':
			normal[index] = '/'
		default:
			normal[index] = b
		}
	}
	decoded := make([]byte, base64.RawStdEncoding.DecodedLen(len(normal)))
	length, err := base64.RawStdEncoding.Decode(decoded, normal)
	return decoded[:length], err == nil
}
