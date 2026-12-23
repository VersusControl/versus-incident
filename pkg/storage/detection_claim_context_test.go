package storage

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

// expiringContext is a context with a deadline that passes when the test
// calls expire, not on a clock: it then ends with context.DeadlineExceeded,
// as a context.WithTimeout does when its time is up.
type expiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringContext(parent context.Context) *expiringContext {
	return &expiringContext{Context: parent, done: make(chan struct{})}
}

func (c *expiringContext) Deadline() (time.Time, bool) { return time.Now().Add(time.Hour), true }
func (c *expiringContext) Done() <-chan struct{}       { return c.done }
func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
func (c *expiringContext) expire() { c.once.Do(func() { close(c.done) }) }

// On the memory and file backends a claim or completion whose context has
// ended changes nothing and returns the context's error.
func TestDetectionClaimEndsWithItsContextOnLocalBackends(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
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
			store := provider.(DetectionEpisodeContextStore)
			claimed, err := store.RecordDetectionOccurrenceContext(t.Context(), DetectionOccurrence{
				Identity: guardIdentity("claimed"), Frequency: 1, Severity: "high", ReceivedAt: now,
			})
			if err != nil || !claimed.NotificationClaimed {
				t.Fatalf("claim under a live context = %+v (%v)", claimed, err)
			}

			ended := newExpiringContext(t.Context())
			ended.expire()
			guardCalls := 0
			_, err = store.RecordDetectionOccurrenceContext(ended, DetectionOccurrence{
				Identity: guardIdentity("late"), Frequency: 1, Severity: "high", ReceivedAt: now,
				Guard: func(context.Context, *sql.Tx) error { guardCalls++; return nil },
			})
			if !errors.Is(err, context.DeadlineExceeded) || guardCalls != 0 {
				t.Fatalf("claim after the deadline = %v, guard ran %d times; want DeadlineExceeded and no guard", err, guardCalls)
			}
			err = store.CompleteDetectionNotificationContext(ended, DetectionNotificationCompletion{
				EpisodeID: claimed.EpisodeID, ClaimToken: claimed.ClaimToken, Outcome: "sent", CompletedAt: now,
			})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("completion after the deadline = %v, want DeadlineExceeded", err)
			}
			open, err := provider.(OpenDetectionEpisodeReader).ListOpenDetectionEpisodes(t.Context(), OpenDetectionEpisodeQuery{Since: now.Add(-time.Hour)})
			if err != nil || len(open) != 1 || open[0].ConditionKey != "claimed" {
				t.Fatalf("open episodes after the ended calls = %+v (%v), want only the first claim", open, err)
			}
			// The ended completion left the claim pending: a completion
			// under a live context still holds its token.
			if err := store.CompleteDetectionNotificationContext(t.Context(), DetectionNotificationCompletion{
				EpisodeID: claimed.EpisodeID, ClaimToken: claimed.ClaimToken, Outcome: "sent", CompletedAt: now,
			}); err != nil {
				t.Fatalf("completion under a live context: %v", err)
			}
		})
	}
}

// waitForEpisodeLockWaiter waits until a statement of this database waits on
// a lock, the event that shows the claim reached Postgres and is held there.
func waitForEpisodeLockWaiter(t *testing.T, db *sql.DB) {
	t.Helper()
	eventually(t, "the claim waits on the held lock", func() bool {
		var waiting int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatalf("read lock waiters: %v", err)
		}
		return waiting > 0
	})
}

// A claim held by a lock on the episodes table returns once its deadline
// passes, with the context's error, before its guard runs, and leaves the
// episodes as they were.
func TestPostgresDetectionClaimEndsWithItsContext(t *testing.T) {
	p := detectionEpisodePostgres(t)
	now := time.Now().UTC()
	first, err := p.RecordDetectionOccurrenceForOrg(DefaultOrgID, DetectionOccurrence{
		Identity: guardIdentity("held-row"), Frequency: 1, Severity: "medium", ReceivedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.CompleteDetectionNotificationForOrg(DefaultOrgID, DetectionNotificationCompletion{
		EpisodeID: first.EpisodeID, ClaimToken: first.ClaimToken, Outcome: "sent", CompletedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	locks := map[string]struct {
		statement string
		condition string
		args      []any
	}{
		// An escalation of a known episode waits on its row.
		"row lock": {`SELECT 1 FROM vs_detection_episodes WHERE episode_id = $1 FOR UPDATE`, "held-row", []any{first.EpisodeID}},
		// A new condition waits on the table, as behind a migration.
		"table lock": {`LOCK TABLE vs_detection_episodes IN ACCESS EXCLUSIVE MODE`, "held-table", nil},
	}
	for name, lock := range locks {
		t.Run(name, func(t *testing.T) {
			holder, err := p.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback() }()
			if _, err := holder.ExecContext(t.Context(), lock.statement, lock.args...); err != nil {
				t.Fatal(err)
			}
			ctx := newExpiringContext(t.Context())
			guardCalls := 0
			result := make(chan error, 1)
			go func() {
				_, err := p.RecordDetectionOccurrenceForOrgContext(ctx, DefaultOrgID, DetectionOccurrence{
					Identity: guardIdentity(lock.condition), Frequency: 1, Severity: "critical", ReceivedAt: now.Add(time.Second),
					Guard: func(context.Context, *sql.Tx) error { guardCalls++; return nil },
				})
				result <- err
			}()
			waitForEpisodeLockWaiter(t, p.db)
			ctx.expire()
			err = waitFor(t, result, "the held claim to return once its deadline passed")
			if !errors.Is(err, context.DeadlineExceeded) || guardCalls != 0 {
				t.Fatalf("held claim returned %v, guard ran %d times; want DeadlineExceeded before the guard", err, guardCalls)
			}
			if err := holder.Rollback(); err != nil {
				t.Fatal(err)
			}
			var episodes, occurrences int
			var pending sql.NullString
			if err := p.db.QueryRowContext(t.Context(), `SELECT count(*), COALESCE(max(occurrence_count), 0), max(pending_token)
				FROM vs_detection_episodes WHERE condition_key = $1`, lock.condition).Scan(&episodes, &occurrences, &pending); err != nil {
				t.Fatal(err)
			}
			want := 0
			if lock.condition == "held-row" {
				want = 1
			}
			if episodes != want || occurrences > 1 || pending.Valid {
				t.Fatalf("after the ended claim: episodes=%d occurrences=%d pending=%v; want %d untouched", episodes, occurrences, pending, want)
			}
		})
	}
}
