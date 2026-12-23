package kubernetes

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Values keep four significant digits and ratios three, so float noise
// never reaches the answer and 217.1 is not shown as 217.
func TestRoundLearningValueKeepsFourAndRatioThreeSignificantDigits(t *testing.T) {
	for _, c := range []struct{ in, value, ratio float64 }{
		{217.10000000000002, 217.1, 217},
		{10.900000000000002, 10.9, 10.9},
		{19.917431192660553, 19.92, 19.9},
		{0.0012345, 0.001234, 0.00123},
		{-4.5678, -4.568, -4.57},
		{123456, 123500, 123000},
		{0, 0, 0},
	} {
		if got := RoundLearningValue(c.in); got != c.value {
			t.Errorf("RoundLearningValue(%v) = %v, want %v", c.in, got, c.value)
		}
		if got := RoundLearningRatio(c.in); got != c.ratio {
			t.Errorf("RoundLearningRatio(%v) = %v, want %v", c.in, got, c.ratio)
		}
	}
}

// A cluster's status answers an unknown grace end and an unknown count of
// today's findings as null, never as a zero time or zero counts, and a known
// count with its three parts.
func TestLearningClusterGraceAndTodayWireShape(t *testing.T) {
	b, err := json.Marshal(LearningCluster{Cluster: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"first_grace_ends_at":null`, `"findings_today":null`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("unknown status lacks %s: %s", want, b)
		}
	}
	ends := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	b, err = json.Marshal(LearningCluster{Cluster: "prod", FirstGraceEndsAt: &ends, FindingsToday: &LearningFindingsCount{Total: 3, Shadow: 2, Notified: 1}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"first_grace_ends_at":"2026-12-18T09:30:00Z"`, `"findings_today":{"total":3,"shadow":2,"notified":1}`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("known status lacks %s: %s", want, b)
		}
	}
}

// The build without a learning worker lists no clusters, so it shows no
// grace or count of its own.
func TestLearningNeedsEnterpriseStatusHasNoClusters(t *testing.T) {
	status, err := DefaultLearningView().Status(t.Context(), LearningStatusQuery{})
	if err != nil || status.State != LearningNeedsEnterprise || len(status.Clusters) != 0 {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

// The reasons a shadow finding can show are fixed texts the UI maps.
func TestLearningShadowReasonTexts(t *testing.T) {
	for got, want := range map[string]string{
		LearningShadowNotifyPending: "notify_pending",
		LearningShadowOther:         "other",
	} {
		if got != want {
			t.Errorf("shadow reason %q, want %q", got, want)
		}
	}
}

// A finding answers its numbers as a list with null for an unknown other
// side, its churn and shadow reason, its owning workload (empty, not
// omitted, when unknown), and no raw signals document.
func TestLearningFindingWireShape(t *testing.T) {
	against, ratio := 10.9, 19.9
	b, err := json.Marshal(LearningFinding{
		Subject: "logging/fluent-bit-hs4cf", Workload: "logging/fluent-bit", Delivery: "shadow", Churn: "node churn", ShadowReason: LearningShadowLayer,
		Values: []LearningFindingValue{
			{Name: "cpu", Unit: "m", Value: 217, Against: &against, AgainstWhat: "median of the other Pods", Ratio: &ratio},
			{Name: "restarts", Value: 4},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	for _, want := range []string{
		`"values":[{"name":"cpu","unit":"m","value":217,"against":10.9,"against_what":"median of the other Pods","ratio":19.9},`,
		`{"name":"restarts","unit":"","value":4,"against":null,"against_what":"","ratio":null}]`,
		`"churn":"node churn"`, `"shadow_reason":"layer_in_shadow"`,
		`"workload":"logging/fluent-bit"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("finding JSON lacks %s: %s", want, body)
		}
	}
	unknown, err := json.Marshal(LearningFinding{Subject: "node/ip-10-0-1-5"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unknown), `"workload":""`) {
		t.Fatalf("finding JSON omits an unknown workload instead of sending empty: %s", unknown)
	}
	if strings.Contains(body, `"signals"`) || strings.Contains(body, `"text"`) {
		t.Fatalf("finding JSON carries the raw document: %s", body)
	}
}

// Status warnings answer as a list of lane and text, an empty list when
// there is none or the view left the list nil, and keep a lane-less warning.
func TestLearningStatusWarningsWireShape(t *testing.T) {
	for _, status := range []LearningStatus{{State: LearningRunning}, {State: LearningRunning, Warnings: []LearningWarning{}}} {
		b, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"warnings":[]`) {
			t.Fatalf("no warnings not answered as an empty list: %s", b)
		}
	}
	b, err := json.Marshal(LearningStatus{State: LearningRunning, Warnings: []LearningWarning{
		{Lane: LearningWarningLaneEvents, Text: "Cluster prod, events lane: forbidden"},
		{Lane: LearningWarningLaneNone, Text: "A worker clock differs"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `"warnings":[{"lane":"events","text":"Cluster prod, events lane: forbidden"},{"lane":"","text":"A worker clock differs"}]`
	if !strings.Contains(string(b), want) {
		t.Fatalf("warnings JSON = %s, want %s", b, want)
	}
	// The status keeps its other fields through the custom encoding.
	if !strings.Contains(string(b), `"state":"running"`) || !strings.Contains(string(b), `"workers":null`) {
		t.Fatalf("status lost a field: %s", b)
	}
}

// The lanes and layer states a client maps are fixed texts.
func TestLearningLaneAndLayerStateTexts(t *testing.T) {
	for got, want := range map[string]string{
		string(LearningWarningLaneMetrics):         "metrics",
		string(LearningWarningLaneEvents):          "events",
		string(LearningWarningLaneLogs):            "logs",
		string(LearningWarningLaneTraces):          "traces",
		string(LearningLayerBaseline):              "baseline",
		string(LearningLayerSibling):               "sibling",
		string(LearningLayerVersion):               "version",
		string(LearningLayerStatusLearning):        "learning",
		string(LearningLayerStatusLearned):         "learned",
		string(LearningLayerStatusTooFewReplicas):  "too_few_replicas",
		string(LearningLayerStatusNotComparable):   "not_comparable",
		string(LearningLayerStatusWatchingRollout): "watching_rollout",
		string(LearningLayerStatusNoRollout):       "no_rollout",
		string(LearningLayerStatusUnknown):         "unknown",
		LearningValueNewPodsReady:                  "new_pods_ready",
		LearningValueNewPodsWanted:                 "new_pods_wanted",
		LearningValueNewPodsNotScheduled:           "new_pods_not_scheduled",
		LearningValueUnitPods:                      "pods",
	} {
		if got != want {
			t.Errorf("text %q, want %q", got, want)
		}
	}
	if LearningWarningLaneNone != "" {
		t.Errorf("lane-less warning lane %q, want empty", LearningWarningLaneNone)
	}
}

// A workload answers its layer states as a list, an empty list when they are
// not known, an unknown open-findings count as null and a known zero as 0,
// and keeps its record time.
func TestLearningWorkloadWireShape(t *testing.T) {
	b, err := json.Marshal(LearningWorkload{Cluster: "prod", Namespace: "shop", Workload: "api", State: LearningWorkloadUnknown})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"layer_states":[]`, `"open_findings":null`, `"updated_at":null`, `"state":"unknown"`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("unknown workload lacks %s: %s", want, b)
		}
	}
	if strings.Contains(string(b), `"layers"`) {
		t.Fatalf("workload still answers the old layers list: %s", b)
	}
	zero := 0
	at := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	b, err = json.Marshal(LearningWorkload{Cluster: "prod", State: LearningWorkloadKnown, OpenFindings: &zero, UpdatedAt: &at, LayerStates: []LearningLayerState{
		{Layer: LearningLayerBaseline, State: LearningLayerStatusLearned},
		{Layer: LearningLayerSibling, State: LearningLayerStatusTooFewReplicas, Reason: "one replica"},
		{Layer: LearningLayerVersion, State: LearningLayerStatusNoRollout},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"layer_states":[{"layer":"baseline","state":"learned","reason":""},{"layer":"sibling","state":"too_few_replicas","reason":"one replica"},{"layer":"version","state":"no_rollout","reason":""}]`,
		`"open_findings":0`, `"updated_at":"2026-12-18T09:30:00Z"`,
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("known workload lacks %s: %s", want, b)
		}
	}
}

// The build without a learning worker answers the status with no warnings
// and the workload with no layer states and an unknown open count.
func TestLearningNeedsEnterpriseAnswersEmptyListsAndNulls(t *testing.T) {
	status, err := DefaultLearningView().Status(t.Context(), LearningStatusQuery{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(status)
	if !strings.Contains(string(b), `"warnings":[]`) {
		t.Fatalf("status = %s", b)
	}
	workload, err := DefaultLearningView().Workload(t.Context(), LearningWorkloadQuery{Cluster: "prod", Namespace: "shop", Workload: "api"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(workload)
	for _, want := range []string{`"state":"needs_enterprise"`, `"layer_states":[]`, `"open_findings":null`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("workload lacks %s: %s", want, b)
		}
	}
}
