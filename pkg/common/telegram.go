package common

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

type TelegramProvider struct {
	sendScope
	kubernetesIssueTemplatePath string
	botToken                    string
	chatID                      string
	templatePath                string
	client                      *http.Client
}

type TelegramMessage struct {
	ChatID    string `json:"chat_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode,omitempty"`
}

func NewTelegramProvider(cfg config.TelegramConfig, proxyConfig config.ProxyConfig) *TelegramProvider {
	client := withoutLosingAlerts(utils.CreateHTTPClient(proxyConfig, cfg.UseProxy))

	return &TelegramProvider{
		kubernetesIssueTemplatePath: cfg.KubernetesIssueTemplatePath,
		botToken:                    cfg.BotToken,
		chatID:                      cfg.ChatID,
		templatePath:                cfg.TemplatePath,
		client:                      client,
	}
}

// Name implements core.AlertProvider.
func (t *TelegramProvider) Name() string { return "telegram" }

// SendAttachment implements core.AttachmentSender: it uploads the report
// PNG via the Bot API sendPhoto multipart endpoint with the caption.
func (t *TelegramProvider) SendAttachment(i *m.Incident, att core.Attachment) error {
	if len(att.Data) == 0 {
		return fmt.Errorf("telegram: empty attachment")
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("chat_id", t.chatID); err != nil {
		return fmt.Errorf("telegram: form field: %w", err)
	}
	if att.Caption != "" {
		if err := w.WriteField("caption", att.Caption); err != nil {
			return fmt.Errorf("telegram: form field: %w", err)
		}
	}
	fw, err := w.CreateFormFile("photo", att.Filename)
	if err != nil {
		return fmt.Errorf("telegram: form file: %w", err)
	}
	if _, err := fw.Write(att.Data); err != nil {
		return fmt.Errorf("telegram: write photo: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("telegram: close writer: %w", err)
	}

	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendPhoto", t.botToken)
	ctx, cancel := t.beginUpload()
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return fmt.Errorf("telegram: create request: %w", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("telegram: sendPhoto: %w", core.SendError(ctx, err))
	}
	defer resp.Body.Close()

	return telegramError(resp, "telegram sendPhoto")
}

// SendAlert implements core.AlertProvider.
func (t *TelegramProvider) SendAlert(i *m.Incident) error {
	_, err := t.SendAlertWithNote(i)
	return err
}

// SendAlertWithNote sends an alert. The note is what the incident says of an
// alert that arrived in another form than its template makes, or "".
func (t *TelegramProvider) SendAlertWithNote(i *m.Incident) (note string, err error) {
	tplPath := t.templatePath
	if i.Content != nil && utils.IsKubernetesIssueIncident(*i.Content) {
		tplPath = utils.KubernetesIssueTemplatePath(t.kubernetesIssueTemplatePath, utils.KubernetesIssueTelegramTemplatePath)
	} else if i.Content != nil && utils.IsAgentIncident(*i.Content) {
		tplPath = utils.AgentTelegramTemplatePath
	}

	last := t.lastMoment()
	alert := t.renderAlertText(t.Name(), tplPath, utils.HTMLStyle, i, contentOf(i))
	return t.sendOnceMore(last, t.Name(), tplPath, alert.note, func(ctx context.Context) error {
		return t.sendMessage(ctx, shortenForTelegram(alert, ackAddress(i)), "HTML")
	}, func(ctx context.Context) error {
		text, err := t.plainVersion(utils.HTMLStyle, alert, i, ackAddress(i))
		if err != nil {
			return err
		}
		return t.sendMessage(ctx, text, "")
	})
}

// SendShortVersion implements ShortSender.
func (t *TelegramProvider) SendShortVersion(i *m.Incident) (note string, err error) {
	return t.sendOnceMore(t.lastMoment(), t.Name(), "", NoteStopped, func(ctx context.Context) error {
		return t.sendMessage(ctx, t.stoppedVersion(t.Name(), utils.HTMLStyle, i, false), "HTML")
	}, func(ctx context.Context) error {
		return t.sendMessage(ctx, t.stoppedVersion(t.Name(), utils.PlainStyle, i, true), "")
	})
}

func (t *TelegramProvider) sendMessage(ctx context.Context, text, parseMode string) error {
	jsonData, err := json.Marshal(TelegramMessage{ChatID: t.chatID, Text: text, ParseMode: parseMode})
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", t.botToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBuffer(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send message: %w", core.SendError(ctx, err))
	}
	defer resp.Body.Close()

	return telegramError(resp, "telegram API")
}
