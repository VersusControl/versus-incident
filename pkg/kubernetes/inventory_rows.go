package kubernetes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// A generation is stored as a small header and one row per object or section,
// so a publish writes only what changed. These are the row parts.
const (
	// inventoryPartRecord is a cluster-wide view record, keyed by UID.
	inventoryPartRecord int16 = 0
	// inventoryPartNamespaceRecord is a record of a namespace-scoped view; its
	// scope is the namespace.
	inventoryPartNamespaceRecord int16 = 1
	// inventoryPartResource is an additional resource; its scope is the
	// resource ID.
	inventoryPartResource int16 = 2
	// inventoryPartSection holds fields that change together; its scope names
	// the section and its key is empty.
	inventoryPartSection int16 = 3
)

// Sections. Usage, discovery and crashes are written on every generation; there is one resource-status section per optional API and one
// namespace-kinds section per scoped namespace, so a status that changes on
// every list rewrites only its own row.
const (
	inventorySectionUsage          = "usage"
	inventorySectionDiscovery      = "discovery"
	inventorySectionCrashes        = "crashes"
	inventorySectionResourceStatus = "resource-status:"
	inventorySectionNamespaceKinds = "namespace-kinds:"
)

type inventoryRowID struct {
	part  int16
	scope string
	key   string
}

type inventoryRowHash [16]byte

func hashInventoryRow(data []byte) inventoryRowHash {
	sum := sha256.Sum256(data)
	return inventoryRowHash(sum[:16])
}

// inventoryEncoded is a generation in its stored form.
type inventoryEncoded struct {
	header []byte
	rows   map[inventoryRowID][]byte
}

// inventoryStoredState is what this replica knows of the stored copy of its
// own scope: the publish it last read or wrote, a hash of every row of that
// publish, and, when it holds it, the generation the rows make up. A publish
// is diffed against the hashes; a follower applies the rows changed since seq
// to the generation.
type inventoryStoredState struct {
	org        string
	seq        int64
	revision   string
	hashes     map[inventoryRowID]inventoryRowHash
	generation *inventoryGeneration
}

// storedInventoryScope is the store's key for a scope's inventory: org and
// cluster, never the credential, so a renewed credential keeps the rows.
func storedInventoryScope(scope Scope) storage.KubernetesInventoryScope {
	return storage.KubernetesInventoryScope{OrgID: scope.OrgID, ClusterID: scope.ClusterID}
}

// inventoryStoreOf returns the provider's inventory store, with its errors
// classified the way every other store call of this package is.
func inventoryStoreOf(provider storage.Provider) storage.KubernetesInventoryStore {
	if provider == nil {
		return nil
	}
	store, ok := storage.Unobserved(provider).(storage.KubernetesInventoryStore)
	if !ok {
		return nil
	}
	return classifiedInventoryStore{store}
}

// storeClockOf returns the provider's clock, with its errors classified, or
// nil for a store without one (memory and file stores run in one process, so
// the local clock is the only clock).
func storeClockOf(provider storage.Provider) storage.StoreClock {
	if provider == nil {
		return nil
	}
	clock, ok := storage.Unobserved(provider).(storage.StoreClock)
	if !ok {
		return nil
	}
	return classifiedStoreClock{clock}
}

type classifiedStoreClock struct {
	inner storage.StoreClock
}

func (clock classifiedStoreClock) StoreNow(ctx context.Context) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	now, err := clock.inner.StoreNow(ctx)
	return now, classifyStoreError(err)
}

type classifiedInventoryStore struct {
	inner storage.KubernetesInventoryStore
}

func (store classifiedInventoryStore) KubernetesInventoryHead(ctx context.Context, scope storage.KubernetesInventoryScope) (storage.KubernetesInventoryHead, bool, error) {
	if err := ctx.Err(); err != nil {
		return storage.KubernetesInventoryHead{}, false, err
	}
	head, found, err := store.inner.KubernetesInventoryHead(ctx, scope)
	return head, found, classifyStoreError(err)
}

func (store classifiedInventoryStore) ReadKubernetesInventory(ctx context.Context, scope storage.KubernetesInventoryScope, since int64) (storage.KubernetesInventoryRead, bool, error) {
	if err := ctx.Err(); err != nil {
		return storage.KubernetesInventoryRead{}, false, err
	}
	read, found, err := store.inner.ReadKubernetesInventory(ctx, scope, since)
	return read, found, classifyStoreError(err)
}

func (store classifiedInventoryStore) PublishKubernetesInventory(ctx context.Context, publish storage.KubernetesInventoryPublish) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	seq, err := store.inner.PublishKubernetesInventory(ctx, publish)
	return seq, classifyStoreError(err)
}

// storedKey makes a row key safe for the store: valid UTF-8 without NUL. A
// key that is not is stored hex encoded, under a prefix no real key has.
func storedKey(key string) string {
	if utf8.ValidString(key) && !strings.ContainsRune(key, 0) && !strings.HasPrefix(key, "x:") {
		return key
	}
	return "x:" + hex.EncodeToString([]byte(key))
}

// recordKey is a record's row key: its UID, or its kind, namespace and name
// when it has none.
func recordKey(record kubeindex.Record) string {
	if record.UID != "" {
		return storedKey(record.UID)
	}
	return storedKey("~" + record.Kind + "/" + record.Namespace + "/" + record.Name)
}

func resourceKey(resource ProjectedResource) string {
	if resource.UID != "" {
		return storedKey(resource.UID)
	}
	return storedKey("~" + resource.Kind + "/" + resource.Namespace + "/" + resource.Name)
}

// uniqueKeys gives each item of a sorted slice a row key, numbering the
// repeats of a key in order, so two items never share a row.
func uniqueKeys[T any](items []T, key func(T) string) []string {
	keys := make([]string, len(items))
	seen := make(map[string]int, len(items))
	for i, item := range items {
		base := key(item)
		seen[base]++
		if n := seen[base]; n > 1 {
			base += "#" + strconv.Itoa(n)
		}
		keys[i] = base
	}
	return keys
}

// sortRecords orders records the way an index snapshot does: by kind,
// namespace and name. Records equal on those are ordered by UID and then by
// content, so the order, and with it each repeated key's number, is the same
// on every replica.
func sortRecords(records []kubeindex.Record) {
	sort.SliceStable(records, func(i, j int) bool {
		a, b := records[i], records[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.UID != b.UID {
			return a.UID < b.UID
		}
		left, _ := json.Marshal(a)
		right, _ := json.Marshal(b)
		return bytes.Compare(left, right) < 0
	})
}

// sortResources orders resources by namespace and name, as pages show them.
func sortResources(resources []ProjectedResource) {
	sort.SliceStable(resources, func(i, j int) bool {
		a, b := resources[i], resources[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.UID != b.UID {
			return a.UID < b.UID
		}
		left, _ := json.Marshal(a)
		right, _ := json.Marshal(b)
		return bytes.Compare(left, right) < 0
	})
}

// emptyLike keeps whether a list was nil or empty, the one thing the header
// says about a list whose items are stored as rows.
func emptyLike[T any](items []T) []T {
	if items == nil {
		return nil
	}
	return []T{}
}

// canonicalizeInventory puts a generation's lists in their stored order. It
// replaces the lists rather than sorting them in place, since they may be
// shared with a generation readers hold.
func canonicalizeInventory(generation *inventoryGeneration) {
	if generation.View.Records != nil {
		records := append([]kubeindex.Record{}, generation.View.Records...)
		sortRecords(records)
		generation.View.Records = records
	}
	if generation.Namespaces != nil {
		namespaces := make(map[string]kubeindex.Snapshot, len(generation.Namespaces))
		for namespace, snapshot := range generation.Namespaces {
			if snapshot.Records != nil {
				records := append([]kubeindex.Record{}, snapshot.Records...)
				sortRecords(records)
				snapshot.Records = records
			}
			namespaces[namespace] = snapshot
		}
		generation.Namespaces = namespaces
	}
	if generation.Resources != nil {
		resources := make(map[string][]ProjectedResource, len(generation.Resources))
		for id, items := range generation.Resources {
			if items != nil {
				items = append([]ProjectedResource{}, items...)
				sortResources(items)
			}
			resources[id] = items
		}
		generation.Resources = resources
	}
}

// encodeInventoryGeneration turns a generation into its header and rows. It
// first puts the generation's lists in stored order, so the generation this
// process keeps is the one a reader of the store assembles.
func encodeInventoryGeneration(generation *inventoryGeneration) (inventoryEncoded, error) {
	canonicalizeInventory(generation)
	encoded := inventoryEncoded{rows: map[inventoryRowID][]byte{}}
	put := func(id inventoryRowID, value any) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		encoded.rows[id] = raw
		return nil
	}
	header := *generation
	header.Revision = ""
	header.View = kubeindex.Snapshot{Records: emptyLike(generation.View.Records), Kinds: generation.View.Kinds}
	for i, key := range uniqueKeys(generation.View.Records, recordKey) {
		if err := put(inventoryRowID{inventoryPartRecord, "", key}, generation.View.Records[i]); err != nil {
			return inventoryEncoded{}, err
		}
	}
	if generation.Namespaces != nil {
		header.Namespaces = make(map[string]kubeindex.Snapshot, len(generation.Namespaces))
		for namespace, snapshot := range generation.Namespaces {
			header.Namespaces[namespace] = kubeindex.Snapshot{Records: emptyLike(snapshot.Records)}
			scope := storedKey(namespace)
			for i, key := range uniqueKeys(snapshot.Records, recordKey) {
				if err := put(inventoryRowID{inventoryPartNamespaceRecord, scope, key}, snapshot.Records[i]); err != nil {
					return inventoryEncoded{}, err
				}
			}
			if err := put(inventoryRowID{inventoryPartSection, inventorySectionNamespaceKinds + scope, ""}, snapshot.Kinds); err != nil {
				return inventoryEncoded{}, err
			}
		}
	}
	if generation.Resources != nil {
		header.Resources = make(map[string][]ProjectedResource, len(generation.Resources))
		for id, items := range generation.Resources {
			header.Resources[id] = emptyLike(items)
			scope := storedKey(id)
			for i, key := range uniqueKeys(items, resourceKey) {
				if err := put(inventoryRowID{inventoryPartResource, scope, key}, items[i]); err != nil {
					return inventoryEncoded{}, err
				}
			}
		}
	}
	if generation.ResourceStatus != nil {
		header.ResourceStatus = map[string]kubeindex.KindStatus{}
		for id, state := range generation.ResourceStatus {
			if err := put(inventoryRowID{inventoryPartSection, inventorySectionResourceStatus + storedKey(id), ""}, state); err != nil {
				return inventoryEncoded{}, err
			}
		}
	}
	// A prepared capture is never stored: it lives in memory until its save
	// ends, and only its CaptureID stays in the header.
	header.Usage, header.Discovery, header.Crashes, header.EvidenceBatch = Usage{}, nil, nil, nil
	for name, value := range map[string]any{inventorySectionUsage: generation.Usage, inventorySectionDiscovery: generation.Discovery, inventorySectionCrashes: generation.Crashes} {
		if err := put(inventoryRowID{inventoryPartSection, name, ""}, value); err != nil {
			return inventoryEncoded{}, err
		}
	}
	raw, err := json.Marshal(header)
	if err != nil {
		return inventoryEncoded{}, err
	}
	encoded.header = raw
	return encoded, nil
}

// storedName reverses storedKey.
func storedName(key string) (string, error) {
	if !strings.HasPrefix(key, "x:") {
		return key, nil
	}
	raw, err := hex.DecodeString(key[2:])
	return string(raw), err
}

// inventoryRowValues are a generation's rows, decoded.
type inventoryRowValues map[inventoryRowID]any

// decodeInventoryRow decodes one stored row by what its part and scope say
// it holds.
func decodeInventoryRow(id inventoryRowID, data []byte) (any, error) {
	var value any
	switch id.part {
	case inventoryPartRecord, inventoryPartNamespaceRecord:
		value = new(kubeindex.Record)
	case inventoryPartResource:
		value = new(ProjectedResource)
	case inventoryPartSection:
		switch {
		case id.scope == inventorySectionUsage:
			value = new(Usage)
		case id.scope == inventorySectionDiscovery:
			value = new(*Discovery)
		case id.scope == inventorySectionCrashes:
			value = new([]kubechanges.CrashEvent)
		case strings.HasPrefix(id.scope, inventorySectionResourceStatus):
			value = new(kubeindex.KindStatus)
		case strings.HasPrefix(id.scope, inventorySectionNamespaceKinds):
			value = new(map[string]kubeindex.KindStatus)
		}
	}
	if value == nil {
		return nil, inventoryPayloadError{fmt.Errorf("%w: unknown stored inventory row %d/%s", ErrIncompleteInventory, id.part, id.scope)}
	}
	if err := json.Unmarshal(data, value); err != nil {
		return nil, inventoryPayloadError{err}
	}
	return value, nil
}

// InventoryRecordRow decodes one stored inventory row the way this process's
// reader does. Rows of the cluster-wide and namespace-scoped record parts each
// hold one indexed object record; for them isRecord is true. A removal row of
// a record part (row.Data nil) is a record row with no record to decode: it
// returns isRecord true, a zero record and no error, and the caller drops the
// row named by InventoryRowID. Every other row is a section or an additional
// resource and returns isRecord false without being decoded. A record row
// whose data does not decode returns isRecord true and the decode error.
func InventoryRecordRow(row storage.KubernetesInventoryRow) (record kubeindex.Record, isRecord bool, err error) {
	if row.Part != inventoryPartRecord && row.Part != inventoryPartNamespaceRecord {
		return kubeindex.Record{}, false, nil
	}
	if row.Data == nil {
		return kubeindex.Record{}, true, nil
	}
	value, err := decodeInventoryRow(inventoryRowID{row.Part, row.Scope, row.Key}, row.Data)
	if err != nil {
		return kubeindex.Record{}, true, err
	}
	return *value.(*kubeindex.Record), true, nil
}

// InventoryRowID names a stored inventory row by its part, scope and key, the
// identity the store keeps it under. A removal row has the same ID as the row
// it removes. Scope and key are stored without NUL, so the ID is unambiguous.
func InventoryRowID(row storage.KubernetesInventoryRow) string {
	return strconv.Itoa(int(row.Part)) + "\x00" + row.Scope + "\x00" + row.Key
}

// splitInventoryGeneration returns a generation's rows without encoding
// them, so the rows a follower reads can be applied to the generation it
// holds. The generation is in stored order.
func splitInventoryGeneration(generation inventoryGeneration) inventoryRowValues {
	values := inventoryRowValues{}
	for i, key := range uniqueKeys(generation.View.Records, recordKey) {
		values[inventoryRowID{inventoryPartRecord, "", key}] = &generation.View.Records[i]
	}
	for namespace, snapshot := range generation.Namespaces {
		scope := storedKey(namespace)
		for i, key := range uniqueKeys(snapshot.Records, recordKey) {
			values[inventoryRowID{inventoryPartNamespaceRecord, scope, key}] = &snapshot.Records[i]
		}
		kinds := snapshot.Kinds
		values[inventoryRowID{inventoryPartSection, inventorySectionNamespaceKinds + scope, ""}] = &kinds
	}
	for id, items := range generation.Resources {
		scope := storedKey(id)
		for i, key := range uniqueKeys(items, resourceKey) {
			values[inventoryRowID{inventoryPartResource, scope, key}] = &items[i]
		}
	}
	for id, state := range generation.ResourceStatus {
		values[inventoryRowID{inventoryPartSection, inventorySectionResourceStatus + storedKey(id), ""}] = &state
	}
	usage, discovery, crashes := generation.Usage, generation.Discovery, generation.Crashes
	values[inventoryRowID{inventoryPartSection, inventorySectionUsage, ""}] = &usage
	values[inventoryRowID{inventoryPartSection, inventorySectionDiscovery, ""}] = &discovery
	values[inventoryRowID{inventoryPartSection, inventorySectionCrashes, ""}] = &crashes
	return values
}

// assembleInventoryGeneration builds a generation from its header and rows.
// A row that the header does not account for means the stored copy is not
// one generation, and is refused as malformed.
func assembleInventoryGeneration(header []byte, revision string, values inventoryRowValues) (inventoryGeneration, error) {
	var generation inventoryGeneration
	if err := json.Unmarshal(header, &generation); err != nil {
		return inventoryGeneration{}, inventoryPayloadError{err}
	}
	generation.Revision = revision
	orphan := func(id inventoryRowID) error {
		return inventoryPayloadError{fmt.Errorf("%w: stored inventory row %d/%s outside its generation", ErrIncompleteInventory, id.part, id.scope)}
	}
	namespaced := map[string][]kubeindex.Record{}
	resources := map[string][]ProjectedResource{}
	for id, value := range values {
		switch id.part {
		case inventoryPartRecord:
			generation.View.Records = append(generation.View.Records, *value.(*kubeindex.Record))
		case inventoryPartNamespaceRecord:
			namespace, err := storedName(id.scope)
			if err != nil {
				return inventoryGeneration{}, inventoryPayloadError{err}
			}
			if _, known := generation.Namespaces[namespace]; !known {
				return inventoryGeneration{}, orphan(id)
			}
			namespaced[namespace] = append(namespaced[namespace], *value.(*kubeindex.Record))
		case inventoryPartResource:
			resourceID, err := storedName(id.scope)
			if err != nil {
				return inventoryGeneration{}, inventoryPayloadError{err}
			}
			if _, known := generation.Resources[resourceID]; !known {
				return inventoryGeneration{}, orphan(id)
			}
			resources[resourceID] = append(resources[resourceID], *value.(*ProjectedResource))
		case inventoryPartSection:
			switch {
			case id.scope == inventorySectionUsage:
				generation.Usage = *value.(*Usage)
			case id.scope == inventorySectionDiscovery:
				generation.Discovery = *value.(**Discovery)
			case id.scope == inventorySectionCrashes:
				generation.Crashes = *value.(*[]kubechanges.CrashEvent)
			case strings.HasPrefix(id.scope, inventorySectionResourceStatus):
				resourceID, err := storedName(strings.TrimPrefix(id.scope, inventorySectionResourceStatus))
				if err != nil {
					return inventoryGeneration{}, inventoryPayloadError{err}
				}
				if generation.ResourceStatus == nil {
					return inventoryGeneration{}, orphan(id)
				}
				generation.ResourceStatus[resourceID] = *value.(*kubeindex.KindStatus)
			case strings.HasPrefix(id.scope, inventorySectionNamespaceKinds):
				namespace, err := storedName(strings.TrimPrefix(id.scope, inventorySectionNamespaceKinds))
				if err != nil {
					return inventoryGeneration{}, inventoryPayloadError{err}
				}
				snapshot, known := generation.Namespaces[namespace]
				if !known {
					return inventoryGeneration{}, orphan(id)
				}
				snapshot.Kinds = *value.(*map[string]kubeindex.KindStatus)
				generation.Namespaces[namespace] = snapshot
			}
		}
	}
	if generation.View.Records != nil {
		sortRecords(generation.View.Records)
	}
	for namespace, records := range namespaced {
		sortRecords(records)
		snapshot := generation.Namespaces[namespace]
		snapshot.Records = records
		generation.Namespaces[namespace] = snapshot
	}
	for id, items := range resources {
		sortResources(items)
		generation.Resources[id] = items
	}
	return generation, nil
}

// decodeInventoryRead assembles a generation from a full read.
func decodeInventoryRead(read storage.KubernetesInventoryRead) (inventoryGeneration, map[inventoryRowID]inventoryRowHash, error) {
	values := make(inventoryRowValues, len(read.Rows))
	hashes := make(map[inventoryRowID]inventoryRowHash, len(read.Rows))
	for _, row := range read.Rows {
		id := inventoryRowID{row.Part, row.Scope, row.Key}
		value, err := decodeInventoryRow(id, row.Data)
		if err != nil {
			return inventoryGeneration{}, nil, err
		}
		values[id], hashes[id] = value, hashInventoryRow(row.Data)
	}
	generation, err := assembleInventoryGeneration(read.Head.Header, read.Head.Revision, values)
	return generation, hashes, err
}

// mergeInventoryDelta applies the rows changed since held's publish to held's
// generation, and returns the new generation and row hashes. held is not
// changed.
func mergeInventoryDelta(held inventoryStoredState, read storage.KubernetesInventoryRead) (inventoryGeneration, map[inventoryRowID]inventoryRowHash, error) {
	values := splitInventoryGeneration(*held.generation)
	hashes := make(map[inventoryRowID]inventoryRowHash, len(held.hashes)+len(read.Rows))
	for id, hash := range held.hashes {
		hashes[id] = hash
	}
	for _, row := range read.Rows {
		id := inventoryRowID{row.Part, row.Scope, row.Key}
		if row.Data == nil {
			delete(values, id)
			delete(hashes, id)
			continue
		}
		value, err := decodeInventoryRow(id, row.Data)
		if err != nil {
			return inventoryGeneration{}, nil, err
		}
		values[id], hashes[id] = value, hashInventoryRow(row.Data)
	}
	if len(values) != len(hashes) {
		// The generation held does not match the hashes held: it is not the
		// stored one, so the caller reads everything instead.
		return inventoryGeneration{}, nil, errInventoryHeldMismatch
	}
	generation, err := assembleInventoryGeneration(read.Head.Header, read.Head.Revision, values)
	return generation, hashes, err
}

var errInventoryHeldMismatch = fmt.Errorf("%w: held inventory does not match its stored rows", ErrIncompleteInventory)

// inventoryDelta is the rows a publish sends: each row whose bytes differ
// from the base, and a removal for each base row the generation lacks.
func inventoryDelta(encoded inventoryEncoded, base map[inventoryRowID]inventoryRowHash) (rows []storage.KubernetesInventoryRow, written, removedRows, sections int, hashes map[inventoryRowID]inventoryRowHash) {
	hashes = make(map[inventoryRowID]inventoryRowHash, len(encoded.rows))
	for id, data := range encoded.rows {
		hash := hashInventoryRow(data)
		hashes[id] = hash
		if previous, known := base[id]; known && previous == hash {
			continue
		}
		rows = append(rows, storage.KubernetesInventoryRow{Part: id.part, Scope: id.scope, Key: id.key, Data: data})
		if id.part == inventoryPartSection {
			sections++
		} else {
			written++
		}
	}
	for id := range base {
		if _, kept := encoded.rows[id]; !kept {
			rows = append(rows, storage.KubernetesInventoryRow{Part: id.part, Scope: id.scope, Key: id.key})
			removedRows++
		}
	}
	return rows, written, removedRows, sections, hashes
}
