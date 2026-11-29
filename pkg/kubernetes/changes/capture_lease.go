package changes

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The capture lease lives in a small record of its own per cluster, so a
// renewal writes about a hundred bytes. The previous release kept it inside
// the capture-state document; a replica of that release still reads and
// claims it there. For this release, the owner also keeps a copy there (the
// mirror) with a long expiry, renewed well before it ends, so an older
// replica in a rolling update always sees a live lease and never captures
// alongside a newer one.
const (
	leaseMirrorTTL = storage.MaxKubernetesCaptureStateLeaseTerm
	// leaseMirrorRefresh is how much expiry the mirror may have left before
	// a renewal refreshes it.
	leaseMirrorRefresh = 5 * time.Minute
	// leaseMirrorMargin is the expiry left at which an owner whose mirror
	// could not be refreshed gives the lease up rather than let an older
	// replica take it while it still captures.
	leaseMirrorMargin = time.Minute
)

// captureLease is the lease record: {"Owner","Expires","Epoch"}, the shape the
// store's break-log commit checks.
type captureLease struct {
	Owner   string
	Expires time.Time
	Epoch   time.Time `json:",omitzero"`
}

// live reports whether the lease is held at now. A lease expiring further
// ahead than a capture lease can run is held by no one, as the store's
// break-log fence judges it, so a claim takes it over.
func (lease captureLease) live(now time.Time) bool {
	return lease.Owner != "" && lease.Expires.After(now) && storage.KubernetesLeaseExpiryHonored(lease.Expires, now, storage.MaxKubernetesCaptureLeaseTerm)
}

// documentLease is the lease as the capture-state document keeps it. Mirrored
// marks the copy a newer replica keeps; newer replicas do not treat it as a
// holder, while older ones, which do not know the field, do.
type documentLease struct {
	Owner    string    `json:"owner"`
	Expires  time.Time `json:"expires"`
	Epoch    time.Time `json:"epoch,omitempty,omitzero"`
	Mirrored bool      `json:"mirrored,omitempty"`
}

// captureLeaseKey addresses a cluster's capture lease by org and cluster, so a
// renewed or rotated credential takes over the same lease.
func captureLeaseKey(orgID, clusterID string) string {
	return storage.KubernetesCaptureLeasePrefix + storage.KubernetesClusterDigest(orgID, clusterID)
}

func (store *Store) readLease(ctx context.Context) (captureLease, []byte, error) {
	raw, err := storage.ReadBlobContext(ctx, store.provider, store.leaseKey)
	if errors.Is(err, storage.ErrNotFound) {
		raw, err = nil, nil
	}
	if err != nil {
		return captureLease{}, nil, err
	}
	var lease captureLease
	if len(raw) > 0 && (len(raw) > 4096 || json.Unmarshal(raw, &lease) != nil) {
		return captureLease{}, nil, ErrStoreLimit
	}
	return lease, raw, nil
}

func (store *Store) leaseCAS() (storage.BlobCAS, bool) {
	if store == nil || store.provider == nil {
		return nil, false
	}
	cas, ok := store.provider.(storage.BlobCAS)
	return cas, ok
}

// swapLease replaces the lease record read as expected.
func (store *Store) swapLease(ctx context.Context, cas storage.BlobCAS, expected []byte, next captureLease) (bool, error) {
	replacement, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	return storage.CompareAndSwapBlobContext(ctx, cas, store.leaseKey, expected, replacement)
}

func (store *Store) ClaimLease(owner string, now time.Time, ttl time.Duration) error {
	return store.ClaimLeaseContext(context.Background(), owner, now, ttl)
}

// ClaimLeaseContext takes the cluster's capture lease for owner, or keeps it
// when owner already holds it. A fresh claim starts a new epoch; a claim
// fails while another owner holds a live lease, in the record or, written by
// an older replica, in the capture-state document.
func (store *Store) ClaimLeaseContext(ctx context.Context, owner string, now time.Time, ttl time.Duration) error {
	if owner == "" || len(owner) > 128 || ttl <= 0 || ttl > storage.MaxKubernetesCaptureLeaseTerm {
		return ErrInvalidQuery
	}
	if store == nil {
		return ErrStoreLimit
	}
	cas, ok := store.leaseCAS()
	if !ok {
		return ErrLeaseLost
	}
	store.leaseMu.Lock()
	defer store.leaseMu.Unlock()
	// The record is kept in the store's time, measured again before each
	// attempt reads the record: attempts that lose to other writers can run
	// long enough for one measure to go stale.
	started := store.localNow()
	at, err := store.storeNow(ctx, now)
	if err != nil {
		return err
	}
	// The record first: a live record held by another owner refuses the
	// claim without reading the much larger capture-state document.
	current, raw, err := store.readLease(ctx)
	if err != nil {
		return err
	}
	if current.Owner != owner && current.live(at) {
		// A newer replica holds the lease, so an older one cannot.
		store.olderOwnerUntil.Store(0)
		return ErrLeaseLost
	}
	// Read only: an older replica's lease, judged on the local clock it was
	// written on, stops the claim before any write.
	if held, _, err := store.readDocumentLease(ctx); err != nil {
		return err
	} else if held.Owner != owner && !held.Mirrored && held.Expires.After(now) {
		store.olderOwnerUntil.Store(held.Expires.UnixNano())
		return ErrLeaseLost
	}
	store.olderOwnerUntil.Store(0)
	for attempt := 0; attempt < 16; attempt++ {
		if attempt > 0 {
			if at, err = store.storeNow(ctx, now.Add(store.localNow().Sub(started))); err != nil {
				return err
			}
			if current, raw, err = store.readLease(ctx); err != nil {
				return err
			}
			if current.Owner != owner && current.live(at) {
				return ErrLeaseLost
			}
		}
		epoch := time.Now().UTC()
		if current.Owner == owner && current.live(at) {
			epoch = current.Epoch
		}
		swapped, err := store.swapLease(ctx, cas, raw, captureLease{Owner: owner, Expires: at.Add(ttl), Epoch: epoch})
		if err != nil {
			return err
		}
		if !swapped {
			continue
		}
		// The mirror's compare-and-swap is what orders this claim against an
		// older replica's: a claim never stands without it.
		if err := store.writeMirror(ctx, cas, owner, epoch, now); err != nil {
			if releaseErr := store.releaseRecord(context.WithoutCancel(ctx), cas, owner); releaseErr != nil {
				logging.Debugf("kubernetes: capture lease release after a refused claim unavailable")
			}
			return err
		}
		return nil
	}
	return ErrLeaseLost
}

func (store *Store) RenewLease(owner string, now time.Time, ttl time.Duration) error {
	return store.RenewLeaseContext(context.Background(), owner, now, ttl)
}

// RenewLeaseContext extends owner's live lease, and refreshes the mirror when
// it is due. It refuses a term a claim would refuse: one longer than a
// capture lease may run would write an expiry the store's fences do not
// honor.
func (store *Store) RenewLeaseContext(ctx context.Context, owner string, now time.Time, ttl time.Duration) error {
	if ttl <= 0 || ttl > storage.MaxKubernetesCaptureLeaseTerm {
		return ErrInvalidQuery
	}
	if store == nil {
		return ErrStoreLimit
	}
	cas, ok := store.leaseCAS()
	if !ok {
		return ErrLeaseLost
	}
	store.leaseMu.Lock()
	defer store.leaseMu.Unlock()
	// Measured again at every renewal: a local clock stepped while this
	// process owns the lease must not make it write expiries the store
	// already considers past.
	at, err := store.storeNow(ctx, now)
	if err != nil {
		return err
	}
	var held captureLease
	renewed := false
	for attempt := 0; attempt < 16 && !renewed; attempt++ {
		current, raw, err := store.readLease(ctx)
		if err != nil {
			return err
		}
		if current.Owner != owner || !current.Expires.After(at) {
			return ErrLeaseLost
		}
		held = current
		held.Expires = at.Add(ttl)
		if renewed, err = store.swapLease(ctx, cas, raw, held); err != nil {
			return err
		}
	}
	if !renewed {
		return ErrLeaseLost
	}
	// The mirror is checked on every renewal, not only when it is due: a
	// document removed or rewritten from outside is restored at once, so an
	// older replica never finds it without this owner's lease for longer
	// than one renewal. Where the store can tell a blob's version, an
	// unchanged document is not read again: it can be megabytes.
	mirrored, known := store.mirrors[owner]
	due := !known || mirrored.Sub(now) <= leaseMirrorRefresh
	version, versioned := store.documentVersion(ctx)
	if !due && versioned && store.mirrorVersion != "" && version == store.mirrorVersion {
		return nil
	}
	document, present, err := store.readDocumentLease(ctx)
	if err == nil && present && document.Owner == owner && document.Mirrored && document.Expires.Sub(now) > leaseMirrorRefresh {
		store.mirrors = map[string]time.Time{owner: document.Expires}
		// The version was taken before the read, so a write in between
		// moves it and the next renewal reads again.
		store.mirrorVersion = ""
		if versioned {
			store.mirrorVersion = version
		}
		return nil
	}
	if err == nil {
		err = store.writeMirror(ctx, cas, owner, held.Epoch, now)
	}
	if err != nil {
		if errors.Is(err, ErrLeaseLost) || !known || mirrored.Sub(now) <= leaseMirrorMargin {
			return ErrLeaseLost
		}
		logging.Debugf("kubernetes: capture lease mirror refresh unavailable, retrying at the next renewal")
	}
	return nil
}

// storeNow is local, a time on this process's clock, in the store's time, and
// measures how far the store's clock is from this process's again, so a
// local clock stepped while this process owns the lease is followed at the
// next renewal. When the store's answer came too slowly to measure by, that
// answer is the time, as the inventory claim takes it: a measure kept from
// before cannot then make a live lease look expired. A store without a clock
// (memory, file, a wrapper that keeps none) runs in one process, so its time
// is local.
func (store *Store) storeNow(ctx context.Context, local time.Time) (time.Time, error) {
	clock, ok := storage.Unobserved(store.provider).(storage.StoreClock)
	if !ok {
		return store.storeTime(local), nil
	}
	before := store.localNow()
	answer, err := store.skew.Sample(ctx, clock, store.localNow)
	if errors.Is(err, storage.ErrUnsupported) {
		return store.storeTime(local), nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if store.localNow().Sub(before) > storage.StoreClockSampleLimit {
		return answer, nil
	}
	return store.storeTime(local), nil
}

// storeTime is local, a time on this process's clock, in the store's time.
func (store *Store) storeTime(local time.Time) time.Time {
	return local.Add(store.skew.Skew())
}

func (store *Store) ReleaseLease(owner string) error {
	return store.ReleaseLeaseContext(context.Background(), owner)
}

// ReleaseLeaseContext clears owner's lease and its mirror. It never touches
// another holder's lease.
func (store *Store) ReleaseLeaseContext(ctx context.Context, owner string) error {
	if store == nil {
		return ErrStoreLimit
	}
	cas, ok := store.leaseCAS()
	if !ok {
		return nil
	}
	store.leaseMu.Lock()
	defer store.leaseMu.Unlock()
	if err := store.releaseRecord(ctx, cas, owner); err != nil {
		return err
	}
	return store.clearMirror(ctx, cas, owner)
}

// releaseRecord clears the record when it names owner. The record stays, with
// no owner, so a commit always finds a row to lock.
func (store *Store) releaseRecord(ctx context.Context, cas storage.BlobCAS, owner string) error {
	for attempt := 0; attempt < 16; attempt++ {
		current, raw, err := store.readLease(ctx)
		if err != nil {
			return err
		}
		if current.Owner != owner {
			return nil
		}
		swapped, err := store.swapLease(ctx, cas, raw, captureLease{})
		if err != nil || swapped {
			return err
		}
	}
	return ErrStoreLimit
}

func (store *Store) CheckCaptureLease(owner string) error {
	return store.CheckCaptureLeaseContext(context.Background(), owner)
}

// CheckCaptureLeaseContext reports ErrLeaseLost unless owner holds a live
// lease, or, for an empty owner, unless no lease is held.
func (store *Store) CheckCaptureLeaseContext(ctx context.Context, owner string) error {
	if store == nil {
		return ErrStoreLimit
	}
	lease, _, err := store.readLease(ctx)
	if err != nil {
		return err
	}
	return leaseAdmits(lease, owner, store.storeTime(store.localNow().UTC()))
}

// localNow is this process's clock.
func (store *Store) localNow() time.Time {
	if store.localClock != nil {
		return store.localClock()
	}
	return time.Now()
}

// OlderReplicaHoldsLease reports whether, as this process's last claim of the
// lease found, a replica of the previous release holds the cluster's capture
// lease at now (this process's clock). During a rolling update that replica
// still saves the cluster's history itself, so a newer one leaves history to
// it until it lets the lease go. It reads nothing: a replica that does not hold
// the lease claims it every few seconds and keeps the answer current, and an
// answer whose lease has expired by now is no longer a holder.
func (store *Store) OlderReplicaHoldsLease(now time.Time) bool {
	if store == nil {
		return false
	}
	until := store.olderOwnerUntil.Load()
	return until != 0 && now.UnixNano() < until
}

// leaseAdmits is the check every fenced write makes: owner must hold a live
// lease, and an empty owner writes only while no lease is held.
func leaseAdmits(lease captureLease, owner string, now time.Time) error {
	if owner == "" {
		if lease.live(now) {
			return ErrLeaseLost
		}
		return nil
	}
	if lease.Owner != owner || !lease.live(now) {
		return ErrLeaseLost
	}
	return nil
}

// readDocument reads the capture-state document as its top-level keys, so a
// write can change the keys it owns and keep every other one byte for byte.
func (store *Store) readDocument(ctx context.Context) ([]byte, map[string]json.RawMessage, error) {
	raw, err := storage.ReadBlobContext(ctx, store.provider, store.key)
	if errors.Is(err, storage.ErrNotFound) {
		raw, err = nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	document, err := decodeDocument(raw)
	return raw, document, err
}

func decodeDocument(raw []byte) (map[string]json.RawMessage, error) {
	document := map[string]json.RawMessage{}
	if len(raw) == 0 {
		return document, nil
	}
	if len(raw) > maxStoreBytes || json.Unmarshal(raw, &document) != nil {
		return nil, ErrStoreLimit
	}
	return document, nil
}

func (store *Store) readDocumentLease(ctx context.Context) (documentLease, bool, error) {
	_, document, err := store.readDocument(ctx)
	if err != nil {
		return documentLease{}, false, err
	}
	return documentLeaseOf(document)
}

func documentLeaseOf(document map[string]json.RawMessage) (documentLease, bool, error) {
	raw, ok := document["lease"]
	if !ok || string(raw) == "null" {
		return documentLease{}, false, nil
	}
	var lease documentLease
	if json.Unmarshal(raw, &lease) != nil {
		return documentLease{}, false, ErrStoreLimit
	}
	return lease, true, nil
}

// writeMirror sets the document's lease to owner's mirror. It fails with
// ErrLeaseLost when an older replica holds a live lease there.
func (store *Store) writeMirror(ctx context.Context, cas storage.BlobCAS, owner string, epoch, now time.Time) error {
	expires := now.Add(leaseMirrorTTL)
	for attempt := 0; attempt < 16; attempt++ {
		raw, document, err := store.readDocument(ctx)
		if err != nil {
			return err
		}
		held, _, err := documentLeaseOf(document)
		if err != nil {
			return err
		}
		if held.Owner != owner && !held.Mirrored && held.Expires.After(now) {
			return ErrLeaseLost
		}
		mirror, err := json.Marshal(documentLease{Owner: owner, Expires: expires, Epoch: epoch, Mirrored: true})
		if err != nil {
			return err
		}
		document["lease"] = mirror
		store.markCluster(document)
		replacement, err := json.Marshal(document)
		if err != nil {
			return err
		}
		swapped, err := storage.CompareAndSwapBlobContext(ctx, cas, store.key, raw, replacement)
		if err != nil {
			return err
		}
		if swapped {
			// One owner holds the lease at a time, so only its mirror is
			// remembered, with the document version this write gave it.
			store.mirrors = map[string]time.Time{owner: expires}
			store.mirrorVersion, _ = store.documentVersion(ctx)
			return nil
		}
	}
	return ErrStoreLimit
}

// clearMirror removes owner's mirror from the document, so an older replica
// can take over at once after a graceful stop.
func (store *Store) clearMirror(ctx context.Context, cas storage.BlobCAS, owner string) error {
	delete(store.mirrors, owner)
	store.mirrorVersion = ""
	for attempt := 0; attempt < 16; attempt++ {
		raw, document, err := store.readDocument(ctx)
		if err != nil {
			return err
		}
		held, present, err := documentLeaseOf(document)
		if err != nil || !present || held.Owner != owner {
			return err
		}
		delete(document, "lease")
		replacement, err := json.Marshal(document)
		if err != nil {
			return err
		}
		swapped, err := storage.CompareAndSwapBlobContext(ctx, cas, store.key, raw, replacement)
		if err != nil || swapped {
			return err
		}
	}
	return ErrStoreLimit
}

// documentVersion is the capture-state document's version, and false when
// the store cannot tell one (no versioner, a failed probe, no document): the
// caller then reads the document.
func (store *Store) documentVersion(ctx context.Context) (string, bool) {
	versioner := storage.BlobVersionerOf(store.provider)
	if versioner == nil {
		return "", false
	}
	version, found, err := versioner.BlobVersion(ctx, store.key)
	if err != nil || !found || version == "" {
		return "", false
	}
	return version, true
}
