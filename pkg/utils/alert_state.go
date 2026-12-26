package utils

import (
	"slices"
	"strings"
)

// AlertState is what an alert says of its problem.
type AlertState string

const (
	// AlertFiring: the problem goes on. Also for an alert that does not say, or
	// not clearly: a page too many is better than none.
	AlertFiring AlertState = "firing"
	// AlertOver: the sender says that the problem is over.
	AlertOver AlertState = "over"
	// AlertNoData: the sender has no data to judge by. That is no recovery.
	AlertNoData AlertState = "no data"
)

// ReadAlertState reads the state from the payload of the tools that send
// alerts. "resolved" in status, state or alertState counts from any sender.
// Every other word counts only in the payload of a tool that is known to use
// it, because in a custom webhook a field such as status may be about something
// else. A field that says the problem goes on wins over all others, in the
// alerts of a group too.
func ReadAlertState(content map[string]interface{}) AlertState {
	return readState(NewFoldedPayload(content))
}

func readState(payload *FoldedPayload) AlertState {
	content := payload.content
	if anyFiring(content) {
		return AlertFiring
	}
	word := strings.ToLower(payload.String("status", "state", "alertState"))
	if entries, ok := payload.key("alerts", isAnyValue); ok {
		if alerts := ListOf(content[entries]); len(alerts) > 0 && (word == "" || word == "resolved") {
			return groupState(payload, alerts, word == "resolved")
		}
	}
	if word == "resolved" {
		return AlertOver
	}
	if word != "" {
		return namedSenderState(payload, word)
	}
	return ownFieldState(payload)
}

var (
	firingFields = []string{"status", "state", "alertstate", "newstatevalue", "alert_transition"}
	firingWords  = []string{"firing", "alerting", "alarm", "active", "triggered", "re-triggered", "unresolved"}
)

// anyFiring reports whether a field of the alert, or of one in its group, says
// that the problem goes on. It reads every spelling of a field.
func anyFiring(content map[string]interface{}) bool {
	for field, value := range content {
		if strings.EqualFold(field, "alerts") && slices.ContainsFunc(ListOf(value), func(alert interface{}) bool { return saysFiring(Fields(alert)) }) {
			return true
		}
	}
	return saysFiring(content)
}

func saysFiring(alert map[string]interface{}) bool {
	for field, value := range alert {
		word, _ := value.(string)
		if slices.Contains(firingFields, strings.ToLower(field)) && slices.Contains(firingWords, strings.ToLower(strings.TrimSpace(word))) {
			return true
		}
	}
	return false
}

// groupState is the state of alerts that come together: over only when each of
// them is. One without a status of its own has that of the group.
func groupState(payload *FoldedPayload, alerts []interface{}, resolved bool) AlertState {
	if !resolved {
		// The sender left some alerts out, and nothing tells their state.
		if left, ok := payload.key("truncatedAlerts", isAnyValue); ok && payload.content[left] != nil && payload.content[left] != float64(0) {
			return AlertFiring
		}
	}
	for _, alert := range alerts {
		word := strings.ToLower(NewFoldedPayload(Fields(alert)).String("status"))
		if word != "resolved" && (word != "" || !resolved) {
			return AlertFiring
		}
	}
	return AlertOver
}

// namedSenderState reads another word than "resolved" in a common field, for
// the tools whose other fields show who sent it.
func namedSenderState(payload *FoldedPayload, word string) AlertState {
	has := func(name string) bool {
		_, ok := payload.key(name, func(v interface{}) bool { return v != nil })
		return ok
	}
	switch {
	case has("ruleId") && has("ruleName"): // Grafana before its unified alerting
		switch word {
		case "ok":
			return AlertOver
		case "no_data":
			return AlertNoData
		}
	case has("kibanaUrl"): // Kibana, with the body from our guide
		if word == "ok" || word == "recovered" {
			return AlertOver
		}
	}
	return AlertFiring
}

// ownFieldState is for the tools that have a field of their own for the state.
func ownFieldState(payload *FoldedPayload) AlertState {
	if payload.String("AlarmName") != "" { // CloudWatch, direct or through SNS
		switch strings.ToUpper(payload.String("NewStateValue")) {
		case "OK":
			return AlertOver
		case "INSUFFICIENT_DATA":
			return AlertNoData
		}
	}
	if data, ok := payload.child("data"); ok && strings.EqualFold(payload.String("action"), "resolved") { // Sentry
		_, issue := data.child("issue")
		_, metric := data.child("metric_alert")
		if issue || metric {
			return AlertOver
		}
	}
	switch strings.ToLower(payload.String("alert_transition")) { // Datadog's $ALERT_TRANSITION
	case "recovered":
		return AlertOver
	case "no data", "re-no data":
		return AlertNoData
	}
	return AlertFiring
}
