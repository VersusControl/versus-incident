package common

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

type LarkProvider struct {
	sendScope
	kubernetesIssueTemplatePath string
	webhookURL                  string
	templatePath                string
	client                      *http.Client
}

func NewLarkProvider(cfg config.LarkConfig, proxyConfig config.ProxyConfig) *LarkProvider {
	client := withoutLosingAlerts(utils.CreateHTTPClient(proxyConfig, cfg.UseProxy))
	return &LarkProvider{
		kubernetesIssueTemplatePath: cfg.KubernetesIssueTemplatePath,
		webhookURL:                  cfg.WebhookURL,
		templatePath:                cfg.TemplatePath,
		client:                      client,
	}
}

// Name implements core.AlertProvider.
func (l *LarkProvider) Name() string { return "lark" }

// SendAlert implements core.AlertProvider.
func (l *LarkProvider) SendAlert(i *m.Incident) error {
	_, err := l.SendAlertWithNote(i)
	return err
}

// SendAlertWithNote sends an alert. The note is what the incident says of an
// alert that arrived in another form than its template makes, or "".
func (l *LarkProvider) SendAlertWithNote(i *m.Incident) (note string, err error) {
	tplPath := l.templatePath
	if i.Content != nil {
		tplPath = utils.AlertTemplatePath(*i.Content, utils.ChannelLark, tplPath, l.kubernetesIssueTemplatePath)
	}

	last := l.lastMoment()
	// An AWS issue alert is fitted to the card it is sent in.
	budget := awsIssueBudget{utils.LarkAlertBudget, func(text string) int {
		encoded, _ := json.Marshal(larkCard(text, i))
		return len(encoded)
	}}
	alert := l.renderAlertTextWithin(l.Name(), tplPath, utils.MarkdownStyle, i, contentOf(i), budget)
	return l.sendOnceMore(last, l.Name(), tplPath, alert.note, func(ctx context.Context) error {
		message, err := larkMessage(alert, i, utils.ShortenedIncident)
		if err != nil {
			return err
		}
		return l.post(ctx, message, deliveryKey(i))
	}, func(ctx context.Context) error {
		text, err := l.plainVersion(utils.MarkdownStyle, alert, i, ackAddress(i))
		if err != nil {
			return err
		}
		return l.post(ctx, larkText(text), plainDeliveryKey(i))
	})
}

// SendShortVersion implements ShortSender.
func (l *LarkProvider) SendShortVersion(i *m.Incident) (note string, err error) {
	return l.sendOnceMore(l.lastMoment(), l.Name(), "", NoteStopped, func(ctx context.Context) error {
		return l.post(ctx, utils.CreateLarkMessage(l.stoppedVersion(l.Name(), utils.MarkdownStyle, i, false), i.Resolved), deliveryKey(i))
	}, func(ctx context.Context) error {
		return l.post(ctx, larkText(l.stoppedVersion(l.Name(), utils.PlainStyle, i, true)), plainDeliveryKey(i))
	})
}

// larkCard is the card of an alert. An AWS issue alert is framed by what it
// is; any other alert keeps the firing or resolved header.
func larkCard(text string, i *m.Incident) *utils.LarkMessage {
	if i.Content != nil && utils.IsAWSIssueIncident(*i.Content) && !i.Resolved {
		title, colour := utils.AWSIssueLarkHeader(*i.Content)
		return utils.CreateLarkCard(text, title, colour)
	}
	return utils.CreateLarkMessage(text, i.Resolved)
}

// larkText is a message without a card. A tag in it would still be read, such
// as a mention.
func larkText(text string) any {
	return map[string]any{"msg_type": "text", "content": map[string]string{"text": utils.LarkCode(text)}}
}

// post sends one message to the webhook.
func (l *LarkProvider) post(ctx context.Context, message any, idempotencyKey string) error {
	jsonData, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.webhookURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	setIdempotencyKey(req, idempotencyKey)

	resp, err := l.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send message: %w", core.SendError(ctx, err))
	}
	defer resp.Body.Close()
	return larkError(resp)
}

// SendText implements core.TextSender: the image-fallback path for Lark,
// which cannot upload a binary over a custom-bot webhook. It posts the
// already-redacted report caption + note as an interactive text card. No
// raw incident content is referenced.
func (l *LarkProvider) SendText(i *m.Incident, text string) error {
	larkMsg, err := larkMessage(alertText{text: text}, i, utils.ShortenedText)
	if err != nil {
		return err
	}

	ctx, cancel := l.begin()
	defer cancel()
	return l.post(ctx, larkMsg, "")
}
