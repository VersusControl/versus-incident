package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// holdSharedPool locks the incident table from a connection outside the
// provider and blocks incident inserts on it until they hold every
// connection they may, then holds the rest of the shared pool on pinned
// connections, so no connection of the shared pool is free. release unlocks
// the table, returns the pinned connections and checks the inserts then
// finish.
func holdSharedPool(t *testing.T, p *postgresProvider, dsn string) (release func()) {
	t.Helper()
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lock.ExecContext(t.Context(), `LOCK TABLE vs_incidents IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	shared := p.db.Stats().MaxOpenConnections
	writes := IncidentWriteConnections(shared)
	inserted := make(chan error, shared)
	for i := range shared {
		go func() {
			inserted <- p.SaveIncident(&IncidentRecord{ID: fmt.Sprintf("held-%02d", i), CreatedAt: time.Now().UTC(), Title: "held"})
		}()
	}
	eventually(t, "the incident inserts' connections waiting on the incident table", func() bool {
		return incidentInsertsWaiting(t, admin) == writes && p.db.Stats().InUse == writes
	})
	pinned := make([]*sql.Conn, 0, shared-writes)
	for range shared - writes {
		conn, err := p.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		pinned = append(pinned, conn)
	}
	released := false
	release = func() {
		t.Helper()
		if released {
			return
		}
		released = true
		if stats := p.db.Stats(); stats.InUse != shared {
			t.Errorf("%d of %d shared connections in use before the release, want every one still held", stats.InUse, shared)
		}
		for _, conn := range pinned {
			_ = conn.Close()
		}
		_ = lock.Rollback()
		for range shared {
			if err := waitFor(t, inserted, "an incident insert after the table is unlocked"); err != nil {
				t.Errorf("incident insert after the lock: %v", err)
			}
		}
		_ = admin.Close()
	}
	t.Cleanup(release)
	return release
}

// incidentInsertsWaiting counts the sessions waiting on a lock of the
// incident table.
func incidentInsertsWaiting(t *testing.T, admin *sql.DB) int {
	t.Helper()
	var waiting int
	if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query ILIKE '%vs_incidents%'`).Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	return waiting
}

// Incident writes stalled on a locked incident table hold at most their
// share of the shared pool: other work keeps reading and writing settings
// blobs on the rest, at once, while the stall lasts. Every kind of incident
// write counts against that share: creations, detection incidents, a
// detection occurrence of a known incident, a detection notification's
// completion, a retention purge and a delete by id. An acknowledgement must not
// wait behind them, so it has a connection of its own. Each
// waiting write returns once the table is unlocked, without an error, and
// only after its change is stored.
func TestPostgresStalledIncidentWritesLeaveSharedConnectionsFree(t *testing.T) {
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	shared := p.db.Stats().MaxOpenConnections
	writes := IncidentWriteConnections(shared)
	if writes < 1 || writes >= shared {
		t.Fatalf("incident writes may hold %d of %d shared connections, want at least one and fewer than all", writes, shared)
	}
	const settings = "models/settings/service-health/default"
	if err := p.WriteBlob(settings, []byte(`{"enabled":true}`)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, id := range []string{"acked", "deleted"} {
		if err := p.SaveIncident(&IncidentRecord{ID: id, CreatedAt: now, Title: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.SaveIncident(&IncidentRecord{ID: "expired", CreatedAt: now.Add(-48 * time.Hour), Title: "expired"}); err != nil {
		t.Fatal(err)
	}
	// Two detection episodes with their incidents: one whose notification
	// completes during the stall, one that sees another occurrence.
	episode := func(condition string) (DetectionIdentity, DetectionEpisodeDecision) {
		t.Helper()
		identity := DetectionIdentity{AgentKind: "kubernetes", Source: "kubernetes:stall", Service: "shop/Deployment/api", SignalKind: "kubernetes_issue", ConditionKey: condition}
		decision, err := p.RecordDetectionOccurrence(DetectionOccurrence{Identity: identity, Frequency: 1, Severity: "high", ReceivedAt: now, ClaimOwner: "stall", ClaimLease: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.SaveDetectionIncident(&IncidentRecord{ID: decision.IncidentID, CreatedAt: now, Title: condition}); err != nil {
			t.Fatal(err)
		}
		return identity, decision
	}
	_, notified := episode("pod.crash_loop")
	repeated, seen := episode("pod.image_pull")

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	lock, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Rollback() })
	if _, err = lock.ExecContext(t.Context(), `LOCK TABLE vs_incidents IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	// More writes than the shared pool holds, of every kind, as concurrent
	// requests and the retention job make them. Each answers a check of the
	// change it stored.
	type result struct {
		id     string
		err    error
		stored func() error
	}
	returned := atomic.Int32{}
	writers := 0
	done := make(chan result, 2*shared+8)
	write := func(id string, run func() error, stored func() error) {
		writers++
		go func() {
			err := run()
			returned.Add(1)
			done <- result{id: id, err: err, stored: stored}
		}()
	}
	incidentStored := func(id string, want func(*IncidentRecord) bool) func() error {
		return func() error {
			record, err := p.GetIncident(id)
			if err != nil || record.ID != id || !want(record) {
				return fmt.Errorf("incident %s: %+v %v", id, record, err)
			}
			return nil
		}
	}
	exists := func(*IncidentRecord) bool { return true }
	// The kinds other than creations start first, so each has every chance
	// to take a connection of its own if it is not bounded.
	write("ack", func() error { return p.UpdateIncidentAck("acked", now) },
		incidentStored("acked", func(r *IncidentRecord) bool { return r.AckedAt != nil }))
	write("occurrence", func() error {
		_, err := p.RecordDetectionOccurrence(DetectionOccurrence{Identity: repeated, Frequency: 4, Severity: "high", ReceivedAt: now.Add(time.Second), ExistingOnly: true})
		return err
	}, incidentStored(seen.IncidentID, func(r *IncidentRecord) bool { return r.OccurrenceCount == 5 }))
	write("completion", func() error {
		return p.CompleteDetectionNotification(DetectionNotificationCompletion{EpisodeID: notified.EpisodeID, ClaimToken: notified.ClaimToken, Outcome: "sent", CompletedAt: now})
	}, incidentStored(notified.IncidentID, func(r *IncidentRecord) bool { return r.HighestNotifiedSeverity == "high" }))
	purged := atomic.Int32{}
	write("purge", func() error {
		n, err := p.PurgeOlderThan(DomainIncidents, now.Add(-24*time.Hour))
		purged.Store(int32(n))
		return err
	}, func() error {
		if _, err := p.GetIncident("expired"); !errors.Is(err, ErrNotFound) || purged.Load() != 1 {
			return fmt.Errorf("the purge removed %d incidents and the expired one reads %v, want 1 and not found", purged.Load(), err)
		}
		return nil
	})
	write("delete", func() error { return p.DeleteByID(DomainIncidents, "deleted") }, func() error {
		if _, err := p.GetIncident("deleted"); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("the deleted incident reads %v, want not found", err)
		}
		return nil
	})
	for i := range 2 * shared {
		id := fmt.Sprintf("stalled-%02d", i)
		if i%2 == 0 {
			write(id, func() error {
				return p.SaveIncident(&IncidentRecord{ID: id, CreatedAt: now, Title: "stalled"})
			}, incidentStored(id, exists))
		} else {
			write(id, func() error {
				return p.SaveDetectionIncident(&IncidentRecord{ID: id, CreatedAt: now, Title: "stalled"})
			}, incidentStored(id, exists))
		}
	}
	eventually(t, "the incident writes' connections waiting on the incident table", func() bool {
		return incidentInsertsWaiting(t, admin) == writes+1 && p.db.Stats().InUse == writes && p.deliveryDB.Stats().InUse == 1
	})

	// Settings reads and writes, each under the deadline a scheduled job
	// gives them, find a free connection at once.
	for round := range shared {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		data, err := p.ReadBlobContext(ctx, settings)
		if err == nil {
			err = p.WriteBlobContext(ctx, settings, fmt.Appendf(nil, `{"enabled":true,"round":%d}`, round))
		}
		cancel()
		if err != nil || len(data) == 0 {
			t.Fatalf("settings round %d while incident writes stall: %q %v", round, data, err)
		}
	}
	if got, waiting, inUse := returned.Load(), incidentInsertsWaiting(t, admin), p.db.Stats().InUse; got != 0 || waiting != writes+1 || inUse != writes {
		t.Fatalf("%d incident writes returned, %d wait and %d shared connections are in use during the stall, want none returned, %d waiting and %d in use", got, waiting, inUse, writes+1, writes)
	}

	_ = lock.Rollback()
	for range writers {
		got := waitFor(t, done, "an incident write after the table is unlocked")
		if got.err != nil {
			t.Fatalf("incident write %s after the stall: %v", got.id, got.err)
		}
		if err := got.stored(); err != nil {
			t.Fatalf("incident write %s returned without its change stored: %v", got.id, err)
		}
	}
}

// historyLease is a capture lease blob held by owner until expires. It
// reports through its error, so goroutines may call it.
func historyLease(owner string, expires time.Time) ([]byte, error) {
	return json.Marshal(map[string]any{"Owner": owner, "Expires": expires.UTC()})
}

// mustHistoryLease is historyLease for the test's own goroutine.
func mustHistoryLease(t *testing.T, owner string, expires time.Time) []byte {
	t.Helper()
	raw, err := historyLease(owner, expires)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// historyCaptures are the captures c0, c1, ... a fresh scope saves one after
// another, a minute apart from start, each reporting the given issues; every
// capture after the first covers its time. They are built on the test's own
// goroutine, so the goroutines that save them never call a fatal helper.
func historyCaptures(t *testing.T, start time.Time, issues ...map[string]string) []EvidenceBatch {
	t.Helper()
	captures := make([]EvidenceBatch, 0, len(issues))
	expected := ""
	for i, reported := range issues {
		at := start.Add(time.Duration(i) * time.Minute)
		batch := issueCapture(t, fmt.Sprintf("c%d", i), expected, 0, at, 1, reported)
		if i > 0 {
			batch.CoveredThrough = at
		}
		captures = append(captures, batch)
		expected = batch.ID
	}
	return captures
}

// leaseFencedSave saves a capture fenced by the lease at leaseKey, renewing
// the lease by compare-and-swap whenever the store asks, as the Kubernetes
// capture does. It returns how many renewals succeeded, and is safe to call
// from any goroutine.
func leaseFencedSave(ctx context.Context, p *postgresProvider, scope EvidenceScope, leaseKey, owner string, lease *[]byte, batch EvidenceBatch) (int, error) {
	batch.GuardKey, batch.GuardOwner = leaseKey, owner
	renewed := 0
	batch.KeepLease = func(ctx context.Context) ([]byte, error) {
		replacement, err := historyLease(owner, time.Now().Add(time.Minute))
		if err != nil {
			return nil, err
		}
		won, err := p.CompareAndSwapBlobContext(ctx, leaseKey, *lease, replacement)
		if err != nil {
			return nil, err
		}
		if !won {
			return nil, ErrEvidenceConflict
		}
		*lease = replacement
		renewed++
		return replacement, nil
	}
	return renewed, p.CommitEvidence(ctx, scope, batch)
}

// History saves, the typed inventory publication, and the lease and state
// blobs a capture writes around them, keep working while incident writes wait on a locked incident
// table and hold every connection of the shared pool: they use connections of
// their own, carved out of the configured total.
func TestPostgresHistorySavesCommitWhileIncidentWritesHoldTheSharedPool(t *testing.T) {
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	if p.historySaveDB == nil {
		t.Fatal("history saves share the pool with every other write")
	}
	shared, saves := p.db.Stats().MaxOpenConnections, p.historySaveDB.Stats().MaxOpenConnections
	urgent := p.deliveryDB.Stats().MaxOpenConnections
	if shared+saves+urgent != defaultPostgresMaxOpenConns || saves != historySaveConnections(defaultPostgresMaxOpenConns) {
		t.Fatalf("shared pool %d, history save pool %d and urgent calls %d connections, want %d in all with %d for saves", shared, saves, urgent, defaultPostgresMaxOpenConns, historySaveConnections(defaultPostgresMaxOpenConns))
	}
	leaseKey, owner := "kubernetes/inventory-lease/save-pool", "replica-a"
	lease := mustHistoryLease(t, owner, time.Now().Add(time.Minute))
	if err := p.WriteBlob(leaseKey, lease); err != nil {
		t.Fatal(err)
	}
	release := holdSharedPool(t, p, dsn)

	// The blobs a capture writes, under the default org and an org namespace.
	for _, name := range []string{"kubernetes/first-publication/save-pool", "kubernetes/namespace-candidates/save-pool", "kubernetes/capture-state/save-pool", "kubernetes/history-scope/save-pool", "kubernetes/history-save/save-pool", "org/acme/kubernetes/inventory-lease/save-pool", "org/acme/kubernetes/capture-state/save-pool"} {
		if err := p.WriteBlobContext(t.Context(), name, []byte(`{"slot":1}`)); err != nil {
			t.Fatalf("write %s while the shared pool is held: %v", name, err)
		}
		if data, err := p.ReadBlobContext(t.Context(), name); err != nil || string(data) != `{"slot":1}` {
			t.Fatalf("read %s while the shared pool is held: %q %v", name, data, err)
		}
	}
	// The typed inventory: clock, publish, head and both reads.
	inventory := KubernetesInventoryScope{OrgID: "default", ClusterID: "save-pool"}
	if _, err := p.StoreNow(t.Context()); err != nil {
		t.Fatalf("store clock while the shared pool is held: %v", err)
	}
	for seq := int64(0); seq < 2; seq++ {
		if _, err := p.PublishKubernetesInventory(t.Context(), KubernetesInventoryPublish{Scope: inventory, LeaseKey: leaseKey, Owner: owner, BaseSeq: seq, Revision: fmt.Sprintf("r%d", seq+1), Header: []byte(`{}`),
			Rows: []KubernetesInventoryRow{{Key: "pod", Data: fmt.Appendf(nil, `{"seq":%d}`, seq)}}, TombstoneAge: time.Hour}); err != nil {
			t.Fatalf("inventory publish %d while the shared pool is held: %v", seq+1, err)
		}
	}
	if head, found, err := p.KubernetesInventoryHead(t.Context(), inventory); err != nil || !found || head.Seq != 2 {
		t.Fatalf("inventory head while the shared pool is held: %+v %v %v", head, found, err)
	}
	if read, found, err := p.ReadKubernetesInventory(t.Context(), inventory, 1); err != nil || !found || len(read.Rows) != 1 {
		t.Fatalf("inventory delta read while the shared pool is held: %+v %v %v", read, found, err)
	}
	renewal := mustHistoryLease(t, owner, time.Now().Add(time.Minute+time.Second))
	if won, err := p.CompareAndSwapBlobContext(t.Context(), leaseKey, lease, renewal); err != nil || !won {
		t.Fatalf("lease renewal while the shared pool is held: won %t, %v", won, err)
	}
	lease = renewal

	// The capture lease, its renewal, and break-log commits and reads.
	captureLeaseKey := "kubernetes/capture-lease/save-pool"
	captureLease := mustHistoryLease(t, owner, time.Now().Add(time.Minute))
	if won, err := p.CompareAndSwapBlobContext(t.Context(), captureLeaseKey, nil, captureLease); err != nil || !won {
		t.Fatalf("capture lease claim while the shared pool is held: won %t, %v", won, err)
	}
	if won, err := p.CompareAndSwapBlobContext(t.Context(), captureLeaseKey, captureLease, mustHistoryLease(t, owner, time.Now().Add(time.Minute+time.Second))); err != nil || !won {
		t.Fatalf("capture lease renewal while the shared pool is held: won %t, %v", won, err)
	}
	if _, found, err := p.BlobVersion(t.Context(), "kubernetes/capture-state/save-pool"); err != nil || !found {
		t.Fatalf("capture-state version probe while the shared pool is held: %v %v", found, err)
	}
	if won, err := p.CompareAndSwapBlobContext(t.Context(), "kubernetes/break-settle-admission.json", nil, []byte(`[]`)); err != nil || !won {
		t.Fatalf("break settle admission while the shared pool is held: won %t, %v", won, err)
	}
	breakLogs := KubernetesBreakLogScope{OrgID: "default", ClusterID: "save-pool"}
	for seq := int64(0); seq < 2; seq++ {
		if _, err := p.CommitKubernetesBreakLogs(t.Context(), KubernetesBreakLogCommit{Scope: breakLogs, LeaseKey: captureLeaseKey, Owner: owner, BaseSeq: seq, Header: []byte(`{}`),
			Records: []KubernetesBreakLogRecord{{Kind: 3, Key: "job", Data: fmt.Appendf(nil, `%d`, seq)}}}); err != nil {
			t.Fatalf("break-log commit %d while the shared pool is held: %v", seq+1, err)
		}
	}
	if seq, found, err := p.KubernetesBreakLogHead(t.Context(), breakLogs); err != nil || !found || seq != 2 {
		t.Fatalf("break-log head while the shared pool is held: %d %v %v", seq, found, err)
	}
	if read, found, err := p.ReadKubernetesBreakLogs(t.Context(), breakLogs); err != nil || !found || len(read.Records) != 1 {
		t.Fatalf("break-log read while the shared pool is held: %+v %v %v", read, found, err)
	}

	scope := EvidenceScope{OrgID: "default", ClusterID: "save-pool", ClusterUID: "physical"}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	renewed := 0
	for i, batch := range historyCaptures(t, start, steadyIssues, map[string]string{"api": "high"}) {
		count, err := leaseFencedSave(t.Context(), p, scope, leaseKey, owner, &lease, batch)
		if err != nil {
			t.Fatalf("lease-fenced save %d while the shared pool is held: %v", i, err)
		}
		renewed += count
	}
	if renewed == 0 {
		t.Fatal("the saves never renewed their lease")
	}
	cp, err := p.EvidenceCheckpoint(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if cp.ID != "c1" {
		t.Fatalf("checkpoint %q after two saves, want c1", cp.ID)
	}
	release()
}

// Four clusters that each publish to the typed inventory, renew their lease
// and save, over and over
// and at once, all finish on the history save pool while the shared pool is
// held: none waits on another for good.
func TestPostgresClustersShareTheHistorySavePool(t *testing.T) {
	const clusters, rounds = 4, 4
	dsn := worstCaseDatabase(t)
	p := worstCaseProvider(t, dsn, PostgresOptions{})
	leases := make([][]byte, clusters)
	for c := range clusters {
		leases[c] = mustHistoryLease(t, "replica", time.Now().Add(time.Minute))
		if err := p.WriteBlob(fmt.Sprintf("kubernetes/inventory-lease/cluster-%d", c), leases[c]); err != nil {
			t.Fatal(err)
		}
	}
	release := holdSharedPool(t, p, dsn)
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	// Every capture is built here, before the goroutines start.
	issues := make([]map[string]string, rounds)
	for round := range rounds {
		issues[round] = steadyIssues
	}
	captures := historyCaptures(t, start, issues...)
	ctx := t.Context()
	done := make(chan error, clusters)
	for c := range clusters {
		go func() {
			leaseKey := fmt.Sprintf("kubernetes/inventory-lease/cluster-%d", c)
			scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("cluster-%d", c), ClusterUID: "physical"}
			inventory := KubernetesInventoryScope{OrgID: "default", ClusterID: scope.ClusterID}
			seq := int64(0)
			for round := range rounds {
				// Two typed inventory publications, each with a lease
				// renewal, then a save of the second.
				for publish := range 2 {
					next, err := p.PublishKubernetesInventory(ctx, KubernetesInventoryPublish{Scope: inventory, LeaseKey: leaseKey, Owner: "replica", BaseSeq: seq, Revision: fmt.Sprintf("r%d-%d", round, publish), Header: []byte(`{}`),
						Rows: []KubernetesInventoryRow{{Key: "pod", Data: fmt.Appendf(nil, `{"round":%d,"publish":%d}`, round, publish)}}, TombstoneAge: time.Hour})
					if err != nil {
						done <- fmt.Errorf("cluster %d round %d publication: %w", c, round, err)
						return
					}
					seq = next
					replacement, err := historyLease("replica", time.Now().Add(time.Minute))
					if err != nil {
						done <- fmt.Errorf("cluster %d round %d lease: %w", c, round, err)
						return
					}
					if won, err := p.CompareAndSwapBlobContext(ctx, leaseKey, leases[c], replacement); err != nil || !won {
						done <- fmt.Errorf("cluster %d round %d lease: won %t, %v", c, round, won, err)
						return
					}
					leases[c] = replacement
				}
				if _, err := leaseFencedSave(ctx, p, scope, leaseKey, "replica", &leases[c], captures[round]); err != nil {
					done <- fmt.Errorf("cluster %d round %d save: %w", c, round, err)
					return
				}
			}
			done <- nil
		}()
	}
	for range clusters {
		if err := waitFor(t, done, "a cluster's publications, renewals and saves"); err != nil {
			t.Fatal(err)
		}
	}
	for c := range clusters {
		cp, err := p.EvidenceCheckpoint(t.Context(), EvidenceScope{OrgID: "default", ClusterID: fmt.Sprintf("cluster-%d", c), ClusterUID: "physical"})
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("c%d", rounds-1); cp.ID != want {
			t.Fatalf("cluster %d checkpoint %q, want %s", c, cp.ID, want)
		}
	}
	release()
}

// Blob names the history save path writes use the history save pool, after
// an optional org namespace; every other blob uses the shared pool.
func TestHistoryBlobsUseTheHistorySavePool(t *testing.T) {
	shared, saves := &sql.DB{}, &sql.DB{}
	p := &postgresProvider{db: shared, historySaveDB: saves}
	for name, want := range map[string]*sql.DB{
		"kubernetes/inventory-lease/abc":               saves,
		"kubernetes/capture-lease/abc":                 saves,
		"org/acme/kubernetes/capture-lease/abc":        saves,
		"kubernetes/break-settle-admission.json":       saves,
		"kubernetes/first-publication/abc":             saves,
		"kubernetes/namespace-candidates/abc":          saves,
		"kubernetes/capture-state/abc":                 saves,
		"org/acme/kubernetes/inventory-lease/abc":      saves,
		"org/acme/kubernetes/first-publication/abc":    saves,
		"org/acme/kubernetes/namespace-candidates/abc": saves,
		"org/acme/kubernetes/capture-state/abc":        saves,
		"kubernetes/history-scope/abc":                 saves,
		"kubernetes/history-save/abc":                  saves,
		"org/acme/kubernetes/history-scope/abc":        saves,
		"org/acme/kubernetes/history-save/abc":         saves,
		// Nothing writes the old inventory blobs any more.
		"kubernetes/inventory/abc":              shared,
		"kubernetes/inventory/abc/data/owner/1": shared,
		"kubernetes/changes/abc":                shared,
		"kubernetes/agent-settings/abc":         shared,
		"org/acme/kubernetes/changes/abc":       shared,
		"org/kubernetes/inventory/abc":          shared,
		"vs_patterns":                           shared,
		"models/kubernetes/inventory/abc":       shared,
	} {
		if got := p.blobDB(name); got != want {
			t.Errorf("%s: history save pool %t, want %t", name, got == saves, want == saves)
		}
	}
}
