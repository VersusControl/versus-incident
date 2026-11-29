package changes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// recordingProvider counts the blob writes a store makes, by key, and can
// fail the swaps of one key.
type recordingProvider struct {
	storage.Provider
	cas storage.BlobCAS
	storage.KubernetesBreakLogStore
	mu      sync.Mutex
	reads   map[string]int
	writes  map[string]int
	sizes   map[string][]int
	failKey string
	commits []storage.KubernetesBreakLogCommit
}

func newRecordingProvider() *recordingProvider {
	base := storage.NewMemory()
	return &recordingProvider{Provider: base, cas: base.(storage.BlobCAS), KubernetesBreakLogStore: base.(storage.KubernetesBreakLogStore), reads: map[string]int{}, writes: map[string]int{}, sizes: map[string][]int{}}
}

func (provider *recordingProvider) ReadBlob(key string) ([]byte, error) {
	provider.mu.Lock()
	provider.reads[key]++
	provider.mu.Unlock()
	return provider.Provider.ReadBlob(key)
}

// clockedProvider is a recording provider whose store keeps its own clock,
// offset from this process's.
type clockedProvider struct {
	*recordingProvider
	offset time.Duration
}

func (provider *clockedProvider) StoreNow(context.Context) (time.Time, error) {
	return time.Now().Add(provider.offset), nil
}

func (provider *recordingProvider) CompareAndSwapBlob(key string, expected, replacement []byte) (bool, error) {
	provider.mu.Lock()
	fail := provider.failKey != "" && key == provider.failKey
	provider.mu.Unlock()
	if fail {
		return false, errors.New("store unavailable")
	}
	swapped, err := provider.cas.CompareAndSwapBlob(key, expected, replacement)
	if swapped {
		provider.mu.Lock()
		provider.writes[key]++
		provider.sizes[key] = append(provider.sizes[key], len(replacement))
		provider.mu.Unlock()
	}
	return swapped, err
}

func (provider *recordingProvider) CommitKubernetesBreakLogs(ctx context.Context, commit storage.KubernetesBreakLogCommit) (int64, error) {
	seq, err := provider.KubernetesBreakLogStore.CommitKubernetesBreakLogs(ctx, commit)
	if err == nil {
		provider.mu.Lock()
		provider.commits = append(provider.commits, commit)
		provider.mu.Unlock()
	}
	return seq, err
}

func (provider *recordingProvider) keys() []string {
	blobs, _ := provider.ListBlobs("kubernetes/")
	keys := []string{}
	for _, blob := range blobs {
		keys = append(keys, blob.Name)
	}
	sort.Strings(keys)
	return keys
}

// olderReplicaDocument is a capture-state document as the previous release
// writes it: its lease, and break logs this release no longer reads.
func olderReplicaDocument(t *testing.T, owner string, expires time.Time) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"changes":    []any{},
		"lease":      map[string]any{"owner": owner, "expires": expires},
		"break_logs": map[string]any{"snapshots": []any{}, "gaps": []any{map[string]any{"from": "2026-11-28T10:00:00Z", "to": "2026-11-28T10:01:00Z", "reason": "budget"}}, "jobs": map[string]any{"job": "2026-11-28T10:00:00Z"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func documentPart(t *testing.T, raw []byte, key string) []byte {
	t.Helper()
	document := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	return document[key]
}

// A renewal rewrites only the small lease record; the mirror in the
// capture-state document is refreshed once every five minutes. Every
// renewal's record stays under 1 KB.
func TestCaptureLeaseRenewalWritesOnlyTheSmallRecord(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 100; i++ {
		if err := store.RenewLease("owner", start.Add(time.Duration(i)*20*time.Second), 90*time.Second); err != nil {
			t.Fatalf("renewal %d: %v", i, err)
		}
	}
	if got := provider.writes[store.leaseKey]; got != 101 {
		t.Fatalf("%d lease record writes for a claim and 100 renewals, want 101", got)
	}
	for _, size := range provider.sizes[store.leaseKey] {
		if size >= 1024 {
			t.Fatalf("a lease record of %d bytes, want under 1 KB", size)
		}
	}
	// The claim writes the mirror; 100 renewals 20 s apart span 2,000 s and
	// refresh it at 300, 600, ... 1,800 s.
	if got := provider.writes[store.key]; got != 7 {
		t.Fatalf("%d capture-state document writes, want 7 (the claim and six refreshes)", got)
	}
	if keys := provider.keys(); len(keys) != 2 {
		t.Fatalf("renewals created keys %v, want the lease record and the document only", keys)
	}
}

// An older replica's live lease in the capture-state document stops a claim
// before any write; once it has expired, the claim takes the record and
// mirrors itself into the document, keeping the document's other keys byte
// for byte.
func TestCaptureLeaseRespectsAnOlderReplicaAndKeepsItsDocument(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	now := time.Now().UTC()
	older := olderReplicaDocument(t, "older-replica", now.Add(time.Minute))
	if err := provider.WriteBlob(store.key, older); err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimLease("owner", now, time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("claim under an older replica's lease: %v", err)
	}
	if provider.writes[store.leaseKey] != 0 || provider.writes[store.key] != 0 {
		t.Fatalf("a refused claim wrote: record %d, document %d", provider.writes[store.leaseKey], provider.writes[store.key])
	}
	if err := store.ClaimLease("owner", now.Add(2*time.Minute), time.Minute); err != nil {
		t.Fatalf("claim after the older replica's lease expired: %v", err)
	}
	document, _ := provider.ReadBlob(store.key)
	if !bytes.Equal(documentPart(t, document, "break_logs"), documentPart(t, older, "break_logs")) || !bytes.Equal(documentPart(t, document, "changes"), documentPart(t, older, "changes")) {
		t.Fatal("the mirror changed keys it does not own")
	}
	// What an older replica decodes: a live lease it does not hold.
	var lease struct {
		Lease struct {
			Owner   string    `json:"owner"`
			Expires time.Time `json:"expires"`
		} `json:"lease"`
	}
	if err := json.Unmarshal(document, &lease); err != nil || lease.Lease.Owner != "owner" || !lease.Lease.Expires.After(now.Add(2*time.Minute+5*time.Minute)) {
		t.Fatalf("the mirror an older replica reads: %+v %v", lease, err)
	}
	if err := store.ReleaseLease("owner"); err != nil {
		t.Fatal(err)
	}
	document, _ = provider.ReadBlob(store.key)
	if documentPart(t, document, "lease") != nil || !bytes.Equal(documentPart(t, document, "break_logs"), documentPart(t, older, "break_logs")) {
		t.Fatalf("release left the mirror or changed the document: %s", document)
	}
	if record, _, err := store.readLease(t.Context()); err != nil || record.live(time.Now()) {
		t.Fatalf("release left a live record: %+v %v", record, err)
	}
}

// A claim tells whether a replica of the previous release holds the lease: a
// claim its live document lease refused says so until that lease expires; a
// claim that finds a newer replica holding the record, or that takes the
// lease, says no one older does. A newer replica's mirror never counts.
func TestCaptureLeaseClaimTellsWhetherAPreviousReleaseHoldsIt(t *testing.T) {
	provider := newRecordingProvider()
	scope := index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"}
	first, second := NewCaptureState(provider, scope), NewCaptureState(provider, scope)
	now := time.Now().UTC()
	if second.OlderReplicaHoldsLease(now) {
		t.Fatal("a replica that never claimed reports an older holder")
	}
	if err := provider.WriteBlob(first.key, olderReplicaDocument(t, "older-replica", now.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	for _, store := range []*Store{first, second} {
		if err := store.ClaimLease("newer", now, time.Minute); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("claim under an older replica's lease: %v", err)
		}
		if !store.OlderReplicaHoldsLease(now) || store.OlderReplicaHoldsLease(now.Add(time.Minute)) {
			t.Fatal("a claim refused by an older replica's lease does not report it held until it expires")
		}
	}
	// The older lease expired; the first newer replica takes the lease and
	// mirrors it into the document.
	later := now.Add(2 * time.Minute)
	if err := first.ClaimLease("first", later, time.Minute); err != nil {
		t.Fatal(err)
	}
	if first.OlderReplicaHoldsLease(later) {
		t.Fatal("the owner reports an older holder after taking the lease")
	}
	// The second, refused by the first's record, learns no older replica
	// holds it, though its last claim had found one.
	if err := second.ClaimLease("second", now.Add(30*time.Second), time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("claim under a newer owner's record: %v", err)
	}
	if second.OlderReplicaHoldsLease(now.Add(30 * time.Second)) {
		t.Fatal("a claim refused by a newer owner's record reports an older holder")
	}
}

// Between newer replicas the record decides: a mirror left by an owner that
// stopped without releasing does not stop another newer replica.
func TestCaptureLeaseNewerReplicasIgnoreTheMirror(t *testing.T) {
	provider := newRecordingProvider()
	scope := index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"}
	first, second := NewCaptureState(provider, scope), NewCaptureState(provider, scope)
	now := time.Now().UTC()
	if err := first.ClaimLease("first", now.Add(-2*time.Minute), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := second.ClaimLease("second", now, time.Minute); err != nil {
		t.Fatalf("takeover after the record expired, with the mirror still live: %v", err)
	}
	if err := first.CheckCaptureLease("first"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the crashed owner still holds the lease: %v", err)
	}
	held, _, err := second.readDocumentLease(t.Context())
	if err != nil || held.Owner != "second" || !held.Mirrored {
		t.Fatalf("the mirror after a takeover: %+v %v", held, err)
	}
	if err := first.ClaimLease("first", now, time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a second owner took a live lease: %v", err)
	}
}

// An owner whose mirror cannot be refreshed keeps the lease while the mirror
// still has more than a minute left, and gives it up after that, so an older
// replica never sees the lease end while a newer one captures.
func TestCaptureLeaseGivesUpWhenTheMirrorCannotBeKept(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	provider.failKey = store.key
	for at := 20 * time.Second; at < 9*time.Minute; at += 20 * time.Second {
		if err := store.RenewLease("owner", start.Add(at), 90*time.Second); err != nil {
			t.Fatalf("renewal at %s with the mirror %s from expiry: %v", at, 10*time.Minute-at, err)
		}
	}
	if err := store.RenewLease("owner", start.Add(9*time.Minute), 90*time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("renewal a minute before the mirror expires: %v", err)
	}
	provider.failKey = ""
}

// A claim the mirror refuses (an older replica claimed in between) leaves no
// lease held in the record.
func TestCaptureLeaseClaimWithoutItsMirrorStandsDown(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	provider.failKey = store.key
	if err := store.ClaimLease("owner", time.Now().UTC(), time.Minute); err == nil {
		t.Fatal("a claim stood without its mirror")
	}
	if record, _, err := store.readLease(t.Context()); err != nil || record.live(time.Now()) {
		t.Fatalf("a claim without its mirror left a live record: %+v %v", record, err)
	}
}

// One hundred handovers between capture owners, and a rotated credential,
// keep the same lease record and the same break-log rows: no new keys, and
// the history stays whole.
func TestCaptureHandoversKeepOneLeaseAndOneHistory(t *testing.T) {
	provider := newRecordingProvider()
	scope := index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"}
	now := time.Now().UTC()
	var keys []string
	for i := range 100 {
		store := NewCaptureState(provider, scope)
		owner := "owner-" + strings.Repeat("x", i%3) + string(rune('a'+i%26))
		if err := store.ClaimLease(owner, now, time.Minute); err != nil {
			t.Fatalf("handover %d: %v", i, err)
		}
		item := breaklogs.Snapshot{Cluster: "cluster", Namespace: "shop", RootUID: "root", Pod: "api", PodUID: "pod", Container: "app", Slot: "previous", TerminationAt: now.Add(-time.Duration(i+1) * time.Second), CapturedAt: now, From: now.Add(-time.Minute), To: now, Lines: []breaklogs.Line{}}
		item.ID = breaklogs.Identity(item)
		if err := store.CommitBreakLogs([]breaklogs.Snapshot{item}, nil, "job", owner, now); err != nil {
			t.Fatalf("commit after handover %d: %v", i, err)
		}
		if err := store.ReleaseLease(owner); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			keys = provider.keys()
		}
	}
	if after := provider.keys(); strings.Join(after, ",") != strings.Join(keys, ",") {
		t.Fatalf("handovers created keys: %v, then %v", keys, after)
	}
	if state, err := NewCaptureState(provider, scope).BreakLogs(now); err != nil || len(state.Snapshots) != 100 {
		t.Fatalf("the same principal sees %d of 100 snapshots after the handovers: %v", len(state.Snapshots), err)
	}
	// A credential of another principal shares the lease and the rows, but
	// never sees what the previous principal captured; its first commit
	// replaces those rows instead of leaving them behind.
	rotated := scope
	rotated.CredentialID = "rotated"
	store := NewCaptureState(provider, rotated)
	if state, err := store.BreakLogs(now); err != nil || len(state.Snapshots) != 0 {
		t.Fatalf("another principal sees %d snapshots of the previous one: %v", len(state.Snapshots), err)
	}
	if err := store.ClaimLease("rotated-owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := NewCaptureState(provider, scope).ClaimLease("previous-credential", now, time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("the previous credential took the lease a rotated one holds: %v", err)
	}
	if err := store.CommitBreakLogs(nil, nil, "rotated-job", "rotated-owner", now); err != nil {
		t.Fatal(err)
	}
	if replaced := provider.commits[len(provider.commits)-1]; len(replaced.RemovedSnapshots) != 100 {
		t.Fatalf("the new principal's first commit removed %d of the previous principal's 100 snapshots", len(replaced.RemovedSnapshots))
	}
	if state, err := NewCaptureState(provider, scope).BreakLogs(now); err != nil || len(state.Snapshots) != 0 {
		t.Fatalf("the previous principal still sees %d snapshots after the new one committed: %v", len(state.Snapshots), err)
	}
}

// The lease record is written and judged in the store's time; the mirror, read
// by older replicas against their own clocks, stays in local time.
func TestCaptureLeaseRecordKeepsStoreTimeAndMirrorLocalTime(t *testing.T) {
	provider := &clockedProvider{recordingProvider: newRecordingProvider(), offset: -2 * time.Minute}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	now := time.Now().UTC()
	if err := store.ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	record, _, err := store.readLease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if gap := record.Expires.Sub(now.Add(-time.Minute)); gap < -time.Second || gap > time.Second {
		t.Fatalf("record expires %s, want the store's time plus a minute (%s)", record.Expires, now.Add(-time.Minute))
	}
	// On this process's clock the record has expired; on the store's it has not.
	if err := store.CheckCaptureLease("owner"); err != nil {
		t.Fatalf("a lease live in the store's time was judged on the local clock: %v", err)
	}
	if err := store.RenewLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatalf("renewal in the store's time: %v", err)
	}
	mirror, _, err := store.readDocumentLease(t.Context())
	if err != nil || mirror.Expires.Sub(now.Add(leaseMirrorTTL)) < -time.Second {
		t.Fatalf("the mirror expires %s, want local time plus ten minutes: %v", mirror.Expires, err)
	}
}

// A follower whose claim the record refuses never reads the capture-state
// document, which can be megabytes.
func TestCaptureLeaseClaimRefusedByTheRecordSkipsTheDocument(t *testing.T) {
	provider := newRecordingProvider()
	scope := index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"}
	now := time.Now().UTC()
	if err := NewCaptureState(provider, scope).ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	follower := NewCaptureState(provider, scope)
	before := provider.reads[follower.key]
	for range 5 {
		if err := follower.ClaimLease("follower", now, time.Minute); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("follower claim under a live lease: %v", err)
		}
	}
	if got := provider.reads[follower.key] - before; got != 0 {
		t.Fatalf("refused claims read the capture-state document %d times", got)
	}
}

// A mirror removed or replaced from outside is restored at the next renewal,
// not when it would have been due; an older replica's lease found there makes
// the owner stand down.
func TestCaptureLeaseRestoresAMissingMirrorAtTheNextRenewal(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	document, _ := provider.ReadBlob(store.key)
	if swapped, err := provider.cas.CompareAndSwapBlob(store.key, document, nil); err != nil || !swapped {
		t.Fatalf("remove the document: %t %v", swapped, err)
	}
	if err := store.RenewLease("owner", start.Add(20*time.Second), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	held, present, err := store.readDocumentLease(t.Context())
	if err != nil || !present || held.Owner != "owner" || !held.Mirrored {
		t.Fatalf("the mirror after a renewal following its removal: %+v present=%t %v", held, present, err)
	}
	// An older replica claimed the document in between: the owner stands down.
	if err := provider.WriteBlob(store.key, olderReplicaDocument(t, "older-replica", start.Add(5*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := store.RenewLease("owner", start.Add(40*time.Second), 90*time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("renewal with an older replica's lease in the document: %v", err)
	}
}

// blockingCommits holds every break-log commit until released.
type blockingCommits struct {
	*recordingProvider
	entered chan struct{}
	release chan struct{}
}

func (provider *blockingCommits) CommitKubernetesBreakLogs(ctx context.Context, commit storage.KubernetesBreakLogCommit) (int64, error) {
	provider.entered <- struct{}{}
	<-provider.release
	return provider.recordingProvider.CommitKubernetesBreakLogs(ctx, commit)
}

// A read answers from the stored state while a commit is in progress; it
// never waits for the commit.
func TestBreakLogReadDoesNotWaitForACommit(t *testing.T) {
	provider := &blockingCommits{recordingProvider: newRecordingProvider(), entered: make(chan struct{}), release: make(chan struct{})}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	now := time.Now().UTC()
	if err := store.ClaimLease("owner", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	committed := make(chan error, 1)
	go func() { committed <- store.CommitBreakLogs(nil, nil, "job", "owner", now) }()
	waitForEvent(t, provider.entered, "the commit reaching the store")
	read := make(chan error, 1)
	go func() {
		_, err := store.BreakLogsContext(storage.EvidenceReadContext(t.Context()), now)
		read <- err
	}()
	if err := waitForEvent(t, read, "a read while a commit is in progress"); err != nil {
		t.Fatal(err)
	}
	close(provider.release)
	if err := waitForEvent(t, committed, "the commit after its release"); err != nil {
		t.Fatal(err)
	}
}

// waitForEvent receives one value from ch, failing the test only if nothing
// arrives within a hang guard no passing test comes near.
func waitForEvent[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	select {
	case value := <-ch:
		return value
	case <-timer.C:
		t.Fatalf("hang guard reached: %s", what)
		var zero T
		return zero
	}
}

// The upgrade guide's cleanup leaves a live mirror as a lease-only document,
// {"lease":{...}}. The owner keeps it as it is: renewals neither rewrite nor
// lose it.
func TestCaptureLeaseKeepsTheLeaseOnlyDocumentTheCleanupLeaves(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	if err := provider.WriteBlob(store.key, olderReplicaDocument(t, "gone", start.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	document, _ := provider.ReadBlob(store.key)
	cleaned := append(append([]byte(`{"lease":`), documentPart(t, document, "lease")...), '}')
	if err := provider.WriteBlob(store.key, cleaned); err != nil {
		t.Fatal(err)
	}
	writes := provider.writes[store.key]
	for i := 1; i <= 3; i++ {
		if err := store.RenewLease("owner", start.Add(time.Duration(i)*20*time.Second), 90*time.Second); err != nil {
			t.Fatalf("renewal %d over the cleaned document: %v", i, err)
		}
	}
	if after, _ := provider.ReadBlob(store.key); provider.writes[store.key] != writes || !bytes.Equal(after, cleaned) {
		t.Fatalf("renewals rewrote the cleaned document: %d writes, %s", provider.writes[store.key]-writes, after)
	}
}

// versionedProvider is a recording provider whose store tells blob versions.
type versionedProvider struct {
	*recordingProvider
}

func (provider *versionedProvider) BlobVersion(ctx context.Context, name string) (string, bool, error) {
	return provider.recordingProvider.Provider.(storage.BlobVersioner).BlobVersion(ctx, name)
}

// Renewals over an unchanged capture-state document never read it: the
// version probe answers, until the mirror is due.
func TestCaptureLeaseRenewalsSkipAnUnchangedDocument(t *testing.T) {
	provider := &versionedProvider{newRecordingProvider()}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	if err := provider.WriteBlob(store.key, olderReplicaDocument(t, "gone", start.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	before := provider.reads[store.key]
	// Fourteen renewals 20 s apart stay inside the five minutes before the
	// mirror is due.
	for i := 1; i <= 14; i++ {
		if err := store.RenewLease("owner", start.Add(time.Duration(i)*20*time.Second), 90*time.Second); err != nil {
			t.Fatalf("renewal %d: %v", i, err)
		}
	}
	if got := provider.reads[store.key] - before; got != 0 {
		t.Fatalf("renewals read the unchanged document %d times", got)
	}
	// The fifteenth is due: it reads and refreshes the mirror.
	if err := store.RenewLease("owner", start.Add(300*time.Second), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if provider.reads[store.key] == before {
		t.Fatal("the due mirror refresh did not read the document")
	}
}

// With version probes, a document deleted or rewritten from outside is still
// noticed at the next renewal.
func TestCaptureLeaseVersionProbeNoticesOutsideChanges(t *testing.T) {
	provider := &versionedProvider{newRecordingProvider()}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.RenewLease("owner", start.Add(20*time.Second), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	document, _ := provider.ReadBlob(store.key)
	if swapped, err := provider.cas.CompareAndSwapBlob(store.key, document, nil); err != nil || !swapped {
		t.Fatalf("remove the document: %t %v", swapped, err)
	}
	if err := store.RenewLease("owner", start.Add(40*time.Second), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if held, present, err := store.readDocumentLease(t.Context()); err != nil || !present || held.Owner != "owner" || !held.Mirrored {
		t.Fatalf("a deleted mirror was not restored at the next renewal: %+v %t %v", held, present, err)
	}
	if err := provider.WriteBlob(store.key, olderReplicaDocument(t, "older-replica", start.Add(5*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := store.RenewLease("owner", start.Add(60*time.Second), 90*time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("an outside rewrite was not noticed at the next renewal: %v", err)
	}
}

// A store that cannot tell versions reads the document on every renewal, and
// still restores a deleted mirror at the next one.
func TestCaptureLeaseWithoutVersionsReadsTheDocumentEachRenewal(t *testing.T) {
	provider := newRecordingProvider()
	if _, ok := any(provider).(storage.BlobVersioner); ok {
		t.Fatal("the recording provider tells versions")
	}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	start := time.Now().UTC()
	if err := store.ClaimLease("owner", start, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	before := provider.reads[store.key]
	for i := 1; i <= 3; i++ {
		if err := store.RenewLease("owner", start.Add(time.Duration(i)*20*time.Second), 90*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if got := provider.reads[store.key] - before; got != 3 {
		t.Fatalf("%d document reads over 3 renewals without versions, want 3", got)
	}
	document, _ := provider.ReadBlob(store.key)
	if swapped, err := provider.cas.CompareAndSwapBlob(store.key, document, nil); err != nil || !swapped {
		t.Fatal("remove the document", err)
	}
	if err := store.RenewLease("owner", start.Add(80*time.Second), 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if held, present, err := store.readDocumentLease(t.Context()); err != nil || !present || held.Owner != "owner" {
		t.Fatalf("a deleted mirror was not restored without versions: %+v %t %v", held, present, err)
	}
}

// steppedClock is a local clock that reads real time moved by offset, and
// moves on by advance at every read, so a store round trip timed on it can be
// made as slow as a test needs without waiting.
type steppedClock struct {
	mu      sync.Mutex
	offset  time.Duration
	advance time.Duration
}

func (clock *steppedClock) now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.offset += clock.advance
	return time.Now().Add(clock.offset)
}

func (clock *steppedClock) set(offset, advance time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.offset, clock.advance = offset, advance
}

func writeCaptureLease(t *testing.T, provider storage.Provider, key string, lease captureLease) {
	t.Helper()
	raw, err := json.Marshal(lease)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.WriteBlob(key, raw); err != nil {
		t.Fatal(err)
	}
}

// A claim whose store clock answer was too slow to measure the skew by
// judges the record on that answer, not on the local clock: with the store's
// clock two minutes behind, a record another owner holds for another minute
// of store time is live, though on the local clock it ran out a minute ago.
func TestCaptureLeaseSlowClockAnswerJudgesTheRecordOnTheStoresTime(t *testing.T) {
	provider := &clockedProvider{recordingProvider: newRecordingProvider(), offset: -2 * time.Minute}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	clock := &steppedClock{advance: 2 * storage.StoreClockSampleLimit}
	store.localClock = clock.now
	writeCaptureLease(t, provider, store.leaseKey, captureLease{Owner: "holder", Expires: time.Now().Add(-2*time.Minute + time.Minute), Epoch: time.Now().UTC()})
	if err := store.ClaimLease("claimant", time.Now().UTC(), time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("claim of a record live in the store's time: %v, want the lease lost", err)
	}
	record, _, err := store.readLease(t.Context())
	if err != nil || record.Owner != "holder" {
		t.Fatalf("the record holds %q (%v), want the live holder kept", record.Owner, err)
	}
}

// The store clock is measured again at every renewal. A local clock stepped
// back two minutes while this process owns the lease would otherwise make
// each renewal write an expiry the store already considers past, and every
// fenced commit would be refused until a restart.
func TestCaptureLeaseRenewalFollowsALocalClockStep(t *testing.T) {
	provider := &clockedProvider{recordingProvider: newRecordingProvider()}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	clock := &steppedClock{}
	store.localClock = clock.now
	if err := store.ClaimLease("owner", clock.now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	clock.set(-2*time.Minute, 0)
	if err := store.RenewLease("owner", clock.now().UTC(), time.Minute); err != nil {
		t.Fatalf("renewal after the local clock stepped back: %v", err)
	}
	record, _, err := store.readLease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if storeNow := time.Now(); !record.Expires.After(storeNow.Add(30 * time.Second)) {
		t.Fatalf("renewed record expires %s, already within 30 s of the store's time %s", record.Expires, storeNow)
	}
	if err := store.CheckCaptureLease("owner"); err != nil {
		t.Fatalf("the renewed lease is not held on the store's clock: %v", err)
	}
}

// A record expiring further ahead than a capture lease can run is held by no
// one: a claim takes it over, so it cannot keep the cluster from being
// captured until someone edits it.
func TestCaptureLeaseClaimTakesOverARecordExpiringTooFarAhead(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	writeCaptureLease(t, provider, store.leaseKey, captureLease{Owner: "stuck", Expires: time.Now().Add(24 * time.Hour), Epoch: time.Now().UTC()})
	if err := store.ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatalf("claim over a record expiring a day ahead: %v", err)
	}
	if err := store.CheckCaptureLease("owner"); err != nil {
		t.Fatalf("the claimed lease is not held: %v", err)
	}
	writeCaptureLease(t, provider, store.leaseKey, captureLease{Owner: "owner", Expires: time.Now().Add(24 * time.Hour), Epoch: time.Now().UTC()})
	if err := store.CheckCaptureLease("owner"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("a lease expiring a day ahead admits its owner: %v", err)
	}
}

// jumpingClockProvider is a clocked store whose first swap of the lease
// record loses to another owner: while it was in flight the store's clock
// moved on by jump and the other owner renewed the record for a capture term
// from that time.
type jumpingClockProvider struct {
	*recordingProvider
	mu       sync.Mutex
	offset   time.Duration
	jump     time.Duration
	leaseKey string
	lost     bool
}

func (provider *jumpingClockProvider) StoreNow(context.Context) (time.Time, error) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return time.Now().Add(provider.offset), nil
}

func (provider *jumpingClockProvider) CompareAndSwapBlob(key string, expected, replacement []byte) (bool, error) {
	provider.mu.Lock()
	lose := key == provider.leaseKey && !provider.lost
	if lose {
		provider.lost = true
		provider.offset += provider.jump
	}
	offset := provider.offset
	provider.mu.Unlock()
	if !lose {
		return provider.recordingProvider.CompareAndSwapBlob(key, expected, replacement)
	}
	raw, err := json.Marshal(captureLease{Owner: "holder", Expires: time.Now().Add(offset + 90*time.Second), Epoch: time.Now().UTC()})
	if err != nil {
		return false, err
	}
	return false, provider.Provider.WriteBlob(key, raw)
}

// Every claim attempt judges the record on the store's time as it is then.
// An attempt that lost to another owner while the store's clock moved on six
// minutes finds that owner's renewed record live; judged on the time the
// first attempt measured, it would lie beyond a capture term and be taken
// over from its live holder.
func TestCaptureLeaseClaimMeasuresTheStoreTimeAtEveryAttempt(t *testing.T) {
	provider := &jumpingClockProvider{recordingProvider: newRecordingProvider(), jump: 6 * time.Minute}
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	provider.leaseKey = store.leaseKey
	if err := store.ClaimLease("claimant", time.Now().UTC(), time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("claim after losing to a live holder: %v, want the lease lost", err)
	}
	record, _, err := store.readLease(t.Context())
	if err != nil || record.Owner != "holder" {
		t.Fatalf("the record holds %q (%v), want the live holder kept", record.Owner, err)
	}
}

// A renewal for longer than a capture lease may run is refused, as a claim
// is, and leaves the record as it was.
func TestCaptureLeaseRenewalRefusesATermOverTheCap(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	if err := store.ClaimLease("owner", time.Now().UTC(), time.Minute); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := store.readLease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RenewLease("owner", time.Now().UTC(), storage.MaxKubernetesCaptureLeaseTerm+time.Second); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("renewal over the cap: %v, want it refused", err)
	}
	record, _, err := store.readLease(t.Context())
	if err != nil || !record.Expires.Equal(claimed.Expires) {
		t.Fatalf("the refused renewal moved the record to %s (%v), want %s", record.Expires, err, claimed.Expires)
	}
	if err := store.RenewLease("owner", time.Now().UTC(), storage.MaxKubernetesCaptureLeaseTerm); err != nil {
		t.Fatalf("renewal at the cap: %v", err)
	}
}

// Every write of the capture-state document names its org and cluster, so a
// prune of the cluster once it is removed finds the document.
func TestCaptureStateDocumentNamesItsCluster(t *testing.T) {
	provider := newRecordingProvider()
	store := NewCaptureState(provider, index.Scope{OrgID: "default", ClusterID: "cluster", CredentialID: "credential"})
	if err := store.Append([]Change{{ID: "change", Cluster: "cluster", Kind: "Pod", Name: "pod", Type: Created, At: time.Now().UTC().Add(-time.Second)}}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	raw, err := provider.ReadBlob(store.key)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(storage.KubernetesClusterDigest("default", "cluster"))
	if got := documentPart(t, raw, storage.KubernetesCaptureStateClusterField); !bytes.Equal(got, want) {
		t.Fatalf("the committed document names cluster %s, want %s", got, want)
	}
}
