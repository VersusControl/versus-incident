package utils

import (
	"strings"
	"unicode"
)

// An alert is a map of fields, and Versus adds fields of its own to it. This is
// the one list of their names. Whoever trusts such a field, in a template, a
// channel, the API or the UI, relies on the intake: it drops the names in
// ownFields from every alert that comes from outside.
//
// A new field belongs in one of the two lists. A test finds the fields that the
// code, the templates and the UI use and that are in neither.

// ownFields are the names only Versus may set.
var ownFields = []string{
	// They mark an incident as made by Versus, or choose its template.
	"AlertKind", "InternalAlert", "PatternID", "pattern_id",
	// They are links that Versus signs or builds, or that become buttons.
	"AckURL", "AgentURL", "Links", "TimelineURL",
	// They are what Versus says about the incident.
	"DeliveryID", "HistoryIncomplete", "KubernetesSeverity", "PatternTemplate", "pattern_template", "RoutingNotice", "Verdict",
}

// sharedFields are names that Versus sets and senders use for the same thing. No
// template, channel or page takes them for a sign that Versus made the alert.
// Source is kept unless its value names a part of Versus; see IsOwnSource.
var sharedFields = []string{
	"Affected", "AlertName", "Baseline", "BrokeAgo", "BrokeAt", "Category", "Changes", "Cluster", "Confidence", "Evidence", "Frequency",
	"Logs", "Namespace", "Notice", "Rule", "RuleLabel", "Service", "ServiceName", "Severity", "Source", "Status", "Suggestions", "Summary",
	"Workload", "WorkloadKind",
}

// IsOwnField reports whether only Versus may set a field, in any letter case.
func IsOwnField(name string) bool { return listed(ownFields, name) }

// IsListedField reports whether a field that the code uses is on a list here.
func IsListedField(name string) bool { return IsOwnField(name) || listed(sharedFields, name) }

func listed(names []string, name string) bool {
	for _, known := range names {
		if strings.EqualFold(known, name) {
			return true
		}
	}
	return false
}

// IsOwnSource reports whether a source is one that Versus gives to the incidents
// it makes itself. Characters that a reader does not see make no difference.
func IsOwnSource(source string) bool {
	seen := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector) || strings.ContainsRune(invisible, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, source)
	kind, _, more := strings.Cut(seen, ":")
	kind = strings.TrimSpace(kind)
	return kind == "agent" || more && (kind == "anomaly" || kind == "intel" || kind == "kubernetes")
}
