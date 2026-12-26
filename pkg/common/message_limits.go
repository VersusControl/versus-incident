package common

import (
	"encoding/json"
	"maps"
	"strings"

	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// What each channel accepts, from its documentation. A message over a limit
// is refused, and refused again on every retry, so a sender shortens it
// first.
const (
	// maxSlackSectionChars is the longest text of a section block.
	maxSlackSectionChars = 3000
	// maxSlackMessageChars keeps a message to a few sections. Slack cuts the
	// end off a message above 40,000 characters and refuses blocks that are
	// too long together, without stating that length.
	maxSlackMessageChars = 12000
	// maxSlackButtonURL is the longest address of a button.
	maxSlackButtonURL = 3000
	// maxTelegramChars is the longest text of a message, counted after its
	// tags are read.
	maxTelegramChars = 4096
	// maxTeamsBytes and maxLarkBytes are just under the largest webhook
	// request, 28 KB and 20 KB.
	maxTeamsBytes = 27 << 10
	maxLarkBytes  = 19 << 10
	// maxViberChars is the longest text of a message; maxViberBytes is just
	// under the largest request, 30 KB.
	maxViberChars = 7000
	maxViberBytes = 29 << 10
)

// ackAddress is the incident's acknowledge address, or "".
func ackAddress(i *m.Incident) string {
	if i == nil || i.Content == nil {
		return ""
	}
	address, _ := (*i.Content)["AckURL"].(string)
	return address
}

func shortenForSlack(alert alertText, ackURL string) string {
	text, _ := utils.MessageFit{Style: utils.SlackStyle, MaxChars: maxSlackMessageChars, AckURL: ackURL, Notice: utils.ShortenedIncident, Facts: alert.facts}.Fit(alert.text, nil)
	return text
}

func shortenForTelegram(alert alertText, ackURL string) string {
	text, _ := utils.MessageFit{Style: utils.HTMLStyle, MaxChars: maxTelegramChars, AckURL: ackURL, Notice: utils.ShortenedIncident, Facts: alert.facts}.Fit(alert.text, nil)
	return text
}

// shortenForViber measures the text with room for the request around it.
func shortenForViber(alert alertText, ackURL, notice string) (string, error) {
	return utils.MessageFit{Style: utils.PlainStyle, MaxChars: maxViberChars, MaxBytes: maxViberBytes - 1<<10, AckURL: ackURL, Notice: notice, Facts: alert.facts}.
		Fit(alert.text, func(s string) ([]byte, error) { return json.Marshal(s) })
}

func larkMessage(alert alertText, i *m.Incident, notice string) (*utils.LarkMessage, error) {
	text, err := utils.MessageFit{Style: utils.MarkdownStyle, MaxBytes: maxLarkBytes, AckURL: ackAddress(i), Notice: notice, Facts: alert.facts}.
		Fit(alert.text, func(s string) ([]byte, error) { return json.Marshal(utils.CreateLarkMessage(s, i.Resolved)) })
	if err != nil {
		return nil, err
	}
	return utils.CreateLarkMessage(text, i.Resolved), nil
}

// minTeamsFieldBytes is kept for the incident's own fields beside a long text.
const minTeamsFieldBytes = 4 << 10

// teamsPayload is the request for a Teams webhook. A workflow that takes a
// plain text also gets the incident's own fields; they are shortened, largest
// first, to what the text leaves, so the whole request fits.
func teamsPayload(webhookURL string, alert alertText, i *m.Incident, notice string) ([]byte, error) {
	text := alert.text
	convert := func(s string) ([]byte, error) { return utils.ConvertToTeamsPayload(webhookURL, s, &m.Incident{}) }
	fit := utils.MessageFit{Style: utils.MarkdownStyle, MaxBytes: maxTeamsBytes, AckURL: ackAddress(i), Notice: notice, Facts: alert.facts}
	if i == nil || i.Content == nil || utils.IsTeamsConnectorURL(webhookURL) || utils.ContainsMarkdownSyntax(text) {
		text, err := fit.Fit(text, convert)
		if err != nil {
			return nil, err
		}
		return convert(text)
	}
	fields := maps.Clone(*i.Content)
	delete(fields, "messageText")
	least, err := utils.FitFields(fields, minTeamsFieldBytes)
	if err != nil {
		return nil, err
	}
	reserved, err := json.Marshal(least)
	if err != nil {
		return nil, err
	}
	fit.MaxBytes -= len(reserved)
	if text, err = fit.Fit(text, convert); err != nil {
		return nil, err
	}
	message, err := convert(text)
	if err != nil {
		return nil, err
	}
	if fields, err = utils.FitFields(fields, maxTeamsBytes-len(message)); err != nil {
		return nil, err
	}
	return utils.ConvertToTeamsPayload(webhookURL, text, &m.Incident{Content: &fields})
}

const (
	// maxMailBytes is the longest page of a mail. Common mail servers take more,
	// but up to 16 mails are held at once while a server is slow, each a third
	// longer than its page.
	maxMailBytes = 2 << 20
	// maxMailFieldBytes is what the incident's fields are shortened to for a
	// mail over that; escaping makes a character at most five times longer. A
	// template that shows a field many times gets less, down to
	// minMailFieldBytes.
	maxMailFieldBytes = 512 << 10
	minMailFieldBytes = 2 << 10
	// maxMailFieldText is how much of one value the functions of a mail's
	// template use.
	maxMailFieldText = 1 << 20
	// maxMailLine is the longest line of a mail without its line end; servers
	// may refuse a longer one (RFC 5321, 4.5.3.1.6).
	maxMailLine = 998
)

// shortMailIncident is the incident with its largest fields shortened to limit
// bytes together.
func shortMailIncident(i *m.Incident, limit int) (*m.Incident, error) {
	fields, err := utils.FitFields(*i.Content, limit)
	if err != nil {
		return nil, err
	}
	short := *i
	short.Content = &fields
	return &short, nil
}

// noteShortened puts the notice at the end of a mail's page.
func noteShortened(body string) string {
	note := "<p>" + utils.ShortenedIncident + "</p>"
	const end = "</body>"
	for at := strings.LastIndexByte(body, '<'); at >= 0; at = strings.LastIndexByte(body[:at], '<') {
		if len(body)-at >= len(end) && strings.EqualFold(body[at:at+len(end)], end) {
			return body[:at] + note + body[at:]
		}
	}
	return body + note
}

func hasLongLine(body string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if len(line) > maxMailLine {
			return true
		}
	}
	return false
}
