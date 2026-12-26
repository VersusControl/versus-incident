package config

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
)

// maxKeptSubject bounds a subject that is stored with an alert.
const maxKeptSubject = 1000

// maxParamBytes are the parameters an alert can have, with the longest value of
// each. A longer one is cut.
var maxParamBytes = map[string]int{
	"slack_channel_id":              maxTargetBytes,
	"telegram_chat_id":              maxTargetBytes,
	"viber_user_id":                 maxTargetBytes,
	"viber_channel_id":              maxTargetBytes,
	"email_to":                      4000,
	"msteams_other_power_url":       maxTargetBytes,
	"lark_other_webhook_url":        maxTargetBytes,
	"awsim_other_response_plan":     maxTargetBytes,
	"pagerduty_other_routing_key":   maxTargetBytes,
	"servicenow_other_instance":     maxTargetBytes,
	"incidentio_other_alert_source": maxTargetBytes,
	"email_subject":                 maxKeptSubject,
	"oncall_enable":                 20,
	"oncall_wait_minutes":           20,
}

const maxTargetBytes = 200

// cutMark ends a recipient that was cut. No recipient holds it, so what is left
// of one is never taken for another.
const cutMark = "\x00"

// recipientParams are the parameters whose value can be a recipient itself, and
// not only the name of one in the config.
var recipientParams = []string{"slack_channel_id", "telegram_chat_id", "viber_user_id", "viber_channel_id", "email_to"}

// KnownParams returns the parameters of a request that mean something, in memory
// of their own. They are kept for as long as its alerts wait, and a stranger can
// send any number of others. It is nil without any.
func KnownParams(query map[string]string) map[string]string {
	var known map[string]string
	for name, value := range query {
		limit := maxParamBytes[name]
		if limit == 0 || value == "" {
			continue
		}
		if known == nil {
			known = map[string]string{}
		}
		end := ""
		if len(value) > limit && slices.Contains(recipientParams, name) {
			limit, end = limit-len(cutMark), cutMark
		}
		known[strings.Clone(name)] = strings.Clone(strings.ToValidUTF8(value[:min(len(value), limit)], "") + end)
	}
	return known
}

// RoutingParams returns the parameters that say where an alert goes, for
// resolving them again later. A target is only kept when the alert goes there: one
// the config lists or, for a recipient without a list, any valid one. One that
// stands for a URL or a key is kept by its name, so the result holds no secret.
func RoutingParams(ctx context.Context, params *map[string]string) map[string]string {
	if params == nil || len(*params) == 0 {
		return nil
	}
	cfg, _ := ResolveForAlert(ctx, nil)
	alert, oncall := &cfg.Alert, &cfg.OnCall
	kept := map[string]string{}
	for name, find := range map[string]func(string) (string, bool){
		"slack_channel_id":              pickRecipient(alert.Slack.ChannelID, alert.Slack.OtherChannelIDs, sameSlackChannel, validTarget),
		"telegram_chat_id":              pickRecipient(alert.Telegram.ChatID, alert.Telegram.OtherChatIDs, strings.EqualFold, validTarget),
		"viber_user_id":                 pickRecipient(alert.Viber.UserID, alert.Viber.OtherUserIDs, nil, validTarget),
		"viber_channel_id":              pickRecipient(alert.Viber.ChannelID, alert.Viber.OtherChannelIDs, nil, validViberChannel),
		"email_to":                      pickAddresses(alert.Email.To, alert.Email.OtherRecipients),
		"msteams_other_power_url":       nameIn(alert.MSTeams.OtherPowerURLs),
		"lark_other_webhook_url":        nameIn(alert.Lark.OtherWebhookURLs),
		"awsim_other_response_plan":     nameIn(oncall.AwsIncidentManager.OtherResponsePlanArns),
		"pagerduty_other_routing_key":   nameIn(oncall.PagerDuty.OtherRoutingKeys),
		"servicenow_other_instance":     nameIn(oncall.ServiceNow.OtherInstanceURLs),
		"incidentio_other_alert_source": nameIn(oncall.Incidentio.OtherAlertSourceConfigIDs),
		"email_subject": func(subject string) (string, bool) {
			subject = OneLine(subject)
			return strings.ToValidUTF8(subject[:min(len(subject), maxKeptSubject)], ""), true
		},
		"oncall_enable": func(value string) (string, bool) {
			on, err := strconv.ParseBool(value)
			return strconv.FormatBool(on), err == nil
		},
		"oncall_wait_minutes": func(value string) (string, bool) {
			minutes, err := strconv.ParseFloat(value, 64)
			return strconv.Itoa(int(min(max(minutes, 0), MaxOnCallWaitMinutes))), err == nil && !math.IsNaN(minutes)
		},
	} {
		requested := strings.TrimSpace((*params)[name])
		if requested == "" {
			continue
		}
		// email_to finds the default addresses for one that can't be used.
		if value, ok := find(requested); value != "" && (ok || name == "email_to") {
			kept[name] = value
		}
	}
	return kept
}

// nameIn is fromMap for the name of the entry instead of its value.
func nameIn(entries map[string]string) func(string) (string, bool) {
	find := fromMap(entries)
	return func(requested string) (string, bool) {
		if _, listed := find(requested); !listed {
			return "", false
		}
		return requested, true
	}
}
