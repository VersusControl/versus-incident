package index

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

// ComparedReferenceCategories are the reference categories a configuration
// reference change is computed over: what a workload mounts or runs as.
var ComparedReferenceCategories = []string{"config_maps", "secrets", "persistent_volume_claims", "service_accounts"}

// The bound on the full reference list a record keeps beside its trimmed
// References. The list is stored only when References lost a compared name,
// so a record carries at most this much on top of its own budget. A longer
// list keeps its first sorted names and is marked partial; the digest still
// covers every name, so a change is still found, just without every name.
const (
	MaxReferenceSetNames = 256
	MaxReferenceSetBytes = 4 << 10
	referenceDigestBytes = 32
)

// CanonicalReferenceSet turns reference lists into sorted, de-duplicated
// "category/name" entries over the compared categories, so the order a spec
// lists its names in never reads as a change.
func CanonicalReferenceSet(references map[string][]string) []string {
	seen := map[string]bool{}
	var names []string
	for _, category := range ComparedReferenceCategories {
		for _, name := range references[category] {
			entry := category + "/" + name
			if name == "" || seen[entry] {
				continue
			}
			seen[entry] = true
			names = append(names, entry)
		}
	}
	sort.Strings(names)
	return names
}

// ReferenceSetDigest is a stable digest of a canonical reference set. An
// empty set has an empty digest.
func ReferenceSetDigest(canonical []string) string {
	if len(canonical) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(canonical, "\n")))
	return hex.EncodeToString(sum[:referenceDigestBytes/2])
}

// BoundReferenceSet keeps the first sorted entries of a canonical set that
// fit the per-record bound, and reports whether any were left out.
func BoundReferenceSet(canonical []string) ([]string, bool) {
	size := 0
	for position, entry := range canonical {
		size += len(entry) + 1
		if position == MaxReferenceSetNames || size > MaxReferenceSetBytes {
			return append([]string(nil), canonical[:position]...), true
		}
	}
	return append([]string(nil), canonical...), false
}

// SetReferences records the digest of an object's full reference set and,
// when the record's own References lost a compared name, the bounded full
// list beside them.
func (record *Record) SetReferences(canonical []string) {
	record.ReferencesDigest = ReferenceSetDigest(canonical)
	record.ReferenceSet, record.ReferenceSetPartial = nil, false
	if record.ReferencesDigest == "" || ReferenceSetDigest(CanonicalReferenceSet(record.References)) == record.ReferencesDigest {
		return
	}
	record.ReferenceSet, record.ReferenceSetPartial = BoundReferenceSet(canonical)
}

// FullReferences returns the record's full canonical reference set and
// whether it holds every name the digest covers.
func (record Record) FullReferences() ([]string, bool) {
	if len(record.ReferenceSet) > 0 || record.ReferenceSetPartial {
		names := append([]string(nil), record.ReferenceSet...)
		return names, !record.ReferenceSetPartial && ReferenceSetDigest(names) == record.ReferencesDigest
	}
	names := CanonicalReferenceSet(record.References)
	return names, ReferenceSetDigest(names) == record.ReferencesDigest
}

func validReferenceSet(record Record) bool {
	if len(record.ReferencesDigest) > referenceDigestBytes || strings.Trim(record.ReferencesDigest, "0123456789abcdef") != "" {
		return false
	}
	if len(record.ReferenceSet) > MaxReferenceSetNames {
		return false
	}
	size := 0
	for _, entry := range record.ReferenceSet {
		size += len(entry) + 1
		if !validText(entry, 128+1+253) {
			return false
		}
	}
	return size <= MaxReferenceSetBytes
}
