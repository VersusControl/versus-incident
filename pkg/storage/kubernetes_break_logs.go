package storage

import (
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

// KubernetesBreakLogStore keeps each cluster's break-log state as rows: one
// per saved log snapshot and one per small record (a coverage gap, a
// completed job, a break manifest, a pod the capture saw), with a head that
// counts commits. A commit writes only the rows that changed, so a capture
// that changes a few records no longer rewrites the whole state.
//
// What the rows mean belongs to the caller. The store keeps them, fences
// every commit with the capture lease, and moves the head on by one per
// commit, so a writer that read the state at one head never overwrites a
// newer one.
//
// Memory, file and Postgres implement it. A wrapper that scopes storage by
// org must forward it, prefix LeaseKey the way it prefixes blob names, and
// check the org of every scope it is asked about.
type KubernetesBreakLogStore interface {
	// KubernetesBreakLogHead returns the cluster's commit counter, and false
	// when nothing was committed for the cluster yet.
	KubernetesBreakLogHead(ctx context.Context, scope KubernetesBreakLogScope) (int64, bool, error)
	// ReadKubernetesBreakLogs reads the head, header and every row in one
	// consistent snapshot, and false when nothing was committed yet.
	ReadKubernetesBreakLogs(ctx context.Context, scope KubernetesBreakLogScope) (KubernetesBreakLogRead, bool, error)
	// CommitKubernetesBreakLogs applies one commit and returns the new head.
	// It fails with ErrKubernetesBreakLogLeaseLost unless the lease at
	// LeaseKey admits Owner, and with ErrKubernetesBreakLogBaseMoved unless
	// the head is at BaseSeq (0 for a cluster never committed). A failed
	// commit changes nothing.
	CommitKubernetesBreakLogs(ctx context.Context, commit KubernetesBreakLogCommit) (int64, error)
}

// ErrKubernetesBreakLogLeaseLost is a commit by a writer the capture lease no
// longer admits.
var ErrKubernetesBreakLogLeaseLost = errors.New("storage: kubernetes capture lease not held")

// ErrKubernetesBreakLogBaseMoved is a commit computed from a state that is no
// longer the stored one: the writer reads again and recomputes.
var ErrKubernetesBreakLogBaseMoved = errors.New("storage: kubernetes break logs changed since the base of this commit")

// ErrInvalidKubernetesBreakLogs is a commit or scope the store refuses as
// malformed.
var ErrInvalidKubernetesBreakLogs = errors.New("storage: invalid kubernetes break logs")

// KubernetesBreakLogScope names one cluster's break logs. A credential is not
// part of it: a renewed or rotated credential writes the same rows, never new
// ones beside them.
type KubernetesBreakLogScope struct {
	OrgID     string
	ClusterID string
}

// KubernetesBreakLogSnapshot is one saved log snapshot. Namespace, RootUID
// and CapturedAt are stored as columns, so the rows can be found by workload
// and time.
type KubernetesBreakLogSnapshot struct {
	ID         string
	Namespace  string
	RootUID    string
	CapturedAt time.Time
	Data       []byte
}

// KubernetesBreakLogRecordKey identifies a record: its kind and its key
// within that kind.
type KubernetesBreakLogRecordKey struct {
	Kind int16
	Key  string
}

// KubernetesBreakLogRecord is one small record. ExpiresAt is when its owner
// drops it; zero means it does not expire on its own.
type KubernetesBreakLogRecord struct {
	Kind      int16
	Key       string
	ExpiresAt time.Time
	Data      []byte
}

// KubernetesBreakLogRead is one consistent read of a cluster's break logs.
type KubernetesBreakLogRead struct {
	Seq       int64
	Header    []byte
	Snapshots []KubernetesBreakLogSnapshot
	Records   []KubernetesBreakLogRecord
}

// KubernetesBreakLogCommit is one commit: the rows to write, the rows to
// remove, and the new header.
type KubernetesBreakLogCommit struct {
	Scope KubernetesBreakLogScope
	// LeaseKey is the capture lease blob. With Owner set, the lease must
	// name Owner, be unexpired and, when Epoch is set, carry that epoch.
	// With Owner empty, no lease may be held: the blob is missing, released
	// or expired. Expiry is judged on the store's clock: the database's for
	// Postgres, this process's for memory and file.
	LeaseKey         string
	Owner            string
	Epoch            time.Time
	BaseSeq          int64
	Header           []byte
	Snapshots        []KubernetesBreakLogSnapshot
	Records          []KubernetesBreakLogRecord
	RemovedSnapshots []string
	RemovedRecords   []KubernetesBreakLogRecordKey
	// SnapshotsBefore and RecordsExpiredBefore, when set, also remove the
	// cluster's snapshots captured before the one and records that expired
	// before the other. The owner removes old rows itself; these catch rows
	// a crashed owner left.
	SnapshotsBefore      time.Time
	RecordsExpiredBefore time.Time
}

// captureLeaseHolds reports whether the capture lease in raw admits a commit
// by owner at now. The lease is the record the capture writes:
// {"Owner","Expires","Epoch"}. A lease expiring further ahead than a capture
// lease can run is held by no one.
func captureLeaseHolds(raw []byte, owner string, epoch, now time.Time) bool {
	var lease struct {
		Owner   string
		Expires time.Time
		Epoch   time.Time
	}
	if len(raw) > 0 && json.Unmarshal(raw, &lease) != nil {
		return false
	}
	live := lease.Owner != "" && lease.Expires.After(now) && KubernetesLeaseExpiryHonored(lease.Expires, now, MaxKubernetesCaptureLeaseTerm)
	if owner == "" {
		return !live
	}
	return live && lease.Owner == owner && (epoch.IsZero() || lease.Epoch.Equal(epoch))
}

func (scope KubernetesBreakLogScope) valid() bool {
	return scope.ClusterID != "" && len(scope.OrgID) <= 256 && len(scope.ClusterID) <= 256
}

func validKubernetesBreakLogCommit(commit KubernetesBreakLogCommit) error {
	if !commit.Scope.valid() || commit.LeaseKey == "" || len(commit.Owner) > 256 || commit.Header == nil || commit.BaseSeq < 0 {
		return ErrInvalidKubernetesBreakLogs
	}
	snapshots := make(map[string]bool, len(commit.Snapshots)+len(commit.RemovedSnapshots))
	for _, snapshot := range commit.Snapshots {
		if snapshot.ID == "" || snapshot.Data == nil || snapshot.CapturedAt.IsZero() || snapshots[snapshot.ID] {
			return fmt.Errorf("%w: snapshot %q empty or repeated", ErrInvalidKubernetesBreakLogs, snapshot.ID)
		}
		snapshots[snapshot.ID] = true
	}
	for _, id := range commit.RemovedSnapshots {
		if id == "" || snapshots[id] {
			return fmt.Errorf("%w: snapshot %q both written and removed", ErrInvalidKubernetesBreakLogs, id)
		}
		snapshots[id] = true
	}
	records := make(map[KubernetesBreakLogRecordKey]bool, len(commit.Records)+len(commit.RemovedRecords))
	for _, record := range commit.Records {
		key := KubernetesBreakLogRecordKey{record.Kind, record.Key}
		if record.Kind <= 0 || record.Key == "" || record.Data == nil || records[key] {
			return fmt.Errorf("%w: record %d/%q empty or repeated", ErrInvalidKubernetesBreakLogs, record.Kind, record.Key)
		}
		records[key] = true
	}
	for _, key := range commit.RemovedRecords {
		if key.Kind <= 0 || key.Key == "" || records[key] {
			return fmt.Errorf("%w: record %d/%q both written and removed", ErrInvalidKubernetesBreakLogs, key.Kind, key.Key)
		}
		records[key] = true
	}
	return nil
}

// kubernetesBreakLogImage is one cluster's whole stored break-log state, the
// form the memory and file stores keep.
type kubernetesBreakLogImage struct {
	// scope is the cluster the image was committed for, kept so the file
	// store can tell whose image a file holds.
	scope     KubernetesBreakLogScope
	Seq       int64
	UpdatedAt time.Time
	Header    []byte
	snapshots map[string]KubernetesBreakLogSnapshot
	records   map[KubernetesBreakLogRecordKey]KubernetesBreakLogRecord
}

// kubernetesBreakLogImageFile is the image as the file store writes it. Row
// data that is JSON is kept as raw JSON, so the file is not inflated by
// base64.
type kubernetesBreakLogImageFile struct {
	OrgID     string `json:",omitempty"`
	ClusterID string `json:",omitempty"`
	Seq       int64
	UpdatedAt time.Time
	Header    json.RawMessage `json:",omitempty"`
	Snapshots []kubernetesBreakLogFileRow
	Records   []kubernetesBreakLogFileRow
}

type kubernetesBreakLogFileRow struct {
	Kind       int16           `json:",omitempty"`
	Key        string          `json:",omitempty"`
	ID         string          `json:",omitempty"`
	Namespace  string          `json:",omitempty"`
	RootUID    string          `json:",omitempty"`
	CapturedAt time.Time       `json:",omitzero"`
	ExpiresAt  time.Time       `json:",omitzero"`
	JSON       json.RawMessage `json:",omitempty"`
	Bytes      []byte          `json:",omitempty"`
}

func kubernetesBreakLogFileData(data []byte) (json.RawMessage, []byte) {
	if rawJSONRoundTrips(data) {
		return data, nil
	}
	return nil, data
}

func kubernetesBreakLogFromFile(row kubernetesBreakLogFileRow) []byte {
	switch {
	case row.JSON != nil:
		return []byte(row.JSON)
	case row.Bytes != nil:
		return row.Bytes
	default:
		return []byte{}
	}
}

func (image *kubernetesBreakLogImage) MarshalJSON() ([]byte, error) {
	file := kubernetesBreakLogImageFile{OrgID: image.scope.OrgID, ClusterID: image.scope.ClusterID, Seq: image.Seq, UpdatedAt: image.UpdatedAt}
	if rawJSONRoundTrips(image.Header) {
		file.Header = image.Header
	}
	read := image.read()
	for _, snapshot := range read.Snapshots {
		row := kubernetesBreakLogFileRow{ID: snapshot.ID, Namespace: snapshot.Namespace, RootUID: snapshot.RootUID, CapturedAt: snapshot.CapturedAt}
		row.JSON, row.Bytes = kubernetesBreakLogFileData(snapshot.Data)
		file.Snapshots = append(file.Snapshots, row)
	}
	for _, record := range read.Records {
		row := kubernetesBreakLogFileRow{Kind: record.Kind, Key: record.Key, ExpiresAt: record.ExpiresAt}
		row.JSON, row.Bytes = kubernetesBreakLogFileData(record.Data)
		file.Records = append(file.Records, row)
	}
	return json.Marshal(file)
}

func (image *kubernetesBreakLogImage) UnmarshalJSON(raw []byte) error {
	var file kubernetesBreakLogImageFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return err
	}
	image.scope = KubernetesBreakLogScope{OrgID: file.OrgID, ClusterID: file.ClusterID}
	image.Seq, image.UpdatedAt = file.Seq, file.UpdatedAt
	image.Header = []byte("{}")
	if file.Header != nil {
		image.Header = []byte(file.Header)
	}
	image.snapshots = make(map[string]KubernetesBreakLogSnapshot, len(file.Snapshots))
	for _, row := range file.Snapshots {
		image.snapshots[row.ID] = KubernetesBreakLogSnapshot{ID: row.ID, Namespace: row.Namespace, RootUID: row.RootUID, CapturedAt: row.CapturedAt, Data: kubernetesBreakLogFromFile(row)}
	}
	image.records = make(map[KubernetesBreakLogRecordKey]KubernetesBreakLogRecord, len(file.Records))
	for _, row := range file.Records {
		image.records[KubernetesBreakLogRecordKey{row.Kind, row.Key}] = KubernetesBreakLogRecord{Kind: row.Kind, Key: row.Key, ExpiresAt: row.ExpiresAt, Data: kubernetesBreakLogFromFile(row)}
	}
	return nil
}

// read copies the whole image, rows in key order.
func (image *kubernetesBreakLogImage) read() KubernetesBreakLogRead {
	result := KubernetesBreakLogRead{Seq: image.Seq, Header: append([]byte(nil), image.Header...)}
	for _, snapshot := range image.snapshots {
		snapshot.Data = append([]byte{}, snapshot.Data...)
		result.Snapshots = append(result.Snapshots, snapshot)
	}
	for _, record := range image.records {
		record.Data = append([]byte{}, record.Data...)
		result.Records = append(result.Records, record)
	}
	sortKubernetesBreakLogRead(&result)
	return result
}

func sortKubernetesBreakLogRead(read *KubernetesBreakLogRead) {
	sort.Slice(read.Snapshots, func(i, j int) bool { return read.Snapshots[i].ID < read.Snapshots[j].ID })
	sort.Slice(read.Records, func(i, j int) bool {
		if read.Records[i].Kind != read.Records[j].Kind {
			return read.Records[i].Kind < read.Records[j].Kind
		}
		return read.Records[i].Key < read.Records[j].Key
	})
}

// apply commits onto a copy of image and returns the copy. The caller has
// checked the lease and holds the image exclusively.
func (image *kubernetesBreakLogImage) apply(commit KubernetesBreakLogCommit, now time.Time) (*kubernetesBreakLogImage, error) {
	if image.Seq != commit.BaseSeq {
		return nil, ErrKubernetesBreakLogBaseMoved
	}
	next := &kubernetesBreakLogImage{scope: commit.Scope, Seq: commit.BaseSeq + 1, UpdatedAt: now.UTC(), Header: append([]byte(nil), commit.Header...),
		snapshots: make(map[string]KubernetesBreakLogSnapshot, len(image.snapshots)+len(commit.Snapshots)),
		records:   make(map[KubernetesBreakLogRecordKey]KubernetesBreakLogRecord, len(image.records)+len(commit.Records))}
	for id, snapshot := range image.snapshots {
		next.snapshots[id] = snapshot
	}
	for key, record := range image.records {
		next.records[key] = record
	}
	for _, id := range commit.RemovedSnapshots {
		delete(next.snapshots, id)
	}
	for _, key := range commit.RemovedRecords {
		delete(next.records, key)
	}
	for _, snapshot := range commit.Snapshots {
		snapshot.Data = append([]byte{}, snapshot.Data...)
		snapshot.CapturedAt = snapshot.CapturedAt.UTC()
		next.snapshots[snapshot.ID] = snapshot
	}
	for _, record := range commit.Records {
		record.Data = append([]byte{}, record.Data...)
		record.ExpiresAt = record.ExpiresAt.UTC()
		next.records[KubernetesBreakLogRecordKey{record.Kind, record.Key}] = record
	}
	if !commit.SnapshotsBefore.IsZero() {
		for id, snapshot := range next.snapshots {
			if snapshot.CapturedAt.Before(commit.SnapshotsBefore) {
				delete(next.snapshots, id)
			}
		}
	}
	if !commit.RecordsExpiredBefore.IsZero() {
		for key, record := range next.records {
			if !record.ExpiresAt.IsZero() && record.ExpiresAt.Before(commit.RecordsExpiredBefore) {
				delete(next.records, key)
			}
		}
	}
	return next, nil
}

func (m *memoryProvider) KubernetesBreakLogHead(ctx context.Context, scope KubernetesBreakLogScope) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if !scope.valid() {
		return 0, false, ErrInvalidKubernetesBreakLogs
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	image := m.breakLogs[scope]
	if image == nil {
		return 0, false, nil
	}
	return image.Seq, true, nil
}

func (m *memoryProvider) ReadKubernetesBreakLogs(ctx context.Context, scope KubernetesBreakLogScope) (KubernetesBreakLogRead, bool, error) {
	if err := ctx.Err(); err != nil {
		return KubernetesBreakLogRead{}, false, err
	}
	if !scope.valid() {
		return KubernetesBreakLogRead{}, false, ErrInvalidKubernetesBreakLogs
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	image := m.breakLogs[scope]
	if image == nil {
		return KubernetesBreakLogRead{}, false, nil
	}
	return image.read(), true, nil
}

// CommitKubernetesBreakLogs checks the lease and applies the commit under the
// lock the lease blob is written under, so a takeover cannot land between
// the two.
func (m *memoryProvider) CommitKubernetesBreakLogs(ctx context.Context, commit KubernetesBreakLogCommit) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := validKubernetesBreakLogCommit(commit); err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !captureLeaseHolds(m.blobs[commit.LeaseKey], commit.Owner, commit.Epoch, time.Now()) {
		return 0, ErrKubernetesBreakLogLeaseLost
	}
	image := m.breakLogs[commit.Scope]
	if image == nil {
		image = &kubernetesBreakLogImage{}
	}
	next, err := image.apply(commit, time.Now())
	if err != nil {
		return 0, err
	}
	if m.breakLogs == nil {
		m.breakLogs = map[KubernetesBreakLogScope]*kubernetesBreakLogImage{}
	}
	m.breakLogs[commit.Scope] = next
	return next.Seq, nil
}

// kubernetesBreakLogName is the file name of a cluster's break-log image.
func kubernetesBreakLogName(scope KubernetesBreakLogScope) string {
	sum := sha256.Sum256([]byte(scope.OrgID + "\x00" + scope.ClusterID))
	return "kubernetes-break-logs/" + hex.EncodeToString(sum[:16])
}

// kubernetesBreakLogHeadName holds the head alone, so the check a capture
// makes every second never reads the image.
func kubernetesBreakLogHeadName(scope KubernetesBreakLogScope) string {
	return kubernetesBreakLogName(scope) + ".head"
}

func (p *fileProvider) readKubernetesBreakLogImage(scope KubernetesBreakLogScope) (*kubernetesBreakLogImage, error) {
	rel, err := p.blobRel(kubernetesBreakLogName(scope))
	if err != nil {
		return nil, err
	}
	raw, err := p.readBlobRel(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("storage: read kubernetes break logs: %w", blobError(kubernetesBreakLogName(scope), err))
	}
	image := &kubernetesBreakLogImage{}
	if err := json.Unmarshal(raw, image); err != nil {
		return nil, fmt.Errorf("%w: stored image unreadable", ErrInvalidKubernetesBreakLogs)
	}
	return image, nil
}

// KubernetesBreakLogHead reads the head file. A commit renames the image
// into place before the head, so the head is never ahead of the image.
func (p *fileProvider) KubernetesBreakLogHead(ctx context.Context, scope KubernetesBreakLogScope) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if !scope.valid() {
		return 0, false, ErrInvalidKubernetesBreakLogs
	}
	rel, err := p.blobRel(kubernetesBreakLogHeadName(scope))
	if err != nil {
		return 0, false, err
	}
	raw, err := p.readBlobRel(rel)
	if errors.Is(err, os.ErrNotExist) {
		image, err := p.readKubernetesBreakLogImage(scope)
		if err != nil || image == nil {
			return 0, false, err
		}
		return image.Seq, true, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("storage: read kubernetes break log head: %w", blobError(kubernetesBreakLogHeadName(scope), err))
	}
	var head struct{ Seq int64 }
	if err := json.Unmarshal(raw, &head); err != nil {
		return 0, false, fmt.Errorf("%w: stored head unreadable", ErrInvalidKubernetesBreakLogs)
	}
	return head.Seq, true, nil
}

func (p *fileProvider) ReadKubernetesBreakLogs(ctx context.Context, scope KubernetesBreakLogScope) (KubernetesBreakLogRead, bool, error) {
	if err := ctx.Err(); err != nil {
		return KubernetesBreakLogRead{}, false, err
	}
	if !scope.valid() {
		return KubernetesBreakLogRead{}, false, ErrInvalidKubernetesBreakLogs
	}
	// The image is replaced by a rename, so a read without the lock sees one
	// whole commit.
	image, err := p.readKubernetesBreakLogImage(scope)
	if err != nil || image == nil {
		return KubernetesBreakLogRead{}, false, err
	}
	return image.read(), true, nil
}

// CommitKubernetesBreakLogs rewrites the cluster's image file while holding
// the lease blob's lock, the lock a compare-and-swap of the lease takes, so a
// takeover cannot land between the lease check and the rename that commits.
func (p *fileProvider) CommitKubernetesBreakLogs(ctx context.Context, commit KubernetesBreakLogCommit) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := validKubernetesBreakLogCommit(commit); err != nil {
		return 0, err
	}
	leasePath, err := p.blobPath(commit.LeaseKey)
	if err != nil {
		return 0, err
	}
	imagePath, err := p.blobPath(kubernetesBreakLogName(commit.Scope))
	if err != nil {
		return 0, err
	}
	shard := func(path string) uint32 {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(path))
		return hash.Sum32() % fileBlobLockShardCount
	}
	// Shard locks are taken in index order, as the other guarded writes
	// take them, so two writers needing the same pair never wait in a cycle.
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
	lease, err := p.ReadBlob(commit.LeaseKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	if !captureLeaseHolds(lease, commit.Owner, commit.Epoch, time.Now()) {
		return 0, ErrKubernetesBreakLogLeaseLost
	}
	image, err := p.readKubernetesBreakLogImage(commit.Scope)
	if err != nil {
		return 0, err
	}
	if image == nil {
		image = &kubernetesBreakLogImage{}
	}
	next, err := image.apply(commit, time.Now())
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return 0, err
	}
	rel, err := p.blobRel(kubernetesBreakLogName(commit.Scope))
	if err != nil {
		return 0, err
	}
	if err := p.writeBlobRel(rel, raw, 0o600); err != nil {
		return 0, fmt.Errorf("storage: write kubernetes break logs: %w", blobError(kubernetesBreakLogName(commit.Scope), err))
	}
	// The image rename above is the commit; the head follows it.
	headRaw, err := json.Marshal(struct{ Seq int64 }{next.Seq})
	if err != nil {
		return 0, err
	}
	headRel, err := p.blobRel(kubernetesBreakLogHeadName(commit.Scope))
	if err != nil {
		return 0, err
	}
	if err := p.writeBlobRel(headRel, headRaw, 0o600); err != nil {
		return 0, fmt.Errorf("storage: write kubernetes break log head: %w", blobError(kubernetesBreakLogHeadName(commit.Scope), err))
	}
	return next.Seq, nil
}
