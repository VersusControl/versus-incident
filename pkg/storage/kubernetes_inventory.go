package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"sort"
	"time"
)

// KubernetesInventoryStore keeps the durable copy of each cluster's inventory:
// one head per cluster and one row per object or section. A publish writes
// only the rows that changed, marks removed rows, and moves the head forward
// in one atomic step, so a reader always sees one whole generation. Live pages
// read the generation the inventory worker holds in memory; this store is
// what a restarted process, a follower replica or a reader without a worker
// loads it from.
//
// Memory, file and Postgres implement it. A wrapper that scopes storage by
// org must forward it, prefix LeaseKey the way it prefixes blob names, and
// check the org of every scope it is asked about.
type KubernetesInventoryStore interface {
	// KubernetesInventoryHead returns the cluster's head without its header,
	// and false when nothing was published for the cluster yet.
	KubernetesInventoryHead(ctx context.Context, scope KubernetesInventoryScope) (KubernetesInventoryHead, bool, error)
	// ReadKubernetesInventory reads the head, header and rows in one
	// consistent snapshot. With since > 0 it returns only the rows written
	// after since, removed ones included, when that is still possible;
	// otherwise, and with since <= 0, it returns every present row and sets
	// Full. It returns false when nothing was published for the cluster yet.
	ReadKubernetesInventory(ctx context.Context, scope KubernetesInventoryScope, since int64) (KubernetesInventoryRead, bool, error)
	// PublishKubernetesInventory writes one generation and returns its
	// sequence number. It fails with ErrKubernetesInventoryLeaseLost unless
	// the blob at LeaseKey names Owner with an expiry still ahead, and with
	// ErrKubernetesInventoryBaseMoved unless the head is at BaseSeq (0 for a
	// cluster never published). A failed publish changes nothing.
	PublishKubernetesInventory(ctx context.Context, publish KubernetesInventoryPublish) (int64, error)
}

// StoreClock is a store that tells the time on its own clock. Replicas that
// judge a lease's expiry against it agree on when the lease runs out even when
// their own clocks disagree; the store's fences use the same clock.
type StoreClock interface {
	StoreNow(ctx context.Context) (time.Time, error)
}

// The longest a Kubernetes lease may run from now: the inventory lease and the
// capture lease. A writer claims and renews within its term, so an expiry
// further ahead than the term plus KubernetesLeaseSkewLeeway was not written
// by a writer that keeps it. The store's fences refuse such a lease and a
// claim takes it over, so a record set to a far-future expiry, by hand or by a
// broken writer, cannot keep a cluster from being captured until someone
// edits it.
const (
	MaxKubernetesInventoryLeaseTerm = time.Minute
	MaxKubernetesCaptureLeaseTerm   = 5 * time.Minute
	// MaxKubernetesCaptureStateLeaseTerm is the longest the lease copy in a
	// capture-state document may run from now: the owner's mirror, which
	// outlasts the lease it copies so an older replica never claims it.
	MaxKubernetesCaptureStateLeaseTerm = 10 * time.Minute
	// KubernetesLeaseSkewLeeway covers what is left of the clock difference
	// between the writer and the judge after the writer measured the store's
	// clock.
	KubernetesLeaseSkewLeeway = 30 * time.Second
)

// KubernetesLeaseExpiryHonored reports whether a lease expiring at expires
// lies within term (plus the skew leeway) of now. A lease that does not is
// treated as held by no one.
func KubernetesLeaseExpiryHonored(expires, now time.Time, term time.Duration) bool {
	return !expires.After(now.Add(term + KubernetesLeaseSkewLeeway))
}

// kubernetesInventoryLeaseHolds reports whether the inventory lease in raw
// admits a publish by owner at now.
func kubernetesInventoryLeaseHolds(raw []byte, owner string, now time.Time) bool {
	var lease struct {
		Owner   string
		Expires time.Time
	}
	return json.Unmarshal(raw, &lease) == nil && owner != "" && lease.Owner == owner && lease.Expires.After(now) &&
		KubernetesLeaseExpiryHonored(lease.Expires, now, MaxKubernetesInventoryLeaseTerm)
}

// ErrKubernetesInventoryLeaseLost is a publish by a writer that no longer
// holds the cluster's inventory lease.
var ErrKubernetesInventoryLeaseLost = errors.New("storage: kubernetes inventory lease not held")

// ErrKubernetesInventoryBaseMoved is a publish diffed against a generation
// that is no longer the stored one: the writer reads what changed and diffs
// again.
var ErrKubernetesInventoryBaseMoved = errors.New("storage: kubernetes inventory changed since the base of this publish")

// ErrInvalidKubernetesInventory is a publish the store refuses as malformed.
var ErrInvalidKubernetesInventory = errors.New("storage: invalid kubernetes inventory publish")

// DefaultKubernetesInventoryTombstoneAge is how long a removed row is kept so
// followers can read the removal as a change rather than reading everything.
const DefaultKubernetesInventoryTombstoneAge = 15 * time.Minute

// KubernetesInventoryScope names one cluster's inventory. A credential is not
// part of it: a renewed credential keeps the same rows.
type KubernetesInventoryScope struct {
	OrgID     string
	ClusterID string
}

// KubernetesInventoryRow is one stored object or section. Part, Scope and Key
// identify it; their meaning belongs to the caller. Data nil marks a row
// removed at Seq.
type KubernetesInventoryRow struct {
	Part  int16
	Scope string
	Key   string
	Seq   int64
	Data  []byte
}

// KubernetesInventoryHead is a cluster's publish counter and the generation
// it names. Rows removed at or below PurgedSeq are gone, so a reader whose
// copy is older than PurgedSeq reads everything again.
type KubernetesInventoryHead struct {
	Seq         int64
	Revision    string
	PurgedSeq   int64
	PublishedAt time.Time
	Header      []byte
}

// KubernetesInventoryRead is one consistent read of a cluster's inventory.
type KubernetesInventoryRead struct {
	Head KubernetesInventoryHead
	// Full is set when Rows holds every present row rather than the changes
	// since the requested sequence.
	Full bool
	Rows []KubernetesInventoryRow
}

// KubernetesInventoryPublish is one generation's changes: the rows whose
// bytes changed, a nil-data row for each removed one, and the new header.
type KubernetesInventoryPublish struct {
	Scope    KubernetesInventoryScope
	LeaseKey string
	Owner    string
	BaseSeq  int64
	Revision string
	Header   []byte
	Rows     []KubernetesInventoryRow
	// TombstoneAge is how long removed rows are kept before a later publish
	// purges them. Zero purges, at each publish, the rows removed before the
	// previous one.
	TombstoneAge time.Duration
}

// valid accepts an empty org, the single org of a store that is not scoped
// by org, but never an empty cluster.
func (scope KubernetesInventoryScope) valid() bool {
	return scope.ClusterID != "" && len(scope.OrgID) <= 256 && len(scope.ClusterID) <= 256
}

// kubernetesInventoryName is the file name of a cluster's inventory image.
func kubernetesInventoryName(scope KubernetesInventoryScope) string {
	sum := sha256.Sum256([]byte(scope.OrgID + "\x00" + scope.ClusterID))
	return "kubernetes-inventory/" + hex.EncodeToString(sum[:16])
}

func validKubernetesInventoryPublish(publish KubernetesInventoryPublish) error {
	if !publish.Scope.valid() || publish.LeaseKey == "" || publish.Owner == "" || publish.Revision == "" || publish.Header == nil || publish.BaseSeq < 0 {
		return ErrInvalidKubernetesInventory
	}
	seen := make(map[kubernetesInventoryRowKey]bool, len(publish.Rows))
	for _, row := range publish.Rows {
		key := kubernetesInventoryRowKey{row.Part, row.Scope, row.Key}
		if row.Part < 0 || seen[key] {
			return fmt.Errorf("%w: row %d/%q/%q repeated or out of range", ErrInvalidKubernetesInventory, row.Part, row.Scope, row.Key)
		}
		seen[key] = true
	}
	return nil
}

type kubernetesInventoryRowKey struct {
	Part  int16
	Scope string
	Key   string
}

// kubernetesInventoryImage is one cluster's whole stored inventory, the form
// the memory and file stores keep. MarkSeq and MarkAt remember the head at the
// last purge, so the next purge removes only rows removed before it.
type kubernetesInventoryImage struct {
	// scope is the cluster the image was published for, kept so the file
	// store can tell whose image a file holds.
	scope   KubernetesInventoryScope
	Head    KubernetesInventoryHead
	MarkSeq int64
	MarkAt  time.Time
	rows    map[kubernetesInventoryRowKey]KubernetesInventoryRow
}

// kubernetesInventoryImageFile is the image as the file store writes it. A
// row's data is kept as raw JSON when it is JSON, which every Kubernetes row
// is, so the file is not inflated by base64; other bytes are kept encoded.
type kubernetesInventoryImageFile struct {
	OrgID     string `json:",omitempty"`
	ClusterID string `json:",omitempty"`
	Head      KubernetesInventoryHead
	MarkSeq   int64
	MarkAt    time.Time
	Rows      []kubernetesInventoryFileRow
}

type kubernetesInventoryFileRow struct {
	Part    int16
	Scope   string
	Key     string
	Seq     int64
	Removed bool            `json:",omitempty"`
	JSON    json.RawMessage `json:",omitempty"`
	Bytes   []byte          `json:",omitempty"`
}

func (image *kubernetesInventoryImage) MarshalJSON() ([]byte, error) {
	file := kubernetesInventoryImageFile{OrgID: image.scope.OrgID, ClusterID: image.scope.ClusterID, Head: image.Head, MarkSeq: image.MarkSeq, MarkAt: image.MarkAt}
	for _, row := range image.sortedRows(0) {
		stored := kubernetesInventoryFileRow{Part: row.Part, Scope: row.Scope, Key: row.Key, Seq: row.Seq, Removed: row.Data == nil}
		switch {
		case row.Data == nil:
		case rawJSONRoundTrips(row.Data):
			stored.JSON = row.Data
		default:
			stored.Bytes = row.Data
		}
		file.Rows = append(file.Rows, stored)
	}
	return json.Marshal(file)
}

// rawJSONRoundTrips reports whether data, written as raw JSON inside the
// image, reads back byte for byte. The encoder compacts raw JSON, so data with
// spaces or other non-canonical forms is kept encoded instead.
func rawJSONRoundTrips(data []byte) bool {
	if len(data) == 0 || !json.Valid(data) {
		return false
	}
	written, err := json.Marshal(json.RawMessage(data))
	return err == nil && bytes.Equal(written, data)
}

func (image *kubernetesInventoryImage) UnmarshalJSON(raw []byte) error {
	var file kubernetesInventoryImageFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return err
	}
	image.scope = KubernetesInventoryScope{OrgID: file.OrgID, ClusterID: file.ClusterID}
	image.Head, image.MarkSeq, image.MarkAt = file.Head, file.MarkSeq, file.MarkAt
	image.rows = make(map[kubernetesInventoryRowKey]KubernetesInventoryRow, len(file.Rows))
	for _, stored := range file.Rows {
		row := KubernetesInventoryRow{Part: stored.Part, Scope: stored.Scope, Key: stored.Key, Seq: stored.Seq}
		switch {
		case stored.Removed:
		case stored.JSON != nil:
			row.Data = []byte(stored.JSON)
		case stored.Bytes != nil:
			row.Data = stored.Bytes
		default:
			row.Data = []byte{}
		}
		image.rows[kubernetesInventoryRowKey{row.Part, row.Scope, row.Key}] = row
	}
	return nil
}

// sortedRows returns copies of the rows written after since, in key order.
func (image *kubernetesInventoryImage) sortedRows(since int64) []KubernetesInventoryRow {
	rows := make([]KubernetesInventoryRow, 0, len(image.rows))
	for _, row := range image.rows {
		if row.Seq > since {
			rows = append(rows, row)
		}
	}
	sortKubernetesInventoryRows(rows)
	return rows
}

func sortKubernetesInventoryRows(rows []KubernetesInventoryRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Part != rows[j].Part {
			return rows[i].Part < rows[j].Part
		}
		if rows[i].Scope != rows[j].Scope {
			return rows[i].Scope < rows[j].Scope
		}
		return rows[i].Key < rows[j].Key
	})
}

// read answers ReadKubernetesInventory from a whole image.
func (image *kubernetesInventoryImage) read(since int64) KubernetesInventoryRead {
	head := image.Head
	head.Header = append([]byte(nil), head.Header...)
	result := KubernetesInventoryRead{Head: head}
	if since <= 0 || since > head.Seq || since < head.PurgedSeq {
		result.Full = true
		for _, row := range image.sortedRows(0) {
			if row.Data != nil {
				row.Data = append([]byte{}, row.Data...)
				result.Rows = append(result.Rows, row)
			}
		}
		return result
	}
	for _, row := range image.sortedRows(since) {
		if row.Data != nil {
			row.Data = append([]byte{}, row.Data...)
		}
		result.Rows = append(result.Rows, row)
	}
	return result
}

// apply publishes onto image. The caller has checked the lease and holds the
// image exclusively; the image is unchanged when apply fails.
func (image *kubernetesInventoryImage) apply(publish KubernetesInventoryPublish, now time.Time) (int64, error) {
	if image.Head.Seq != publish.BaseSeq {
		return 0, ErrKubernetesInventoryBaseMoved
	}
	if image.rows == nil {
		image.rows = map[kubernetesInventoryRowKey]KubernetesInventoryRow{}
	}
	image.scope = publish.Scope
	seq := publish.BaseSeq + 1
	for _, row := range publish.Rows {
		row.Seq = seq
		if row.Data != nil {
			row.Data = append([]byte{}, row.Data...)
		}
		image.rows[kubernetesInventoryRowKey{row.Part, row.Scope, row.Key}] = row
	}
	if image.MarkAt.IsZero() {
		image.MarkSeq, image.MarkAt = publish.BaseSeq, now
	} else if now.Sub(image.MarkAt) >= publish.TombstoneAge {
		for key, row := range image.rows {
			if row.Data == nil && row.Seq <= image.MarkSeq {
				delete(image.rows, key)
			}
		}
		image.Head.PurgedSeq = max(image.Head.PurgedSeq, image.MarkSeq)
		image.MarkSeq, image.MarkAt = publish.BaseSeq, now
	}
	image.Head.Seq, image.Head.Revision, image.Head.PublishedAt = seq, publish.Revision, now.UTC()
	image.Head.Header = append([]byte(nil), publish.Header...)
	return seq, nil
}

// clone copies image so a failed publish can be discarded.
func (image *kubernetesInventoryImage) clone() *kubernetesInventoryImage {
	copied := &kubernetesInventoryImage{scope: image.scope, Head: image.Head, MarkSeq: image.MarkSeq, MarkAt: image.MarkAt, rows: make(map[kubernetesInventoryRowKey]KubernetesInventoryRow, len(image.rows))}
	for key, row := range image.rows {
		copied.rows[key] = row
	}
	return copied
}

func (m *memoryProvider) KubernetesInventoryHead(ctx context.Context, scope KubernetesInventoryScope) (KubernetesInventoryHead, bool, error) {
	if err := ctx.Err(); err != nil {
		return KubernetesInventoryHead{}, false, err
	}
	if !scope.valid() {
		return KubernetesInventoryHead{}, false, ErrInvalidKubernetesInventory
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	image := m.inventories[scope]
	if image == nil {
		return KubernetesInventoryHead{}, false, nil
	}
	head := image.Head
	head.Header = nil
	return head, true, nil
}

func (m *memoryProvider) ReadKubernetesInventory(ctx context.Context, scope KubernetesInventoryScope, since int64) (KubernetesInventoryRead, bool, error) {
	if err := ctx.Err(); err != nil {
		return KubernetesInventoryRead{}, false, err
	}
	if !scope.valid() {
		return KubernetesInventoryRead{}, false, ErrInvalidKubernetesInventory
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	image := m.inventories[scope]
	if image == nil {
		return KubernetesInventoryRead{}, false, nil
	}
	return image.read(since), true, nil
}

func (m *memoryProvider) PublishKubernetesInventory(ctx context.Context, publish KubernetesInventoryPublish) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := validKubernetesInventoryPublish(publish); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !kubernetesInventoryLeaseHolds(m.blobs[publish.LeaseKey], publish.Owner, time.Now()) {
		return 0, ErrKubernetesInventoryLeaseLost
	}
	image := m.inventories[publish.Scope]
	if image == nil {
		image = &kubernetesInventoryImage{}
	}
	// The stored image is replaced, never changed in place: a reader's copy
	// of an earlier read stays as it was.
	next := image.clone()
	seq, err := next.apply(publish, time.Now())
	if err != nil {
		return 0, err
	}
	if m.inventories == nil {
		m.inventories = map[KubernetesInventoryScope]*kubernetesInventoryImage{}
	}
	m.inventories[publish.Scope] = next
	return seq, nil
}

// kubernetesInventoryHeadName is the file of a cluster's head: a few hundred
// bytes, so the check a worker makes every second never reads the image.
func kubernetesInventoryHeadName(scope KubernetesInventoryScope) string {
	return kubernetesInventoryName(scope) + ".head"
}

// readKubernetesInventoryImage loads a cluster's image file, or nil when the
// cluster was never published.
func (p *fileProvider) readKubernetesInventoryImage(scope KubernetesInventoryScope) (*kubernetesInventoryImage, error) {
	p.inventoryImageReads.Add(1)
	rel, err := p.blobRel(kubernetesInventoryName(scope))
	if err != nil {
		return nil, err
	}
	raw, err := p.readBlobRel(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("storage: read kubernetes inventory: %w", blobError(kubernetesInventoryName(scope), err))
	}
	image := &kubernetesInventoryImage{}
	if err := json.Unmarshal(raw, image); err != nil {
		return nil, fmt.Errorf("%w: stored image unreadable", ErrInvalidKubernetesInventory)
	}
	return image, nil
}

// KubernetesInventoryHead reads the head file only. A publish renames the
// image into place before the head, so the head is never ahead of the image;
// after a crash between the two it is behind until the next publish, which
// reads the image and is told the base moved if it diffed against the head.
// An image without a head file yet answers from the image.
func (p *fileProvider) KubernetesInventoryHead(ctx context.Context, scope KubernetesInventoryScope) (KubernetesInventoryHead, bool, error) {
	if err := ctx.Err(); err != nil {
		return KubernetesInventoryHead{}, false, err
	}
	if !scope.valid() {
		return KubernetesInventoryHead{}, false, ErrInvalidKubernetesInventory
	}
	rel, err := p.blobRel(kubernetesInventoryHeadName(scope))
	if err != nil {
		return KubernetesInventoryHead{}, false, err
	}
	raw, err := p.readBlobRel(rel)
	if errors.Is(err, os.ErrNotExist) {
		image, err := p.readKubernetesInventoryImage(scope)
		if err != nil || image == nil {
			return KubernetesInventoryHead{}, false, err
		}
		head := image.Head
		head.Header = nil
		return head, true, nil
	}
	if err != nil {
		return KubernetesInventoryHead{}, false, fmt.Errorf("storage: read kubernetes inventory head: %w", blobError(kubernetesInventoryHeadName(scope), err))
	}
	var head KubernetesInventoryHead
	if err := json.Unmarshal(raw, &head); err != nil {
		return KubernetesInventoryHead{}, false, fmt.Errorf("%w: stored head unreadable", ErrInvalidKubernetesInventory)
	}
	head.Header = nil
	return head, true, nil
}

func (p *fileProvider) ReadKubernetesInventory(ctx context.Context, scope KubernetesInventoryScope, since int64) (KubernetesInventoryRead, bool, error) {
	if err := ctx.Err(); err != nil {
		return KubernetesInventoryRead{}, false, err
	}
	if !scope.valid() {
		return KubernetesInventoryRead{}, false, ErrInvalidKubernetesInventory
	}
	// The image is replaced by a rename, so a read without the lock sees one
	// whole publish.
	image, err := p.readKubernetesInventoryImage(scope)
	if err != nil || image == nil {
		return KubernetesInventoryRead{}, false, err
	}
	return image.read(since), true, nil
}

// PublishKubernetesInventory rewrites the cluster's image file while holding
// the lease blob's lock, the lock a compare-and-swap of the lease takes, so a
// takeover cannot land between the lease check and the rename that commits.
func (p *fileProvider) PublishKubernetesInventory(ctx context.Context, publish KubernetesInventoryPublish) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := validKubernetesInventoryPublish(publish); err != nil {
		return 0, err
	}
	leasePath, err := p.blobPath(publish.LeaseKey)
	if err != nil {
		return 0, err
	}
	imagePath, err := p.blobPath(kubernetesInventoryName(publish.Scope))
	if err != nil {
		return 0, err
	}
	shard := func(path string) uint32 {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(path))
		return hash.Sum32() % fileBlobLockShardCount
	}
	// Shard locks are taken in index order, as a guarded evidence save takes
	// them, so two writers needing the same pair never wait in a cycle.
	a, b := shard(leasePath), shard(imagePath)
	if a > b {
		a, b = b, a
	}
	fileBlobLocks[a].Lock()
	defer fileBlobLocks[a].Unlock()
	if a != b {
		fileBlobLocks[b].Lock()
		defer fileBlobLocks[b].Unlock()
	}
	lease, err := p.ReadBlob(publish.LeaseKey)
	if err != nil {
		return 0, err
	}
	if !kubernetesInventoryLeaseHolds(lease, publish.Owner, time.Now()) {
		return 0, ErrKubernetesInventoryLeaseLost
	}
	image, err := p.readKubernetesInventoryImage(publish.Scope)
	if err != nil {
		return 0, err
	}
	if image == nil {
		image = &kubernetesInventoryImage{}
	}
	seq, err := image.apply(publish, time.Now())
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(image)
	if err != nil {
		return 0, err
	}
	rel, err := p.blobRel(kubernetesInventoryName(publish.Scope))
	if err != nil {
		return 0, err
	}
	if err := p.writeBlobRel(rel, raw, 0o600); err != nil {
		return 0, fmt.Errorf("storage: write kubernetes inventory: %w", blobError(kubernetesInventoryName(publish.Scope), err))
	}
	// The image rename above is the commit; the head follows it, so it is
	// never ahead of the image.
	head := image.Head
	head.Header = nil
	headRaw, err := json.Marshal(head)
	if err != nil {
		return 0, err
	}
	headRel, err := p.blobRel(kubernetesInventoryHeadName(publish.Scope))
	if err != nil {
		return 0, err
	}
	if err := p.writeBlobRel(headRel, headRaw, 0o600); err != nil {
		return 0, fmt.Errorf("storage: write kubernetes inventory head: %w", blobError(kubernetesInventoryHeadName(publish.Scope), err))
	}
	return seq, nil
}
