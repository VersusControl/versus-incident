package utils

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The functions in this file are for message templates. Text from the
// monitored system, a webhook sender or a model goes through the one of its
// channel, so that it shows as text and can form no link, mention or code
// block of its own.

// templateText is a template value as text, up to what a chat message can use;
// a missing one is empty.
func templateText(v interface{}) string {
	if v == nil {
		return ""
	}
	return textOf(v, maxFieldText)
}

var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// EscapeSlack makes text safe in Slack mrkdwn. Slack documents an escape for
// &, < and > only: with them no link or mention can form. A code fence, which
// would take in the rest of the message, becomes quotes; a word between
// asterisks still shows bold.
func EscapeSlack(v interface{}) string {
	return slackEscaper.Replace(CodeBlock(v))
}

// markdownScan reads text once from its start to its end and says which bytes
// have a meaning in Markdown. What it has to know of the bytes before the
// current one it carries along, so the work grows with the length of the text
// and with nothing else.
type markdownScan struct {
	text string
	// marked is true while the line holds only spaces and block markers.
	marked bool
	// read counts the bytes looked at.
	read int
}

func newMarkdownScan(text string) *markdownScan { return &markdownScan{text: text, marked: true} }

func (s *markdownScan) at(i int) byte {
	s.read++
	if i < 0 || i >= len(s.text) {
		return ' '
	}
	return s.text[i]
}

// escape writes the text with escape for each byte that has a meaning in
// Markdown or that extra names.
func (s *markdownScan) escape(extra func(i int) bool, escape func(b *strings.Builder, c byte)) string {
	var b strings.Builder
	b.Grow(len(s.text))
	for i := 0; i < len(s.text); i++ {
		c := s.at(i)
		if s.active(i) || extra(i) {
			escape(&b, c)
		} else {
			b.WriteByte(c)
		}
		s.marked = c == '\n' || s.marked && strings.IndexByte(" \t\r#>", c) >= 0
	}
	return b.String()
}

// active reports whether the byte at i starts, ends or escapes Markdown
// there. It names no more than needed, since an older client may show an
// escape as written: brackets with no link stay as they are, as do an
// underscore inside a word and a list marker, so that bullets in a summary
// stay bullets.
func (s *markdownScan) active(i int) bool {
	switch s.text[i] {
	case '*', '`':
		return true
	case '_':
		return !isMarkdownWord(s.at(i-1)) || !isMarkdownWord(s.at(i+1))
	case ']':
		return s.endsLink(i)
	case '(':
		return s.at(i-1) == ']'
	case '<':
		c := s.at(i + 1)
		return isLetter(c) || c == '/' || c == '!' || c == '?'
	case '&':
		window := s.text[i:min(len(s.text), i+maxReferenceBytes)]
		s.read += len(window)
		return referenceLen(window) > 0
	case '#', '>':
		return s.marked
	}
	return false
}

// endsLink reports whether the bracket at i ends the label of a link: its
// address, or the definition of one, comes right after it.
func (s *markdownScan) endsLink(i int) bool {
	i++
	if c := s.at(i); c != ':' {
		return c == '(' || c == '['
	}
	// None of the loops passes another bracket, so no byte is read again for
	// the next one.
	for i++; i < len(s.text) && strings.IndexByte(" \t\n\f\r", s.at(i)) >= 0; i++ {
	}
	if s.at(i) == '<' {
		i++
	}
	if !isLetter(s.at(i)) {
		return false
	}
	for c := s.at(i); isLetter(c) || c >= '0' && c <= '9' || c == '+' || c == '.' || c == '-'; c = s.at(i) {
		i++
	}
	return s.at(i) == ':'
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// isMarkdownWord counts every byte of a non-ASCII letter as part of a word.
func isMarkdownWord(c byte) bool {
	return c >= '0' && c <= '9' || isLetter(c) || c >= utf8.RuneSelf
}

// EscapeTeams makes text safe in the Markdown of a Teams message.
func EscapeTeams(v interface{}) string { return escapeTeams(newMarkdownScan(templateText(v))) }

func escapeTeams(s *markdownScan) string {
	return s.escape(func(i int) bool {
		if s.text[i] != '\\' {
			return false
		}
		next := s.at(i + 1)
		return i+1 == len(s.text) || next > ' ' && next != 0x7f && !isMarkdownWord(next)
	}, func(b *strings.Builder, c byte) {
		b.WriteByte('\\')
		b.WriteByte(c)
	})
}

// EscapeLark makes text safe in the Markdown of a Lark card, which takes
// character references rather than backslashes.
func EscapeLark(v interface{}) string { return escapeLark(newMarkdownScan(templateText(v))) }

func escapeLark(s *markdownScan) string {
	return s.escape(func(i int) bool {
		// Two tildes strike text out here, which a Teams card does not.
		return s.text[i] == '~' && (s.at(i-1) == '~' || s.at(i+1) == '~')
	}, func(b *strings.Builder, c byte) {
		b.WriteString("&#")
		b.WriteString(strconv.Itoa(int(c)))
		b.WriteByte(';')
	})
}

var codeSpanEscaper = strings.NewReplacer("`", "'", "](", "] (", "\r", " ", "\n", " ")

// CodeSpan is text for between two single backticks: one line that cannot
// close the span or be read as a link in it.
func CodeSpan(v interface{}) string {
	return codeSpanEscaper.Replace(templateText(v))
}

var codeFence = regexp.MustCompile("`{3,}")

// CodeBlock is text for between two code fences: it holds no fence.
func CodeBlock(v interface{}) string {
	return codeFence.ReplaceAllStringFunc(templateText(v), func(fence string) string { return strings.Repeat("'", len(fence)) })
}

// LarkCode keeps a Lark tag such as a mention from forming inside code, where
// character references may show as written.
func LarkCode(v interface{}) string {
	text := templateText(v)
	var b strings.Builder
	b.Grow(len(text) + strings.Count(text, "<"))
	for i := range len(text) {
		b.WriteByte(text[i])
		if rest := strings.TrimPrefix(text[i+1:], "/"); text[i] == '<' && rest != "" && isLetter(rest[0]) {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// webLink returns raw when it can be a link, with every byte in
// unsafe, and each space and control character, percent-encoded.
func webLink(v interface{}, unsafe string) string {
	raw := strings.TrimSpace(templateText(v))
	if len(raw) >= maxFieldText/4 {
		return "" // no address is so long
	}
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c <= ' ' || c == 0x7f || strings.IndexByte(unsafe, c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
			continue
		}
		b.WriteByte(raw[i])
	}
	link := b.String()
	if !isLinkable(link) {
		return ""
	}
	return link
}

// isLinkable is the one place that says which addresses a message may turn into
// a link: those of the web and of a mailbox. Others can run code or open a
// program, and are shown as text.
func isLinkable(address string) bool {
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "http", "https":
		return u.Host != ""
	case "mailto":
		return u.Opaque != ""
	}
	return false
}

// LinkURL is an address for a link as it came, or "" when it must not be one.
// Put it into an attribute of HTML with escapeHTML.
func LinkURL(v interface{}) string {
	address := strings.TrimSpace(templateText(v))
	if len(address) >= maxFieldText/4 || !isLinkable(address) {
		return ""
	}
	return address
}

// SlackURL is an address for a Slack link, <address|label>, or "" when it is
// not one of the web or of a mailbox.
func SlackURL(v interface{}) string { return EscapeSlack(webLink(v, "<>|`\"")) }

// MarkdownURL is an address for a Markdown link, [label](address), or "" when
// it is not one of the web or of a mailbox.
func MarkdownURL(v interface{}) string { return webLink(v, "<>()[]\\`\"") }

// VerdictLabel is the verdict of a detection in the words the app uses; see
// verdictLabel in ui/src/lib/decisionLabels.ts. A missing verdict and one that
// has no word here are empty, so that an alert shows no code.
func VerdictLabel(v interface{}) string {
	if v == nil {
		return ""
	}
	switch strings.ToLower(templateText(v)) {
	case "unknown":
		return "New"
	case "spike":
		return "Spike"
	case "known", "known_pattern":
		return "Known"
	case "":
		return "Learning"
	}
	return ""
}
