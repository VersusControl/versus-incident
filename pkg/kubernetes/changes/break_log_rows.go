package changes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The kinds of break-log record rows.
const (
	recordGap      int16 = 1
	recordPodGap   int16 = 2
	recordJob      int16 = 3
	recordManifest int16 = 4
	recordPod      int16 = 5
)

// breakLogHeader holds the break-log fields that are not rows, and the
// principal the rows were captured under: break logs one principal captured
// are never shown to another, and the first commit under a new principal
// replaces them.
type breakLogHeader struct {
	Principal             string    `json:"principal,omitempty"`
	PodHistoryAt          time.Time `json:"pod_history_at,omitzero"`
	PodHistoryTruncatedAt time.Time `json:"pod_history_truncated_at,omitzero"`
}

// breakLogPrincipal is the header's name for the principal of a scope's
// credential.
func breakLogPrincipal(credentialID string) string {
	sum := sha256.Sum256([]byte("break-log-principal\x00" + credentialID))
	return hex.EncodeToString(sum[:16])
}

// breakLogRows is a break-log state as the rows the store keeps.
type breakLogRows struct {
	header    []byte
	snapshots map[string]storage.KubernetesBreakLogSnapshot
	records   map[storage.KubernetesBreakLogRecordKey]storage.KubernetesBreakLogRecord
}

type rowDigest [16]byte

func digestOf(data []byte) rowDigest {
	sum := sha256.Sum256(data)
	var digest rowDigest
	copy(digest[:], sum[:])
	return digest
}

// gapKey names a gap by its content: equal gaps are one row.
func gapKey(encoded []byte) string {
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:16])
}

// encodeBreakLogs turns a state into rows. A pod seen in the latest
// observation is stored without its LastSeen, which is the header's
// PodHistoryAt: every observation moves every such pod's LastSeen, and
// storing it would rewrite every pod row on every observation.
func encodeBreakLogs(state breaklogs.State, principal string) (breakLogRows, error) {
	header, err := json.Marshal(breakLogHeader{Principal: principal, PodHistoryAt: state.PodHistoryAt, PodHistoryTruncatedAt: state.PodHistoryTruncatedAt})
	if err != nil {
		return breakLogRows{}, err
	}
	rows := breakLogRows{header: header, snapshots: make(map[string]storage.KubernetesBreakLogSnapshot, len(state.Snapshots)), records: map[storage.KubernetesBreakLogRecordKey]storage.KubernetesBreakLogRecord{}}
	for _, snapshot := range state.Snapshots {
		data, err := json.Marshal(snapshot)
		if err != nil {
			return breakLogRows{}, err
		}
		rows.snapshots[snapshot.ID] = storage.KubernetesBreakLogSnapshot{ID: snapshot.ID, Namespace: snapshot.Namespace, RootUID: snapshot.RootUID, CapturedAt: snapshot.CapturedAt, Data: data}
	}
	add := func(kind int16, key string, expires time.Time, value any) error {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if key == "" {
			key = gapKey(data)
		}
		rows.records[storage.KubernetesBreakLogRecordKey{Kind: kind, Key: key}] = storage.KubernetesBreakLogRecord{Kind: kind, Key: key, ExpiresAt: expires, Data: data}
		return nil
	}
	for _, gap := range state.Gaps {
		if err := add(recordGap, "", gap.To.Add(breaklogs.Retention), gap); err != nil {
			return breakLogRows{}, err
		}
	}
	for _, gap := range state.PodHistoryGaps {
		if err := add(recordPodGap, "", gap.To.Add(breaklogs.Retention), gap); err != nil {
			return breakLogRows{}, err
		}
	}
	for id, at := range state.Jobs {
		if err := add(recordJob, id, at.Add(breaklogs.Retention), at); err != nil {
			return breakLogRows{}, err
		}
	}
	for _, manifest := range state.Manifests {
		if err := add(recordManifest, manifest.ID, manifest.CapturedAt.Add(breaklogs.Retention), manifest); err != nil {
			return breakLogRows{}, err
		}
	}
	for _, pod := range state.PodHistory {
		expires := pod.LastSeen.Add(breaklogs.Retention)
		if !state.PodHistoryAt.IsZero() && pod.LastSeen.Equal(state.PodHistoryAt) {
			pod.LastSeen, expires = time.Time{}, time.Time{}
		}
		if err := add(recordPod, pod.UID, expires, pod); err != nil {
			return breakLogRows{}, err
		}
	}
	return rows, nil
}

// decodeBreakLogs rebuilds a state from stored rows. Rows captured under
// another principal read as no break logs. A row that does not decode is left
// out, so one bad row never hides a cluster's break logs; the next commit
// removes it. It returns how many rows were left out as unreadable.
func decodeBreakLogs(read storage.KubernetesBreakLogRead, principal string) (breaklogs.State, int) {
	state := breaklogs.State{}
	dropped := 0
	var header breakLogHeader
	if len(read.Header) > 0 && json.Unmarshal(read.Header, &header) != nil {
		return state, 1
	}
	if header.Principal != principal {
		return state, 0
	}
	state.PodHistoryAt, state.PodHistoryTruncatedAt = header.PodHistoryAt, header.PodHistoryTruncatedAt
	for _, row := range read.Snapshots {
		var snapshot breaklogs.Snapshot
		if json.Unmarshal(row.Data, &snapshot) != nil || snapshot.ID != row.ID || snapshot.ID != breaklogs.Identity(snapshot) {
			dropped++
			continue
		}
		state.Snapshots = append(state.Snapshots, snapshot)
	}
	type keyedGap struct {
		key string
		gap breaklogs.Gap
	}
	gaps := []keyedGap{}
	for _, row := range read.Records {
		switch row.Kind {
		case recordGap, recordPodGap:
			var gap breaklogs.Gap
			if json.Unmarshal(row.Data, &gap) != nil {
				dropped++
				continue
			}
			if row.Kind == recordGap {
				gaps = append(gaps, keyedGap{row.Key, gap})
			} else {
				state.PodHistoryGaps = append(state.PodHistoryGaps, gap)
			}
		case recordJob:
			var at time.Time
			if json.Unmarshal(row.Data, &at) != nil {
				dropped++
				continue
			}
			if state.Jobs == nil {
				state.Jobs = map[string]time.Time{}
			}
			state.Jobs[row.Key] = at
		case recordManifest:
			var manifest breaklogs.Manifest
			if json.Unmarshal(row.Data, &manifest) != nil || manifest.ID != row.Key {
				dropped++
				continue
			}
			state.Manifests = append(state.Manifests, manifest)
		case recordPod:
			var pod breaklogs.ManifestPod
			if json.Unmarshal(row.Data, &pod) != nil || pod.UID != row.Key {
				dropped++
				continue
			}
			if pod.LastSeen.IsZero() {
				pod.LastSeen = state.PodHistoryAt
			}
			state.PodHistory = append(state.PodHistory, pod)
		default:
			dropped++
		}
	}
	sort.Slice(state.Snapshots, func(i, j int) bool {
		left, right := state.Snapshots[i], state.Snapshots[j]
		if !left.CapturedAt.Equal(right.CapturedAt) {
			return left.CapturedAt.Before(right.CapturedAt)
		}
		return left.ID < right.ID
	})
	sort.Slice(gaps, func(i, j int) bool {
		left, right := gaps[i].gap, gaps[j].gap
		if !left.From.Equal(right.From) {
			return left.From.Before(right.From)
		}
		if !left.To.Equal(right.To) {
			return left.To.Before(right.To)
		}
		return gaps[i].key < gaps[j].key
	})
	for _, item := range gaps {
		state.Gaps = append(state.Gaps, item.gap)
	}
	sort.Slice(state.PodHistoryGaps, func(i, j int) bool {
		left, right := state.PodHistoryGaps[i], state.PodHistoryGaps[j]
		if !left.To.Equal(right.To) {
			return left.To.Before(right.To)
		}
		return left.Namespace+"\x00"+left.RootUID+"\x00"+left.Reason < right.Namespace+"\x00"+right.RootUID+"\x00"+right.Reason
	})
	sort.Slice(state.Manifests, func(i, j int) bool {
		if !state.Manifests[i].CapturedAt.Equal(state.Manifests[j].CapturedAt) {
			return state.Manifests[i].CapturedAt.Before(state.Manifests[j].CapturedAt)
		}
		return state.Manifests[i].ID < state.Manifests[j].ID
	})
	sort.Slice(state.PodHistory, func(i, j int) bool {
		if !state.PodHistory[i].LastSeen.Equal(state.PodHistory[j].LastSeen) {
			return state.PodHistory[i].LastSeen.Before(state.PodHistory[j].LastSeen)
		}
		return state.PodHistory[i].UID < state.PodHistory[j].UID
	})
	return state, dropped
}

// breakLogCache is the state a store last read or committed, with the digest
// of each stored row, so the next commit sends only what changed.
type breakLogCache struct {
	seq       int64
	state     breaklogs.State
	header    rowDigest
	snapshots map[string]rowDigest
	records   map[storage.KubernetesBreakLogRecordKey]rowDigest
}

// cacheOfRead records the digests of the bytes as stored, so a row stored in
// another encoding is rewritten once, at the next commit.
func cacheOfRead(read storage.KubernetesBreakLogRead, state breaklogs.State) *breakLogCache {
	cache := &breakLogCache{seq: read.Seq, state: state, header: digestOf(read.Header), snapshots: make(map[string]rowDigest, len(read.Snapshots)), records: make(map[storage.KubernetesBreakLogRecordKey]rowDigest, len(read.Records))}
	for _, row := range read.Snapshots {
		cache.snapshots[row.ID] = digestOf(row.Data)
	}
	for _, row := range read.Records {
		cache.records[storage.KubernetesBreakLogRecordKey{Kind: row.Kind, Key: row.Key}] = digestOf(row.Data)
	}
	return cache
}

func cacheOfRows(seq int64, state breaklogs.State, rows breakLogRows) *breakLogCache {
	cache := &breakLogCache{seq: seq, state: state, header: digestOf(rows.header), snapshots: make(map[string]rowDigest, len(rows.snapshots)), records: make(map[storage.KubernetesBreakLogRecordKey]rowDigest, len(rows.records))}
	for id, row := range rows.snapshots {
		cache.snapshots[id] = digestOf(row.Data)
	}
	for key, row := range rows.records {
		cache.records[key] = digestOf(row.Data)
	}
	return cache
}

// diff fills commit with the rows of next that differ from the cached ones
// and the cached rows next no longer has. It reports whether anything, the
// header included, changed.
func (cache *breakLogCache) diff(next breakLogRows, commit *storage.KubernetesBreakLogCommit) bool {
	changed := cache.header != digestOf(next.header)
	commit.Header = next.header
	for id, row := range next.snapshots {
		if digest, ok := cache.snapshots[id]; !ok || digest != digestOf(row.Data) {
			commit.Snapshots = append(commit.Snapshots, row)
		}
	}
	for id := range cache.snapshots {
		if _, ok := next.snapshots[id]; !ok {
			commit.RemovedSnapshots = append(commit.RemovedSnapshots, id)
		}
	}
	for key, row := range next.records {
		if digest, ok := cache.records[key]; !ok || digest != digestOf(row.Data) {
			commit.Records = append(commit.Records, row)
		}
	}
	for key := range cache.records {
		if _, ok := next.records[key]; !ok {
			commit.RemovedRecords = append(commit.RemovedRecords, key)
		}
	}
	sort.Slice(commit.Snapshots, func(i, j int) bool { return commit.Snapshots[i].ID < commit.Snapshots[j].ID })
	sort.Strings(commit.RemovedSnapshots)
	sort.Slice(commit.Records, func(i, j int) bool {
		if commit.Records[i].Kind != commit.Records[j].Kind {
			return commit.Records[i].Kind < commit.Records[j].Kind
		}
		return commit.Records[i].Key < commit.Records[j].Key
	})
	sort.Slice(commit.RemovedRecords, func(i, j int) bool {
		if commit.RemovedRecords[i].Kind != commit.RemovedRecords[j].Kind {
			return commit.RemovedRecords[i].Kind < commit.RemovedRecords[j].Kind
		}
		return commit.RemovedRecords[i].Key < commit.RemovedRecords[j].Key
	})
	return changed || len(commit.Snapshots) > 0 || len(commit.RemovedSnapshots) > 0 || len(commit.Records) > 0 || len(commit.RemovedRecords) > 0
}

// cloneBreakLogState copies a state deeply, so an update on the copy never
// changes the cached state a reader or the next commit starts from.
func cloneBreakLogState(state breaklogs.State) breaklogs.State {
	clone := state
	clone.PodHistoryGaps = append([]breaklogs.Gap(nil), state.PodHistoryGaps...)
	clone.Gaps = append([]breaklogs.Gap(nil), state.Gaps...)
	clone.Snapshots = make([]breaklogs.Snapshot, len(state.Snapshots))
	for i, snapshot := range state.Snapshots {
		snapshot.Lines = append([]breaklogs.Line(nil), snapshot.Lines...)
		clone.Snapshots[i] = snapshot
	}
	if state.Snapshots == nil {
		clone.Snapshots = nil
	}
	clone.Manifests = nil
	for _, manifest := range state.Manifests {
		manifest.Pods = clonePods(manifest.Pods)
		clone.Manifests = append(clone.Manifests, manifest)
	}
	clone.PodHistory = clonePods(state.PodHistory)
	if state.Jobs != nil {
		clone.Jobs = make(map[string]time.Time, len(state.Jobs))
		for id, at := range state.Jobs {
			clone.Jobs[id] = at
		}
	}
	return clone
}

func clonePods(pods []breaklogs.ManifestPod) []breaklogs.ManifestPod {
	if pods == nil {
		return nil
	}
	clone := make([]breaklogs.ManifestPod, len(pods))
	for i, pod := range pods {
		pod.Containers = append([]breaklogs.ManifestContainer(nil), pod.Containers...)
		clone[i] = pod
	}
	return clone
}
