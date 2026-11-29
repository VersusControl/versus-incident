package kubernetes

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/kref"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// While incident writes wait on a locked incident table and other work holds
// the rest of the shared database connections, an issue alert run cannot
// read its settings in time:
// the warning names the database, never the alert channel. Once the table is
// released, the next run sends every alert, and each alert's notification is
// claimed exactly once, however many runs see the issue.
func TestPostgresIssueAlertsWaitOutAnIncidentTableStallAndNotifyOnce(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN required")
	}
	base, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	episodes, ok := base.(storage.DetectionEpisodeStore)
	if !ok {
		t.Fatal("the Postgres store keeps no detection episodes")
	}
	logs := captureLogLines(t, "info")
	cluster := "stall-" + uuid.NewString()[:8]
	s := newTestService(t, "http://127.0.0.1:1", Scope{OrgID: "default", ClusterID: cluster})
	s.SetChangeStorage(base)
	s.SetScrubber(breakLogScrubber{})
	if err = s.SaveIssueAlertSettings(t.Context(), true, "warning", "stall-admin"); err != nil {
		t.Fatal(err)
	}
	owner := "stall-owner"
	if err = s.changeStore().ClaimLease(owner, time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	items := make([]kubebreaks.Break, 3)
	for i := range items {
		items[i] = kubebreaks.Break{Root: kref.Ref{UID: fmt.Sprintf("uid-%d", i), Name: fmt.Sprintf("checkout-%d", i), Kind: "Deployment", Namespace: "shop"},
			Rule: "pod.crash_loop", Severity: "critical", BrokeAt: time.Now().UTC().Add(time.Second)}
	}
	// The sink records each alert as the incident path does, through the
	// detection episode and its incident, and counts the notifications it
	// claims.
	var mu sync.Mutex
	claims := map[string]int{}
	s.SetIssueAlertSink(func(_ context.Context, a IssueAlert) (Outcome, error) {
		decision, err := episodes.RecordDetectionOccurrence(storage.DetectionOccurrence{
			Identity:  storage.DetectionIdentity{AgentKind: "kubernetes", Source: "kubernetes:" + a.Cluster, Service: a.Namespace + "/" + a.WorkloadKind + "/" + a.Workload, SignalKind: "kubernetes_issue", ConditionKey: a.Rule},
			Frequency: 1, Severity: a.Severity, ReceivedAt: time.Now().UTC(), ClaimLease: storage.DefaultDetectionNotificationLease,
		})
		if err != nil {
			return Outcome{}, err
		}
		if decision.NotificationClaimed {
			mu.Lock()
			claims[a.Workload]++
			mu.Unlock()
			// The incident the notification is about, as the incident path
			// stores it.
			if err = base.SaveIncident(&storage.IncidentRecord{ID: decision.IncidentID, CreatedAt: time.Now().UTC(), Title: a.Workload}); err != nil {
				return Outcome{}, err
			}
			if err = episodes.CompleteDetectionNotification(storage.DetectionNotificationCompletion{EpisodeID: decision.EpisodeID, ClaimToken: decision.ClaimToken, Outcome: "sent", CompletedAt: time.Now().UTC()}); err != nil {
				return Outcome{}, err
			}
		}
		return Outcome{NotificationOutcome: "sent"}, nil
	})

	// Lock the incident table, let blocked incident inserts take every
	// shared connection they may, and hold the rest.
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	lock, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	var pinned []*sql.Conn
	release := func() {
		if !released {
			released = true
			for _, conn := range pinned {
				_ = conn.Close()
			}
			_ = lock.Rollback()
		}
	}
	defer release()
	if _, err = lock.ExecContext(t.Context(), `LOCK TABLE vs_incidents IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	pool := base.(storage.SQLAccessor).DB()
	shared := pool.Stats().MaxOpenConnections
	writes := storage.IncidentWriteConnections(shared)
	inserted := make(chan error, shared)
	for i := range shared {
		go func() {
			inserted <- base.SaveIncident(&storage.IncidentRecord{ID: fmt.Sprintf("%s-held-%02d", cluster, i), CreatedAt: time.Now().UTC(), Title: "held"})
		}()
	}
	eventually(t, "the incident inserts' connections waiting on the incident table", func() bool {
		var waiting int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query ILIKE '%INSERT INTO vs_incidents%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting == writes && pool.Stats().InUse == writes
	})
	for range shared - writes {
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		pinned = append(pinned, conn)
	}

	window := &issueAlertWindow{}
	stalled := s.emitIssueAlerts(t.Context(), items, owner, time.Now().UTC(), window)
	if stalled == nil {
		t.Fatal("an alert run with every shared connection held succeeded")
	}
	s.logIssueAlertDelivery(stalled)
	lines := logs.all()
	if len(lines) != 1 || !strings.Contains(lines[0], "the database did not answer in time") || strings.Contains(lines[0], "channel") {
		t.Fatalf("stalled alert run logged %q, want one line naming the database and not the channel", lines)
	}
	mu.Lock()
	if len(claims) != 0 {
		t.Fatalf("notifications claimed during the stall: %v", claims)
	}
	mu.Unlock()

	release()
	for range shared {
		if err := waitFor(t, inserted, "an incident insert after the table is unlocked"); err != nil {
			t.Fatalf("incident insert after the lock: %v", err)
		}
	}
	// The next runs see the same issues: each is notified once.
	for run := range 2 {
		err := s.emitIssueAlerts(t.Context(), items, owner, time.Now().UTC(), window)
		if err != nil {
			t.Fatalf("alert run %d after the stall: %v", run+1, err)
		}
		s.logIssueAlertDelivery(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, item := range items {
		if claims[item.Root.Name] != 1 {
			t.Fatalf("notifications claimed per workload %v, want exactly one for each of the %d issues", claims, len(items))
		}
	}
}
