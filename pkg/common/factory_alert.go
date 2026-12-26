package common

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// Alert Provider
type AlertProviderFactory struct {
	cfg *config.Config
	ctx context.Context
}

// SetContext binds all network delivery to the caller's budget and cancellation.
// Without it each send still has its own limit.
func (f *AlertProviderFactory) SetContext(ctx context.Context) { f.ctx = ctx }

func NewAlertProviderFactory(cfg *config.Config) *AlertProviderFactory {
	return &AlertProviderFactory{cfg: cfg}
}

// CreateProviders returns the channels that are turned on, or an error when
// the settings of one are incomplete.
func (f *AlertProviderFactory) CreateProviders() ([]core.AlertProvider, error) {
	providers := f.AllProviders()
	for _, provider := range providers {
		if incomplete, ok := provider.(incompleteChannel); ok {
			return nil, incomplete.err
		}
	}
	return providers, nil
}

// AllProviders returns every channel that is turned on. One with incomplete
// settings fails each send with the reason, so it does not keep an alert from
// the others.
func (f *AlertProviderFactory) AllProviders() []core.AlertProvider {
	var providers []core.AlertProvider
	alert := &f.cfg.Alert
	for _, channel := range []struct {
		enable      bool
		name, label string
		create      func() (core.AlertProvider, error)
	}{
		{alert.Slack.Enable, "slack", "Slack", f.createSlackProvider},
		{alert.Telegram.Enable, "telegram", "Telegram", f.createTelegramProvider},
		{alert.Viber.Enable, "viber", "Viber", f.createViberProvider},
		{alert.Email.Enable, "email", "Email", f.createEmailProvider},
		{alert.MSTeams.Enable, "msteams", "MS Teams", f.createMSTeamsProvider},
		{alert.Lark.Enable, "lark", "Lark", f.createLarkProvider},
	} {
		if !channel.enable {
			continue
		}
		provider, err := channel.create()
		if err != nil {
			channelWarnings.Fail(slog.LevelWarn, channel.name, err.Error(), "alert: nothing is sent to %s: %v; add it to the settings of the channel or turn the channel off", channel.label, utils.SafeErrorText(err))
			provider = incompleteChannel{channel.name, fmt.Errorf("failed to create %s provider: %w", channel.label, err)}
		}
		if p, ok := provider.(interface {
			bindSends(context.Context, time.Duration)
		}); ok {
			p.bindSends(f.ctx, alert.SendLimit())
		}
		if p, ok := provider.(interface{ setPublicHost(string) }); ok {
			p.setPublicHost(f.cfg.PublicHost)
		}
		providers = append(providers, provider)
	}
	return providers
}

var channelWarnings logging.Throttle

// incompleteChannel stands for a channel whose settings are incomplete.
type incompleteChannel struct {
	name string
	err  error
}

var errIncompleteChannel = errors.New("Not sent, because the settings of this channel are incomplete. Add what is missing, or turn the channel off")

func (c incompleteChannel) Name() string                       { return c.name }
func (c incompleteChannel) SendAlert(*m.Incident) error        { return errIncompleteChannel }
func (c incompleteChannel) SendText(*m.Incident, string) error { return errIncompleteChannel }

func (f *AlertProviderFactory) createSlackProvider() (core.AlertProvider, error) {
	sc := f.cfg.Alert.Slack
	if sc.Token == "" || sc.ChannelID == "" || sc.TemplatePath == "" {
		return nil, fmt.Errorf("missing required Slack configuration")
	}

	return NewSlackProvider(config.SlackConfig{
		KubernetesIssueTemplatePath: sc.KubernetesIssueTemplatePath,
		Token:                       sc.Token,
		ChannelID:                   sc.ChannelID,
		TemplatePath:                sc.TemplatePath,
		MessageProperties:           sc.MessageProperties,
	}), nil
}

func (f *AlertProviderFactory) createTelegramProvider() (core.AlertProvider, error) {
	tc := f.cfg.Alert.Telegram
	if tc.BotToken == "" || tc.ChatID == "" || tc.TemplatePath == "" {
		return nil, fmt.Errorf("missing required Telegram configuration")
	}

	return NewTelegramProvider(config.TelegramConfig{
		KubernetesIssueTemplatePath: tc.KubernetesIssueTemplatePath,
		BotToken:                    tc.BotToken,
		ChatID:                      tc.ChatID,
		TemplatePath:                tc.TemplatePath,
		UseProxy:                    tc.UseProxy,
	}, f.cfg.Proxy), nil
}

func (f *AlertProviderFactory) createViberProvider() (core.AlertProvider, error) {
	vc := f.cfg.Alert.Viber

	// Default to channel API if not specified
	apiType := vc.APIType
	if apiType == "" {
		apiType = "channel"
	}

	// Validate required fields based on API type
	if vc.BotToken == "" || vc.TemplatePath == "" {
		return nil, fmt.Errorf("missing required Viber configuration: bot_token and template_path are required")
	}

	if vc.SendsToUser() && vc.UserID == "" {
		return nil, fmt.Errorf("missing required Viber Bot configuration: user_id is required for bot API")
	}

	if !vc.SendsToUser() && vc.ChannelID == "" {
		return nil, fmt.Errorf("missing required Viber Channel configuration: channel_id is required for channel API")
	}

	return NewViberProvider(config.ViberConfig{
		KubernetesIssueTemplatePath: vc.KubernetesIssueTemplatePath,
		BotToken:                    vc.BotToken,
		UserID:                      vc.UserID,
		ChannelID:                   vc.ChannelID,
		TemplatePath:                vc.TemplatePath,
		APIType:                     apiType,
		UseProxy:                    vc.UseProxy,
	}, f.cfg.Proxy), nil
}

func (f *AlertProviderFactory) createEmailProvider() (core.AlertProvider, error) {
	ec := f.cfg.Alert.Email
	if ec.SMTPHost == "" || ec.Username == "" || ec.Password == "" || ec.To == "" || ec.TemplatePath == "" {
		return nil, fmt.Errorf("missing required Email configuration")
	}

	return NewEmailProvider(config.EmailConfig{
		KubernetesIssueTemplatePath: ec.KubernetesIssueTemplatePath,
		SMTPHost:                    ec.SMTPHost,
		SMTPPort:                    ec.SMTPPort,
		Username:                    ec.Username,
		Password:                    ec.Password,
		To:                          ec.To,
		Subject:                     ec.Subject,
		TemplatePath:                ec.TemplatePath,
	}), nil
}

func (f *AlertProviderFactory) createMSTeamsProvider() (core.AlertProvider, error) {
	msc := f.cfg.Alert.MSTeams
	// Check that Power Automate URL and template path are provided
	if msc.PowerAutomateURL == "" || msc.TemplatePath == "" {
		return nil, fmt.Errorf("missing required MS Teams configuration: need power_automate_url and template_path")
	}

	return NewMSTeamsProvider(config.MSTeamsConfig{
		KubernetesIssueTemplatePath: msc.KubernetesIssueTemplatePath,
		PowerAutomateURL:            msc.PowerAutomateURL,
		TemplatePath:                msc.TemplatePath,
	}), nil
}

func (f *AlertProviderFactory) createLarkProvider() (core.AlertProvider, error) {
	lc := f.cfg.Alert.Lark
	// Check that webhook URL and template path are provided
	if lc.WebhookURL == "" || lc.TemplatePath == "" {
		return nil, fmt.Errorf("missing required Lark configuration: need webhook_url and template_path")
	}

	return NewLarkProvider(config.LarkConfig{
		KubernetesIssueTemplatePath: lc.KubernetesIssueTemplatePath,
		WebhookURL:                  lc.WebhookURL,
		TemplatePath:                lc.TemplatePath,
		UseProxy:                    lc.UseProxy,
	}, f.cfg.Proxy), nil
}
