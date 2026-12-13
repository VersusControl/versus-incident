package changes

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// keyRecorder wraps any provider and records the names of the blobs written
// through it, so a test sharing a database with others can tell which keys
// it created.
type keyRecorder struct {
	storage.Provider
	cas storage.BlobCAS
	storage.KubernetesBreakLogStore
	mu      sync.Mutex
	written map[string]bool
}

func newKeyRecorder(provider storage.Provider) *keyRecorder {
	return &keyRecorder{Provider: provider, cas: provider.(storage.BlobCAS), KubernetesBreakLogStore: storage.KubernetesBreakLogStoreOf(provider), written: map[string]bool{}}
}

func (recorder *keyRecorder) WriteBlob(key string, data []byte) error {
	recorder.mu.Lock()
	recorder.written[key] = true
	recorder.mu.Unlock()
	return recorder.Provider.WriteBlob(key, data)
}

func (recorder *keyRecorder) CompareAndSwapBlob(key string, expected, replacement []byte) (bool, error) {
	recorder.mu.Lock()
	recorder.written[key] = true
	recorder.mu.Unlock()
	return recorder.cas.CompareAndSwapBlob(key, expected, replacement)
}

func (recorder *keyRecorder) take() []string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	keys := []string{}
	for key := range recorder.written {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	recorder.written = map[string]bool{}
	return keys
}

// gateBackends runs a test on memory, file and, when configured, Postgres.
func gateBackends(t *testing.T, run func(t *testing.T, provider storage.Provider, postgres bool)) {
	t.Run("memory", func(t *testing.T) { run(t, storage.NewMemory(), false) })
	t.Run("file", func(t *testing.T) {
		provider, err := storage.NewFile(storage.FileOptions{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		run(t, provider, false)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN not set")
		}
		provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = provider.Close() })
		run(t, provider, true)
	})
}

func gateScope(credential string) index.Scope {
	return index.Scope{OrgID: "default", ClusterID: "gate-" + strconv.FormatInt(time.Now().UnixNano(), 10), CredentialID: credential}
}

// gateSnapshot is a previous-container excerpt of about lines*4 KB.
func gateSnapshot(pod string, at time.Time, lines int) breaklogs.Snapshot {
	item := breaklogs.Snapshot{Cluster: "cluster", Namespace: "shop", RootUID: "root", Pod: pod, PodUID: "uid-" + pod, Container: "app", Slot: "previous", TerminationAt: at, Restarts: 1, CapturedAt: at, From: at.Add(-time.Minute), To: at}
	for i := range lines {
		item.Lines = append(item.Lines, breaklogs.Line{At: at.Add(-time.Duration(lines-i) * time.Millisecond), Text: pod + " <line> & " + strconv.Itoa(i) + " " + strings.Repeat("x", 3900)})
	}
	item.ID = breaklogs.Identity(item)
	return item
}

// comparable clears what only the store sets and orders gaps as a set.
func comparableState(state breaklogs.State) breaklogs.State {
	state = cloneBreakLogState(state)
	for i := range state.Manifests {
		state.Manifests[i].SettleEpoch = time.Time{}
	}
	sortGaps := func(gaps []breaklogs.Gap) {
		sort.Slice(gaps, func(i, j int) bool { return fmt.Sprint(gaps[i]) < fmt.Sprint(gaps[j]) })
	}
	sortGaps(state.Gaps)
	sortGaps(state.PodHistoryGaps)
	return state
}

// A long capture sequence on the stored rows gives the same break logs as the
// same steps on one plain state: a commit large enough to rotate old
// excerpts out (over 8 MB), two unchanged observations, a settle claim and
// its commit, a takeover by another owner with a new epoch and its commit,
// and retention applied when the state is read a day later.
func TestBreakLogLongSequenceMatchesAPlainState(t *testing.T) {
	gateBackends(t, func(t *testing.T, provider storage.Provider, _ bool) {
		scope := gateScope("credential")
		store := NewCaptureState(provider, scope)
		now := time.Now().UTC().Truncate(time.Microsecond)
		start := now.Add(-23 * time.Hour)
		reference := breaklogs.State{}

		// 1. A capture with a manifest, gaps and about 9 MB of excerpts:
		// the oldest rotate out.
		if err := store.ClaimLease("first", now, 90*time.Second); err != nil {
			t.Fatal(err)
		}
		var snapshots []breaklogs.Snapshot
		for i := range 150 {
			snapshots = append(snapshots, gateSnapshot("pod-"+strconv.Itoa(i), start.Add(time.Duration(i)*time.Minute), 15))
		}
		gaps := []breaklogs.Gap{{From: start, To: start.Add(time.Minute), Namespace: "shop", RootUID: "root", Reason: "budget"}}
		manifest := breaklogs.Manifest{ID: breaklogs.ManifestIdentity("root", now.Add(-20*time.Minute)), Namespace: "shop", RootUID: "root", BreakAt: now.Add(-20 * time.Minute), From: now.Add(-30 * time.Minute), To: now.Add(-10 * time.Minute), CapturedAt: now.Add(-20 * time.Minute), SettleAt: now.Add(-time.Minute),
			Pods: []breaklogs.ManifestPod{{Namespace: "shop", RootUID: "root", Name: "api", UID: "uid-api", CreatedAt: now.Add(-3 * time.Hour), LastSeen: now.Add(-20 * time.Minute), Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 1}}}}}
		if err := store.CommitBreakLogs(snapshots, gaps, "job-1", "first", now, manifest); err != nil {
			t.Fatal(err)
		}
		if err := breaklogs.MergeManifests(&reference, []breaklogs.Manifest{manifest}, now); err != nil {
			t.Fatal(err)
		}
		if err := breaklogs.Merge(&reference, snapshots, gaps, "job-1", now); err != nil {
			t.Fatal(err)
		}
		if len(reference.Snapshots) == len(snapshots) {
			t.Fatal("the first capture did not rotate: the sequence must exceed the size bound")
		}

		// 2. Two observations of the same pods.
		pods := []breaklogs.ManifestPod{{Namespace: "shop", RootUID: "root", Name: "api", UID: "uid-api", CreatedAt: now.Add(-3 * time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app", Restarts: 1}}},
			{Namespace: "shop", RootUID: "root", Name: "worker", UID: "uid-worker", CreatedAt: now.Add(-2 * time.Hour), Containers: []breaklogs.ManifestContainer{{Name: "app"}}}}
		for _, at := range []time.Time{now.Add(time.Second), now.Add(2 * time.Second)} {
			if err := store.ObserveBreakPods(pods, "first", at); err != nil {
				t.Fatal(err)
			}
			breaklogs.ObservePods(&reference, pods, at)
			if err := breaklogs.Merge(&reference, nil, nil, "", time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		}

		// 3. A settle claim and its commit.
		settleAt := time.Now().UTC().Truncate(time.Microsecond)
		claim, err := store.ClaimBreakSettle(manifest.ID, "first", settleAt)
		if err != nil {
			t.Fatal(err)
		}
		settled := gateSnapshot("api", settleAt.Add(-time.Second), 2)
		if err := store.CommitBreakSettle(claim, []breaklogs.Snapshot{settled}, false, "first", settleAt); err != nil {
			t.Fatal(err)
		}
		for i := range reference.Manifests {
			item := &reference.Manifests[i]
			if item.ID == manifest.ID {
				item.Attempts++
				item.SettleAt = item.BreakAt.Add(10 * time.Minute)
				if until := settleAt.Add(30 * time.Second); item.SettleAt.Before(until) {
					item.SettleAt = until
				}
				item.Done = true
			}
		}
		if err := breaklogs.Merge(&reference, []breaklogs.Snapshot{settled}, nil, "", settleAt); err != nil {
			t.Fatal(err)
		}

		// 4. The first owner stops without releasing; another owner takes
		// over once the record expires, with a new epoch, and commits.
		successor := NewCaptureState(provider, scope)
		takeover := now.Add(3 * time.Minute)
		if err := successor.ClaimLease("second", takeover, 90*time.Second); err != nil {
			t.Fatalf("takeover after the record expired: %v", err)
		}
		if record, _, err := successor.readLease(t.Context()); err != nil || record.Owner != "second" || !record.Epoch.After(claim.SettleEpoch) {
			t.Fatalf("the takeover's record %+v does not carry a new epoch after %s: %v", record, claim.SettleEpoch, err)
		}
		later := []breaklogs.Snapshot{gateSnapshot("after-takeover", now.Add(2*time.Second), 3)}
		if err := successor.CommitBreakLogs(later, nil, "job-2", "second", takeover); err != nil {
			t.Fatal(err)
		}
		if err := breaklogs.Merge(&reference, later, nil, "job-2", takeover); err != nil {
			t.Fatal(err)
		}
		if err := store.CommitBreakLogs(later, nil, "job-stale", "first", now.Add(3*time.Second)); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("the former owner committed after the takeover: %v", err)
		}

		// 5. Read a day after the first capture: retention drops what aged
		// out, on the rows as on the plain state.
		for _, at := range []time.Time{takeover, now.Add(90 * time.Minute)} {
			got, err := NewCaptureState(provider, scope).BreakLogs(at)
			if err != nil {
				t.Fatal(err)
			}
			want := cloneBreakLogState(reference)
			if err := breaklogs.Merge(&want, nil, nil, "", at); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(comparableState(got), comparableState(want)) {
				left, _ := json.Marshal(comparableState(got))
				right, _ := json.Marshal(comparableState(want))
				var leftFields, rightFields map[string]json.RawMessage
				_ = json.Unmarshal(left, &leftFields)
				_ = json.Unmarshal(right, &rightFields)
				for field, value := range leftFields {
					if !bytes.Equal(value, rightFields[field]) {
						a, b := string(value), string(rightFields[field])
						i := 0
						for i < len(a) && i < len(b) && a[i] == b[i] {
							i++
						}
						t.Errorf("field %s differs at byte %d: rows %.300q plain %.300q", field, i, a[max(i-200, 0):], b[max(i-200, 0):])
					}
				}
				t.Fatalf("break logs read at %s differ from the plain state (%d vs %d bytes, %d vs %d snapshots, %d vs %d pods)", at, len(left), len(right), len(got.Snapshots), len(want.Snapshots), len(got.PodHistory), len(want.PodHistory))
			}
			if at.Equal(takeover) && len(got.Snapshots) == 0 {
				t.Fatal("no excerpts survived to compare")
			}
		}
	})
}

// A settle claimed under one epoch of the lease is refused once the lease has
// a new epoch, even when the same owner holds it again; the refused commit
// changes nothing.
func TestBreakSettleClaimedUnderOneEpochIsRefusedUnderTheNext(t *testing.T) {
	gateBackends(t, func(t *testing.T, provider storage.Provider, _ bool) {
		scope := gateScope("credential")
		store := NewCaptureState(provider, scope)
		now := time.Now().UTC().Truncate(time.Microsecond)
		if err := store.ClaimLease("owner", now, 90*time.Second); err != nil {
			t.Fatal(err)
		}
		manifest := breaklogs.Manifest{ID: breaklogs.ManifestIdentity("root", now.Add(-20*time.Minute)), Namespace: "shop", RootUID: "root", BreakAt: now.Add(-20 * time.Minute), From: now.Add(-30 * time.Minute), To: now.Add(-10 * time.Minute), CapturedAt: now.Add(-20 * time.Minute), SettleAt: now.Add(-time.Minute)}
		if err := store.CommitBreakLogs(nil, nil, "job", "owner", now, manifest); err != nil {
			t.Fatal(err)
		}
		claim, err := store.ClaimBreakSettle(manifest.ID, "owner", time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		// The lease ends and the same owner claims afresh: a new epoch.
		if err := store.ReleaseLease("owner"); err != nil {
			t.Fatal(err)
		}
		if err := store.ClaimLease("owner", time.Now().UTC(), 90*time.Second); err != nil {
			t.Fatal(err)
		}
		if record, _, err := store.readLease(t.Context()); err != nil || record.Epoch.Equal(claim.SettleEpoch) {
			t.Fatalf("the fresh claim kept the epoch %s: %v", claim.SettleEpoch, err)
		}
		before, err := NewCaptureState(provider, scope).BreakLogs(time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CommitBreakSettle(claim, []breaklogs.Snapshot{gateSnapshot("api", time.Now().UTC().Add(-time.Second), 1)}, false, "owner", time.Now().UTC()); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("a settle claimed under the previous epoch committed: %v", err)
		}
		after, err := NewCaptureState(provider, scope).BreakLogs(time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) || len(after.Snapshots) != 0 || after.Manifests[0].Done {
			t.Fatalf("the refused settle changed the break logs: %+v", after.Manifests)
		}
	})
}

// A hundred credential renewals of one principal, each a new capture state
// with the lease handed between owners and renewed, keep one lease record,
// one head and the same keys, and the break logs grow by exactly what each
// epoch committed. Another principal starts from nothing and leaves the
// first principal's view untouched until it commits.
func TestBreakLogRenewalsKeepOneLeaseOneHeadAndContinuousState(t *testing.T) {
	gateBackends(t, func(t *testing.T, provider storage.Provider, postgres bool) {
		const renewals = 100
		recorder := newKeyRecorder(provider)
		scope := gateScope("principal")
		now := time.Now().UTC().Truncate(time.Microsecond)
		var firstKeys []string
		previousSeq := int64(0)
		for i := range renewals {
			store := NewCaptureState(recorder, scope)
			owner := "worker-" + strconv.Itoa(i%3)
			if err := store.ClaimLease(owner, now, 90*time.Second); err != nil {
				t.Fatalf("renewal %d: claim: %v", i, err)
			}
			if err := store.RenewLease(owner, now.Add(time.Second), 90*time.Second); err != nil {
				t.Fatalf("renewal %d: renew: %v", i, err)
			}
			item := gateSnapshot("epoch-"+strconv.Itoa(i), now.Add(-time.Duration(renewals-i)*time.Second), 1)
			if err := store.CommitBreakLogs([]breaklogs.Snapshot{item}, nil, "job-"+strconv.Itoa(i), owner, now); err != nil {
				t.Fatalf("renewal %d: commit: %v", i, err)
			}
			seq, found, err := storage.KubernetesBreakLogStoreOf(provider).KubernetesBreakLogHead(t.Context(), store.scope)
			if err != nil || !found || seq <= previousSeq {
				t.Fatalf("renewal %d: head %d after %d: %t %v", i, seq, previousSeq, found, err)
			}
			previousSeq = seq
			state, err := NewCaptureState(provider, scope).BreakLogs(now)
			if err != nil || len(state.Snapshots) != i+1 || len(state.Jobs) != i+1 {
				t.Fatalf("renewal %d: the principal sees %d snapshots and %d jobs, want %d: %v", i, len(state.Snapshots), len(state.Jobs), i+1, err)
			}
			if err := store.ReleaseLease(owner); err != nil {
				t.Fatal(err)
			}
			keys := recorder.take()
			if i == 0 {
				firstKeys = keys
				continue
			}
			for _, key := range keys {
				if !containsKey(firstKeys, key) {
					t.Fatalf("renewal %d wrote the new key %q; the first epoch wrote %q", i, key, firstKeys)
				}
			}
		}
		leases := 0
		for _, key := range firstKeys {
			if strings.HasPrefix(key, "kubernetes/capture-lease/") {
				leases++
			}
		}
		if leases != 1 {
			t.Fatalf("%d lease records: %q", leases, firstKeys)
		}
		if postgres {
			db, err := sql.Open("pgx", os.Getenv("TEST_POSTGRES_DSN"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var heads, records int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM kubernetes_break_log_heads WHERE cluster_id=$1`, scope.ClusterID).Scan(&heads); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM vs_blobs WHERE name=$1`, captureLeaseKey(scope.OrgID, scope.ClusterID)).Scan(&records); err != nil {
				t.Fatal(err)
			}
			if heads != 1 || records != 1 {
				t.Fatalf("after %d renewals: %d heads and %d lease records, want one of each", renewals, heads, records)
			}
		}

		// Another principal shares the lease and rows but starts empty.
		other := scope
		other.CredentialID = "another-principal"
		stranger := NewCaptureState(provider, other)
		if state, err := stranger.BreakLogs(now); err != nil || len(state.Snapshots) != 0 || len(state.Jobs) != 0 {
			t.Fatalf("another principal sees %d snapshots and %d jobs: %v", len(state.Snapshots), len(state.Jobs), err)
		}
		if err := stranger.ClaimLease("stranger", now, 90*time.Second); err != nil {
			t.Fatal(err)
		}
		if err := stranger.CommitBreakLogs([]breaklogs.Snapshot{gateSnapshot("stranger", now.Add(-time.Second), 1)}, nil, "stranger-job", "stranger", now); err != nil {
			t.Fatal(err)
		}
		if state, err := stranger.BreakLogs(now); err != nil || len(state.Snapshots) != 1 || len(state.Jobs) != 1 {
			t.Fatalf("another principal's first commit carried %d snapshots and %d jobs of the first: %v", len(state.Snapshots), len(state.Jobs), err)
		}
		if state, err := NewCaptureState(provider, scope).BreakLogs(now); err != nil || len(state.Snapshots) != 0 {
			t.Fatalf("the first principal sees %d snapshots of another: %v", len(state.Snapshots), err)
		}
	})
}

func containsKey(keys []string, key string) bool {
	for _, candidate := range keys {
		if candidate == key {
			return true
		}
	}
	return false
}

// Twenty mirror refreshes keep every key of the capture-state document an
// older replica wrote, break logs included, byte for byte.
func TestCaptureLeaseMirrorKeepsTheDocumentOverTwentyRefreshes(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	// The document as the previous release writes it: json.Marshal of its
	// state, with log text that the encoder escapes.
	type line struct {
		At   time.Time `json:"at"`
		Text string    `json:"text"`
	}
	older, err := json.Marshal(map[string]any{
		"changes": []any{map[string]any{"id": "c1", "kind": "Pod"}},
		"lease":   map[string]any{"owner": "older-replica", "expires": start.Add(-time.Minute)},
		"break_logs": map[string]any{
			"snapshots": []any{map[string]any{"id": "s1", "lines": []line{{At: start, Text: `panic: <nil> & "quoted" é`}}}},
			"gaps":      []any{map[string]any{"from": start.Add(-time.Hour), "to": start, "reason": "budget"}},
			"jobs":      map[string]any{"job": start},
		},
		"unknown_later_field": 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(store.key, older); err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		document, err := provider.ReadBlob(store.key)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"break_logs", "changes", "unknown_later_field"} {
			if !bytes.Equal(documentPart(t, document, key), documentPart(t, older, key)) {
				t.Fatalf("%s: the document's %q changed:\nbefore %s\nafter  %s", when, key, documentPart(t, older, key), documentPart(t, document, key))
			}
		}
	}
	check("after the claim")
	writes := provider.writes[store.key]
	refreshes := 0
	for at := 20 * time.Second; refreshes < 20; at += 20 * time.Second {
		if err := store.RenewLease("owner", start.Add(at), 90*time.Second); err != nil {
			t.Fatalf("renewal at %s: %v", at, err)
		}
		if provider.writes[store.key] > writes {
			writes = provider.writes[store.key]
			refreshes++
			check(fmt.Sprintf("after mirror refresh %d", refreshes))
		}
	}
}

// A replica whose clock runs ahead of the store's never takes a record that
// is live in the store's time; once it has expired there, it may.
func TestCaptureLeaseReplicaWithAFastClockCannotTakeALiveRecord(t *testing.T) {
	shared := newRecordingProvider()
	scope := index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"}
	holder := NewCaptureState(shared, scope)
	if err := holder.ClaimLease("holder", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	// The fast replica's clock reads three minutes ahead: its store answers
	// three minutes behind what it calls now.
	const ahead = 3 * time.Minute
	fast := NewCaptureState(&clockedProvider{recordingProvider: shared, offset: -ahead}, scope)
	if err := fast.ClaimLease("fast", time.Now().UTC().Add(ahead), time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a replica three minutes ahead took a record live in the store's time: %v", err)
	}
	if err := holder.CheckCaptureLease("holder"); err != nil {
		t.Fatalf("the holder lost its lease to a fast clock: %v", err)
	}
	if err := fast.ClaimLease("fast", time.Now().UTC().Add(ahead+2*time.Minute), time.Minute); err != nil {
		t.Fatalf("a claim after the record expired in the store's time: %v", err)
	}
	if err := holder.CheckCaptureLease("holder"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the holder still holds a lease another replica took: %v", err)
	}
}

// Two healthy cycles where an owner commits and a follower replica reads the
// break logs after each commit, as its pages do, write no line at the
// default level: the follower's full refresh is debug.
func TestHealthyBreakLogCyclesWithAFollowerLogNothingAtTheDefaultLevel(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	provider := newRecordingProvider()
	scope := index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"}
	owner, follower := NewCaptureState(provider, scope), NewCaptureState(provider, scope)
	now := time.Now().UTC()
	if err := owner.ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	refreshed := 0
	for cycle := range 2 {
		at := now.Add(time.Duration(cycle) * 20 * time.Second)
		if err := owner.RenewLease("owner", at, time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := owner.CommitBreakLogs([]breaklogs.Snapshot{gateSnapshot("cycle-"+strconv.Itoa(cycle), at.Add(-time.Second), 1)}, nil, "job-"+strconv.Itoa(cycle), "owner", at); err != nil {
			t.Fatal(err)
		}
		state, err := follower.BreakLogs(at)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Snapshots) == cycle+1 {
			refreshed++
		}
	}
	if refreshed != 2 {
		t.Fatalf("the follower read the new commit in %d of 2 cycles", refreshed)
	}
	if output.Len() != 0 {
		t.Fatalf("healthy cycles with a follower logged at the default level:\n%s", output.String())
	}
}

// Pod history keeps the start of the last terminated container, whether status
// reported it or it was carried from the running start seen one restart
// earlier. A linked log source decides which lines it may accept from these
// times, so every backend must read them back unchanged after a restart.
func TestPodHistoryKeepsPreviousContainerStartAcrossBackends(t *testing.T) {
	gateBackends(t, func(t *testing.T, provider storage.Provider, postgres bool) {
		scope := gateScope("history-start")
		store := NewStore(provider, scope)
		now := time.Now().UTC().Truncate(time.Second)
		if err := store.ClaimLease("owner", now, time.Minute); err != nil {
			t.Fatal(err)
		}
		created := now.Add(-time.Hour)
		reportedStart, reportedEnd := now.Add(-10*time.Minute), now.Add(-8*time.Minute)
		carriedStart, carriedEnd := now.Add(-6*time.Minute), now.Add(-3*time.Minute)
		pod := func(containers ...breaklogs.ManifestContainer) []breaklogs.ManifestPod {
			return []breaklogs.ManifestPod{{Namespace: "shop", RootUID: "root", Name: "api-0", UID: "uid-api", CreatedAt: created, Containers: containers}}
		}
		if err := store.ObserveBreakPods(pod(breaklogs.ManifestContainer{Name: "app", Restarts: 3, PreviousStartedAt: reportedStart, TerminationAt: reportedEnd, TerminationReason: "OOMKilled", TerminationExitCode: 137}, breaklogs.ManifestContainer{Name: "sidecar", Restarts: 1, StartedAt: carriedStart}), "owner", now.Add(-2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		// The next LIST: the sidecar restarted once, so its previous container
		// is the one seen running, and status did not report its start.
		if err := store.ObserveBreakPods(pod(breaklogs.ManifestContainer{Name: "app", Restarts: 3, PreviousStartedAt: reportedStart, TerminationAt: reportedEnd, TerminationReason: "OOMKilled", TerminationExitCode: 137}, breaklogs.ManifestContainer{Name: "sidecar", Restarts: 2, TerminationAt: carriedEnd}), "owner", now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		state, err := NewStore(provider, scope).BreakLogs(now)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.PodHistory) != 1 || len(state.PodHistory[0].Containers) != 2 {
			t.Fatalf("pod history not read back: %+v", state.PodHistory)
		}
		got := map[string]breaklogs.ManifestContainer{}
		for _, container := range state.PodHistory[0].Containers {
			got[container.Name] = container
		}
		if app := got["app"]; !app.PreviousStartedAt.Equal(reportedStart) || !app.TerminationAt.Equal(reportedEnd) || app.Restarts != 3 {
			t.Fatalf("reported previous start lost (postgres=%v): %+v", postgres, app)
		}
		if sidecar := got["sidecar"]; !sidecar.PreviousStartedAt.Equal(carriedStart) || !sidecar.TerminationAt.Equal(carriedEnd) || sidecar.Restarts != 2 {
			t.Fatalf("carried previous start lost (postgres=%v): %+v", postgres, sidecar)
		}
	})
}
