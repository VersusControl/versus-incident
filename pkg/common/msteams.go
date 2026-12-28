package common

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

type MSTeamsProvider struct {
	sendScope
	client                      *http.Client
	kubernetesIssueTemplatePath string
	powerAutomateURL            string
	templatePath                string
}

// teamsTransport opens a connection for each request. On one that was used
// before, Go repeats a request with an Idempotency-Key when the connection ends
// without an answer, and tells only how the repeat went. The first one may have
// arrived all the same.
var teamsTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone() // it uses the proxy of the environment
	transport.DisableKeepAlives = true
	return transport
}()

func teamsClient() *http.Client {
	return withoutLosingAlerts(&http.Client{Transport: teamsTransport, Timeout: utils.ClientTimeout})
}

func NewMSTeamsProvider(cfg config.MSTeamsConfig) *MSTeamsProvider {
	return &MSTeamsProvider{
		client:                      teamsClient(),
		kubernetesIssueTemplatePath: cfg.KubernetesIssueTemplatePath,
		powerAutomateURL:            cfg.PowerAutomateURL,
		templatePath:                cfg.TemplatePath,
	}
}

// Name implements core.AlertProvider.
func (m *MSTeamsProvider) Name() string { return "msteams" }

// SendAlert implements core.AlertProvider.
func (t *MSTeamsProvider) SendAlert(i *m.Incident) error {
	_, err := t.SendAlertWithNote(i)
	return err
}

// SendAlertWithNote sends an alert. The note is what the incident says of an
// alert that arrived in another form than its template makes, or "".
func (t *MSTeamsProvider) SendAlertWithNote(i *m.Incident) (note string, err error) {
	tplPath := t.templateFor(i)
	last := t.lastMoment()
	content := contentOf(i)
	// An AWS issue alert sent to a workflow is its own card: the links become
	// buttons and the heading is accented by what the alert is. An Office 365
	// connector shows the Markdown text, links included.
	awsCard := utils.IsAWSIssueIncident(content) && !utils.IsTeamsConnectorURL(t.powerAutomateURL)
	budget := awsIssueBudgets[t.Name()]
	if awsCard {
		// The card, its buttons included, is fitted to the message limit.
		budget.measure = func(text string) int {
			encoded, _ := json.Marshal(utils.AWSIssueTeamsCard(text, contentOf(i)))
			return len(encoded)
		}
		content = utils.WithoutAlertLinks(content)
	}
	alert := t.renderAlertTextWithin(t.Name(), tplPath, utils.MarkdownStyle, i, content, budget)
	return t.sendOnceMore(last, t.Name(), tplPath, alert.note, func(ctx context.Context) error {
		if awsCard {
			payload, err := json.Marshal(utils.AWSIssueTeamsCard(alert.text, contentOf(i)))
			if err != nil {
				return fmt.Errorf("failed to prepare message payload: %w", err)
			}
			return t.post(ctx, deliveryKey(i), payload)
		}
		payload, err := teamsPayload(t.powerAutomateURL, alert, i, utils.ShortenedIncident)
		if err != nil {
			return fmt.Errorf("failed to prepare message payload: %w", err)
		}
		return t.post(ctx, deliveryKey(i), payload)
	}, func(ctx context.Context) error {
		text, err := t.plainVersion(utils.MarkdownStyle, alert, i, ackAddress(i))
		if err != nil {
			return err
		}
		payload, err := plainTeamsPayload(t.powerAutomateURL, text, utils.ContainsMarkdownSyntax(alert.text))
		if err != nil {
			return fmt.Errorf("failed to prepare message payload: %w", err)
		}
		return t.post(ctx, plainDeliveryKey(i), payload)
	})
}

func (t *MSTeamsProvider) templateFor(i *m.Incident) string {
	return utils.AlertTemplatePath(contentOf(i), utils.ChannelMSTeams, t.templatePath, t.kubernetesIssueTemplatePath)
}

// SendShortVersion implements ShortSender. The request is of the kind the
// template makes, which its file tells without running it.
func (t *MSTeamsProvider) SendShortVersion(i *m.Incident) (note string, err error) {
	tmpl, err := parseAlertTemplate(t.templateFor(i))
	card := err != nil || utils.ContainsMarkdownSyntax(ownText(tmpl))
	payload, err := plainTeamsPayload(t.powerAutomateURL, t.stoppedVersion(t.Name(), utils.PlainStyle, i, true), card)
	if err != nil {
		return "", fmt.Errorf("failed to prepare message payload: %w", err)
	}
	ctx, cancel := t.begin()
	defer cancel()
	return noteOf(NoteStopped, t.post(ctx, deliveryKey(i), payload))
}

// plainTeamsPayload is the smallest request that shows a text. It is of the
// kind the refused one was: a connector message, a card or the text of a
// workflow, without the fields of the incident.
func plainTeamsPayload(webhookURL, text string, card bool) ([]byte, error) {
	switch {
	case utils.IsTeamsConnectorURL(webhookURL):
		return json.Marshal(utils.MSTeamsMessage{Text: utils.EscapeTeams(text)})
	case !card:
		return json.Marshal(map[string]string{"messageText": text})
	}
	var body []interface{}
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			body = append(body, map[string]interface{}{"type": "TextBlock", "text": utils.EscapeTeams(line), "wrap": true})
		}
	}
	return json.Marshal(utils.AdaptiveCard{Type: "AdaptiveCard", Schema: "http://adaptivecards.io/schemas/adaptive-card.json", Version: "1.2", Body: body})
}

// post sends one payload to the webhook.
func (t *MSTeamsProvider) post(ctx context.Context, idempotencyKey string, payload []byte) error {
	client := t.client
	if client == nil {
		client = teamsClient()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.powerAutomateURL, bytes.NewBuffer(payload))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	setIdempotencyKey(req, idempotencyKey)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send message: %w", core.SendError(ctx, err))
	}
	defer resp.Body.Close()
	return msteamsError(resp, utils.IsTeamsConnectorURL(t.powerAutomateURL))
}

// SendText implements core.TextSender: the image-fallback path for Teams,
// which cannot upload a binary over its Power Automate webhook. It posts the
// already-redacted text (report caption + note) as a Teams message. The
// incident carrier has no raw content, so nothing unredacted is passed
// through ConvertToTeamsPayload.
func (m *MSTeamsProvider) SendText(i *m.Incident, text string) error {
	payload, err := teamsPayload(m.powerAutomateURL, alertText{text: text}, i, utils.ShortenedText)
	if err != nil {
		return fmt.Errorf("failed to prepare text payload: %w", err)
	}
	ctx, cancel := m.begin()
	defer cancel()
	return m.post(ctx, deliveryKey(i), payload)
}
