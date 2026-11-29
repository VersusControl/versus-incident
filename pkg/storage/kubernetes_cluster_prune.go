package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

// KubernetesClusterPrune is one removed-cluster prune.
type KubernetesClusterPrune struct {
	// OrgID is the org whose clusters are judged.
	OrgID string
	// Keep lists the clusters the deployment runs; they are never touched.
	Keep []string
	// Idle is how long a cluster's state must have gone unwritten.
	Idle time.Duration
	// BlobNamespace is what the org's blob names start with in the store:
	// empty when blobs are stored under the names their writers give them.
	// A wrapper that stores an org's blobs under a prefix sets it.
	BlobNamespace string
}

// KubernetesClusterPruner removes the stored state of clusters a deployment
// no longer runs.
//
// Memory, file and Postgres implement it. A wrapper that scopes storage by
// org must forward it, refuse any org it does not write and name the blob
// namespace it writes that org's blobs under.
type KubernetesClusterPruner interface {
	// PruneKubernetesClusters deletes the inventory and the break logs of
	// every cluster of prune.OrgID that is not in prune.Keep and was last
	// published, or last committed, more than prune.Idle ago on the store's
	// clock. The two are judged apart, so a cluster whose capture still
	// commits keeps its break logs.
	//
	// The cluster's blobs keyed by its org and cluster (the inventory and
	// capture leases, the first-publication time, and every capture-state
	// document that names the cluster) go with them, once all its rows are
	// idle and none of those blobs was written within prune.Idle or holds a
	// live lease. Until then its rows stay too, so a cluster is never left
	// with blobs nothing leads back to.
	//
	// It returns how many cluster inventories and break-log sets it removed.
	// A cluster in Keep is never touched, however long it has been silent.
	PruneKubernetesClusters(ctx context.Context, prune KubernetesClusterPrune) (int, error)
}

// ErrInvalidKubernetesClusterPrune is a prune the store refuses as malformed.
var ErrInvalidKubernetesClusterPrune = errors.New("storage: invalid kubernetes cluster prune")

// KubernetesCaptureStateClusterField is the capture-state document field
// that names the document's org and cluster by KubernetesClusterDigest. The
// document's own name also covers the credential, which a prune cannot know
// for a cluster that is gone.
const KubernetesCaptureStateClusterField = "cluster_key"

// The blobs a prune removes with a cluster: these are named by prefix and the
// cluster's digest, the capture-state documents by prefix and a name the
// document's cluster field ties to the cluster.
const (
	KubernetesInventoryLeasePrefix   = "kubernetes/inventory-lease/"
	KubernetesCaptureLeasePrefix     = "kubernetes/capture-lease/"
	KubernetesFirstPublicationPrefix = "kubernetes/first-publication/"
	KubernetesCaptureStatePrefix     = "kubernetes/capture-state/"
)

// KubernetesClusterDigest names an org's cluster in blob names and in the
// capture-state document, without spelling out either.
func KubernetesClusterDigest(orgID, clusterID string) string {
	digest := sha256.Sum256([]byte(orgID + "\x00" + clusterID))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// kubernetesClusterBlobNames are the names of the blobs keyed by org and
// cluster alone, under namespace.
func kubernetesClusterBlobNames(namespace, orgID, clusterID string) []string {
	digest := KubernetesClusterDigest(orgID, clusterID)
	return []string{
		namespace + KubernetesInventoryLeasePrefix + digest,
		namespace + KubernetesCaptureLeasePrefix + digest,
		namespace + KubernetesFirstPublicationPrefix + digest,
	}
}

// kubernetesCaptureStateCluster returns the cluster digest a capture-state
// document names, or "" for a document that names none or cannot be read.
//
// A document names a cluster only by one top-level cluster field, spelled
// exactly and written compact, the way the capture writes it
// ("cluster_key":"<digest>", no escapes or spaces). A field in another letter
// case, a nested one, a spaced or escaped one, or a field given twice names
// nothing. Postgres finds the documents by that exact text, so every backend
// reads the same documents as naming the same cluster.
func kubernetesCaptureStateCluster(raw []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	cluster, found := "", false
	for decoder.More() {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return ""
		}
		if key != KubernetesCaptureStateClusterField {
			continue
		}
		if found {
			return ""
		}
		found = true
		var digest string
		field := bytes.TrimLeft(raw[start:decoder.InputOffset()], " \t\r\n,")
		if json.Unmarshal(value, &digest) == nil && string(field) == `"`+KubernetesCaptureStateClusterField+`":"`+digest+`"` {
			cluster = digest
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return ""
	}
	if _, err := decoder.Token(); err != io.EOF {
		return ""
	}
	return cluster
}

// kubernetesClusterBlob is one blob a prune judges: its name, contents and
// last write on the store's clock.
type kubernetesClusterBlob struct {
	name string
	data []byte
	at   time.Time
}

// kubernetesBlobHeld reports whether a cluster blob holds a lease live at
// now. A lease record or capture-state document that cannot be read counts as
// held: a prune never removes what it cannot judge. A lease that expires
// further ahead than its kind's term allows is held by no one, as the store's
// fences judge it, so a far-future expiry cannot keep a removed cluster.
func kubernetesBlobHeld(namespace string, blob kubernetesClusterBlob, now time.Time) bool {
	rest := strings.TrimPrefix(blob.name, namespace)
	var term time.Duration
	switch {
	case strings.HasPrefix(rest, KubernetesInventoryLeasePrefix):
		term = MaxKubernetesInventoryLeaseTerm
	case strings.HasPrefix(rest, KubernetesCaptureLeasePrefix):
		term = MaxKubernetesCaptureLeaseTerm
	case strings.HasPrefix(rest, KubernetesCaptureStatePrefix):
		term = MaxKubernetesCaptureStateLeaseTerm
	default:
		return false
	}
	var lease struct {
		Owner   string
		Expires time.Time
	}
	if strings.HasPrefix(rest, KubernetesCaptureStatePrefix) {
		var document struct {
			Lease json.RawMessage `json:"lease"`
		}
		if json.Unmarshal(blob.data, &document) != nil {
			return true
		}
		if len(document.Lease) == 0 || string(document.Lease) == "null" {
			return false
		}
		if json.Unmarshal(document.Lease, &lease) != nil {
			return true
		}
	} else if json.Unmarshal(blob.data, &lease) != nil {
		return true
	}
	return lease.Owner != "" && lease.Expires.After(now) && KubernetesLeaseExpiryHonored(lease.Expires, now, term)
}

// kubernetesClusterBlobsQuiet reports whether every blob of a cluster was
// last written more than idle before now and holds no live lease.
func kubernetesClusterBlobsQuiet(namespace string, blobs []kubernetesClusterBlob, idle time.Duration, now time.Time) bool {
	for _, blob := range blobs {
		if now.Sub(blob.at) <= idle || kubernetesBlobHeld(namespace, blob, now) {
			return false
		}
	}
	return true
}

// kubernetesPruneCandidates collects, for the clusters of a prune that are
// not kept, whether every row head they have is idle.
type kubernetesPruneCandidates map[string]bool

func (candidates kubernetesPruneCandidates) note(cluster string, last time.Time, kept map[string]bool, idle time.Duration, now time.Time) {
	if cluster == "" || kept[cluster] {
		return
	}
	quiet := now.Sub(last) > idle
	if previous, seen := candidates[cluster]; seen {
		quiet = quiet && previous
	}
	candidates[cluster] = quiet
}

func validKubernetesClusterPrune(prune KubernetesClusterPrune) (map[string]bool, error) {
	if len(prune.OrgID) > 256 || prune.Idle <= 0 || !validKubernetesBlobNamespace(prune.BlobNamespace) {
		return nil, ErrInvalidKubernetesClusterPrune
	}
	kept := make(map[string]bool, len(prune.Keep))
	for _, cluster := range prune.Keep {
		if cluster == "" || len(cluster) > 256 {
			return nil, ErrInvalidKubernetesClusterPrune
		}
		kept[cluster] = true
	}
	return kept, nil
}

// validKubernetesBlobNamespace accepts no namespace, or one that ends with a
// slash and has no empty, dot or dot-dot element, so the names a prune builds
// under it never leave it.
func validKubernetesBlobNamespace(namespace string) bool {
	if namespace == "" {
		return true
	}
	if len(namespace) > 512 || !strings.HasSuffix(namespace, "/") || strings.ContainsAny(namespace, "\\\x00") {
		return false
	}
	for _, element := range strings.Split(strings.TrimSuffix(namespace, "/"), "/") {
		if element == "" || element == "." || element == ".." {
			return false
		}
	}
	return true
}

// prunable reports whether a cluster's stored state may go: it is not kept,
// not blocked by blobs that are still in use, and its last write is more
// than idle before now.
func prunable(cluster string, last time.Time, kept, blocked map[string]bool, idle time.Duration, now time.Time) bool {
	return cluster != "" && !kept[cluster] && !blocked[cluster] && now.Sub(last) > idle
}

// kubernetesClusterBlobOrder is the order a prune removes a cluster's blobs
// in: the leases and the capture-state documents, then the first-publication
// time, which a returning writer would otherwise read as its own.
func kubernetesClusterBlobOrder(namespace, orgID, clusterID string, documents []string) []string {
	exact := kubernetesClusterBlobNames(namespace, orgID, clusterID)
	names := append([]string{}, exact[:2]...)
	names = append(names, documents...)
	return append(names, exact[2])
}

func (m *memoryProvider) PruneKubernetesClusters(ctx context.Context, prune KubernetesClusterPrune) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	kept, err := validKubernetesClusterPrune(prune)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now, removed := m.kubernetesPruneNow(), 0
	candidates := kubernetesPruneCandidates{}
	for scope, image := range m.inventories {
		if scope.OrgID == prune.OrgID {
			candidates.note(scope.ClusterID, image.Head.PublishedAt, kept, prune.Idle, now)
		}
	}
	for scope, image := range m.breakLogs {
		if scope.OrgID == prune.OrgID {
			candidates.note(scope.ClusterID, image.UpdatedAt, kept, prune.Idle, now)
		}
	}
	blocked := m.pruneKubernetesClusterBlobs(prune, candidates, now)
	for scope, image := range m.inventories {
		if scope.OrgID == prune.OrgID && prunable(scope.ClusterID, image.Head.PublishedAt, kept, blocked, prune.Idle, now) {
			delete(m.inventories, scope)
			removed++
		}
	}
	for scope, image := range m.breakLogs {
		if scope.OrgID == prune.OrgID && prunable(scope.ClusterID, image.UpdatedAt, kept, blocked, prune.Idle, now) {
			delete(m.breakLogs, scope)
			removed++
		}
	}
	return removed, nil
}

// kubernetesPruneNow is the time a memory prune judges against.
func (m *memoryProvider) kubernetesPruneNow() time.Time {
	if m.kubernetesPruneClock != nil {
		return m.kubernetesPruneClock()
	}
	return time.Now()
}

// pruneKubernetesClusterBlobs removes the blobs of each candidate whose rows
// are all idle and whose blobs are quiet, and returns the candidates whose
// rows must stay: those whose blobs are still in use, and those whose blobs
// stay because a row was still recent. A head that turns idle after this
// judgement must not go without its blobs, or nothing would lead back to
// them. The caller holds m.mu.
func (m *memoryProvider) pruneKubernetesClusterBlobs(prune KubernetesClusterPrune, candidates kubernetesPruneCandidates, now time.Time) map[string]bool {
	blocked := map[string]bool{}
	if len(candidates) == 0 {
		return blocked
	}
	documents := map[string][]string{}
	prefix := prune.BlobNamespace + KubernetesCaptureStatePrefix
	for index := sort.SearchStrings(m.blobNames, prefix); index < len(m.blobNames) && strings.HasPrefix(m.blobNames[index], prefix); index++ {
		name := m.blobNames[index]
		if digest := kubernetesCaptureStateCluster(m.blobs[name]); digest != "" {
			documents[digest] = append(documents[digest], name)
		}
	}
	for cluster, rowsIdle := range candidates {
		blobs := []kubernetesClusterBlob{}
		for _, name := range kubernetesClusterBlobOrder(prune.BlobNamespace, prune.OrgID, cluster, documents[KubernetesClusterDigest(prune.OrgID, cluster)]) {
			if data, ok := m.blobs[name]; ok {
				blobs = append(blobs, kubernetesClusterBlob{name: name, data: data, at: m.blobAt[name]})
			}
		}
		if !kubernetesClusterBlobsQuiet(prune.BlobNamespace, blobs, prune.Idle, now) {
			blocked[cluster] = true
			continue
		}
		if !rowsIdle {
			blocked[cluster] = len(blobs) > 0
			continue
		}
		for _, blob := range blobs {
			delete(m.blobs, blob.name)
			delete(m.blobAt, blob.name)
			m.removeBlobName(blob.name)
		}
	}
	return blocked
}

// fileKubernetesImageKinds are the image files a file prune judges, with how
// to read an image's org, cluster and last write.
var fileKubernetesImageKinds = []struct {
	dir  string
	last func(raw []byte) (string, string, time.Time, bool)
}{
	{"kubernetes-inventory", func(raw []byte) (string, string, time.Time, bool) {
		image := &kubernetesInventoryImage{}
		if json.Unmarshal(raw, image) != nil {
			return "", "", time.Time{}, false
		}
		return image.scope.OrgID, image.scope.ClusterID, image.Head.PublishedAt, true
	}},
	{"kubernetes-break-logs", func(raw []byte) (string, string, time.Time, bool) {
		image := &kubernetesBreakLogImage{}
		if json.Unmarshal(raw, image) != nil {
			return "", "", time.Time{}, false
		}
		return image.scope.OrgID, image.scope.ClusterID, image.UpdatedAt, true
	}},
}

// PruneKubernetesClusters reads each image file for the scope it was written
// for, and removes the head file before the image, so a crash between the two
// leaves an image the head read falls back to, never a head without one.
// Each removal holds the image's lock, the lock a publish or commit holds
// while it writes, and judges the image again under it. A blob is removed
// under the lock its compare-and-swap writes take, and judged again there.
func (p *fileProvider) PruneKubernetesClusters(ctx context.Context, prune KubernetesClusterPrune) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	kept, err := validKubernetesClusterPrune(prune)
	if err != nil {
		return 0, err
	}
	candidates, now := kubernetesPruneCandidates{}, p.kubernetesPruneNow()
	for _, kind := range fileKubernetesImageKinds {
		names, err := p.kubernetesImageNames(kind.dir)
		if err != nil {
			return 0, err
		}
		for _, name := range names {
			blob, found, err := p.kubernetesClusterBlob(name)
			if err != nil {
				return 0, err
			}
			if !found {
				continue
			}
			if org, cluster, last, ok := kind.last(blob.data); ok && org == prune.OrgID {
				candidates.note(cluster, last, kept, prune.Idle, now)
			}
		}
	}
	blocked, err := p.pruneKubernetesClusterBlobs(ctx, prune, candidates)
	if err != nil {
		return 0, err
	}
	if p.kubernetesPruneBeforeHeads != nil {
		p.kubernetesPruneBeforeHeads()
	}
	removed := 0
	for _, kind := range fileKubernetesImageKinds {
		names, err := p.kubernetesImageNames(kind.dir)
		if err != nil {
			return removed, err
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return removed, err
			}
			gone, err := p.pruneKubernetesImage(name, func(raw []byte) bool {
				org, cluster, last, ok := kind.last(raw)
				// An image that names no cluster is left alone.
				return ok && org == prune.OrgID && prunable(cluster, last, kept, blocked, prune.Idle, p.kubernetesPruneNow())
			})
			if err != nil {
				return removed, err
			}
			if gone {
				removed++
			}
		}
	}
	return removed, nil
}

// kubernetesPruneNow is the time a file prune judges against.
func (p *fileProvider) kubernetesPruneNow() time.Time {
	if p.kubernetesPruneClock != nil {
		return p.kubernetesPruneClock()
	}
	return time.Now()
}

// kubernetesClusterBlob reads the blob named name with its last write, the
// file's modification time; false when there is none.
func (p *fileProvider) kubernetesClusterBlob(name string) (kubernetesClusterBlob, bool, error) {
	rel, err := p.blobRel(name)
	if err != nil {
		return kubernetesClusterBlob{}, false, err
	}
	raw, err := p.readBlobRel(rel)
	if errors.Is(err, os.ErrNotExist) {
		return kubernetesClusterBlob{}, false, nil
	}
	if err != nil {
		return kubernetesClusterBlob{}, false, fmt.Errorf("storage: read %s: %w", name, blobError(name, err))
	}
	// Timed after the read, so a write in between makes the blob look newer,
	// never older, than what was read.
	info, err := p.root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return kubernetesClusterBlob{}, false, nil
	}
	if err != nil {
		return kubernetesClusterBlob{}, false, fmt.Errorf("storage: stat %s: %w", name, err)
	}
	return kubernetesClusterBlob{name: name, data: raw, at: info.ModTime()}, true, nil
}

// pruneKubernetesClusterBlobs removes the blobs of each candidate whose rows
// are all idle and whose blobs are quiet, and returns the candidates whose
// rows must stay: those whose blobs are still in use, and those whose blobs
// stay because a row was still recent. A head that turns idle after this
// judgement must not go without its blobs, or nothing would lead back to
// them. A blob written again between its judgement and its removal stays,
// and so do the cluster's other blobs and its rows, for the same reason.
func (p *fileProvider) pruneKubernetesClusterBlobs(ctx context.Context, prune KubernetesClusterPrune, candidates kubernetesPruneCandidates) (map[string]bool, error) {
	blocked := map[string]bool{}
	if len(candidates) == 0 {
		return blocked, nil
	}
	documents := map[string][]string{}
	names, err := p.kubernetesImageNames(path.Join(prune.BlobNamespace, KubernetesCaptureStatePrefix))
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		blob, found, err := p.kubernetesClusterBlob(name)
		if err != nil {
			return nil, err
		}
		if digest := kubernetesCaptureStateCluster(blob.data); found && digest != "" {
			documents[digest] = append(documents[digest], name)
		}
	}
	clusters := make([]string, 0, len(candidates))
	for cluster := range candidates {
		clusters = append(clusters, cluster)
	}
	sort.Strings(clusters)
	for _, cluster := range clusters {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		blobs := []kubernetesClusterBlob{}
		for _, name := range kubernetesClusterBlobOrder(prune.BlobNamespace, prune.OrgID, cluster, documents[KubernetesClusterDigest(prune.OrgID, cluster)]) {
			blob, found, err := p.kubernetesClusterBlob(name)
			if err != nil {
				return nil, err
			}
			if found {
				blobs = append(blobs, blob)
			}
		}
		if !kubernetesClusterBlobsQuiet(prune.BlobNamespace, blobs, prune.Idle, p.kubernetesPruneNow()) {
			blocked[cluster] = true
			continue
		}
		if !candidates[cluster] {
			blocked[cluster] = len(blobs) > 0
			continue
		}
		for _, blob := range blobs {
			skipped, err := p.removeQuietKubernetesBlob(prune, blob.name)
			if err != nil {
				return nil, err
			}
			if skipped {
				blocked[cluster] = true
				break
			}
		}
	}
	return blocked, nil
}

// removeQuietKubernetesBlob removes the blob named name if, read again under
// its lock, it is still idle and holds no live lease. It reports the blob
// skipped when it is there but no longer quiet: it was written after it was
// judged.
func (p *fileProvider) removeQuietKubernetesBlob(prune KubernetesClusterPrune, name string) (bool, error) {
	target, err := p.blobPath(name)
	if err != nil {
		return false, err
	}
	if p.kubernetesPruneBeforeBlobRemove != nil {
		p.kubernetesPruneBeforeBlobRemove(name)
	}
	lock := fileBlobLock(target)
	lock.Lock()
	defer lock.Unlock()
	blob, found, err := p.kubernetesClusterBlob(name)
	if err != nil || !found {
		return false, err
	}
	if !kubernetesClusterBlobsQuiet(prune.BlobNamespace, []kubernetesClusterBlob{blob}, prune.Idle, p.kubernetesPruneNow()) {
		return true, nil
	}
	rel, err := p.blobRel(name)
	if err != nil {
		return false, err
	}
	if err := p.root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("storage: remove %s: %w", name, err)
	}
	return false, nil
}

// kubernetesImageNames lists the blob names of the image files in dir.
func (p *fileProvider) kubernetesImageNames(dir string) ([]string, error) {
	f, err := p.root.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: list %s: %w", dir, err)
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("storage: list %s: %w", dir, err)
	}
	names := []string{}
	for _, entry := range entries {
		file := entry.Name()
		if entry.Type()&fs.ModeType != 0 || strings.HasPrefix(file, ".") || !strings.HasSuffix(file, ".json") || strings.HasSuffix(file, ".head.json") {
			continue
		}
		names = append(names, path.Join(dir, strings.TrimSuffix(file, ".json")))
	}
	return names, nil
}

// pruneKubernetesImage removes the image named name and its head when due
// says so of the image as it is under the image's lock.
func (p *fileProvider) pruneKubernetesImage(name string, due func(raw []byte) bool) (bool, error) {
	imagePath, err := p.blobPath(name)
	if err != nil {
		return false, err
	}
	lock := fileBlobLock(imagePath)
	lock.Lock()
	defer lock.Unlock()
	rel, err := p.blobRel(name)
	if err != nil {
		return false, err
	}
	raw, err := p.readBlobRel(rel)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: read %s: %w", name, blobError(name, err))
	}
	if !due(raw) {
		return false, nil
	}
	headRel, err := p.blobRel(name + ".head")
	if err != nil {
		return false, err
	}
	if err := p.root.Remove(headRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("storage: remove %s head: %w", name, err)
	}
	if err := p.root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("storage: remove %s: %w", name, err)
	}
	return true, nil
}

// PruneKubernetesClusters deletes each cluster's head and rows in one
// statement per store, judged on the database's clock. A publish or commit
// holds its head row FOR UPDATE, so a delete that reaches a head being
// written waits for it, then judges the newly written head and keeps it.
// A cluster's blobs are judged and removed first, each cluster in its own
// transaction that holds the blob rows it judges.
func (p *postgresProvider) PruneKubernetesClusters(ctx context.Context, prune KubernetesClusterPrune) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if _, err := validKubernetesClusterPrune(prune); err != nil {
		return 0, err
	}
	keep := append([]string{}, prune.Keep...)
	candidates, err := p.kubernetesPruneCandidates(ctx, prune, keep)
	if err != nil {
		return 0, err
	}
	clusters := make([]string, 0, len(candidates))
	for cluster := range candidates {
		clusters = append(clusters, cluster)
	}
	sort.Strings(clusters)
	spared := keep
	for _, cluster := range clusters {
		stays, err := p.pruneKubernetesClusterBlobs(ctx, prune, cluster, candidates[cluster])
		if err != nil {
			return 0, err
		}
		if stays {
			spared = append(spared, cluster)
		}
	}
	if p.kubernetesPruneBeforeHeads != nil {
		p.kubernetesPruneBeforeHeads()
	}
	removed := 0
	for _, statement := range []string{
		`WITH gone AS (DELETE FROM kubernetes_inventory_heads WHERE org_id=$1 AND cluster_id <> '' AND NOT (cluster_id = ANY($2::text[])) AND published_at < clock_timestamp() - $3::interval RETURNING cluster_id),
 objects AS (DELETE FROM kubernetes_inventory_objects o USING gone WHERE o.org_id=$1 AND o.cluster_id=gone.cluster_id)
 SELECT count(*) FROM gone`,
		`WITH gone AS (DELETE FROM kubernetes_break_log_heads WHERE org_id=$1 AND cluster_id <> '' AND NOT (cluster_id = ANY($2::text[])) AND updated_at < clock_timestamp() - $3::interval RETURNING cluster_id),
 snapshots AS (DELETE FROM kubernetes_break_log_snapshots s USING gone WHERE s.org_id=$1 AND s.cluster_id=gone.cluster_id),
 records AS (DELETE FROM kubernetes_break_log_records r USING gone WHERE r.org_id=$1 AND r.cluster_id=gone.cluster_id)
 SELECT count(*) FROM gone`,
	} {
		var count int
		if err := p.db.QueryRowContext(ctx, statement, prune.OrgID, spared, durationInterval(prune.Idle)).Scan(&count); err != nil {
			return removed, fmt.Errorf("storage: prune kubernetes clusters: %w", err)
		}
		removed += count
	}
	return removed, nil
}

// kubernetesPruneCandidates lists the org's clusters that have a row head and
// are not kept, each with whether all its heads are idle on the database's
// clock.
func (p *postgresProvider) kubernetesPruneCandidates(ctx context.Context, prune KubernetesClusterPrune, keep []string) (kubernetesPruneCandidates, error) {
	rows, err := p.db.QueryContext(ctx, `SELECT cluster_id, bool_and(idle) FROM (
 SELECT cluster_id, published_at < clock_timestamp() - $3::interval AS idle FROM kubernetes_inventory_heads WHERE org_id=$1 AND cluster_id <> '' AND NOT (cluster_id = ANY($2::text[]))
 UNION ALL
 SELECT cluster_id, updated_at < clock_timestamp() - $3::interval FROM kubernetes_break_log_heads WHERE org_id=$1 AND cluster_id <> '' AND NOT (cluster_id = ANY($2::text[]))
) heads GROUP BY cluster_id`, prune.OrgID, keep, durationInterval(prune.Idle))
	if err != nil {
		return nil, fmt.Errorf("storage: prune kubernetes clusters: %w", err)
	}
	defer rows.Close()
	candidates := kubernetesPruneCandidates{}
	for rows.Next() {
		var cluster string
		var idle bool
		if err := rows.Scan(&cluster, &idle); err != nil {
			return nil, fmt.Errorf("storage: prune kubernetes clusters: %w", err)
		}
		candidates[cluster] = idle
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: prune kubernetes clusters: %w", err)
	}
	return candidates, nil
}

// pruneKubernetesClusterBlobs judges one candidate's blobs, locked FOR UPDATE
// so a lease write waits for the judgement, and deletes them when they are
// quiet and rowsIdle says every row head of the cluster is idle. It reports
// whether the cluster keeps blobs, so its rows must stay: blobs still in use,
// or quiet blobs kept because a row was still recent. A head that turns idle
// after this judgement must not go without its blobs, or nothing would lead
// back to them. A capture-state document is found by the exact cluster field
// text and then read to confirm it.
func (p *postgresProvider) pruneKubernetesClusterBlobs(ctx context.Context, prune KubernetesClusterPrune, cluster string, rowsIdle bool) (bool, error) {
	digest := KubernetesClusterDigest(prune.OrgID, cluster)
	exact := kubernetesClusterBlobNames(prune.BlobNamespace, prune.OrgID, cluster)
	statePrefix := prune.BlobNamespace + KubernetesCaptureStatePrefix
	marker := []byte(`"` + KubernetesCaptureStateClusterField + `":"` + digest + `"`)
	tx, err := p.blobDB(statePrefix).BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("storage: prune kubernetes cluster blobs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT name, data, updated_at, clock_timestamp() FROM vs_blobs
 WHERE name = ANY($1::text[]) OR (left(name, char_length($2::text)) = $2::text AND position($3::bytea in data) > 0)
 ORDER BY name FOR UPDATE`, exact, statePrefix, marker)
	if err != nil {
		return false, fmt.Errorf("storage: prune kubernetes cluster blobs: %w", err)
	}
	blobs, first := []kubernetesClusterBlob{}, []kubernetesClusterBlob{}
	var now time.Time
	for rows.Next() {
		var blob kubernetesClusterBlob
		if err := rows.Scan(&blob.name, &blob.data, &blob.at, &now); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("storage: prune kubernetes cluster blobs: %w", err)
		}
		switch {
		case strings.HasPrefix(blob.name, statePrefix):
			if kubernetesCaptureStateCluster(blob.data) != digest {
				continue
			}
		case blob.name == exact[2]:
			first = append(first, blob)
			continue
		}
		blobs = append(blobs, blob)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("storage: prune kubernetes cluster blobs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("storage: prune kubernetes cluster blobs: %w", err)
	}
	blobs = append(blobs, first...)
	if !kubernetesClusterBlobsQuiet(prune.BlobNamespace, blobs, prune.Idle, now) {
		return true, nil
	}
	if !rowsIdle || len(blobs) == 0 {
		return len(blobs) > 0, nil
	}
	names := make([]string, 0, len(blobs))
	for _, blob := range blobs {
		names = append(names, blob.name)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vs_blobs WHERE name = ANY($1::text[])`, names); err != nil {
		return false, fmt.Errorf("storage: prune kubernetes cluster blobs: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("storage: prune kubernetes cluster blobs: %w", err)
	}
	return false, nil
}
