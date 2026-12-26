package agent

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// linesSource brings the same log lines once.
type linesSource struct{ lines []string }

func (*linesSource) Name() string { return "lines" }
func (s *linesSource) Pull(context.Context, time.Time) ([]core.Signal, time.Time, error) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var out []core.Signal
	for _, line := range s.lines {
		out = append(out, core.Signal{Source: "lines", Message: line, Timestamp: at,
			Fields: map[string]interface{}{"text": line}, Raw: map[string]interface{}{"text": line}})
	}
	return out, at, nil
}

// alertTexts returns the sample texts of the alerts that a worker sends for the
// lines.
func alertTexts(t *testing.T, redactor signalRedactor, lines ...string) (texts []string) {
	t.Helper()
	catalog, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(WorkerOptions{
		Cfg:     config.AgentConfig{Mode: "detect"},
		Sources: []core.SignalSource{&linesSource{lines: lines}},
		Miner:   NewMiner(0.4, 4, 100), Catalog: catalog, Cursors: NewCursorStore(nil),
		Emitter: func(_ *core.AIFinding, result core.AgentResult, _, _ string) error {
			for _, sample := range result.SampleSignals {
				texts = append(texts, sample.Message)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	worker.redactor = redactor
	worker.tick(context.Background())
	return texts
}

// The alerts of signals that can't be redacted go out without their content.
func TestSignalsThatCannotBeRedactedLoseOnlyTheirText(t *testing.T) {
	const line = "error: login failed for token hunter2"
	texts := alertTexts(t, panicsOn{text: line}, line, "timeout while calling the payment service of the shop")
	if !slices.Equal(texts, []string{notRedacted, "clean timeout while calling the payment service of the shop"}) {
		t.Fatalf("the alerts show %q", texts)
	}
	if !regexp.MustCompile("(?i).*error.*").MatchString(notRedacted) {
		t.Error("the default pattern for log lines drops the text that stands in for one")
	}
}

type panicsOn struct{ text, field string }

func (p panicsOn) Scrub(text string) string {
	if text == p.text {
		panic(text)
	}
	return "clean " + text
}

func (p panicsOn) ScrubFields(fields map[string]interface{}) map[string]interface{} {
	if p.field != "" && fields["service"] == p.field {
		panic(p.field)
	}
	return map[string]interface{}{"service": "clean"}
}

func TestRedactSignalKeepsWhatWasChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		redactor panicsOn
		message  string
		fields   int
	}{
		"both fine":   {panicsOn{}, "clean text", 1},
		"text fails":  {panicsOn{text: "text"}, notRedacted, 1},
		"field fails": {panicsOn{field: "cart"}, "clean text", 0},
	} {
		signal := core.Signal{Message: "text", Fields: map[string]interface{}{"service": "cart"}}
		redactSignal(tc.redactor, &signal)
		if signal.Message != tc.message || len(signal.Fields) != tc.fields || (tc.fields == 1 && signal.Fields["service"] != "clean") {
			t.Errorf("%s: %+v", name, signal)
		}
	}
}

// panicsForService is every policy and override an operator can install. It
// can't answer for one service.
type panicsForService struct{ calls int }

func (p *panicsForService) ExcludeFromLearning(_ context.Context, _, _ string) bool {
	p.calls++
	panic("the policy is broken")
}

func (p *panicsForService) ExcludeLogPattern(_ context.Context, _, _ string) bool {
	p.calls++
	panic("the policy is broken")
}

func (p *panicsForService) ResolveService(_ context.Context, in ServiceOverrideInput) (string, bool) {
	p.calls++
	if strings.Contains(in.Message, "disk") {
		panic("the rule is broken")
	}
	return "", false
}

// A policy or a rule that can't be asked holds back no alert.
func TestAlertsSurviveAPanicOfAPolicy(t *testing.T) {
	policy := &panicsForService{}
	SetLearnExclusion(policy)
	SetServiceOverride(policy)
	t.Cleanup(func() { SetLearnExclusion(nil); SetServiceOverride(nil) })
	texts := alertTexts(t, nil, "error: disk is full", "timeout error while calling the payment service of the shop")
	if len(texts) != 2 || policy.calls != 6 {
		t.Fatalf("alerts for %q after %d questions", texts, policy.calls)
	}
}

// A line that can't be grouped costs its own alert and no other.
func TestOtherLinesSurviveALineThatCannotBeGrouped(t *testing.T) {
	brain := &logBrain{miner: NewMiner(0.4, 4, 100), matcher: &RegexMatcher{rules: []RegexRule{
		{Name: "good", Pattern: regexp.MustCompile("error")}, {Name: "broken"}, // only other lines get to it
	}}}
	got, err := brain.Group(context.Background(), []core.Signal{
		{Message: "error: disk is full"}, {Message: "hello"}, {Message: "timeout error while calling the payment service"},
	})
	if err != nil || len(got) != 2 {
		t.Fatalf("%v, %v", got, err)
	}
}
