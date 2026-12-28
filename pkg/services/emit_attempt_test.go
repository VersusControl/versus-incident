package services

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
)

// slowInterceptor answers only the alerts it is allowed to, and notes what it is
// told of the others.
type slowInterceptor struct {
	asked   chan string
	answers chan EmitDecision
	unasked chan EmitFacts
}

func (s *slowInterceptor) DecideAttempt(a EmitAttempt) EmitDecision {
	s.asked <- a.Content["title"].(string)
	return <-s.answers
}

func (s *slowInterceptor) SentWithoutAsking(facts EmitFacts, result EmitResult) {
	if result.Delivered && result.IncidentID != "" {
		s.unasked <- facts
	}
}

func useSlowInterceptor(t *testing.T) *slowInterceptor {
	s := &slowInterceptor{make(chan string, 100), make(chan EmitDecision, 100), make(chan EmitFacts, 100)}
	SetEmitAttemptInterceptor(s)
	t.Cleanup(func() { SetEmitInterceptor(nil) })
	return s
}

// An interceptor that does not answer in time is not asked about the rest of the
// request. It hears what became of every alert: through its late answer, also
// when that was to hold the alert, and else by itself.
func TestLateAnswer_StillLearnsWhatHappened(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	config.GetConfig().OnCall.Enable = false
	useHookStore(t)
	s := useSlowInterceptor(t)
	request := &intakeRequest{sender: alertSends, alerts: 3, readUntil: time.Now().Add(20 * time.Millisecond)}
	var sent []*alertDelivery
	for _, title := range []string{"first", "second", "third"} {
		d, err := request.prepare("team", map[string]interface{}{"title": title, "severity": "high"})
		if err != nil || d == nil {
			t.Fatalf("%s is not sent: %v", title, err)
		}
		sent = append(sent, d)
	}
	for _, d := range sent {
		d.mu.Lock()
		d.states[0].done = true
		d.tellLocked()
		d.mu.Unlock()
	}
	results := make(chan EmitResult, 1)
	s.answers <- EmitDecision{Action: EmitSuppress, OnResult: func(r EmitResult) { results <- r }}
	if got := nextResult(t, results); !got.Delivered || got.IncidentID != sent[0].id {
		t.Errorf("the late answer hears %+v", got)
	}
	titles := map[string]bool{}
	for range 2 {
		var facts EmitFacts
		eventually(t, "it hears of an alert it was not asked about", func() bool {
			select {
			case facts = <-s.unasked:
				return true
			default:
				return false
			}
		})
		titles[facts.Title] = true
		if facts.Severity != "high" || facts.TeamID != "team" || facts.Fingerprint == "" || facts.At.IsZero() || !slices.Equal(facts.Targets, []string{"lark default"}) {
			t.Errorf("the facts are %+v", facts)
		}
	}
	if !titles["second"] || !titles["third"] || len(s.asked) != 1 {
		t.Errorf("it was asked %d times and told of %v", len(s.asked), titles)
	}
}

// The answer may also come before the result of the alert is known.
func TestLateAnswer_BeforeTheResult(t *testing.T) {
	useChats(t, newFakeChat(t, false), nil)
	late, results := &lateAnswer{results: &alertSends.results}, make(chan EmitResult, 2)
	if !late.ask() || !late.abandon() {
		t.Fatal("it is not asked")
	}
	late.answer(EmitDecision{OnResult: func(r EmitResult) { results <- r }})
	if len(results) > 0 {
		t.Fatal("it is told before anything is known")
	}
	late.sent(EmitResult{IncidentID: "one", Delivered: true})
	if got := nextResult(t, results); got.IncidentID != "one" {
		t.Fatalf("it is told %+v", got)
	}
}

// A question that was never put is not put after the alert was sent.
func TestLateAnswer_NotAskedAfterwards(t *testing.T) {
	late := &lateAnswer{}
	if late.abandon() || late.ask() {
		t.Error("it is asked about an alert that was sent already")
	}
}

// Requests that end up at the same place have the same targets, whatever they
// asked for, and no address or key is among them.
func TestEmitTargets(t *testing.T) {
	useChats(t, nil, nil)
	cfg := config.GetConfig()
	cfg.Alert.Slack = config.SlackConfig{Enable: true, Token: "secret-token", ChannelID: "C1", OtherChannelIDs: []string{"C2"}}
	cfg.Alert.Lark = config.LarkConfig{Enable: true, WebhookURL: "https://lark/secret-default", OtherWebhookURLs: map[string]string{"ops": "https://lark/secret-ops"}}
	cfg.Alert.MSTeams = config.MSTeamsConfig{Enable: true, PowerAutomateURL: "https://teams/secret"}
	cfg.OnCall.Enable, cfg.OnCall.Provider = true, "pagerduty"
	cfg.OnCall.PagerDuty = config.PagerDutyConfig{RoutingKey: "secret-key", OtherRoutingKeys: map[string]string{"infra": "secret-infra"}}
	seen := make(chan []string, 10)
	SetEmitAttemptInterceptor(targetsOnly(seen))
	t.Cleanup(func() { SetEmitInterceptor(nil) })
	useHookStore(t)
	targets := func(params map[string]string) string {
		content := map[string]interface{}{"title": "x"}
		_, _ = (&intakeRequest{sender: alertSends, params: &params, alerts: 1, readUntil: time.Now().Add(hangGuard)}).prepare("", content)
		own := <-seen
		createIncident("", &content, incidentCreateOptions{}, &params)
		if finding := <-seen; !slices.Equal(own, finding) {
			t.Errorf("a finding goes to %v and an alert to %v", finding, own)
		}
		return strings.Join(own, ", ")
	}
	standard := targets(nil)
	if standard != "lark default, msteams default, on-call default, slack C1" {
		t.Errorf("the targets are %s", standard)
	}
	if got := targets(map[string]string{"slack_channel_id": "C1"}); got != standard {
		t.Errorf("the default channel by its id is another target: %s", got)
	}
	if got := targets(map[string]string{"slack_channel_id": "C2", "lark_other_webhook_url": "ops", "pagerduty_other_routing_key": "infra"}); got != "lark ops, msteams default, on-call infra, slack C2" {
		t.Errorf("the targets are %s", got)
	}
	cfg.Alert.Slack.OtherChannelIDs = nil
	if got := targets(map[string]string{"slack_channel_id": "C9"}); got != "lark default, msteams default, on-call default, slack C9" {
		t.Errorf("without a list the targets are %s", got)
	}
}

// targetsOnly holds every alert back and gives its targets.
type targetsOnly chan []string

func (s targetsOnly) DecideAttempt(a EmitAttempt) EmitDecision {
	s <- a.Targets
	return EmitDecision{Action: EmitSuppress}
}

// What is kept of an alert until it was sent is short, whichever field is long,
// holds on to nothing else, and counts as memory of the alert.
func TestFactsOf_AreShort(t *testing.T) {
	long := strings.Repeat("x", 200000)
	facts := factsOf(EmitAttempt{Content: map[string]interface{}{"title": long, "service": long, "severity": long, "source": long}, TeamID: long}, time.Now())
	for name, text := range map[string]string{"title": facts.Title, "service": facts.Service, "severity": facts.Severity, "source": facts.Source, "team": facts.TeamID, "fingerprint": facts.Fingerprint} {
		if len(text) > maxFactBytes {
			t.Errorf("the %s has %d bytes", name, len(text))
		}
	}
	if want := "sha256:" + strings.Repeat("0", 32); len(facts.Fingerprint) != len(want) {
		t.Errorf("the fingerprint of a long alert is %q", facts.Fingerprint)
	}
	short := map[string]interface{}{"title": "disk full", "severity": "high"}
	if facts := factsOf(EmitAttempt{Content: short}, time.Now()); facts.Fingerprint != EmitFingerprint(short) || facts.Severity != "high" {
		t.Errorf("the facts of a short one are %+v", facts)
	}

	useChats(t, newFakeChat(t, false), nil)
	config.GetConfig().OnCall.Enable = false
	useHookStore(t)
	useSlowInterceptor(t)
	request := &intakeRequest{sender: alertSends, alerts: 1, readUntil: time.Now().Add(-time.Second)}
	d, err := request.prepare("team", map[string]interface{}{"title": long, "severity": long})
	if err != nil {
		t.Fatal(err)
	}
	if d.factBytes < 2*maxFactBytes || d.weight() < deliveryBytes+d.factBytes {
		t.Errorf("it counts %d bytes, %d of them for the facts", d.weight(), d.factBytes)
	}
}
