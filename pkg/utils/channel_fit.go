package utils

import (
	"html"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MessageStyle is the markup a channel reads in a message.
type MessageStyle int

const (
	PlainStyle MessageStyle = iota
	SlackStyle
	MarkdownStyle
	HTMLStyle
)

const (
	// ShortenedIncident tells the reader of an alert that some of it is
	// missing and where the rest is.
	ShortenedIncident = "This message was shortened to fit. Open the incident in Versus to read all of it."
	// ShortenedText is the same for a message that is no incident.
	ShortenedText = "This message was shortened to fit."
	// EmptyIncident stands for an alert with nothing to read in it. A channel
	// refuses such a message, and the alert would be lost.
	EmptyIncident = "This alert has no text to show. Open the incident in Versus to see what was sent."
	// EmptyText is the same for a message that is no incident.
	EmptyText = "This message has no text to show."
)

// maxHTMLBytes bounds a message with its tags. Telegram counts only the text
// between them, which would leave their number open.
const maxHTMLBytes = 64 << 10

// MessageFit shortens a rendered message to what its channel accepts. It
// keeps the start, the facts and the acknowledge link and says that the text
// was shortened. It never cuts inside a character, a tag, a character reference
// or a link, and closes what it leaves open. A message within the limits is
// not changed.
type MessageFit struct {
	Style MessageStyle
	// MaxChars is the most characters the channel takes. Zero is no limit.
	MaxChars int
	// MaxBytes is the largest request the channel takes. Zero is no limit.
	MaxBytes int
	// AckURL is the incident's acknowledge address, if it has one.
	AckURL string
	// Notice is the sentence that says the message was shortened.
	Notice string
	// Facts are lines in the channel's markup that a shortened message has
	// after the notice, when its start does not have them.
	Facts string
}

// Fit returns text, shortened when it is over a limit. build makes the
// request that carries a text; it is needed only with MaxBytes. Text with
// nothing to read becomes a sentence that says so.
func (f MessageFit) Fit(text string, build func(string) ([]byte, error)) (string, error) {
	if blank(f.Style, text) {
		text = EmptyIncident
		if f.Notice != ShortenedIncident {
			text = EmptyText
		}
	}
	whole := text
	if f.MaxChars > 0 && over(f.Style, text, f.MaxChars) {
		// An address that takes most of the message is no use in it.
		if ack := f.ackLine(text); over(f.Style, ack, f.MaxChars/2) || len(ack) > maxHTMLBytes/2 {
			f.AckURL = ""
		}
		text = f.cut(text, f.MaxChars)
	}
	if f.MaxBytes <= 0 {
		return text, nil
	}
	fits := func(s string) (bool, error) {
		request, err := build(s)
		return len(request) <= f.MaxBytes, err
	}
	// Every character takes at least a byte, so no search starts above the
	// limit, whatever the size of the text.
	short := f.cut(text, f.MaxBytes)
	ok, err := fits(short)
	if ok || err != nil {
		return short, err
	}
	best, low, high := f.cut(short, 0), 0, f.MaxBytes
	if f.AckURL != "" {
		least, err := build(best)
		if err != nil {
			return "", err
		}
		if len(least) > f.MaxBytes/2 {
			f.AckURL = ""
			return f.Fit(whole, build)
		}
	}
	// Each step builds a request, so the search ends near the limit rather
	// than at its last byte.
	for high-low > f.MaxBytes/128 {
		middle := (low + high) / 2
		candidate := f.cut(short, middle)
		ok, err := fits(candidate)
		if err != nil {
			return "", err
		}
		if ok {
			best, low = candidate, middle+1
		} else {
			high = middle
		}
	}
	return best, nil
}

// invisible are the characters that Unicode counts as letters or symbols and
// that show nothing.
const invisible = "\u115f\u1160\u2800\u3164\uffa0"

// blank reports text with nothing to read in it.
func blank(style MessageStyle, text string) bool {
	unseen := func(s string) bool {
		return strings.IndexFunc(s, func(r rune) bool {
			return !unicode.IsSpace(r) && !unicode.In(r, unicode.Cc, unicode.Cf) && !strings.ContainsRune(invisible, r)
		}) < 0
	}
	if style != HTMLStyle {
		return unseen(text)
	}
	for text != "" {
		p := nextPiece(style, text)
		if raw := text[:p.size]; p.kind == textPiece && !unseen(raw) && (p.chars == chars(raw) || !unseen(html.UnescapeString(raw))) {
			return false
		}
		text = text[p.size:]
	}
	return true
}

// WholeStart is what can be shown of a text whose end is missing, because its
// template was stopped: without a tag, link or character reference that is not
// whole, and with open markup closed. It is empty when that shows nothing.
func WholeStart(style MessageStyle, text string) string {
	text = strings.ToValidUTF8(text, "")
	if at := unfinished(style, text); at >= 0 {
		text = text[:at]
	}
	n, closing, _ := takeMessage(style, text, math.MaxInt, math.MaxInt, math.MaxInt)
	text = strings.TrimRight(text[:n], " \t\r\n")
	if blank(style, text) {
		return ""
	}
	return text + closing
}

// CutOff makes a message of the whole start of a text: with the notice, the
// facts, and the acknowledge link when withAck is set and the start does not
// have it.
func (f MessageFit) CutOff(start string, markdown, withAck bool) string {
	parts := []string{start, f.Notice}
	if markdown || f.Style == MarkdownStyle && ContainsMarkdownSyntax(parts[0]) {
		parts[1] = "**" + f.Notice + "**"
	}
	if f.Facts != "" {
		parts = append(parts, f.Facts)
	}
	if withAck && f.AckURL != "" && f.ackLine(parts[0]) == "" {
		if link := f.AckLink(parts[0] + parts[1]); link != "" {
			parts = append(parts, link)
		}
	}
	return strings.Join(parts, "\n\n")
}

// unfinished is where a tag, link or character reference starts that the end
// of text cuts, or -1.
func unfinished(style MessageStyle, text string) int {
	if style == PlainStyle {
		return -1
	}
	if at := strings.LastIndexByte(text, '<'); at >= 0 && !strings.Contains(text[at:], ">") {
		if rest := strings.TrimLeft(text[at+1:], "/!@#"); rest == "" || isLetter(rest[0]) {
			return at
		}
	}
	if style == MarkdownStyle {
		line := strings.LastIndexByte(text, '\n') + 1
		if at := strings.LastIndex(text[line:], "]("); at >= 0 && !strings.Contains(text[line+at:], ")") {
			return line + max(strings.LastIndexByte(text[line:line+at], '['), 0)
		}
	}
	// Last, since a link that is not whole can end in one.
	other := func(c rune) bool { return c != '#' && (c >= utf8.RuneSelf || !isLetter(byte(c)) && !isDigit(byte(c))) }
	if at := strings.LastIndexByte(text, '&'); at >= 0 && len(text)-at < maxReferenceBytes && strings.IndexFunc(text[at+1:], other) < 0 {
		return at
	}
	return -1
}

// closeRoom is kept free for the marks that close open markup.
const closeRoom = 16

func (f MessageFit) cut(text string, limit int) string {
	if !over(f.Style, text, limit) {
		return text
	}
	markdown := f.Style == MarkdownStyle && ContainsMarkdownSyntax(text)
	// Space around a message shows nothing and must not push its text out.
	if inner := strings.TrimSpace(text); f.Style != MarkdownStyle || ContainsMarkdownSyntax(inner) == markdown {
		text = inner
	}
	notice, ack, facts := f.Notice, f.ackLine(text), f.Facts
	if markdown {
		// Bold keeps the message Markdown for the channel's converter.
		notice = "**" + notice + "**"
	}
	room := limit - closeRoom - messageLen(f.Style, "\n\n"+notice)
	if ack != "" {
		room -= messageLen(f.Style, "\n\n"+ack)
	}
	if facts != "" {
		room -= messageLen(f.Style, "\n\n"+facts)
	}
	n, closing, _ := takeMessage(f.Style, text, room, room-room/4, maxHTMLBytes-closeRoom-len(notice)-len(ack)-len(facts))
	head := strings.TrimRight(text[:n], " \t\r\n")
	if ack != "" && strings.Contains(head, ack) {
		ack = ""
	}
	parts := []string{notice}
	if head != "" {
		parts = []string{head + closing, notice}
	}
	if facts != "" {
		parts = append(parts, facts)
	}
	if ack != "" {
		parts = append(parts, ack)
	}
	return strings.Join(parts, "\n\n")
}

// ackLine is the line of text that holds the acknowledge link, or a link of
// its own when that line is long or not whole markup. It is empty when the
// text has no acknowledge link, such as when a button carries it.
func (f MessageFit) ackLine(text string) string {
	if f.AckURL == "" {
		return ""
	}
	at := -1
	for _, form := range []string{f.AckURL, html.EscapeString(f.AckURL), SlackURL(f.AckURL), MarkdownURL(f.AckURL)} {
		if form != "" {
			at = max(at, strings.LastIndex(text, form))
		}
	}
	if at < 0 {
		return ""
	}
	line := text[strings.LastIndexByte(text[:at], '\n')+1:]
	line, _, _ = strings.Cut(line, "\n")
	line = strings.TrimSpace(line)
	if len(line) <= len(html.EscapeString(f.AckURL))+300 && !strayTag(f.Style, line) {
		if n, closing, _ := takeMessage(f.Style, line, len(line), 0, math.MaxInt); n == len(line) && closing == "" {
			return line
		}
	}
	return f.AckLink(text)
}

// AckLink is an acknowledge link of its own for text, in the channel's
// markup. In a Markdown channel, text without Markdown gets a plain address,
// since a Teams workflow is sent another kind of request for Markdown. It is
// empty when the address cannot be a link there.
func (f MessageFit) AckLink(text string) string {
	switch f.Style {
	case HTMLStyle:
		if link := LinkURL(f.AckURL); link != "" {
			return `<a href="` + html.EscapeString(link) + `">Acknowledge</a>`
		}
		return ""
	case SlackStyle:
		if link := SlackURL(f.AckURL); link != "" {
			return "<" + link + "|Acknowledge>"
		}
		return ""
	case MarkdownStyle:
		link := MarkdownURL(f.AckURL)
		if link == "" {
			return ""
		}
		if ContainsMarkdownSyntax(text) {
			return "[Acknowledge](" + link + ")"
		}
		return "Acknowledge: " + link
	}
	return "Acknowledge: " + f.AckURL
}

// strayTag reports a closing tag in line whose opening tag is not in it.
func strayTag(style MessageStyle, line string) bool {
	open := 0
	for style == HTMLStyle && line != "" {
		p := nextPiece(style, line)
		line = line[p.size:]
		switch p.kind {
		case openTag:
			open++
		case closeTag:
			open--
		}
		if open < 0 {
			return true
		}
	}
	return false
}

// SplitSlack divides text into parts of at most limit characters, for one
// section each, at line breaks where it can. A code block that spans two
// parts is closed in the first and opened again in the second.
func SplitSlack(text string, limit int) []string {
	var parts []string
	opened := ""
	for over(SlackStyle, text, limit) {
		n, closing, reopen := takeMessage(SlackStyle, text, limit-closeRoom, limit/2, math.MaxInt)
		if n <= len(opened) {
			// A single link or word longer than a section.
			n = firstChars(text, limit-closeRoom)
			if opened != "" {
				closing, reopen = "\n"+strings.TrimSpace(opened), opened
			}
		}
		opened = reopen
		if part := strings.Trim(text[:n], "\n"); !blank(SlackStyle, part) {
			parts = append(parts, part+closing)
		}
		text = reopen + strings.TrimLeft(text[n:], "\n")
	}
	if !blank(SlackStyle, text) || len(parts) == 0 {
		parts = append(parts, text)
	}
	return parts
}

// chars counts as the channels do for what a limit is stated in: UTF-16 code
// units, never fewer than the characters.
func chars(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}

func firstChars(s string, limit int) int {
	n := 0
	for i, r := range s {
		n += chars(string(r))
		if n > limit {
			return i
		}
	}
	return len(s)
}

// messageLen is the length of text in the channel's own count: Telegram
// counts what is left after the tags, the others count what is sent.
func messageLen(style MessageStyle, text string) int {
	if style != HTMLStyle {
		return chars(text)
	}
	n := 0
	for text != "" {
		p := nextPiece(style, text)
		n += p.chars
		text = text[p.size:]
	}
	return n
}

// over reports a text longer than limit. It reads no more of it than that
// takes.
func over(style MessageStyle, text string, limit int) bool {
	if style == HTMLStyle {
		return len(text) > maxHTMLBytes || messageLen(style, text) > limit
	}
	// No character has more than one unit for each of its bytes.
	return len(text) > limit && firstChars(text, limit) < len(text)
}

type pieceKind int

const (
	textPiece pieceKind = iota
	openTag
	closeTag
	fencePiece
)

// piece is the smallest part of a message that is kept or left out whole.
type piece struct {
	size, chars int
	kind        pieceKind
	name        string
}

// maxReferenceBytes is the length of the longest text referenceLen finds.
const maxReferenceBytes = 11

// referenceLen is the length of the character reference s starts with, such as
// &amp; or &#34; or &#x22; and 0 when there is none.
func referenceLen(s string) int {
	end := strings.IndexByte(s[:min(len(s), maxReferenceBytes)], ';')
	if end < 0 || s[0] != '&' {
		return 0
	}
	name, least, most, fits := s[1:end], 2, 8, isLetter
	switch {
	case strings.HasPrefix(name, "#x"):
		name, least, most, fits = name[2:], 1, 6, isHexDigit
	case strings.HasPrefix(name, "#"):
		name, least, fits = name[1:], 1, isDigit
	}
	if len(name) < least || len(name) > most {
		return 0
	}
	for i := range len(name) {
		if !fits(name[i]) {
			return 0
		}
	}
	return end + 1
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool { return isDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

var (
	bareLink      = regexp.MustCompile(`^https?://[^\s<>|)\]"]+`)
	htmlTag       = regexp.MustCompile(`^<(/?)([a-zA-Z][a-zA-Z0-9-]*)[^<>]*>`)
	angleLink     = regexp.MustCompile(`^<[^<>\n]+>`)
	mention       = regexp.MustCompile(`^<at [^<>\n]*>[^<>\n]*</at>`)
	markdownLink  = regexp.MustCompile(`^!?\[(?:\\.|[^\[\]\\\n])*\]\([^()\n]*\)`)
	markdownBreak = regexp.MustCompile("^\\\\[!-/:-@\\[-`{-~]")
)

func nextPiece(style MessageStyle, s string) piece {
	whole := func(size int) piece { return piece{size: size, chars: chars(s[:size])} }
	switch c := s[0]; {
	case c == 'h' && strings.HasPrefix(s, "http"):
		if m := bareLink.FindString(s); m != "" {
			return whole(len(m))
		}
	case c == '&' && style != PlainStyle:
		if m := s[:referenceLen(s)]; m != "" {
			if style == HTMLStyle {
				return piece{size: len(m), chars: telegramChars(m)}
			}
			return whole(len(m))
		}
	case c == '<' && style == HTMLStyle:
		if m := htmlTag.FindStringSubmatch(s); m != nil {
			kind := openTag
			if m[1] != "" {
				kind = closeTag
			}
			return piece{size: len(m[0]), kind: kind, name: strings.ToLower(m[2])}
		}
	case c == '<' && style != PlainStyle:
		if m := mention.FindString(s); m != "" {
			return whole(len(m))
		}
		if m := angleLink.FindString(s); m != "" {
			return whole(len(m))
		}
	case c == '`' && (style == SlackStyle || style == MarkdownStyle) && strings.HasPrefix(s, "```"):
		n := 3
		if style == MarkdownStyle {
			n = len(s) - len(strings.TrimLeft(s, "`"))
		}
		return piece{size: n, chars: n, kind: fencePiece}
	case style == MarkdownStyle && (c == '[' || c == '!'):
		if m := markdownLink.FindString(s); m != "" {
			return whole(len(m))
		}
	case style == MarkdownStyle && c == '\\':
		if m := markdownBreak.FindString(s); m != "" {
			return whole(len(m))
		}
	}
	_, size := utf8.DecodeRuneInString(s)
	return whole(size)
}

// telegramChars is what Telegram counts for a character reference. It knows
// four names and the numbers of characters; any other shows as written.
func telegramChars(reference string) int {
	switch reference {
	case "&lt;", "&gt;", "&amp;", "&quot;":
		return 1
	}
	if reference[1] == '#' {
		if shown := html.UnescapeString(reference); shown != "\uFFFD" {
			return chars(shown)
		}
	}
	return len(reference)
}

// joined reports whether a character belongs to the one before it: an accent,
// a skin tone, or a part of a combined emoji.
func joined(before, after rune) bool {
	return before == '\u200d' || after == '\u200d' || unicode.In(after, unicode.Mn, unicode.Me) || after >= 0x1F3FB && after <= 0x1F3FF
}

// openTags are the tags open at one place of a message, innermost first. Each
// is a link to the ones around it, which many places share.
type openTags struct {
	name   string
	outer  *openTags
	inLink bool
	// closing is the length of all their closing tags.
	closing int
}

func (t *openTags) open(name string) *openTags {
	tag := &openTags{name: name, outer: t, inLink: name == "a", closing: len(name) + len("</>")}
	if t != nil {
		tag.inLink = tag.inLink || t.inLink
		tag.closing += t.closing
	}
	return tag
}

// takeMessage is how much of text to keep within limit characters and, with
// its closing tags, within maxBytes. It prefers to stop at a line break, then
// at a space, when one is past near. closing ends the markup that is open
// there, and reopen starts open code again.
func takeMessage(style MessageStyle, text string, limit, near, maxBytes int) (size int, closing, reopen string) {
	type stop struct {
		size, chars int
		tags        *openTags
		fence       string
	}
	var tags *openTags
	fence, used, pos := "", 0, 0
	var hard, space, line stop
	for pos < len(text) {
		p := nextPiece(style, text[pos:])
		if used+p.chars > limit {
			break
		}
		raw := text[pos : pos+p.size]
		pos, used = pos+p.size, used+p.chars
		switch p.kind {
		case openTag:
			if p.name != "br" {
				tags = tags.open(p.name)
			}
		case closeTag:
			if tags != nil && tags.name == p.name {
				tags = tags.outer
			}
		case fencePiece:
			if fence == "" {
				fence = raw
			} else if len(raw) >= len(fence) {
				fence = ""
			}
		}
		if tags != nil && pos > maxBytes-tags.closing || pos > maxBytes {
			break
		}
		if tags != nil && tags.inLink {
			continue
		}
		before, _ := utf8.DecodeLastRuneInString(raw)
		after, _ := utf8.DecodeRuneInString(text[pos:])
		if pos < len(text) && p.kind == textPiece && joined(before, after) {
			continue
		}
		hard = stop{pos, used, tags, fence}
		if raw == "\n" {
			line = hard
		}
		if raw == " " || raw == "\n" {
			space = hard
		}
	}
	end := hard
	if hard.size < len(text) {
		if line.size > 0 && line.chars >= near {
			end = line
		} else if space.size > 0 && space.chars >= near {
			end = space
		}
	}
	if end.fence != "" {
		return end.size, "\n" + end.fence, end.fence + "\n"
	}
	if closing = openSpans(style, text[:end.size]); closing == "`" {
		reopen = closing
	}
	if end.tags != nil {
		var b strings.Builder
		b.Grow(end.tags.closing)
		for tag := end.tags; tag != nil; tag = tag.outer {
			b.WriteString("</" + tag.name + ">")
		}
		closing += b.String()
	}
	return end.size, closing, reopen
}

// openSpans closes bold and code that the last line of head leaves open.
func openSpans(style MessageStyle, head string) string {
	if style != SlackStyle && style != MarkdownStyle {
		return ""
	}
	last := strings.ReplaceAll(head[strings.LastIndexByte(head, '\n')+1:], "\\`", "")
	if strings.Count(strings.ReplaceAll(last, "```", ""), "`")%2 == 1 {
		return "`"
	}
	if style == MarkdownStyle && strings.Count(strings.ReplaceAll(last, `\*`, ""), "**")%2 == 1 {
		return "**"
	}
	return ""
}
