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

type ViberProvider struct {
	sendScope
	kubernetesIssueTemplatePath string
	botToken                    string
	userID                      string
	channelID                   string
	templatePath                string
	apiType                     string // "bot" or "channel"
	client                      *http.Client
}

// ViberBotMessage represents a message for Viber Bot API
type ViberBotMessage struct {
	Receiver string                 `json:"receiver"`
	Type     string                 `json:"type"`
	Text     string                 `json:"text"`
	Sender   map[string]interface{} `json:"sender"`
}

// ViberChannelMessage represents a message for Viber Channels Post API
type ViberChannelMessage struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func NewViberProvider(cfg config.ViberConfig, proxyConfig config.ProxyConfig) *ViberProvider {
	apiType := cfg.APIType
	if apiType == "" {
		apiType = "bot" // Default to bot API for backward compatibility
	}

	client := withoutLosingAlerts(utils.CreateHTTPClient(proxyConfig, cfg.UseProxy))

	return &ViberProvider{
		kubernetesIssueTemplatePath: cfg.KubernetesIssueTemplatePath,
		botToken:                    cfg.BotToken,
		userID:                      cfg.UserID,
		channelID:                   cfg.ChannelID,
		templatePath:                cfg.TemplatePath,
		apiType:                     apiType,
		client:                      client,
	}
}

// Name implements core.AlertProvider.
func (v *ViberProvider) Name() string { return "viber" }

// SendAlert implements core.AlertProvider.
func (v *ViberProvider) SendAlert(i *m.Incident) error {
	_, err := v.SendAlertWithNote(i)
	return err
}

// SendAlertWithNote sends an alert. The note is what the incident says of an
// alert that arrived in another form than its template makes, or "".
func (v *ViberProvider) SendAlertWithNote(i *m.Incident) (note string, err error) {
	tplPath := v.templatePath
	if i.Content != nil && utils.IsKubernetesIssueIncident(*i.Content) {
		tplPath = utils.KubernetesIssueTemplatePath(v.kubernetesIssueTemplatePath, utils.KubernetesIssueViberTemplatePath)
	} else if i.Content != nil && utils.IsAgentIncident(*i.Content) {
		tplPath = utils.AgentViberTemplatePath
	}

	last := v.lastMoment()
	alert := v.renderAlertText(v.Name(), tplPath, utils.PlainStyle, i, contentOf(i))
	return v.sendOnceMore(last, v.Name(), tplPath, alert.note, func(ctx context.Context) error {
		return v.send(ctx, alert, ackAddress(i), utils.ShortenedIncident)
	}, func(ctx context.Context) error {
		// The message had no formatting to leave out, so its text is what
		// Viber refused.
		return v.send(ctx, alertText{text: v.shortVersion(v.Name(), utils.PlainStyle, i, plainVersionText, ackAddress(i), true)}, "", utils.ShortenedIncident)
	})
}

// SendShortVersion implements ShortSender.
func (v *ViberProvider) SendShortVersion(i *m.Incident) (note string, err error) {
	ctx, cancel := v.begin()
	defer cancel()
	return noteOf(NoteStopped, v.send(ctx, alertText{text: v.stoppedVersion(v.Name(), utils.PlainStyle, i, true)}, "", utils.ShortenedIncident))
}

// SendText implements core.TextSender: the image-fallback path for Viber,
// which posts the already-redacted report caption + note as a text message
// through the configured (bot or channel) API. No raw incident content is
// referenced.
func (v *ViberProvider) SendText(i *m.Incident, text string) error {
	ctx, cancel := v.begin()
	defer cancel()
	return v.send(ctx, alertText{text: text}, "", utils.ShortenedText)
}

// send shortens an alert to what Viber takes and posts it through the configured
// API.
func (v *ViberProvider) send(ctx context.Context, alert alertText, ackURL, notice string) error {
	text, err := shortenForViber(alert, ackURL, notice)
	if err != nil {
		return err
	}
	if v.apiType == "channel" {
		return v.sendChannelMessage(ctx, text)
	}
	return v.sendBotMessage(ctx, text)
}

// sendBotMessage sends a message using Viber Bot API
func (v *ViberProvider) sendBotMessage(ctx context.Context, text string) error {
	viberMsg := ViberBotMessage{
		Receiver: v.userID,
		Type:     "text",
		Text:     text,
		Sender: map[string]interface{}{
			"name":   "Versus Incident",
			"avatar": "",
		},
	}

	jsonData, err := json.Marshal(viberMsg)
	if err != nil {
		return fmt.Errorf("failed to marshal bot message: %w", err)
	}

	return v.makeAPIRequest(ctx, "https://chatapi.viber.com/pa/send_message", jsonData)
}

// sendChannelMessage sends a message using Viber Channels Post API
func (v *ViberProvider) sendChannelMessage(ctx context.Context, text string) error {
	viberMsg := ViberChannelMessage{
		Type: "text",
		Text: text,
	}

	jsonData, err := json.Marshal(viberMsg)
	if err != nil {
		return fmt.Errorf("failed to marshal channel message: %w", err)
	}

	url := fmt.Sprintf("https://chatapi.viber.com/pa/post_to_channel/%s", v.channelID)
	return v.makeAPIRequest(ctx, url, jsonData)
}

// makeAPIRequest makes the HTTP request to Viber API
func (v *ViberProvider) makeAPIRequest(ctx context.Context, url string, jsonData []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBuffer(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Viber-Auth-Token", v.botToken)

	resp, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send message: %w", core.SendError(ctx, err))
	}
	defer resp.Body.Close()

	if err := viberError(resp); err != nil {
		return err
	}

	return nil
}
