package kubernetes

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/kref"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// While the incident table is locked and other work holds every shared database
// connection, an issue alert run cannot read its settings in time:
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

	// Lock the incident table and hold every shared connection, so that new
	// incidents wait as well.
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	lock, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	var pinned []*sql.Conn
	var once sync.Once
	release := func() {
		once.Do(func() {
			close(released)
			for _, conn := range pinned {
				_ = conn.Close()
			}
			_ = lock.Rollback()
		})
	}
	defer release()
	if _, err = lock.ExecContext(t.Context(), `LOCK TABLE vs_incidents IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	pool := base.(storage.SQLAccessor).DB()
	shared := pool.Stats().MaxOpenConnections
	for range shared {
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		pinned = append(pinned, conn)
	}
	inserted := make(chan error, shared)
	for i := range shared {
		go func() {
			inserted <- saveOnceReleased(base, released, &storage.IncidentRecord{ID: fmt.Sprintf("%s-held-%02d", cluster, i), CreatedAt: time.Now().UTC(), Title: "held"})
		}()
	}
	eventually(t, "the incident inserts waiting for a shared connection", func() bool { return pool.Stats().WaitCount > 0 })

	window := &issueAlertWindow{}
	stalled := s.emitIssueAlerts(t.Context(), items, owner, time.Now().UTC(), window)
	if stalled == nil {
		t.Fatal("an alert run with every shared connection held succeeded")
	}
	s.logIssueAlertDelivery(stalled)
	// Other parts of the storage log their own trouble with the locked table.
	lines := slices.DeleteFunc(logs.all(), func(line string) bool { return !strings.Contains(line, "issue alert") })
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

// saveOnceReleased saves an incident while the table may be locked. One save
// ends when its time is up, so it is tried again until the lock is gone, and
// once more after that.
func saveOnceReleased(store storage.Provider, released <-chan struct{}, rec *storage.IncidentRecord) error {
	for {
		var last bool
		select {
		case <-released:
			last = true
		default:
		}
		if err := store.SaveIncident(rec); err == nil || last {
			return err
		}
	}
}
