package common

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"html"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/VersusControl/versus-incident/pkg/logging"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// An alert is not lost for its shape or its formatting. When a template cannot
// show it, a short version is sent in its place. When a channel answers that
// it does not take the message as it is, the text is sent once more without
// formatting. An error without such an answer is never followed by a second
// message, because the first one may have arrived.

const (
	shortVersionText = "The message template could not show this alert, so this is a short version. Open the incident in Versus to read the full alert."
	plainVersionText = "The channel did not accept the formatting of this alert, so it is sent as plain text. Open the incident in Versus to read the full alert."

	tooSlowText = "Preparing the full message took too long, so this is a short version. Open the incident in Versus to read the full alert."
	// tooSlowNotice ends a message of which only the start was ready in time.
	tooSlowNotice = "This message is not complete, because preparing it took too long. Open the incident in Versus to read all of it."

	noTurnText = "Too many large alerts arrived at once, so this is a short version. Open the incident in Versus to read the full alert."

	stoppedText = "Versus stopped while it was sending this alert, so this is a short version. Open the incident in Versus to read the full alert."

	// NoteShortVersion and the others say on an incident how an alert that
	// arrived differs from the one its template makes.
	NoteShortVersion = "Sent as a short version, because the message template could not show this alert. The log of Versus names the template and the error."
	NoteTooSlow      = "Sent as a short version, because preparing the full message took too long. If this happens often, give Versus more CPU, or make the message template simpler."
	NoteStartOnly    = "Only the start of the message was sent, because preparing it took too long. If this happens often, give Versus more CPU, or make the message template simpler."
	NoteNoTurn       = "Sent as a short version, because too many large alerts arrived at once. Check what sends so many of them."
	NotePlainText    = "Sent as plain text, because the channel did not accept the formatting of this alert. The log of Versus names the template."
	NoteStopped      = "Sent as a short version, because Versus stopped while it was sending the full alert."
)

const (
	// maxFactChars bounds each fact of a short version.
	maxFactChars = 300
	// maxPlainChars and maxPlainBytes are what a text without formatting has
	// in every channel, with room for the lines after it.
	maxPlainChars = 3000
	maxPlainBytes = 12 << 10
	// maxPlainAddress is the longest address, as JSON, in those lines.
	maxPlainAddress = 2 << 10
)

// formatRefusal is the answer of a channel that took nothing and will never
// take the same message. reason is a code or status and holds no alert text.
type formatRefusal struct {
	reason string
	err    error
}

func (r *formatRefusal) Error() string { return r.err.Error() }
func (r *formatRefusal) Unwrap() error { return r.err }

var templateWarnings = new(logging.Throttle)

// sendOnceMore sends a message and, when the channel refuses its formatting,
// the plain one. Both share the time of one send, and neither is sent after last.
// The note is empty when the
// alert arrived as its template makes it; sent is the note of the message. path is
// empty for a message no template made.
func (s *sendScope) sendOnceMore(last time.Time, channel, path, sent string, message, plain func(ctx context.Context) error) (note string, err error) {
	ctx, cancel := s.beginBefore(last)
	defer cancel()
	key := channel + " formatting " + path
	err = message(ctx)
	var refused *formatRefusal
	if !errors.As(err, &refused) {
		if err == nil {
			templateWarnings.Clear(key, "alert: %s takes the formatting of alerts again", channel)
			return sent, nil
		}
		return "", err
	}
	if path == "" {
		templateWarnings.Fail(slog.LevelWarn, key, "refused", "alert: %s did not accept the short version of an alert (%s), so it is sent as plain text; check that the settings of the channel allow formatted messages", channel, refused.reason)
	} else {
		templateWarnings.Fail(slog.LevelWarn, key, "refused", "alert: %s did not accept the formatting of an alert (%s), so the alert is sent as plain text; check that the template %s escapes the values it shows", channel, refused.reason, path)
	}
	if err = plain(ctx); err != nil {
		return "", err
	}
	return cmp.Or(sent, NotePlainText), nil
}

// noteOf is the note of a message that was sent, and its error otherwise.
func noteOf(note string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return note, nil
}

// failingPlaces are the warnings of each template that failed: one for each
// place in it, whatever the values there are.
var failingPlaces = struct {
	sync.Mutex
	of map[string]map[string]bool
}{of: map[string]map[string]bool{}}

// templateFailed logs which template could not show an alert, and where.
func templateFailed(channel, path string, err error) {
	reason, key := templateErrorText(err), channel+" "+path
	place := key + " " + templatePlace.FindString(err.Error())
	if errors.Is(err, errNoTurn) {
		templateWarnings.Fail(slog.LevelWarn, channel+" no turn", "busy", "alert: too many large alerts arrive at once, so %s gets a short version of some; check what sends so many alerts over %d KB, and that Versus gets enough CPU", channel, minTurnBytes>>10)
		return
	}
	tooSlow := errors.Is(err, utils.ErrTemplateTooSlow)
	if tooSlow {
		place = key + " too slow" // wherever it was when its time ended
	}
	failingPlaces.Lock()
	if failingPlaces.of[key] == nil {
		failingPlaces.of[key] = map[string]bool{}
	}
	failingPlaces.of[key][place] = true
	failingPlaces.Unlock()
	if tooSlow {
		templateWarnings.Fail(slog.LevelWarn, place, "slow", "alert: preparing the %s message of an alert took too long, so a shorter one is sent; check that Versus gets enough CPU, and that the template %s has no long loops", channel, path)
		return
	}
	templateWarnings.Fail(slog.LevelWarn, place, "template", "alert: the %s template %s could not show an alert, so a short version is sent; correct the template: %s", channel, path, reason)
}

func templateWorked(channel, path string) {
	key := channel + " " + path
	failingPlaces.Lock()
	places := failingPlaces.of[key]
	delete(failingPlaces.of, key)
	failingPlaces.Unlock()
	for place := range places {
		templateWarnings.Clear(place, "alert: the %s template %s shows alerts again", channel, path)
	}
}

var (
	templatePlace  = regexp.MustCompile(`^template: [^\n]*?: executing "[^"\n]*" at <[^\n]*?>: `)
	templateReason = regexp.MustCompile(`^(?:can't evaluate field \w+ in type [\w.*{}\[\] ]+|wrong type for value; expected [\w.*{}\[\] ]+; got [\w.*{}\[\] ]+|nil pointer evaluating [\w.*{}\[\] ]+|error calling \w+|range can't iterate over|wrong number of args for \w+)`)
)

// templateErrorText is the error of a template without anything from the alert:
// the place in the template, and what went wrong when that names only types.
func templateErrorText(err error) string {
	var parse *templateParseError
	if errors.As(err, &parse) {
		return utils.OneLine(utils.SafeErrorText(parse.err), maxFactChars)
	}
	if errors.Is(err, utils.ErrTemplateTooLarge) || errors.Is(err, errRenderedFull) {
		return "it makes or reads too much for one message"
	}
	text := err.Error()
	place := templatePlace.FindString(text)
	if place == "" {
		return "the template stopped with an error"
	}
	reason := templateReason.FindString(text[len(place):])
	if reason == "" {
		reason = "it does not work with the value of this alert"
	}
	return place + reason
}

// templateParseError is a template file that is missing or not valid. Its text
// comes from the file alone.
type templateParseError struct{ err error }

func (e *templateParseError) Error() string { return "failed to parse template: " + e.err.Error() }
func (e *templateParseError) Unwrap() error { return e.err }

// shortReason is what a short version and its incident say of a template that
// ended with err.
func shortReason(err error) (text, note string) {
	switch {
	case errors.Is(err, utils.ErrTemplateTooSlow):
		return tooSlowText, NoteTooSlow
	case errors.Is(err, errNoTurn):
		return noTurnText, NoteNoTurn
	}
	return shortVersionText, NoteShortVersion
}

// contentOf is the fields of an incident, which may have none.
func contentOf(i *m.Incident) map[string]interface{} {
	if i == nil || i.Content == nil {
		return nil
	}
	return *i.Content
}

// ownSource is a source that Versus names for itself. The agent templates leave
// it out too.
var ownSource = regexp.MustCompile(`^(anomaly:|intel:slo$)`)

// alertFacts is what is known of any alert, one fact on each line. Reading it
// depends on no type of any field.
func alertFacts(i *m.Incident) []string { return factsWith(titleOf(i), i) }

func factsWith(title string, i *m.Incident) []string {
	alert := utils.NewFoldedPayload(contentOf(i))
	if title == "" {
		title = "Alert"
	}
	status := "Firing"
	if i != nil && i.Resolved {
		status = "Resolved"
	}
	lines := []string{fact(title), "Status: " + status}
	for _, known := range []struct{ name, value string }{{"Severity", alert.Severity()}, {"Service", alert.Service()}, {"Source", alert.Source()}} {
		if value := fact(known.value); value != "" && !(known.name == "Source" && ownSource.MatchString(value)) {
			lines = append(lines, known.name+": "+value)
		}
	}
	return lines
}

// titleOf is the title of an alert, or the start of its text when it has none.
func titleOf(i *m.Incident) string {
	alert := utils.DescribeAlert(contentOf(i))
	return fact(cmp.Or(alert.Title, alert.Text))
}

// names reports whether a text without markup says that it is about the alert
// with this title.
func names(shown, title string) bool {
	letters := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsNumber(r) {
				return unicode.ToLower(r)
			}
			return -1 // spaces, and what markup or escaping adds
		}, html.UnescapeString(s))
	}
	if wanted := letters(title); wanted != "" {
		return strings.Contains(letters(shown), wanted)
	}
	return title != "" && strings.Contains(shown, title)
}

func fact(s string) string {
	return utils.OneLine(strings.TrimSpace(utils.ValidText(utils.FirstBytes(s, 4*maxFactChars))), maxFactChars)
}

// incidentAddress is the page of the incident in Versus, or "".
func (s *sendScope) incidentAddress(i *m.Incident) string {
	if s.publicHost == "" || i == nil || i.ID == "" {
		return ""
	}
	return plainAddress(strings.TrimRight(s.publicHost, "/") + "/incidents/" + url.PathEscape(i.ID))
}

// plainAddress is address when it is a web address of a length that fits any
// message.
func plainAddress(address string) string {
	if len(address) > maxPlainAddress {
		return ""
	}
	link := utils.MarkdownURL(address)
	if encoded, err := json.Marshal(link); err != nil || len(encoded) > maxPlainAddress {
		return ""
	}
	return link
}

// shortVersion is a message in the markup of a channel with the facts of an
// alert, why it holds no more, and its links. plain leaves the markup out, for a
// Teams workflow that takes text.
func (s *sendScope) shortVersion(channel string, style utils.MessageStyle, i *m.Incident, why, ackURL string, plain bool) string {
	lines := []string{}
	for _, line := range alertFacts(i) {
		lines = append(lines, escapeFor(channel, style, line))
	}
	if !plain {
		mark := map[utils.MessageStyle]string{utils.SlackStyle: "*%*", utils.MarkdownStyle: "**%**", utils.HTMLStyle: "<b>%</b>"}[style]
		if mark != "" {
			lines[0] = strings.Replace(mark, "%", lines[0], 1)
		}
	}
	lines = append(lines, "", why)
	for _, link := range []struct{ label, address string }{{incidentLabel, s.incidentAddress(i)}, {"Acknowledge", plainAddress(ackURL)}} {
		if link.address != "" {
			lines = append(lines, linkLine(style, link.label, link.address, plain))
		}
	}
	return strings.Join(lines, "\n")
}

const incidentLabel = "Open the incident"

// escapeFor makes a text safe in the markup of a channel.
func escapeFor(channel string, style utils.MessageStyle, text string) string {
	switch {
	case style == utils.SlackStyle:
		return utils.EscapeSlack(text)
	case channel == "lark" && style == utils.MarkdownStyle:
		return utils.EscapeLark(text)
	case style == utils.MarkdownStyle:
		return utils.EscapeTeams(text)
	case style == utils.HTMLStyle:
		return html.EscapeString(text)
	}
	return text
}

// linkLine is a link in the markup of a channel, or its address for plain text.
func linkLine(style utils.MessageStyle, label, address string, plain bool) string {
	switch {
	case style == utils.SlackStyle:
		return "<" + utils.SlackURL(address) + "|" + label + ">"
	case style == utils.HTMLStyle:
		return `<a href="` + html.EscapeString(address) + `">` + label + "</a>"
	case style == utils.MarkdownStyle && !plain:
		return "[" + label + "](" + address + ")"
	}
	return label + ": " + address
}

// missingFacts is what start, the first part of a message, does not say of an
// alert, one fact on each line, and the link to its incident. plain is as in
// shortVersion. named reports whether start says which alert it is about.
func (s *sendScope) missingFacts(channel string, style utils.MessageStyle, i *m.Incident, start string, plain bool) (missing string, named bool) {
	shown := utils.PlainText(style, start)
	words := func(s string) string {
		return " " + strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }), " ") + " "
	}
	said := words(shown)
	title := titleOf(i)
	lines := []string{}
	for at, line := range factsWith(title, i) {
		if at == 0 {
			if named = names(shown, title); !named {
				lines = append(lines, escapeFor(channel, style, line))
			}
			continue
		}
		_, value, _ := strings.Cut(line, ": ")
		if known := words(value); strings.TrimSpace(known) == "" && !strings.Contains(shown, value) || !strings.Contains(said, known) {
			lines = append(lines, escapeFor(channel, style, line))
		}
	}
	if address := s.incidentAddress(i); address != "" && !strings.Contains(shown, address) {
		lines = append(lines, linkLine(style, incidentLabel, address, plain))
	}
	return strings.Join(lines, "\n"), named
}

// ShortSender sends the short version of an alert without running its template.
// It is for an alert that ended the process when it was sent in full: only the
// title, status, severity, service, source and links are read. Every provider
// for alerts has it. The note says so on the incident.
type ShortSender interface {
	SendShortVersion(i *m.Incident) (note string, err error)
}

// stoppedVersion is the short version for ShortSender.
func (s *sendScope) stoppedVersion(channel string, style utils.MessageStyle, i *m.Incident, plain bool) string {
	return s.shortVersion(channel, style, i, stoppedText, ackAddress(i), plain)
}

// plainVersion is a rendered message without its formatting, for a channel
// that refused it, with the links to act on it.
func (s *sendScope) plainVersion(style utils.MessageStyle, rendered alertText, i *m.Incident, ackURL string) (string, error) {
	ackURL = plainAddress(ackURL)
	text, err := utils.MessageFit{Style: utils.PlainStyle, MaxChars: maxPlainChars, MaxBytes: maxPlainBytes, AckURL: ackURL, Notice: utils.ShortenedIncident, Facts: utils.PlainText(style, rendered.facts)}.
		Fit(strings.TrimSpace(utils.ValidText(utils.PlainText(style, rendered.text))), func(s string) ([]byte, error) { return json.Marshal(s) })
	if err != nil {
		return "", err
	}
	lines := []string{text, "", plainVersionText}
	if link := s.incidentAddress(i); link != "" && !strings.Contains(text, link) {
		lines = append(lines, incidentLabel+": "+link)
	}
	if ackURL != "" && !strings.Contains(text, ackURL) {
		lines = append(lines, "Acknowledge: "+ackURL)
	}
	return strings.Join(lines, "\n"), nil
}
