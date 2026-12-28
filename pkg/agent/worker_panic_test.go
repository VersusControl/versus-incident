package agent

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent/ai"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// poisonedSource returns one signal the worker can't process, and then others.
type poisonedSource struct {
	name  string
	at    time.Time
	since []time.Time
}

func (s *poisonedSource) Name() string { return s.name }
func (s *poisonedSource) Pull(_ context.Context, since time.Time) ([]core.Signal, time.Time, error) {
	s.since = append(s.since, since)
	return []core.Signal{{Message: "boom", Source: s.name, Timestamp: s.at}}, s.at, nil
}

// A source whose client panics does not stop the other sources, and signals
// that can't be processed don't hold their source on the same place.
func TestWorkerTickSurvivesAPanic(t *testing.T) {
	catalog, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatal(err)
	}
	poisoned := &poisonedSource{name: "poisoned", at: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	worker, err := NewWorker(WorkerOptions{
		Sources: []core.SignalSource{panicPullSource{name: "broken"}, poisoned},
		Miner:   NewMiner(0.4, 4, 100), Catalog: catalog, Cursors: NewCursorStore(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	worker.brains["poisoned"] = typedBrain{} // using it panics
	worker.tick(context.Background())
	worker.tick(context.Background())
	if len(poisoned.since) != 2 || !poisoned.since[1].Equal(poisoned.at) {
		t.Fatalf("read from %v, want the second read to continue at %v", poisoned.since, poisoned.at)
	}
}

// threePatterns turns every read into three patterns that are all alerts. The
// second one can't be judged.
type threePatterns struct{ brokenKey string }

func (threePatterns) Kind() string { return "metrics" }
func (threePatterns) Group(_ context.Context, batch []core.Signal) ([]core.Observation, error) {
	var out []core.Observation
	for _, key := range []string{"first", "second", "third"} {
		out = append(out, core.Observation{Key: key, Service: "cart", Signal: key, Frequency: 1, Timestamp: batch[0].Timestamp})
	}
	return out, nil
}
func (threePatterns) Expected(context.Context, string, time.Time) (float64, float64, bool) {
	return 1, 1, true
}
func (threePatterns) Learn(context.Context, []core.Observation) error { return nil }
func (b threePatterns) Classify(o core.Observation, _, _ float64, _ bool) core.TypedVerdict {
	if o.Key == b.brokenKey {
		panic("this one can't be judged")
	}
	return core.TypedVerdict{Class: core.VerdictSpike, Confident: true}
}

// alertsOfOneRead returns the patterns that alerts went out for when a source
// brings the three patterns once.
func alertsOfOneRead(t *testing.T, brain threePatterns, bundle AIBundle) []string {
	t.Helper()
	catalog, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatal(err)
	}
	var alerts []string
	worker, err := NewWorker(WorkerOptions{
		Cfg:     config.AgentConfig{Mode: "detect"},
		Sources: []core.SignalSource{&poisonedSource{name: "s", at: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}},
		Miner:   NewMiner(0.4, 4, 100), Catalog: catalog, Cursors: NewCursorStore(nil), AI: bundle,
		Emitter: func(_ *core.AIFinding, result core.AgentResult, _, _ string) error {
			alerts = append(alerts, result.PatternID)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	worker.brains["s"] = typedBrain{learner: brain, detector: brain}
	worker.tick(context.Background())
	return alerts
}

// A pattern that can't be judged costs its own alert and no other.
func TestAlertsOfOtherPatternsSurviveAPanic(t *testing.T) {
	if got := alertsOfOneRead(t, threePatterns{brokenKey: "second"}, AIBundle{}); !slices.Equal(got, []string{"first", "third"}) {
		t.Fatalf("alerts for %v, want first and third", got)
	}
}

type panickingAI struct{}

func (panickingAI) Name() string          { return "detect" }
func (panickingAI) Kind() core.AITaskKind { return core.AITaskDetect }
func (panickingAI) Run(context.Context, core.AITask) (*core.AICallResult, error) {
	panic("the model client is broken")
}

type panickingAISettings struct{ helpingAISettings }

func (*panickingAISettings) EffectiveEnabled(context.Context) (bool, bool) {
	panic("the settings are broken")
}

// An alert goes out with its own text when AI, or the question whether AI is
// on, panics.
func TestAlertSurvivesAPanicOfAI(t *testing.T) {
	bundle := AIBundle{Detect: panickingAI{}, Cache: ai.NewResultCache(time.Minute, storage.NewMemory()), Rate: ai.NewRateLimiter(100)}
	for name, settings := range map[string]AISettingsResolver{"the request": nil, "the settings": &panickingAISettings{}} {
		t.Run(name, func(t *testing.T) {
			SetAISettingsResolver(settings)
			t.Cleanup(func() { SetAISettingsResolver(nil) })
			if got := alertsOfOneRead(t, threePatterns{}, bundle); len(got) != 3 {
				t.Fatalf("alerts for %v, want all three", got)
			}
		})
	}
}
