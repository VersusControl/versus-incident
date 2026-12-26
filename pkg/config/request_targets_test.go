package config

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/logging"
)

const targetsYAML = `
alert:
  slack:
    enable: true
    channel_id: C0DEFAULT
    other_channel_ids: [C0OTHER, "#alerts"]
  telegram:
    enable: true
    chat_id: "-100"
    other_chat_ids: [-1001234567890, "@Ops"]
  viber:
    enable: true
    api_type: channel
    channel_id: AbC=
    other_channel_ids: [xYz=]
    user_id: user-default
    other_user_ids: [user-other]
  email:
    enable: true
    to: ops@example.com, sre@example.com
    other_recipients: [DB@Example.com, web@example.com]
  msteams:
    enable: true
    power_automate_url: https://teams.example.com/default
    other_power_urls:
      QC: https://teams.example.com/qc
      empty: ""
  lark:
    enable: true
    webhook_url: https://lark.example.com/default
    other_webhook_urls:
      dev: https://lark.example.com/dev
oncall:
  enable: true
  provider: pagerduty
  aws_incident_manager:
    response_plan_arn: arn:default
    other_response_plan_arns:
      infra: arn:infra
  pagerduty:
    routing_key: pd-default
    other_routing_keys:
      infra: pd-infra
  servicenow:
    instance_url: https://snow.example.com
    other_instance_urls:
      infra: https://infra.example.com
  incident_io:
    alert_source_config_id: inc-default
    other_alert_source_config_ids:
      infra: inc-infra
`

func useTargets(t *testing.T) *Config {
	t.Helper()
	loaded, err := loadYAML(t, targetsYAML)
	if err != nil {
		t.Fatal(err)
	}
	previous := cfg
	cfg = loaded
	t.Cleanup(func() { cfg = previous })
	return loaded
}

func picked(c *Config, param string) string {
	switch param {
	case "slack_channel_id":
		return c.Alert.Slack.ChannelID
	case "telegram_chat_id":
		return c.Alert.Telegram.ChatID
	case "viber_user_id":
		return c.Alert.Viber.UserID
	case "viber_channel_id":
		return c.Alert.Viber.ChannelID
	case "email_to":
		return c.Alert.Email.To
	case "msteams_other_power_url":
		return c.Alert.MSTeams.PowerAutomateURL
	case "lark_other_webhook_url":
		return c.Alert.Lark.WebhookURL
	case "awsim_other_response_plan":
		return c.OnCall.AwsIncidentManager.ResponsePlanArn
	case "pagerduty_other_routing_key":
		return c.OnCall.PagerDuty.RoutingKey
	case "servicenow_other_instance":
		return c.OnCall.ServiceNow.InstanceURL
	case "incidentio_other_alert_source":
		return c.OnCall.Incidentio.AlertSourceConfigID
	}
	return "unknown parameter"
}

// With lists, a request picks a target only when the config lists it, and what is used is
// the configured text. Anything else goes to the default with a notice.
func TestRequestPicksOnlyConfiguredTargets(t *testing.T) {
	loaded := useTargets(t)
	for _, test := range []struct {
		param, value, provider string
		want                   string
		unlisted               bool
	}{
		{param: "slack_channel_id", value: "C0OTHER", want: "C0OTHER"},
		{param: "slack_channel_id", value: "C0DEFAULT", want: "C0DEFAULT"},
		{param: "slack_channel_id", value: " c0other ", want: "C0OTHER"},
		{param: "slack_channel_id", value: "alerts", want: "#alerts"},
		{param: "slack_channel_id", value: "C0ELSEWHERE", want: "C0DEFAULT", unlisted: true},
		{param: "slack_channel_id", value: "C0OTHER,C0DEFAULT", want: "C0DEFAULT", unlisted: true},
		{param: "slack_channel_id", value: "%430OTHER", want: "C0DEFAULT", unlisted: true},
		{param: "slack_channel_id", value: "   ", want: "C0DEFAULT"},
		{param: "telegram_chat_id", value: "-1001234567890", want: "-1001234567890"},
		{param: "telegram_chat_id", value: "@ops", want: "@Ops"},
		{param: "telegram_chat_id", value: "-1009999999999", want: "-100", unlisted: true},
		{param: "viber_channel_id", value: "xYz=", want: "xYz="},
		{param: "viber_channel_id", value: "xyz=", want: "AbC=", unlisted: true},
		{param: "viber_user_id", value: "user-other", want: "user-other"},
		// Viber uses the channel here, so a user nobody receives is no problem.
		{param: "viber_user_id", value: "user-elsewhere", want: "user-default"},
		{param: "email_to", value: "sre@example.com", want: "sre@example.com"},
		{param: "email_to", value: "db@example.com, WEB@example.com ,web@example.com", want: "DB@Example.com, web@example.com"},
		{param: "email_to", value: "else@example.net", want: "ops@example.com, sre@example.com", unlisted: true},
		{param: "email_to", value: "db@example.com,else@example.net,OPS@example.com", want: "DB@Example.com, ops@example.com, sre@example.com", unlisted: true},
		{param: "email_to", value: "web@example.com\r\nBcc: else@example.net", want: "ops@example.com, sre@example.com", unlisted: true},
		{param: "email_to", value: "web@example.com <else@example.net>", want: "ops@example.com, sre@example.com", unlisted: true},
		{param: "email_to", value: "web@example.com;else@example.net", want: "ops@example.com, sre@example.com", unlisted: true},
		{param: "email_to", value: " , ", want: "ops@example.com, sre@example.com"},
		{param: "msteams_other_power_url", value: "qc", want: "https://teams.example.com/qc"},
		{param: "msteams_other_power_url", value: "QC", want: "https://teams.example.com/qc"},
		{param: "msteams_other_power_url", value: "empty", want: "https://teams.example.com/default", unlisted: true},
		{param: "msteams_other_power_url", value: "https://elsewhere.example.net", want: "https://teams.example.com/default", unlisted: true},
		{param: "lark_other_webhook_url", value: "dev", want: "https://lark.example.com/dev"},
		{param: "lark_other_webhook_url", value: "https://elsewhere.example.net", want: "https://lark.example.com/default", unlisted: true},
		{param: "awsim_other_response_plan", value: "infra", want: "arn:infra", provider: "aws_incident_manager"},
		{param: "awsim_other_response_plan", value: "arn:other", want: "arn:default", provider: "", unlisted: true},
		{param: "pagerduty_other_routing_key", value: "infra", want: "pd-infra", provider: "pagerduty"},
		{param: "pagerduty_other_routing_key", value: "pd-other", want: "pd-default", provider: "pagerduty", unlisted: true},
		// Not the provider in use, so nobody expects a page there.
		{param: "pagerduty_other_routing_key", value: "pd-other", want: "pd-default", provider: "servicenow"},
		{param: "servicenow_other_instance", value: "infra", want: "https://infra.example.com", provider: "servicenow"},
		{param: "servicenow_other_instance", value: "https://elsewhere.example.net", want: "https://snow.example.com", provider: "servicenow", unlisted: true},
		{param: "incidentio_other_alert_source", value: "infra", want: "inc-infra", provider: "incident_io"},
		{param: "incidentio_other_alert_source", value: "inc-other", want: "inc-default", provider: "incident_io", unlisted: true},
	} {
		loaded.OnCall.Provider = test.provider
		got, notice := ResolveForAlert(context.Background(), &map[string]string{test.param: test.value})
		if target := picked(got, test.param); target != test.want {
			t.Errorf("%s=%q sends to %q, want %q", test.param, test.value, target, test.want)
		}
		if named := strings.HasPrefix(notice, test.param+" "); named != test.unlisted {
			t.Errorf("%s=%q gives notice %q, want one: %v", test.param, test.value, notice, test.unlisted)
		}
	}
	if loaded.Alert.Slack.ChannelID != "C0DEFAULT" || loaded.Alert.Email.To != "ops@example.com, sre@example.com" {
		t.Error("a request changed the global config")
	}
}

// Without a default target the channel is left out. Kept, it would fail the
// alert before it is stored.
func TestUnlistedTargetWithoutDefaultTurnsOnlyThatChannelOff(t *testing.T) {
	loaded := useTargets(t)
	loaded.Alert.Slack.ChannelID = ""
	got, notice := ResolveForAlert(context.Background(), &map[string]string{"slack_channel_id": "C0ELSEWHERE"})
	if got.Alert.Slack.Enable || !got.Alert.Email.Enable || !strings.Contains(notice, "no default target") {
		t.Errorf("slack on: %v, email on: %v, notice %q", got.Alert.Slack.Enable, got.Alert.Email.Enable, notice)
	}
	got, notice = ResolveForAlert(context.Background(), &map[string]string{"slack_channel_id": "C0OTHER"})
	if !got.Alert.Slack.Enable || got.Alert.Slack.ChannelID != "C0OTHER" || notice != "" {
		t.Errorf("a listed channel: %+v, notice %q", got.Alert.Slack, notice)
	}
}

// With no default recipient, mail for a mixed list goes only to the listed
// addresses, and the notice says so. Alternating outcomes still log once each.
func TestMixedRecipientsWithoutDefaultAreNamedCorrectly(t *testing.T) {
	loaded := useTargets(t)
	loaded.Alert.Email.To = ""
	targetWarnings = logging.Throttle{}
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	for range 3 {
		got, notice := ResolveForAlert(context.Background(), &map[string]string{"email_to": "web@example.com,else@example.net"})
		if !got.Alert.Email.Enable || got.Alert.Email.To != "web@example.com" {
			t.Errorf("email on: %v, to %q; want only the listed address", got.Alert.Email.Enable, got.Alert.Email.To)
		}
		if !strings.Contains(notice, "sent only to the listed ones") || strings.Contains(notice, "default target was used") {
			t.Errorf("mixed list: notice %q", notice)
		}
		got, notice = ResolveForAlert(context.Background(), &map[string]string{"email_to": "else@example.net"})
		if got.Alert.Email.Enable || !strings.Contains(notice, "nothing was sent there") {
			t.Errorf("no listed address: email on: %v, notice %q", got.Alert.Email.Enable, notice)
		}
	}
	if lines := strings.Count(out.String(), "\n"); lines != 2 {
		t.Errorf("logged %d lines, want one for each outcome:\n%s", lines, out.String())
	}
}

// A runtime override that changes the default changes what requests fall back
// to, and the listed targets stay allowed.
func TestRequestTargetsFollowTheRuntimeDefault(t *testing.T) {
	useTargets(t)
	SetAlertConfigResolver(runtimeChannel("C0RUNTIME"))
	t.Cleanup(func() { SetAlertConfigResolver(nil) })
	for requested, want := range map[string]string{"C0RUNTIME": "C0RUNTIME", "C0OTHER": "C0OTHER", "C0DEFAULT": "C0RUNTIME", "C0ELSEWHERE": "C0RUNTIME"} {
		if got := GetConfigForAlert(context.Background(), &map[string]string{"slack_channel_id": requested}); got.Alert.Slack.ChannelID != want {
			t.Errorf("%s sends to %s, want %s", requested, got.Alert.Slack.ChannelID, want)
		}
	}
}

type runtimeChannel string

func (c runtimeChannel) ResolveAlert(_ context.Context, base *AlertConfig) bool {
	base.Slack.ChannelID = string(c)
	return true
}

// The warning names the parameter and the setting, once, and not the value.
func TestUnlistedTargetWarnsOnceWithoutTheValue(t *testing.T) {
	useTargets(t)
	targetWarnings = logging.Throttle{}
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	for _, address := range []string{"private1@example.net", "private2@example.net", "private3@example.net"} {
		_, notice := ResolveForAlert(context.Background(), &map[string]string{"email_to": address})
		if strings.Contains(notice, "private") {
			t.Errorf("the notice holds the value: %s", notice)
		}
	}
	text := out.String()
	if strings.Count(text, "\n") != 1 || strings.Contains(text, "private") || !strings.Contains(text, "WARN") || !strings.Contains(text, "email_to") || !strings.Contains(text, "alert.email.other_recipients") {
		t.Errorf("want one warning that names the parameter and the setting, got:\n%s", text)
	}
}

func TestTargetListsAreReadAndCloned(t *testing.T) {
	t.Setenv("EMAIL_OTHER_RECIPIENTS", "a@example.com, b@example.com,")
	t.Setenv("ONE_CHANNEL", "C1")
	loaded, err := loadYAML(t, "alert:\n  slack:\n    other_channel_ids: [\"${ONE_CHANNEL}\", \"${UNSET_CHANNEL}\", C2]\n")
	if err != nil {
		t.Fatal(err)
	}
	for name, lists := range map[string][2][]string{
		"environment": {loaded.Alert.Email.OtherRecipients, {"a@example.com", "b@example.com"}},
		"yaml list":   {loaded.Alert.Slack.OtherChannelIDs, {"C1", "C2"}},
		"unset":       {loaded.Alert.Viber.OtherUserIDs, {}},
	} {
		if strings.Join(lists[0], "|") != strings.Join(lists[1], "|") {
			t.Errorf("%s: read %q, want %q", name, lists[0], lists[1])
		}
	}
	cloned := cloneConfig(loaded)
	cloned.Alert.Slack.OtherChannelIDs[0] = "changed"
	if loaded.Alert.Slack.OtherChannelIDs[0] != "C1" {
		t.Error("the clone shares its list with the global config")
	}
	if _, err := loadYAML(t, "alert:\n  slack:\n    other_channel_ids:\n      infra: C1\n"); err == nil || !strings.Contains(err.Error(), "alert.slack.other_channel_ids") {
		t.Errorf("a map: err = %v, want it refused by name", err)
	}
}

// The Viber provider sends to the user for every API type but "channel", so a
// request picks a user or a channel by the same rule.
func TestViberTargetFollowsTheProvider(t *testing.T) {
	for apiType, toUser := range map[string]bool{"": false, "channel": false, "bot": true, "Bot": true, "Channel": true} {
		viber := ViberConfig{Enable: true, APIType: apiType, UserID: "user", OtherUserIDs: []string{"user2"}, ChannelID: "channel", OtherChannelIDs: []string{"channel2"}}
		if got := viber.SendsToUser(); got != toUser {
			t.Errorf("API type %q: sends to the user = %v, want %v", apiType, got, toUser)
		}
		cfg := &Config{Alert: AlertConfig{Viber: viber}}
		unlisted := applyParamsOverwrite(cfg, &map[string]string{"viber_user_id": "x", "viber_channel_id": "x"})
		want := "viber_channel_id"
		if toUser {
			want = "viber_user_id"
		}
		if len(unlisted) != 1 || unlisted[0].param != want {
			t.Errorf("API type %q: refused %+v, want %s only", apiType, unlisted, want)
		}
	}
}

// useOpenTargets is useTargets with no list of recipients.
func useOpenTargets(t *testing.T) *Config {
	t.Helper()
	loaded := useTargets(t)
	alert := &loaded.Alert
	alert.Slack.OtherChannelIDs, alert.Telegram.OtherChatIDs, alert.Email.OtherRecipients = nil, []string{}, []string{""}
	alert.Viber.OtherChannelIDs, alert.Viber.OtherUserIDs = []string{" "}, nil
	return loaded
}

// Without a list a request picks any valid recipient, without a notice or a
// warning. The configured spelling still wins, and a value that is no recipient
// goes to the default. What is stored with the alert leads to the same place.
func TestRequestPicksAnyRecipientWithoutAList(t *testing.T) {
	const slack, telegram, viberUser, viberChannel, mail = "C0DEFAULT", "-100", "user-default", "AbC=", "ops@example.com, sre@example.com"
	long, longAddress := strings.Repeat("x", 250), strings.Repeat("x", 195)+"@example.net"
	for _, test := range []struct {
		param, value, want string
		refused            bool
	}{
		{param: "slack_channel_id", value: " C0ELSEWHERE ", want: "C0ELSEWHERE"},
		{param: "slack_channel_id", value: "c0default", want: slack},
		{param: "slack_channel_id", value: "#über-alerts", want: "#über-alerts"},
		{param: "slack_channel_id", value: "C1\nC2", want: slack, refused: true},
		{param: "slack_channel_id", value: "C1\x00", want: slack, refused: true},
		{param: "slack_channel_id", value: "C1\u2028C2", want: slack, refused: true},
		{param: "slack_channel_id", value: long, want: slack, refused: true},
		{param: "telegram_chat_id", value: "-1009999999999", want: "-1009999999999"},
		{param: "telegram_chat_id", value: "@Elsewhere", want: "@Elsewhere"},
		{param: "telegram_chat_id", value: "-1\t2", want: telegram, refused: true},
		{param: "telegram_chat_id", value: long, want: telegram, refused: true},
		{param: "viber_channel_id", value: "01234/5+67890A==", want: "01234/5+67890A=="},
		{param: "viber_channel_id", value: "../send_message", want: viberChannel, refused: true},
		{param: "viber_channel_id", value: "abc?x=1", want: viberChannel, refused: true},
		{param: "viber_channel_id", value: long, want: viberChannel, refused: true},
		{param: "viber_user_id", value: "user-elsewhere", want: "user-elsewhere"},
		{param: "viber_user_id", value: "user\r\nother", want: viberUser, refused: true},
		{param: "viber_user_id", value: long, want: viberUser, refused: true},
		{param: "email_to", value: "Else@example.net, OPS@example.com,else@EXAMPLE.net", want: "Else@example.net, ops@example.com"},
		{param: "email_to", value: "first.last+tag@mail.example.net", want: "first.last+tag@mail.example.net"},
		{param: "email_to", value: "else@example.net,broken", want: "else@example.net, " + mail, refused: true},
		{param: "email_to", value: "else@example.net\r\nBcc: more@example.net", want: mail, refused: true},
		{param: "email_to", value: "else@example.net>\r\nDATA", want: mail, refused: true},
		{param: "email_to", value: "else@example.net> SIZE=1", want: mail, refused: true},
		{param: "email_to", value: "Else <else@example.net>", want: mail, refused: true},
		{param: "email_to", value: "else@example.net (Else)", want: mail, refused: true},
		{param: "email_to", value: `"a b"@example.net`, want: mail, refused: true},
		{param: "email_to", value: "a@example.net;b@example.net", want: mail, refused: true},
		{param: "email_to", value: "else\x00@example.net", want: mail, refused: true},
		{param: "email_to", value: longAddress, want: mail, refused: true},
	} {
		loaded := useOpenTargets(t)
		if test.param == "viber_user_id" {
			loaded.Alert.Viber.APIType = "bot"
		}
		targetWarnings = logging.Throttle{}
		params := KnownParams(map[string]string{test.param: test.value})
		got, notice := ResolveForAlert(context.Background(), &params)
		if target := picked(got, test.param); target != test.want {
			t.Errorf("%s=%q sends to %q, want %q", test.param, test.value, target, test.want)
		}
		if test.refused != strings.HasPrefix(notice, test.param+" has a value that is not a valid target") || !test.refused && notice != "" {
			t.Errorf("%s=%q gives notice %q, want one: %v", test.param, test.value, notice, test.refused)
		}
		if warned := targetWarnings.Len() > 0; warned != test.refused {
			t.Errorf("%s=%q logs a warning: %v, want %v", test.param, test.value, warned, test.refused)
		}
		kept := RoutingParams(context.Background(), &params)
		later, notice := ResolveForAlert(context.Background(), &kept)
		if target := picked(later, test.param); target != test.want || notice != "" {
			t.Errorf("%s=%q is sent to %q later, want %q; notice %q", test.param, test.value, target, test.want, notice)
		}
	}
}

// What is left of a list of addresses that was too long never names another
// address: the whole ones are used, and the default takes the place of the rest.
func TestCutRecipientIsNotUsed(t *testing.T) {
	useOpenTargets(t)
	const first = "first@example.net"
	for room := 1; room < 24; room++ {
		filler := first + strings.Repeat(" ", maxParamBytes["email_to"]-len(first)-room-1)
		params := KnownParams(map[string]string{"email_to": filler + ",next@example.network"})
		got, notice := ResolveForAlert(context.Background(), &params)
		want, cut := first+", ops@example.com, sre@example.com", room < len("next@example.network")
		if !cut {
			want = first + ", next@example.network"
		}
		if got.Alert.Email.To != want || (notice != "") != cut {
			t.Errorf("with room for %d characters it sends to %q with notice %q, want %q", room, got.Alert.Email.To, notice, want)
		}
	}
}

// Each list restricts only its own parameter.
func TestEachRecipientListStandsAlone(t *testing.T) {
	loaded := useOpenTargets(t)
	loaded.Alert.Slack.OtherChannelIDs = []string{"", "C0OTHER"}
	got, notice := ResolveForAlert(context.Background(), &map[string]string{"slack_channel_id": "C0ELSEWHERE", "telegram_chat_id": "-5", "email_to": "else@example.net"})
	if got.Alert.Slack.ChannelID != "C0DEFAULT" || got.Alert.Telegram.ChatID != "-5" || got.Alert.Email.To != "else@example.net" {
		t.Errorf("sends to %q, %q and %q", got.Alert.Slack.ChannelID, got.Alert.Telegram.ChatID, got.Alert.Email.To)
	}
	if !strings.HasPrefix(notice, "slack_channel_id ") || !strings.Contains(notice, "alert.slack.other_channel_ids") || strings.Contains(notice, "\n") {
		t.Errorf("notice %q, want one for Slack only", notice)
	}
}

// A picked recipient needs no default. A value that is none turns only its
// channel off then.
func TestAnyRecipientWithoutDefault(t *testing.T) {
	loaded := useOpenTargets(t)
	loaded.Alert.Slack.ChannelID, loaded.Alert.Email.To = "", ""
	got, notice := ResolveForAlert(context.Background(), &map[string]string{"slack_channel_id": "C0ELSEWHERE", "email_to": "else@example.net"})
	if !got.Alert.Slack.Enable || got.Alert.Slack.ChannelID != "C0ELSEWHERE" || !got.Alert.Email.Enable || got.Alert.Email.To != "else@example.net" || notice != "" {
		t.Errorf("slack %+v, email to %q, notice %q", got.Alert.Slack, got.Alert.Email.To, notice)
	}
	got, notice = ResolveForAlert(context.Background(), &map[string]string{"slack_channel_id": "a\nb", "email_to": "else@example.net,broken"})
	if got.Alert.Slack.Enable || got.Alert.Email.To != "else@example.net" || !strings.Contains(notice, "nothing was sent there") || !strings.Contains(notice, "only to the valid ones") {
		t.Errorf("slack on: %v, email to %q, notice %q", got.Alert.Slack.Enable, got.Alert.Email.To, notice)
	}
}

// The default a runtime setting gives is the one a wrong value falls back to.
func TestAnyRecipientWithTheRuntimeDefault(t *testing.T) {
	useOpenTargets(t)
	SetAlertConfigResolver(runtimeChannel("C0RUNTIME"))
	t.Cleanup(func() { SetAlertConfigResolver(nil) })
	for requested, want := range map[string]string{"c0runtime": "C0RUNTIME", "C0ELSEWHERE": "C0ELSEWHERE", "a\nb": "C0RUNTIME"} {
		if got := GetConfigForAlert(context.Background(), &map[string]string{"slack_channel_id": requested}); got.Alert.Slack.ChannelID != want {
			t.Errorf("%q sends to %s, want %s", requested, got.Alert.Slack.ChannelID, want)
		}
	}
}
