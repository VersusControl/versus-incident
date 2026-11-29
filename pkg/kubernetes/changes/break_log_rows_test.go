package changes

import (
	"bytes"
	"log"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// readOf turns rows into what the store returns for them.
func readOf(seq int64, rows breakLogRows) storage.KubernetesBreakLogRead {
	read := storage.KubernetesBreakLogRead{Seq: seq, Header: rows.header}
	for _, row := range rows.snapshots {
		read.Snapshots = append(read.Snapshots, row)
	}
	for _, row := range rows.records {
		read.Records = append(read.Records, row)
	}
	return read
}

// breakLogFixtureState is a state with every kind of row: snapshots, a gap
// twice, a pod-history gap, jobs, a manifest with pods, and pods seen in the
// latest observation and before it.
func breakLogFixtureState(t *testing.T, now time.Time) breaklogs.State {
	t.Helper()
	state := breaklogs.State{}
	snapshot := func(pod string, at time.Time) breaklogs.Snapshot {
		item := breaklogs.Snapshot{Cluster: "cluster", Namespace: "shop", RootUID: "root", Pod: pod, PodUID: "uid-" + pod, Container: "app", Slot: "previous", TerminationAt: at, Restarts: 2, CapturedAt: at, From: at.Add(-time.Minute), To: at, Lines: []breaklogs.Line{{At: at, Text: "exit " + pod}}}
		item.ID = breaklogs.Identity(item)
		return item
	}
	gap := breaklogs.Gap{From: now.Add(-time.Hour), To: now.Add(-50 * time.Minute), Namespace: "shop", RootUID: "root", Reason: "budget"}
	if err := breaklogs.Merge(&state, []breaklogs.Snapshot{snapshot("a", now.Add(-time.Hour)), snapshot("b", now.Add(-time.Minute))}, []breaklogs.Gap{gap, {From: now.Add(-2 * time.Hour), To: now.Add(-time.Hour), Namespace: "shop", RootUID: "other", Reason: "forbidden"}}, "job-1", now); err != nil {
		t.Fatal(err)
	}
	manifest := breaklogs.Manifest{ID: breaklogs.ManifestIdentity("root", now.Add(-time.Hour)), Namespace: "shop", RootUID: "root", BreakAt: now.Add(-time.Hour), From: now.Add(-70 * time.Minute), To: now.Add(-50 * time.Minute), CapturedAt: now.Add(-time.Hour), SettleAt: now.Add(time.Minute),
		Pods: []breaklogs.ManifestPod{{Namespace: "shop", RootUID: "root", Name: "api", UID: "uid-a", CreatedAt: now.Add(-3 * time.Hour), LastSeen: now.Add(-time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 2}}}}}
	if err := breaklogs.MergeManifests(&state, []breaklogs.Manifest{manifest}, now); err != nil {
		t.Fatal(err)
	}
	pods := []breaklogs.ManifestPod{
		{Namespace: "shop", RootUID: "root", Name: "api", UID: "uid-a", CreatedAt: now.Add(-3 * time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 2}}},
		{Namespace: "shop", RootUID: "root", Name: "worker", UID: "uid-w", CreatedAt: now.Add(-3 * time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app"}}},
	}
	breaklogs.ObservePods(&state, pods, now.Add(-10*time.Minute))
	breaklogs.ObservePods(&state, pods[:1], now.Add(-5*time.Minute))
	state.PodHistoryGaps = append(state.PodHistoryGaps, breaklogs.Gap{From: now.Add(-time.Hour), To: now.Add(-30 * time.Minute), Namespace: "shop", RootUID: "root", Reason: "sampled"})
	if err := breaklogs.Merge(&state, nil, []breaklogs.Gap{gap}, "job-2", now); err != nil {
		t.Fatal(err)
	}
	return state
}

// A state stored as rows reads back as the same state: equal gaps are one
// row, and every list comes back in the order the break-log rules keep it.
func TestBreakLogRowsRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	state := breakLogFixtureState(t, now)
	rows, err := encodeBreakLogs(state, "principal")
	if err != nil {
		t.Fatal(err)
	}
	decoded, dropped := decodeBreakLogs(readOf(3, rows), "principal")
	if dropped != 0 {
		t.Fatalf("%d rows dropped", dropped)
	}
	again, err := encodeBreakLogs(decoded, "principal")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rows, again) {
		t.Fatal("rows of the decoded state differ from the rows it was decoded from")
	}
	// The same state, normalized the way rows keep it.
	want := cloneBreakLogState(state)
	if err := breaklogs.Merge(&want, nil, nil, "", now); err != nil {
		t.Fatal(err)
	}
	got := cloneBreakLogState(decoded)
	if err := breaklogs.Merge(&got, nil, nil, "", now); err != nil {
		t.Fatal(err)
	}
	if len(got.Gaps) != 2 || len(want.Gaps) != 3 {
		t.Fatalf("gaps: %d stored of %d, want the repeated gap stored once", len(got.Gaps), len(want.Gaps))
	}
	want.Gaps, got.Gaps = nil, nil
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("state after rows differs:\nwant %+v\ngot  %+v", want, got)
	}
	current := 0
	for key, row := range rows.records {
		if key.Kind == recordPod && row.ExpiresAt.IsZero() {
			current++
		}
	}
	if current != 1 {
		t.Fatalf("%d pod rows stored in the latest-observation form, want 1", current)
	}
}

// A row that does not decode is left out of the state and removed at the
// next commit; the rest of the cluster's break logs stay readable.
func TestBreakLogUnreadableRowIsDroppedAndRemoved(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster"})
	now := time.Now().UTC()
	if err := store.ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	state := breakLogFixtureState(t, now)
	if err := store.CommitBreakLogs(state.Snapshots, state.Gaps, "job", "owner", now); err != nil {
		t.Fatal(err)
	}
	read, _, err := provider.ReadKubernetesBreakLogs(t.Context(), store.scope)
	if err != nil {
		t.Fatal(err)
	}
	lease, _, _ := store.readLease(t.Context())
	if _, err := provider.KubernetesBreakLogStore.CommitKubernetesBreakLogs(t.Context(), storage.KubernetesBreakLogCommit{Scope: store.scope, LeaseKey: store.leaseKey, Owner: "owner", Epoch: lease.Epoch, BaseSeq: read.Seq, Header: read.Header,
		Records: []storage.KubernetesBreakLogRecord{{Kind: recordManifest, Key: "broken", Data: []byte(`{"id":`)}}}); err != nil {
		t.Fatal(err)
	}
	restarted := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster"})
	view, err := restarted.BreakLogs(now)
	if err != nil || len(view.Snapshots) != len(state.Snapshots) {
		t.Fatalf("one bad row hid the break logs: %d snapshots, %v", len(view.Snapshots), err)
	}
	if err := restarted.CommitBreakLogs(nil, nil, "job-after", "owner", now); err != nil {
		t.Fatal(err)
	}
	last := provider.commits[len(provider.commits)-1]
	if len(last.RemovedRecords) != 1 || last.RemovedRecords[0].Key != "broken" {
		t.Fatalf("the next commit did not remove the bad row: %+v", last.RemovedRecords)
	}
}

// Observing the same pods again writes the head only; one pod that changed
// writes one row. Every other commit writes the rows it changed, not the
// whole state.
func TestUnchangedRelistWritesOnlyTheHead(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster"})
	now := time.Now().UTC()
	if err := store.ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	pods := []breaklogs.ManifestPod{}
	for i := range 50 {
		pods = append(pods, breaklogs.ManifestPod{Namespace: "shop", RootUID: "root-" + strconv.Itoa(i%5), Name: "pod-" + strconv.Itoa(i), UID: "uid-" + strconv.Itoa(i), CreatedAt: now.Add(-time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app"}}})
	}
	if err := store.ObserveBreakPods(pods, "owner", now.Add(-2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if first := provider.commits[len(provider.commits)-1]; len(first.Records) != 50 {
		t.Fatalf("first observation wrote %d pod rows, want 50", len(first.Records))
	}
	if err := store.ObserveBreakPods(pods, "owner", now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	relist := provider.commits[len(provider.commits)-1]
	if len(relist.Records)+len(relist.Snapshots)+len(relist.RemovedRecords)+len(relist.RemovedSnapshots) != 0 {
		t.Fatalf("an unchanged relist wrote rows: %+v", relist)
	}
	pods[7].Containers = []breaklogs.ManifestContainer{{Name: "app", Restarts: 1}}
	if err := store.ObserveBreakPods(pods, "owner", now); err != nil {
		t.Fatal(err)
	}
	changed := provider.commits[len(provider.commits)-1]
	if len(changed.Records) != 1 || changed.Records[0].Key != "uid-7" || len(changed.RemovedRecords) != 0 {
		t.Fatalf("one changed pod wrote %+v", changed.Records)
	}
	// The relist moved every pod's last sighting all the same.
	state, err := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster"}).BreakLogs(now)
	if err != nil {
		t.Fatal(err)
	}
	for _, pod := range state.PodHistory {
		if !pod.LastSeen.Equal(now) {
			t.Fatalf("pod %s last seen %s, want %s", pod.UID, pod.LastSeen, now)
		}
	}
}

// breakLogSequence runs the capture's break-log operations on a store: a
// capture with gaps and a job, two observations of the same pods, a settle
// claim and its commit, then a takeover whose settle commit is refused.
func breakLogSequence(t *testing.T, store *Store, now time.Time) {
	t.Helper()
	state := breakLogFixtureState(t, now)
	if err := store.ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitBreakLogs(state.Snapshots, state.Gaps, "job", "owner", now, state.Manifests...); err != nil {
		t.Fatal(err)
	}
	pods := []breaklogs.ManifestPod{{Namespace: "shop", RootUID: "root", Name: "api", UID: "uid-a", CreatedAt: now.Add(-3 * time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 2}}}}
	for _, at := range []time.Time{now.Add(-2 * time.Second), now.Add(-time.Second)} {
		if err := store.ObserveBreakPods(pods, "owner", at); err != nil {
			t.Fatal(err)
		}
	}
	settleAt := now.Add(2 * time.Minute)
	claim, err := store.ClaimBreakSettle(state.Manifests[0].ID, "owner", settleAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitBreakSettle(claim, nil, true, "owner", settleAt); err != nil {
		t.Fatal(err)
	}
	again, err := store.ClaimBreakSettle(state.Manifests[0].ID, "owner", claim.SettleAt.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseLease("owner"); err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimLease("successor", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitBreakSettle(again, nil, false, "owner", claim.SettleAt.Add(2*time.Second)); err == nil {
		t.Fatal("a settle claimed under a released lease committed")
	}
}

// The same operations give the same break logs on every backend, and the
// same as the state a single document held before.
func TestBreakLogParityAcrossBackends(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	backends := map[string]func(t *testing.T) storage.Provider{
		"memory": func(t *testing.T) storage.Provider { return storage.NewMemory() },
		"file": func(t *testing.T) storage.Provider {
			provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = provider.Close() })
			return provider
		},
		"postgres": func(t *testing.T) storage.Provider {
			dsn := os.Getenv("TEST_POSTGRES_DSN")
			if dsn == "" {
				t.Skip("TEST_POSTGRES_DSN not set")
			}
			provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = provider.Close() })
			return provider
		},
	}
	results := map[string]breaklogs.State{}
	for _, name := range []string{"memory", "file", "postgres"} {
		t.Run(name, func(t *testing.T) {
			provider := backends[name](t)
			scope := index.Scope{OrgID: "parity", ClusterID: "cluster-" + strconv.FormatInt(time.Now().UnixNano(), 10), CredentialID: "credential"}
			breakLogSequence(t, NewCaptureState(provider, scope), now)
			state, err := NewCaptureState(provider, scope).BreakLogs(now.Add(3 * time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			// The settle epoch is the claim's wall-clock time.
			for i := range state.Manifests {
				if state.Manifests[i].SettleEpoch.IsZero() {
					t.Fatal("a settle claim without its lease epoch")
				}
				state.Manifests[i].SettleEpoch = time.Time{}
			}
			results[name] = state
		})
	}
	// The reference: the same steps on one state, as the document kept it.
	fixture := breakLogFixtureState(t, now)
	reference := breaklogs.State{}
	if err := breaklogs.MergeManifests(&reference, fixture.Manifests, now); err != nil {
		t.Fatal(err)
	}
	if err := breaklogs.Merge(&reference, fixture.Snapshots, fixture.Gaps, "job", now); err != nil {
		t.Fatal(err)
	}
	pods := []breaklogs.ManifestPod{{Namespace: "shop", RootUID: "root", Name: "api", UID: "uid-a", CreatedAt: now.Add(-3 * time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 2}}}}
	for _, at := range []time.Time{now.Add(-2 * time.Second), now.Add(-time.Second)} {
		breaklogs.ObservePods(&reference, pods, at)
		if err := breaklogs.Merge(&reference, nil, nil, "", now); err != nil {
			t.Fatal(err)
		}
	}
	if err := breaklogs.Merge(&reference, nil, nil, "", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	memory := results["memory"]
	for name, state := range results {
		if !reflect.DeepEqual(state, memory) {
			t.Fatalf("%s break logs differ from memory:\n%+v\n%+v", name, state, memory)
		}
	}
	gapSet := func(gaps []breaklogs.Gap) map[breaklogs.Gap]bool {
		set := map[breaklogs.Gap]bool{}
		for _, gap := range gaps {
			set[gap] = true
		}
		return set
	}
	if !reflect.DeepEqual(memory.Snapshots, reference.Snapshots) || !reflect.DeepEqual(memory.PodHistory, reference.PodHistory) || !reflect.DeepEqual(memory.Jobs, reference.Jobs) ||
		!reflect.DeepEqual(gapSet(memory.Gaps), gapSet(reference.Gaps)) || !memory.PodHistoryAt.Equal(reference.PodHistoryAt) || len(memory.Manifests) != 1 || memory.Manifests[0].Attempts != 2 {
		t.Fatalf("break logs differ from the single-document reference:\nrows     %+v\ndocument %+v", memory, reference)
	}
}

// Two healthy capture cycles of break-log work write no line at the default
// level.
func TestHealthyBreakLogCyclesLogNothingAtTheDefaultLevel(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	now := time.Now().UTC()
	if err := store.ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	pods := []breaklogs.ManifestPod{{Namespace: "shop", RootUID: "root", Name: "api", UID: "uid", CreatedAt: now.Add(-time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app"}}}}
	for cycle := range 2 {
		at := now.Add(time.Duration(cycle) * 20 * time.Second)
		if err := store.RenewLease("owner", at, time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := store.ObserveBreakPods(pods, "owner", at); err != nil {
			t.Fatal(err)
		}
		if err := store.CommitBreakLogs(nil, nil, "job-"+strconv.Itoa(cycle), "owner", at); err != nil {
			t.Fatal(err)
		}
		if _, err := store.BreakLogs(at); err != nil {
			t.Fatal(err)
		}
		if err := store.CheckCaptureLease("owner"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReleaseLease("owner"); err != nil {
		t.Fatal(err)
	}
	if output.Len() != 0 {
		t.Fatalf("healthy cycles logged at the default level:\n%s", output.String())
	}
}
