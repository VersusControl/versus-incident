package storage

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// openEpisodeSeed is one episode the read tests record; the one whose
// condition is "closed" is closed after it is recorded.
type openEpisodeSeed struct {
	org, agentKind, source, service, signalKind, condition string
	seen                                                   time.Time
}

func openEpisodeSeeds(now time.Time) []openEpisodeSeed {
	return []openEpisodeSeed{
		{"", "detect", "loki-prod", "checkout", "logs", "old", now.Add(-3 * time.Hour)},
		{"", "detect", "loki-prod", "checkout", "logs", "recent-logs", now.Add(-5 * time.Minute)},
		{"", "detect", "prom-prod", "payments", "metrics", "recent-metrics", now.Add(-4 * time.Minute)},
		{"", "kubernetes", "kubernetes:alpha", "shop/Deployment/api", "kubernetes_issue", "crash", now.Add(-3 * time.Minute)},
		{"", "detect", "anomaly:prom:c1", "payments", "metrics", "own-finding", now.Add(-2 * time.Minute)},
		{"", "detect", "loki_prod", "search", "logs", "underscore", now.Add(-time.Minute)},
		{"", "detect", "loki-prod", "checkout", "logs", "closed", now.Add(-time.Minute)},
	}
}

func episodeConditions(episodes []OpenDetectionEpisode) []string {
	out := make([]string, len(episodes))
	for i, episode := range episodes {
		out[i] = episode.ConditionKey
	}
	return out
}

// checkOpenDetectionEpisodeReads asserts the filters, order and bound of the
// read against a backend seeded with openEpisodeSeeds.
func checkOpenDetectionEpisodeReads(t *testing.T, reader OpenDetectionEpisodeReader, now time.Time, orgs []string) {
	t.Helper()
	day := now.Add(-24 * time.Hour)
	cases := []struct {
		name  string
		query OpenDetectionEpisodeQuery
		want  []string
	}{
		{"every open episode, newest first", OpenDetectionEpisodeQuery{Orgs: orgs, Since: day},
			[]string{"underscore", "own-finding", "crash", "recent-metrics", "recent-logs", "old"}},
		{"since", OpenDetectionEpisodeQuery{Orgs: orgs, Since: now.Add(-time.Hour)},
			[]string{"underscore", "own-finding", "crash", "recent-metrics", "recent-logs"}},
		{"agent kind", OpenDetectionEpisodeQuery{Orgs: orgs, Since: day, AgentKinds: []string{" Kubernetes "}},
			[]string{"crash"}},
		{"signal kinds", OpenDetectionEpisodeQuery{Orgs: orgs, SignalKinds: []string{"metrics", "LOGS"}, Since: now.Add(-time.Hour)},
			[]string{"underscore", "own-finding", "recent-metrics", "recent-logs"}},
		{"excluded source prefix, wildcards literal", OpenDetectionEpisodeQuery{Orgs: orgs, Since: day, ExcludeSourcePrefixes: []string{"anomaly:", "loki_"}},
			[]string{"crash", "recent-metrics", "recent-logs", "old"}},
		{"limit", OpenDetectionEpisodeQuery{Orgs: orgs, Since: day, Limit: 2},
			[]string{"underscore", "own-finding"}},
		{"another org", OpenDetectionEpisodeQuery{Orgs: []string{"elsewhere"}, Since: day}, []string{}},
	}
	for _, tc := range cases {
		got, err := reader.ListOpenDetectionEpisodes(t.Context(), tc.query)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if conditions := episodeConditions(got); !slices.Equal(conditions, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, conditions, tc.want)
		}
	}
	// Open episodes close only when their condition fires again, so a read
	// with no Since would take every one that ever stayed open.
	if got, err := reader.ListOpenDetectionEpisodes(t.Context(), OpenDetectionEpisodeQuery{Orgs: orgs, Limit: 10}); !errors.Is(err, ErrInvalidOpenDetectionEpisodeQuery) || got != nil {
		t.Errorf("read without since = %v (%v), want ErrInvalidOpenDetectionEpisodeQuery", episodeConditions(got), err)
	}
	got, err := reader.ListOpenDetectionEpisodes(t.Context(), OpenDetectionEpisodeQuery{Orgs: orgs, Since: day, AgentKinds: []string{"kubernetes"}})
	if err != nil || len(got) != 1 {
		t.Fatalf("kubernetes episode = %+v (%v)", got, err)
	}
	if e := got[0]; e.Source != "kubernetes:alpha" || e.Service != "shop/deployment/api" || e.SignalKind != "kubernetes_issue" ||
		e.AgentKind != "kubernetes" || e.EpisodeID == "" || !e.LastSeen.Equal(now.Add(-3*time.Minute)) || !e.FirstSeen.Equal(e.LastSeen) {
		t.Fatalf("kubernetes episode fields = %+v", e)
	}
}

func seedOpenDetectionEpisodes(t *testing.T, store DetectionEpisodeStore, now time.Time) {
	t.Helper()
	for _, seed := range openEpisodeSeeds(now) {
		decision, err := store.RecordDetectionOccurrence(DetectionOccurrence{
			Identity: DetectionIdentity{AgentKind: seed.agentKind, Source: seed.source, Service: seed.service,
				SignalKind: seed.signalKind, ConditionKey: seed.condition},
			Frequency: 1, Severity: "high", ReceivedAt: seed.seen, QuietPeriod: 24 * time.Hour,
		})
		if err != nil {
			t.Fatalf("seed %s: %v", seed.condition, err)
		}
		if seed.condition == "closed" {
			if err := store.CloseDetectionEpisodeByIncident(decision.IncidentID, now); err != nil {
				t.Fatalf("close %s: %v", seed.condition, err)
			}
		}
	}
}

func TestListOpenDetectionEpisodesOnLocalBackends(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	backends := map[string]func(t *testing.T) Provider{
		"memory": func(*testing.T) Provider { return NewMemory() },
		"file": func(t *testing.T) Provider {
			provider, err := NewFile(FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			return provider
		},
	}
	for name, open := range backends {
		t.Run(name, func(t *testing.T) {
			provider := open(t)
			seedOpenDetectionEpisodes(t, provider.(DetectionEpisodeStore), now)
			checkOpenDetectionEpisodeReads(t, provider.(OpenDetectionEpisodeReader), now, nil)
		})
	}
}

// A limit above the cap, or none, reads at most the cap.
func TestListOpenDetectionEpisodesCapsTheLimit(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	provider := NewMemory()
	store := provider.(DetectionEpisodeStore)
	for i := range MaxOpenDetectionEpisodeRead + 5 {
		if _, err := store.RecordDetectionOccurrence(DetectionOccurrence{
			Identity:  guardIdentity(fmt.Sprintf("condition-%04d", i)),
			Frequency: 1, Severity: "low", ReceivedAt: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{0, -1, MaxOpenDetectionEpisodeRead + 1} {
		got, err := provider.(OpenDetectionEpisodeReader).ListOpenDetectionEpisodes(t.Context(), OpenDetectionEpisodeQuery{Since: now, Limit: limit})
		if err != nil || len(got) != MaxOpenDetectionEpisodeRead {
			t.Fatalf("limit %d read %d rows (%v), want %d", limit, len(got), err, MaxOpenDetectionEpisodeRead)
		}
	}
}
