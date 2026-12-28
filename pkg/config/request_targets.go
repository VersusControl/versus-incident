package config

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/VersusControl/versus-incident/pkg/logging"
)

var targetWarnings logging.Throttle

// ResolveForAlert is GetConfigForAlert that also returns a notice when a
// parameter asked for a target that can't be used: one that a list in the
// config leaves out, or, without a list, a value that is no target. The notice
// names the parameter, never the value, and is empty when every requested
// target was used.
func ResolveForAlert(ctx context.Context, paramsOverwrite *map[string]string) (*Config, string) {
	hasParams := paramsOverwrite != nil && len(*paramsOverwrite) > 0

	// Nothing to overlay: the global config, no clone.
	if !hasParams && alertConfigResolver() == nil {
		return GetConfig(), ""
	}

	clonedCfg := cloneConfig(cfg)
	// Runtime channel override (fail-safe: a panicking or misbehaving resolver
	// leaves the clone at its YAML floor, never breaking alerting).
	applyAlertResolver(ctx, clonedCfg)
	if !hasParams {
		return clonedCfg, ""
	}
	// Per-incident parameters on top.
	refused := applyParamsOverwrite(clonedCfg, paramsOverwrite)
	notices := make([]string, 0, len(refused))
	for _, target := range refused {
		notice := target.notice()
		// The outcome is part of the key: requests with different outcomes
		// take turns, and a changing cause would log every one of them.
		targetWarnings.Fail(slog.LevelWarn, target.param+" "+target.outcome(), "refused target", "alert: %s", notice)
		notices = append(notices, notice)
	}
	return clonedCfg, strings.Join(notices, "\n")
}

// refusedTarget is a parameter whose value is not used, or not all of it.
type refusedTarget struct {
	param, setting string
	// open is set when the config has no list, so the value itself is wrong.
	open bool
	// noDefault is set when there is no default target to use instead.
	noDefault bool
	// someUsed is set when the value also named targets that are used.
	someUsed bool
}

func (t refusedTarget) outcome() string {
	switch {
	case t.noDefault && t.someUsed && t.open:
		return "there is no default target, so it was sent only to the valid ones"
	case t.noDefault && t.someUsed:
		return "there is no default target, so it was sent only to the listed ones"
	case t.noDefault:
		return "there is no default target, so nothing was sent there"
	}
	return "the default target was used"
}

func (t refusedTarget) notice() string {
	if t.open {
		return fmt.Sprintf("%s has a value that is not a valid target or is too long; %s. Correct it in the URL the alert is sent to", t.param, t.outcome())
	}
	return fmt.Sprintf("%s asks for a target that is not in the config; %s. To allow it, add it to %s", t.param, t.outcome(), t.setting)
}

// targetParam is one parameter that picks where an alert goes.
type targetParam struct {
	name, setting string
	// target is the default, replaced when the parameter picks another one.
	target *string
	// used reports whether this alert goes to the channel or provider at all.
	used bool
	// enable is the channel's switch, nil for on-call providers.
	enable *bool
	// find returns the target for a requested value. ok is false when any part
	// of the value can't be used.
	find func(requested string) (target string, ok bool)
	// open is set when the config has no list, so a request may pick any target.
	open bool
}

// applyParamsOverwrite overlays the per-incident parameters onto an
// already-cloned config, in place, so it must only ever be handed a clone. A
// parameter picks among the targets the config lists, in the configured
// spelling. A recipient whose list is empty can be any valid one. It returns the
// parameters that asked for something else.
func applyParamsOverwrite(clonedCfg *Config, paramsOverwrite *map[string]string) []refusedTarget {
	params := *paramsOverwrite
	alert, oncall := &clonedCfg.Alert, &clonedCfg.OnCall

	if v := params["email_subject"]; v != "" {
		alert.Email.Subject = OneLine(v)
	}
	if v := params["oncall_enable"]; v != "" {
		if parsedBool, err := strconv.ParseBool(v); err == nil {
			oncall.Enable = parsedBool
		}
	}
	if v := params["oncall_wait_minutes"]; v != "" {
		if waitMinutesFloat, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(waitMinutesFloat) {
			// Truncates to 3 if v is "3.14"
			oncall.WaitMinutes = int(min(max(waitMinutesFloat, 0), MaxOnCallWaitMinutes))
		}
	}

	slack, telegram, viber, email, teams, lark := &alert.Slack, &alert.Telegram, &alert.Viber, &alert.Email, &alert.MSTeams, &alert.Lark
	viberBot := viber.SendsToUser()
	pages := func(provider string) bool {
		return oncall.Enable && (oncall.Provider == provider || oncall.Provider == "" && provider == "aws_incident_manager")
	}
	var refused []refusedTarget
	for _, param := range []targetParam{
		{"slack_channel_id", "alert.slack.other_channel_ids", &slack.ChannelID, slack.Enable, &slack.Enable, pickRecipient(slack.ChannelID, slack.OtherChannelIDs, sameSlackChannel, validTarget), !hasEntries(slack.OtherChannelIDs)},
		{"telegram_chat_id", "alert.telegram.other_chat_ids", &telegram.ChatID, telegram.Enable, &telegram.Enable, pickRecipient(telegram.ChatID, telegram.OtherChatIDs, strings.EqualFold, validTarget), !hasEntries(telegram.OtherChatIDs)},
		{"viber_user_id", "alert.viber.other_user_ids", &viber.UserID, viber.Enable && viberBot, &viber.Enable, pickRecipient(viber.UserID, viber.OtherUserIDs, nil, validTarget), !hasEntries(viber.OtherUserIDs)},
		{"viber_channel_id", "alert.viber.other_channel_ids", &viber.ChannelID, viber.Enable && !viberBot, &viber.Enable, pickRecipient(viber.ChannelID, viber.OtherChannelIDs, nil, validViberChannel), !hasEntries(viber.OtherChannelIDs)},
		{"email_to", "alert.email.other_recipients", &email.To, email.Enable, &email.Enable, pickAddresses(email.To, email.OtherRecipients), !hasEntries(email.OtherRecipients)},
		{"msteams_other_power_url", "alert.msteams.other_power_urls", &teams.PowerAutomateURL, teams.Enable, &teams.Enable, fromMap(teams.OtherPowerURLs), false},
		{"lark_other_webhook_url", "alert.lark.other_webhook_urls", &lark.WebhookURL, lark.Enable, &lark.Enable, fromMap(lark.OtherWebhookURLs), false},
		{"awsim_other_response_plan", "oncall.aws_incident_manager.other_response_plan_arns", &oncall.AwsIncidentManager.ResponsePlanArn, pages("aws_incident_manager"), nil, fromMap(oncall.AwsIncidentManager.OtherResponsePlanArns), false},
		{"pagerduty_other_routing_key", "oncall.pagerduty.other_routing_keys", &oncall.PagerDuty.RoutingKey, pages("pagerduty"), nil, fromMap(oncall.PagerDuty.OtherRoutingKeys), false},
		{"servicenow_other_instance", "oncall.servicenow.other_instance_urls", &oncall.ServiceNow.InstanceURL, pages("servicenow"), nil, fromMap(oncall.ServiceNow.OtherInstanceURLs), false},
		{"incidentio_other_alert_source", "oncall.incident_io.other_alert_source_config_ids", &oncall.Incidentio.AlertSourceConfigID, pages("incident_io"), nil, fromMap(oncall.Incidentio.OtherAlertSourceConfigIDs), false},
	} {
		requested := strings.TrimSpace(params[param.name])
		if requested == "" {
			continue
		}
		noDefault := blankTarget(*param.target)
		target, ok := param.find(requested)
		if target != "" {
			*param.target = target
		}
		if ok || !param.used {
			continue
		}
		someUsed := !blankTarget(target)
		if noDefault && !someUsed && param.enable != nil {
			// A channel with no target fails the whole alert before it is
			// stored, so leave out only this channel.
			*param.enable = false
		}
		refused = append(refused, refusedTarget{param: param.name, setting: param.setting, open: param.open, noDefault: noDefault, someUsed: someUsed})
	}
	return refused
}

func blankTarget(target string) bool {
	return strings.Trim(target, ", ") == ""
}

// hasEntries reports whether a list of recipients restricts what a request may
// pick. An empty one does not.
func hasEntries(others []string) bool {
	return slices.ContainsFunc(others, func(other string) bool { return strings.TrimSpace(other) != "" })
}

// pickRecipient picks the default or a listed recipient. When none is listed,
// it also takes any other that valid accepts, as the request wrote it.
func pickRecipient(byDefault string, others []string, same func(a, b string) bool, valid func(string) bool) func(string) (string, bool) {
	configured, open := fromList(byDefault, others, same), !hasEntries(others)
	return func(requested string) (string, bool) {
		if target, listed := configured(requested); listed {
			return target, true
		}
		if open && valid(requested) {
			return requested, true
		}
		return "", false
	}
}

// validTarget reports whether a text can be the ID or name of a recipient: one
// line of printable characters that was not cut.
func validTarget(text string) bool {
	return text != "" && len(text) <= maxTargetBytes && utf8.ValidString(text) &&
		!strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) })
}

// validViberChannel takes the characters of a Viber ID, which is base64. The ID
// becomes a part of the address the alert is sent to.
func validViberChannel(text string) bool {
	return validTarget(text) && !strings.ContainsFunc(text, func(r rune) bool {
		return r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("+/=_-", r)
	})
}

// validAddress takes a bare address and nothing around it, like a name.
func validAddress(text string) bool {
	if !validTarget(text) || strings.ContainsAny(text, " <>") {
		return false
	}
	parsed, err := mail.ParseAddress(text)
	return err == nil && parsed.Name == "" && parsed.Address == text
}

// fromList picks the default or one of the others. An exact match wins over
// one that same calls equal; a nil same allows exact matches only.
func fromList(byDefault string, others []string, same func(a, b string) bool) func(string) (string, bool) {
	return func(requested string) (string, bool) {
		configured := append([]string{strings.TrimSpace(byDefault)}, others...)
		for _, target := range configured {
			if target != "" && target == requested {
				return target, true
			}
		}
		for _, target := range configured {
			if target != "" && same != nil && same(target, requested) {
				return target, true
			}
		}
		return "", false
	}
}

// sameSlackChannel compares channel IDs or names. Slack takes a name with or
// without its "#".
func sameSlackChannel(a, b string) bool {
	return strings.EqualFold(strings.TrimPrefix(a, "#"), strings.TrimPrefix(b, "#"))
}

// fromMap picks an entry of a configured map by its key. Loading the config
// turns keys into lower case.
func fromMap(entries map[string]string) func(string) (string, bool) {
	return func(requested string) (string, bool) {
		target := entries[requested]
		if target == "" {
			target = entries[strings.ToLower(requested)]
		}
		return target, target != ""
	}
}

// pickAddresses picks each address of a comma-separated value on its own. The
// default recipients take the place of the addresses that can't be used.
func pickAddresses(byDefault string, others []string) func(string) (string, bool) {
	defaults := splitList(byDefault)
	find := pickRecipient("", others, strings.EqualFold, validAddress)
	findDefault := fromList("", defaults, strings.EqualFold)
	return func(requested string) (string, bool) {
		all := true
		var chosen []string
		add := func(address string) {
			if _, twice := fromList("", chosen, strings.EqualFold)(address); !twice {
				chosen = append(chosen, address)
			}
		}
		for _, address := range splitList(requested) {
			target, ok := findDefault(address)
			if !ok {
				target, ok = find(address)
			}
			if ok {
				add(target)
			} else {
				all = false
			}
		}
		if !all {
			for _, address := range defaults {
				add(address)
			}
		}
		return strings.Join(chosen, ", "), all
	}
}
