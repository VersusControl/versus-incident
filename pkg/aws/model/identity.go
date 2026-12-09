package model

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// AccessKey is one access key of an IAM user or the root user, as the
// credential report lists it: its slot (1 or 2), whether it is active, when
// it was created or last rotated, and when it was last used. A zero
// LastUsed means it was never used, or IAM does not know.
type AccessKey struct {
	Slot     int
	Active   bool
	Created  time.Time
	LastUsed time.Time
}

// EncodeAccessKeys writes keys as AttrAccessKeys holds them, by slot:
// "1:active:2024-01-02T03:04:05Z:2026-11-20T00:00:00Z;2:inactive:...:-".
func EncodeAccessKeys(keys []AccessKey) string {
	sorted := append([]AccessKey(nil), keys...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left].Slot < sorted[right].Slot })
	parts := make([]string, 0, len(sorted))
	for _, key := range sorted {
		state := "inactive"
		if key.Active {
			state = "active"
		}
		parts = append(parts, strconv.Itoa(key.Slot)+":"+state+":"+stamp(key.Created)+":"+stamp(key.LastUsed))
	}
	return strings.Join(parts, ";")
}

// DecodeAccessKeys reads an AttrAccessKeys value. A part it cannot read is
// left out.
func DecodeAccessKeys(value string) []AccessKey {
	var out []AccessKey
	for _, part := range strings.Split(value, ";") {
		// Times hold colons, so the slot and state are cut first and the
		// two times are split on the "Z:" between them.
		slot, rest, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		state, times, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}
		number, err := strconv.Atoi(slot)
		if err != nil || (state != "active" && state != "inactive") {
			continue
		}
		created, used, ok := splitStamps(times)
		if !ok {
			continue
		}
		out = append(out, AccessKey{Slot: number, Active: state == "active", Created: created, LastUsed: used})
	}
	return out
}

// stamp writes a time for AttrAccessKeys: RFC 3339 in UTC, or "-" for none.
func stamp(at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return at.UTC().Format(time.RFC3339)
}

// splitStamps reads the two times of one key: "<created>:<last used>",
// each RFC 3339 or "-".
func splitStamps(value string) (time.Time, time.Time, bool) {
	var first, second string
	switch {
	case strings.HasPrefix(value, "-:"):
		first, second = "-", value[2:]
	default:
		index := strings.Index(value, "Z:")
		if index < 0 {
			return time.Time{}, time.Time{}, false
		}
		first, second = value[:index+1], value[index+2:]
	}
	created, ok := parseStamp(first)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	used, ok := parseStamp(second)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	return created, used, true
}

func parseStamp(value string) (time.Time, bool) {
	if value == "-" {
		return time.Time{}, true
	}
	at, err := time.Parse(time.RFC3339, value)
	return at.UTC(), err == nil
}
