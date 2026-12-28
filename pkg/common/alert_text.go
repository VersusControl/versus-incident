package common

import (
	"bytes"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"

	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// maxRenderedBytes is how much of a rendered alert is kept: several times what
// any chat channel shows, whatever the characters. A template that repeats a
// large field, or an alert with very many entries, stops there.
const maxRenderedBytes = 64 << 10

// errRenderedFull ends a template that wrote more than was asked for.
var errRenderedFull = errors.New("the rendered text is over its limit")

// boundedBuffer keeps the first limit bytes written to it and refuses the rest.
type boundedBuffer struct {
	kept  bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.kept.Len(); len(p) > room {
		n, _ := b.kept.Write(p[:room])
		return n, errRenderedFull
	}
	return b.kept.Write(p)
}

func (b *boundedBuffer) String() string { return b.kept.String() }

// alertText is a rendered alert, or the short version of it when its template
// failed. note says so on the incident. facts are what a text that was cut has
// lost of the alert; the text ends with them, and so does a shorter one.
type alertText struct{ text, note, facts string }

// renderAlertText renders an alert for a chat channel, with the content it
// shows. It always has a text: one the template cannot show is replaced by a
// short version.
func (s *sendScope) renderAlertText(channel, path string, style utils.MessageStyle, i *m.Incident, content map[string]interface{}) alertText {
	return s.renderAlertTextWithin(channel, path, style, i, content, awsIssueBudgets[channel])
}

// renderAlertTextWithin is renderAlertText with the budget an AWS issue alert
// is fitted to.
func (s *sendScope) renderAlertTextWithin(channel, path string, style utils.MessageStyle, i *m.Incident, content map[string]interface{}, budget awsIssueBudget) alertText {
	ackURL, _ := content["AckURL"].(string)
	tmpl, err := parseAlertTemplate(path)
	if err == nil {
		var text string
		err = s.inTurn(content, func() (err error) {
			text, err = executeChannelAlert(budget, tmpl, content)
			return err
		})
		if err == nil {
			templateWorked(channel, path)
			return alertText{text: text}
		}
		if cut, ok := s.cutAlertText(channel, style, tmpl, i, text, ackURL, err); ok {
			if cut.note == "" {
				templateWorked(channel, path)
			} else {
				templateFailed(channel, path, err)
			}
			return cut
		}
	}
	templateFailed(channel, path, err)
	// A Teams workflow gets the kind of request it gets from the template.
	plain := style == utils.MarkdownStyle && tmpl != nil && !utils.ContainsMarkdownSyntax(ownText(tmpl))
	why, note := shortReason(err)
	return alertText{text: s.shortVersion(channel, style, i, why, ackURL, plain), note: note}
}

func parseAlertTemplate(path string) (*template.Template, error) {
	tmpl, err := template.New(filepath.Base(path)).Funcs(utils.GetTemplateFuncMaps()).ParseFiles(path)
	if err != nil {
		return nil, &templateParseError{err}
	}
	for _, t := range tmpl.Templates() {
		utils.BoundLoops(t.Tree)
	}
	return tmpl, nil
}

// executeAlertTemplate renders an alert. A template that writes more than
// maxRenderedBytes, whose functions do too much, or that is not done in time
// gives both the start of the text and the error.
func executeAlertTemplate(tmpl *template.Template, content map[string]interface{}) (string, error) {
	out := boundedBuffer{limit: maxRenderedBytes}
	err := withoutPanic(func() error { return tmpl.Execute(&out, content) })
	if err == nil || errors.Is(err, errRenderedFull) || errors.Is(err, utils.ErrTemplateTooSlow) || errors.Is(err, utils.ErrTemplateTooLarge) {
		return out.String(), err
	}
	return "", err
}

// awsIssueBudget is the size an AWS issue alert is fitted to on a channel,
// and how the channel counts it.
type awsIssueBudget struct {
	size    int
	measure func(string) int
}

var awsIssueBudgets = map[string]awsIssueBudget{
	utils.ChannelSlack:    {utils.SlackAlertBudget, utils.UTF16Length},
	utils.ChannelTelegram: {utils.TelegramAlertBudget, utils.UTF16Length},
	utils.ChannelMSTeams:  {utils.MSTeamsAlertBudget, utils.JSONLength},
	utils.ChannelViber:    {utils.ViberAlertBudget, utils.UTF16Length},
}

// executeChannelAlert renders an alert for one channel. An AWS issue alert is
// fitted to the channel's budget by leaving out its lower-priority lines
// first, so it is not cut at the channel's limit.
func executeChannelAlert(budget awsIssueBudget, tmpl *template.Template, content map[string]interface{}) (string, error) {
	if budget.measure == nil || !utils.IsAWSIssueIncident(content) {
		return executeAlertTemplate(tmpl, content)
	}
	return utils.FitAWSIssueAlert(content, budget.size, budget.measure, func(fitted map[string]interface{}) (string, error) {
		return executeAlertTemplate(tmpl, fitted)
	})
}

// cutAlertText makes a message of the start of a text whose template was
// stopped with err. It says that some is missing, and has what the start does
// not say of the title, status, severity, service and source, the link to the
// incident, and the acknowledge link when the template shows one. The answer is
// false when the start is of no use, because it does not say what the alert is
// about. So long a text that it is over the limit always is of use.
func (s *sendScope) cutAlertText(channel string, style utils.MessageStyle, tmpl *template.Template, i *m.Incident, text, ackURL string, err error) (alertText, bool) {
	start, full := utils.WholeStart(style, text), errors.Is(err, errRenderedFull)
	if start == "" {
		return alertText{}, full // so much of nothing; the sender says so
	}
	markdown := style == utils.MarkdownStyle && utils.ContainsMarkdownSyntax(ownText(tmpl))
	facts, named := s.missingFacts(channel, style, i, start, !markdown && !utils.ContainsMarkdownSyntax(start))
	if !full && !named {
		return alertText{}, false
	}
	cut := alertText{facts: facts}
	fit := utils.MessageFit{Style: style, AckURL: ackURL, Notice: utils.ShortenedIncident, Facts: cut.facts}
	if errors.Is(err, utils.ErrTemplateTooSlow) {
		fit.Notice, cut.note = tooSlowNotice, NoteStartOnly
	}
	cut.text = fit.CutOff(start, markdown, strings.Contains(templateSource(tmpl), "AckURL"))
	return cut, true
}

// withoutPanic turns a panic of a template into an error.
func withoutPanic(run func() error) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("the template ended with a panic")
		}
	}()
	return run()
}

func templateSource(tmpl *template.Template) string {
	var source strings.Builder
	for _, t := range tmpl.Templates() {
		if t.Tree != nil {
			source.WriteString(t.Root.String())
		}
	}
	return source.String()
}

// ownText is what the template writes for any alert.
func ownText(tmpl *template.Template) string {
	return templateAction.ReplaceAllString(templateSource(tmpl), "")
}

var templateAction = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
