// Package issuerule registers two AWS issue rules for the two-replica issue
// tests. No product build imports it: the tests' launcher links it into the
// server binaries it builds with a go build overlay that adds one blank import
// of this package to the server's main package.
//
// The firing rule raises a critical reliability issue for the tests/fakeaws
// collector world's CloudWatch alarm checkout-5xx while it is in ALARM, as it
// is in the bad-deploy scenario. The listed rule raises a medium issue for
// every other alarm, only while the test asks for it. The surge rule raises
// as many critical issues as the test asks for, one per numbered alarm name,
// and the transient rule raises one critical issue that opens only once a
// second CloudWatch read confirms it (issues.Transient), both only while the
// test asks for them.
//
// Before it answers, the firing rule reports each evaluation to the test's
// gate (AWS_ISSUE_RULE_GATE_URL), naming the replica (AWS_ISSUE_RULE_REPLICA).
// The gate can hold the evaluation there, which keeps the replica inside an
// evaluation with the replica lock held, and its answer can add a volatile
// evidence line (a note) and turn the listed rule on. Without a gate, or when
// it cannot be reached, the rules answer from the estate alone.
package issuerule

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
)

const (
	// FiringRuleID is the critical rule's ID.
	FiringRuleID = "replica-test.alarm-firing"
	// ListedRuleID is the medium rule's ID.
	ListedRuleID = "replica-test.alarm-listed"
	// SurgeRuleID is the rule that raises the asked-for count of critical
	// issues.
	SurgeRuleID = "replica-test.alarm-surge"
	// TransientRuleID is the critical rule whose finding needs confirming.
	TransientRuleID = "replica-test.alarm-transient"
	// SurgeAlarmPrefix starts the name of each surge issue's alarm, which is
	// numbered from 1.
	SurgeAlarmPrefix = "surge-"
	// TransientAlarm is the transient rule's alarm name.
	TransientAlarm = "transient-target-group"
	// FiringAlarm is the alarm the firing rule watches.
	FiringAlarm = "checkout-5xx"
	// GateEnv names the gate's URL.
	GateEnv = "AWS_ISSUE_RULE_GATE_URL"
	// ReplicaEnv names the replica in each gate call.
	ReplicaEnv = "AWS_ISSUE_RULE_REPLICA"
	// gateTimeout bounds one gate call; a held evaluation goes on after it.
	gateTimeout = 6 * time.Minute
	// input is the collector unit service the alarms are read by.
	input = "cloudwatch"
)

// Call is what the firing rule sends the gate for each evaluation.
type Call struct {
	Replica  string `json:"replica"`
	Account  string `json:"account"`
	Findings int    `json:"findings"`
}

// Answer is the gate's reply.
type Answer struct {
	// Note, when set, adds a volatile evidence line, so the evaluation
	// writes the issue without changing its material evidence.
	Note string `json:"note,omitempty"`
	// Listed turns the listed rule on for this evaluation.
	Listed bool `json:"listed,omitempty"`
	// Surge is how many critical surge issues this evaluation finds.
	Surge int `json:"surge,omitempty"`
	// Transient turns the transient rule's finding on for this evaluation.
	Transient bool `json:"transient,omitempty"`
}

// listed, surge and transient carry the gate's answer from the firing rule
// to the rules the evaluator runs after it (rules run in ID order).
var (
	listed    atomic.Bool
	surge     atomic.Int64
	transient atomic.Bool
)

func init() {
	for _, rule := range []issues.Rule{firing{}, listedRule{}, surgeRule{}, transientRule{}} {
		if err := issues.Default.Register(rule); err != nil {
			panic("issuerule: " + err.Error())
		}
	}
}

func alarms(view issues.View) []alarm {
	var out []alarm
	for _, resource := range view.Resources() {
		if resource.Service == input && (resource.Type == "alarm" || resource.Type == "composite-alarm") {
			out = append(out, alarm{arn: resource.ARN, name: resource.Name, region: resource.Region, state: resource.State})
		}
	}
	return out
}

type alarm struct{ arn, name, region, state string }

type firing struct{}

func (firing) ID() string             { return FiringRuleID }
func (firing) Kind() issues.Kind      { return issues.KindReliability }
func (firing) Inputs() []issues.Input { return []issues.Input{{Service: input}} }

func (firing) Evaluate(view issues.View) []issues.Finding {
	var findings []issues.Finding
	for _, one := range alarms(view) {
		if one.name != FiringAlarm || !strings.EqualFold(one.state, "alarm") {
			continue
		}
		findings = append(findings, issues.Finding{
			Owner: one.arn, Region: one.region, Severity: issues.SeverityCritical,
			Title:    "CloudWatch alarm " + one.name + " is firing",
			Evidence: []issues.Evidence{{Text: "Alarm " + one.name + " is in ALARM", Status: issues.EvidenceProven, Source: "CloudWatch"}},
			Steps:    []issues.Step{{Text: "Check the targets behind the load balancer the alarm watches"}},
			Material: issues.Material{"alarm": one.arn, "state": "alarm"},
		})
	}
	answer := ask(Call{Replica: os.Getenv(ReplicaEnv), Account: view.Account(), Findings: len(findings)})
	listed.Store(answer.Listed)
	surge.Store(int64(answer.Surge))
	transient.Store(answer.Transient)
	if answer.Note != "" {
		for index := range findings {
			findings[index].Evidence = append(findings[index].Evidence,
				issues.Evidence{Text: "Evaluation note " + answer.Note, Status: issues.EvidenceAssumed, Source: "test gate"})
		}
	}
	return findings
}

type listedRule struct{}

func (listedRule) ID() string             { return ListedRuleID }
func (listedRule) Kind() issues.Kind      { return issues.KindReliability }
func (listedRule) Inputs() []issues.Input { return []issues.Input{{Service: input}} }

func (listedRule) Evaluate(view issues.View) []issues.Finding {
	if !listed.Load() {
		return nil
	}
	var findings []issues.Finding
	for _, one := range alarms(view) {
		if one.name == FiringAlarm {
			continue
		}
		findings = append(findings, issues.Finding{
			Owner: one.arn, Region: one.region, Severity: issues.SeverityMedium,
			Title:    "CloudWatch alarm " + one.name + " is listed",
			Evidence: []issues.Evidence{{Text: "Alarm " + one.name + " exists", Status: issues.EvidenceProven, Source: "CloudWatch"}},
			Material: issues.Material{"alarm": one.arn},
		})
	}
	return findings
}

// region is where the surge and transient alarms are: the fake estate's
// one Region.
const region = "us-east-1"

func alarmARN(account, name string) string {
	return "arn:aws:cloudwatch:" + region + ":" + account + ":alarm:" + name
}

type surgeRule struct{}

func (surgeRule) ID() string             { return SurgeRuleID }
func (surgeRule) Kind() issues.Kind      { return issues.KindReliability }
func (surgeRule) Inputs() []issues.Input { return []issues.Input{{Service: input}} }

func (surgeRule) Evaluate(view issues.View) []issues.Finding {
	count := int(surge.Load())
	findings := make([]issues.Finding, 0, count)
	for index := 1; index <= count; index++ {
		name := SurgeAlarmPrefix + strconv.Itoa(index)
		arn := alarmARN(view.Account(), name)
		findings = append(findings, issues.Finding{
			Owner: arn, Region: region, Severity: issues.SeverityCritical,
			Title:    "CloudWatch alarm " + name + " is firing",
			Evidence: []issues.Evidence{{Text: "Alarm " + name + " is in ALARM", Status: issues.EvidenceProven, Source: "CloudWatch"}},
			Material: issues.Material{"alarm": arn, "state": "alarm"},
		})
	}
	return findings
}

// transientRule confirms on the CloudWatch health read, the way a target
// group or ECS rule confirms on its own health read.
type transientRule struct{}

func (transientRule) ID() string                    { return TransientRuleID }
func (transientRule) Kind() issues.Kind             { return issues.KindReliability }
func (transientRule) Inputs() []issues.Input        { return []issues.Input{{Service: input}} }
func (transientRule) ConfirmInputs() []issues.Input { return []issues.Input{{Service: input}} }

func (transientRule) Evaluate(view issues.View) []issues.Finding {
	if !transient.Load() {
		return nil
	}
	arn := alarmARN(view.Account(), TransientAlarm)
	return []issues.Finding{{
		Owner: arn, Region: region, Severity: issues.SeverityCritical,
		Title:    "Target group " + TransientAlarm + " has no healthy targets",
		Evidence: []issues.Evidence{{Text: "Alarm " + TransientAlarm + " is in ALARM", Status: issues.EvidenceProven, Source: "CloudWatch"}},
		Material: issues.Material{"alarm": arn, "state": "alarm"},
	}}
}

// ask reports one evaluation to the gate and returns its answer; a missing
// or failing gate answers nothing.
func ask(call Call) Answer {
	url := os.Getenv(GateEnv)
	if url == "" {
		return Answer{}
	}
	body, err := json.Marshal(call)
	if err != nil {
		return Answer{}
	}
	client := &http.Client{Timeout: gateTimeout}
	response, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return Answer{}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if err != nil || response.StatusCode != http.StatusOK {
		return Answer{}
	}
	var answer Answer
	if err := json.Unmarshal(data, &answer); err != nil {
		return Answer{}
	}
	return answer
}
