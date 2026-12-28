package utils

import (
	"html"
	"regexp"
	"strings"
)

var (
	telegramAnchor = regexp.MustCompile(`(?i)<a\s[^<>"']*["']([^"'<>]*)["'][^<>]*>([^<>]*)</a>`)
	telegramTag    = regexp.MustCompile(`(?i)</?(?:b|strong|i|em|u|ins|s|strike|del|a|code|pre|blockquote|span|tg-spoiler|tg-emoji)(?:\s[^<>]*)?>`)
	slackLink      = regexp.MustCompile(`<(https?://[^<>|\s]*)(?:\|([^<>]*))?>`)
	markdownURL    = regexp.MustCompile(`\[([^\[\]]*)\]\((https?://[^()\s]*)\)`)
	numberedChar   = regexp.MustCompile(`&#[0-9]{1,7};`)

	slackUnescaper = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
)

// PlainText is a rendered message without the markup of its channel. A link
// becomes its label and its address. What is no markup stays.
func PlainText(style MessageStyle, text string) string {
	switch style {
	case HTMLStyle:
		text = replaceLinks(telegramAnchor, text, 2, 1)
		return html.UnescapeString(telegramTag.ReplaceAllString(text, ""))
	case SlackStyle:
		return slackUnescaper.Replace(replaceLinks(slackLink, text, 2, 1))
	case MarkdownStyle:
		text = strings.ReplaceAll(replaceLinks(markdownURL, text, 1, 2), "**", "")
		text = markdownEscape.ReplaceAllString(text, "$1")
		return numberedChar.ReplaceAllStringFunc(text, html.UnescapeString)
	}
	return text
}

// replaceLinks writes each link as its label and its address, which are the
// given groups of link.
func replaceLinks(link *regexp.Regexp, text string, label, address int) string {
	var b strings.Builder
	last := 0
	for _, at := range link.FindAllStringSubmatchIndex(text, -1) {
		b.WriteString(text[last:at[0]])
		last = at[1]
		to := text[at[2*address]:at[2*address+1]]
		if at[2*label] >= 0 {
			if name := strings.TrimSpace(text[at[2*label]:at[2*label+1]]); name != "" && name != to {
				b.WriteString(name + ": ")
			}
		}
		b.WriteString(to)
	}
	b.WriteString(text[last:])
	return b.String()
}
