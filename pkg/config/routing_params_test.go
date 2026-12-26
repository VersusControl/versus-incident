package config

import (
	"context"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// What is stored with an alert to find its targets again holds no address, no
// key and nothing that a list in the config leaves out, and leads to the same targets.
func TestRoutingParams(t *testing.T) {
	baseConfig(t)
	cfg := GetConfig()
	previous, previousOnCall := cfg.Alert, cfg.OnCall
	t.Cleanup(func() { cfg.Alert, cfg.OnCall = previous, previousOnCall })
	cfg.Alert.Slack.Enable, cfg.Alert.Slack.ChannelID, cfg.Alert.Slack.OtherChannelIDs = true, "C0", []string{"C1"}
	cfg.Alert.Telegram.OtherChatIDs = []string{"-5"}
	cfg.Alert.Lark = LarkConfig{Enable: true, WebhookURL: "https://lark.example.com/default-secret", OtherWebhookURLs: map[string]string{"ops": "https://lark.example.com/ops-secret"}}
	cfg.OnCall.Provider = "pagerduty"
	cfg.OnCall.PagerDuty = PagerDutyConfig{RoutingKey: "key-default-secret", OtherRoutingKeys: map[string]string{"infra": "key-infra-secret"}}

	params := map[string]string{
		"slack_channel_id": "C1", "lark_other_webhook_url": "ops", "pagerduty_other_routing_key": "infra", "telegram_chat_id": "stranger",
		"msteams_other_power_url": "stranger", "oncall_enable": "true", "oncall_wait_minutes": "3.9", "email_subject": "Disk\r\nBcc: x", "anything": "else",
	}
	kept := RoutingParams(context.Background(), &params)
	for name, value := range kept {
		if strings.Contains(value, "secret") || strings.Contains(value, "stranger") || strings.ContainsAny(value, "\r\n") || name == "anything" {
			t.Errorf("kept %s = %q", name, value)
		}
	}
	first, _ := ResolveForAlert(context.Background(), &params)
	again, _ := ResolveForAlert(context.Background(), &kept)
	for name, targets := range map[string][2]string{
		"slack":     {first.Alert.Slack.ChannelID, again.Alert.Slack.ChannelID},
		"lark":      {first.Alert.Lark.WebhookURL, again.Alert.Lark.WebhookURL},
		"pagerduty": {first.OnCall.PagerDuty.RoutingKey, again.OnCall.PagerDuty.RoutingKey},
		"subject":   {first.Alert.Email.Subject, again.Alert.Email.Subject},
	} {
		if targets[0] != targets[1] || targets[0] == "" {
			t.Errorf("%s goes to %q and later to %q", name, targets[0], targets[1])
		}
	}
	if !again.OnCall.Enable || again.OnCall.WaitMinutes != 3 {
		t.Errorf("on-call %v after %d minutes, want on after 3", again.OnCall.Enable, again.OnCall.WaitMinutes)
	}

	// A target that left the config in the meantime gets nothing.
	delete(cfg.Alert.Lark.OtherWebhookURLs, "ops")
	if later, _ := ResolveForAlert(context.Background(), &kept); strings.Contains(later.Alert.Lark.WebhookURL, "ops-secret") {
		t.Error("a target that is not in the config any more is still used")
	}
	if RoutingParams(context.Background(), nil) != nil {
		t.Error("kept something of no parameters")
	}
}

// The parameters of a request stay in memory while its alerts wait, so only those
// that mean something are kept, and not more of them than a real one has.
func TestKnownParams(t *testing.T) {
	baseConfig(t)
	query := map[string]string{"oncall_enable": "true", "empty": "", "email_to": ""}
	for i := range 1000 {
		query[fmt.Sprint("field-", i)] = strings.Repeat("x", 100)
	}
	if kept := KnownParams(query); !maps.Equal(kept, map[string]string{"oncall_enable": "true"}) {
		t.Errorf("kept %d parameters", len(kept))
	}
	if kept := KnownParams(map[string]string{"any": "thing"}); kept != nil {
		t.Errorf("kept %v", kept)
	}
	// Each that an alert can have is known, and has a limit.
	for name := range maxParamBytes {
		long := strings.Repeat("\u00e4", 100000)
		kept := KnownParams(map[string]string{name: long})[name]
		if len(kept) == 0 || len(kept) > maxParamBytes[name] || !utf8.ValidString(kept) {
			t.Errorf("%s keeps %d bytes", name, len(kept))
		}
	}
	source, err := os.ReadFile("request_targets.go")
	if err != nil {
		t.Fatal(err)
	}
	used := regexp.MustCompile(`(?:params\[|\t\t\{)"([a-z_]+)"`).FindAllStringSubmatch(string(source), -1)
	if len(used) != len(maxParamBytes) {
		t.Errorf("%d parameters are used and %d are known", len(used), len(maxParamBytes))
	}
	for _, name := range used {
		if maxParamBytes[name[1]] == 0 {
			t.Errorf("%s is used and not known", name[1])
		}
	}
}
