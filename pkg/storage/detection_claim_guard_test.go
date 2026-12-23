package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var errStaleClaimer = errors.New("claimer no longer holds its lease")

func guardIdentity(condition string) DetectionIdentity {
	return DetectionIdentity{AgentKind: "detect", Source: "loki", Service: "checkout", SignalKind: "logs", ConditionKey: condition}
}

// On the file and memory backends a guard runs under the episode lock with
// no transaction; a refusal records nothing, and an accepted guard records
// the occurrence as an unguarded one would.
func TestDetectionClaimGuardOnLocalBackends(t *testing.T) {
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
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	for name, open := range backends {
		t.Run(name, func(t *testing.T) {
			provider := open(t)
			store := provider.(DetectionEpisodeStore)
			reader := provider.(OpenDetectionEpisodeReader)

			calls := 0
			_, err := store.RecordDetectionOccurrence(DetectionOccurrence{
				Identity: guardIdentity("refused"), Frequency: 1, Severity: "high", ReceivedAt: now,
				Guard: func(_ context.Context, tx *sql.Tx) error {
					calls++
					if tx != nil {
						t.Errorf("local backend passed a transaction")
					}
					return errStaleClaimer
				},
			})
			if !errors.Is(err, ErrDetectionClaimFenced) || !errors.Is(err, errStaleClaimer) {
				t.Fatalf("refused guard error = %v, want the fenced error wrapping the guard's", err)
			}
			if calls != 1 {
				t.Fatalf("guard ran %d times, want 1", calls)
			}
			open, err := reader.ListOpenDetectionEpisodes(t.Context(), OpenDetectionEpisodeQuery{Since: now.Add(-time.Hour)})
			if err != nil || len(open) != 0 {
				t.Fatalf("after a refused guard open episodes = %+v (%v), want none", open, err)
			}

			decision, err := store.RecordDetectionOccurrence(DetectionOccurrence{
				Identity: guardIdentity("accepted"), Frequency: 1, Severity: "high", ReceivedAt: now,
				Guard: func(context.Context, *sql.Tx) error { calls++; return nil },
			})
			if err != nil || !decision.NotificationClaimed || decision.Action != DetectionEpisodeOpened {
				t.Fatalf("accepted guard decision = %+v (%v), want an opened, claimed episode", decision, err)
			}
			if calls != 2 {
				t.Fatalf("guard ran %d times, want 2", calls)
			}
		})
	}
}

// On Postgres the guard runs in the claim's transaction after the episode
// write and before the commit; a refusal rolls the transaction back.
func TestPostgresDetectionClaimGuardRunsInTheClaimTransaction(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	identity := DetectionIdentity{AgentKind: "kubernetes", Source: "kubernetes:alpha", Service: "shop/Deployment/api", SignalKind: "kubernetes_issue", ConditionKey: "pod.crash_loop"}
	run := func(t *testing.T, guardErr error) ([]string, error) {
		t.Helper()
		row := &fakeDetectionRow{
			episodeID: "episode-1", incidentID: "incident-1", occurrences: 1,
			firstSeen: now.Add(-2 * time.Minute), lastSeen: now.Add(-time.Minute),
			observed: "medium", handled: "medium", notified: "medium", completed: "old", outcome: "sent", handledCount: 1,
		}
		provider := &postgresProvider{db: openFakeDetectionDB(t, row)}
		_, err := provider.RecordDetectionOccurrenceForOrg(DefaultOrgID, DetectionOccurrence{
			Identity: identity, Frequency: 1, Severity: "critical", ReceivedAt: now, ClaimLease: time.Minute,
			Guard: func(ctx context.Context, tx *sql.Tx) error {
				if tx == nil {
					t.Fatal("guard got no transaction")
				}
				if _, err := tx.ExecContext(ctx, "SELECT lease fence"); err != nil {
					return err
				}
				return guardErr
			},
		})
		row.mu.Lock()
		defer row.mu.Unlock()
		var order []string
		for _, exec := range row.execs {
			switch {
			case exec.query == "COMMIT", exec.query == "ROLLBACK", exec.query == "SELECT lease fence":
				order = append(order, exec.query)
			case strings.Contains(exec.query, "UPDATE vs_detection_episodes") && strings.Contains(exec.query, "pending_token"):
				order = append(order, "claim")
			}
		}
		return order, err
	}

	t.Run("accepted", func(t *testing.T) {
		order, err := run(t, nil)
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"claim", "SELECT lease fence", "COMMIT"}; !slices.Equal(order, want) {
			t.Fatalf("transaction order = %v, want %v", order, want)
		}
	})
	t.Run("refused", func(t *testing.T) {
		order, err := run(t, errStaleClaimer)
		if !errors.Is(err, ErrDetectionClaimFenced) || !errors.Is(err, errStaleClaimer) {
			t.Fatalf("refused guard error = %v", err)
		}
		if want := []string{"claim", "SELECT lease fence", "ROLLBACK"}; !slices.Equal(order, want) {
			t.Fatalf("transaction order = %v, want %v", order, want)
		}
	})
}

// Normal traffic that only continues an episode (ExistingOnly) can close it:
// when the quiet period has passed, or when its incident is resolved. Those
// closes commit too, so the guard runs before them and a refusal rolls the
// close back.
func TestPostgresDetectionClaimGuardFencesTheContinuationCloses(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	identity := DetectionIdentity{AgentKind: "detect", Source: "loki", Service: "checkout", SignalKind: "logs", ConditionKey: "quiet"}
	closes := map[string]func(*fakeDetectionRow){
		"quiet period passed": func(row *fakeDetectionRow) { row.lastSeen = now.Add(-time.Hour) },
		"incident resolved":   func(row *fakeDetectionRow) { row.resolved = true },
	}
	for name, mutate := range closes {
		for _, guardErr := range []error{nil, errStaleClaimer} {
			t.Run(fmt.Sprintf("%s, guard error %v", name, guardErr), func(t *testing.T) {
				row := &fakeDetectionRow{
					episodeID: "episode-1", incidentID: "incident-1", occurrences: 1,
					firstSeen: now.Add(-2 * time.Hour), lastSeen: now.Add(-time.Minute),
					observed: "medium", handled: "medium", notified: "medium", completed: "old", outcome: "sent", handledCount: 1,
				}
				mutate(row)
				provider := &postgresProvider{db: openFakeDetectionDB(t, row)}
				_, err := provider.RecordDetectionOccurrenceForOrg(DefaultOrgID, DetectionOccurrence{
					Identity: identity, Frequency: 1, Severity: "medium", ReceivedAt: now, ExistingOnly: true,
					Guard: func(ctx context.Context, tx *sql.Tx) error {
						if _, err := tx.ExecContext(ctx, "SELECT lease fence"); err != nil {
							return err
						}
						return guardErr
					},
				})
				var order []string
				row.mu.Lock()
				for _, exec := range row.execs {
					switch {
					case exec.query == "COMMIT", exec.query == "ROLLBACK", exec.query == "SELECT lease fence":
						order = append(order, exec.query)
					case strings.Contains(exec.query, "SET closed_at"):
						order = append(order, "close")
					}
				}
				row.mu.Unlock()
				want := []string{"close", "SELECT lease fence", "COMMIT"}
				if guardErr != nil {
					want = []string{"close", "SELECT lease fence", "ROLLBACK"}
					if !errors.Is(err, ErrDetectionClaimFenced) || !errors.Is(err, guardErr) {
						t.Fatalf("refused close error = %v", err)
					}
				} else if !errors.Is(err, ErrNotFound) {
					t.Fatalf("accepted close error = %v, want ErrNotFound", err)
				}
				if !slices.Equal(order, want) {
					t.Fatalf("transaction order = %v, want %v", order, want)
				}
			})
		}
	}
}
