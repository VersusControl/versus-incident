package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// linkFields are the incident fields that lead back to Versus. They are left
// whole when a request has to be made smaller.
var linkFields = []string{"AckURL", "Links", "TimelineURL", "AgentURL"}

// maxLinkFieldBytes is the most one of them takes; a sender of an alert can
// use the same names for anything.
const maxLinkFieldBytes = 4 << 10

const shortenedMark = "… (shortened)"

// fieldSteps are the bounds a field is cut to, step after step, until the
// request fits: the bytes of each text and the entries of each list. After the
// last one a field is empty.
var fieldSteps = []struct{ text, items int }{{8000, 100}, {2000, 50}, {500, 20}, {120, 5}, {0, 0}}

// FitFields returns the fields of an incident as at most limit bytes of JSON.
// Within the limit they are returned as they are. Over it the largest are
// shortened first, and keep their names and kinds, so that what reads them
// goes on working. A field is dropped only when all of them, emptied, are
// still too large. The links back to Versus stay whole. fields is not changed.
func FitFields(fields map[string]interface{}, limit int) (map[string]interface{}, error) {
	type entry struct {
		name  string
		value interface{}
		size  int
		fixed bool
	}
	measure := func(name string, value interface{}) (int, error) {
		size, err := jsonSize(value)
		// The colon and the comma count too.
		return jsonStringSize(name) + size + 2, err
	}
	total := 2
	entries := make([]entry, 0, len(fields))
	for name, value := range fields {
		size, err := measure(name, value)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", name, err)
		}
		link := slices.Contains(linkFields, name) && size <= maxLinkFieldBytes
		scalar := false
		switch value.(type) {
		case nil, bool, int, int64, float64, json.Number:
			scalar = true
		}
		entries = append(entries, entry{name, value, size, link || scalar})
		total += size
	}
	if total <= limit {
		return fields, nil
	}
	largestFirst := func() {
		slices.SortFunc(entries, func(a, b entry) int {
			if a.size != b.size {
				return b.size - a.size
			}
			return strings.Compare(a.name, b.name)
		})
	}
	for _, step := range fieldSteps {
		largestFirst()
		for i := range entries {
			e := &entries[i]
			if total <= limit {
				break
			}
			if e.fixed {
				continue
			}
			value := shrink(e.value, step.text, step.items)
			size, err := measure(e.name, value)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", e.name, err)
			}
			if size < e.size {
				total += size - e.size
				e.value, e.size = value, size
			}
		}
	}
	largestFirst()
	out := make(map[string]interface{}, len(entries))
	for _, e := range entries {
		if total > limit && !(slices.Contains(linkFields, e.name) && e.fixed) {
			total -= e.size
			continue
		}
		out[e.name] = e.value
	}
	return out, nil
}

// jsonSize is the length of value as JSON. It builds no copy of the texts, so
// that a large field takes no memory to measure.
func jsonSize(value interface{}) (int, error) {
	// The brackets, and a comma after each entry but the last.
	list := func(n int) int { return 2 + max(n-1, 0) }
	switch v := value.(type) {
	case string:
		return jsonStringSize(v), nil
	case []string:
		if v == nil {
			return len("null"), nil
		}
		size := list(len(v))
		for _, s := range v {
			size += jsonStringSize(s)
		}
		return size, nil
	case []interface{}:
		if v == nil {
			return len("null"), nil
		}
		size := list(len(v))
		for _, item := range v {
			n, err := jsonSize(item)
			if err != nil {
				return 0, err
			}
			size += n
		}
		return size, nil
	case map[string]interface{}:
		if v == nil {
			return len("null"), nil
		}
		size := list(len(v))
		for name, item := range v {
			n, err := jsonSize(item)
			if err != nil {
				return 0, err
			}
			size += jsonStringSize(name) + 1 + n
		}
		return size, nil
	}
	encoded, err := json.Marshal(value)
	return len(encoded), err
}

// invalidByteSize is what the JSON encoder makes of a byte that is no text: an
// escape or the character itself, depending on the version of Go.
var invalidByteSize = func() int {
	encoded, _ := json.Marshal("\xff")
	return len(encoded) - len(`""`)
}()

// jsonStringSize is the length of s as a JSON text, with its quotes.
func jsonStringSize(s string) int {
	size := 2
	for i, r := range s {
		switch {
		case r == '"' || r == '\\' || r == '\b' || r == '\f' || r == '\n' || r == '\r' || r == '\t':
			size += 2
		case r < ' ' || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029':
			size += 6
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], "\uFFFD"):
			size += invalidByteSize
		default:
			size += utf8.RuneLen(r)
		}
	}
	return size
}

// shrink is value with every text cut to text bytes and every list and object
// to items entries, down through all levels. Zero for both leaves an empty
// value of the same kind.
func shrink(value interface{}, text, items int) interface{} {
	switch v := value.(type) {
	case nil, bool, int, int64, float64, json.Number:
		return v
	case string:
		if len(v) <= text {
			return v
		}
		if text == 0 || strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			// Half an address leads nowhere.
			return ""
		}
		return FirstBytes(v, text) + shortenedMark
	case []string:
		out := make([]string, 0, min(len(v), items))
		for _, s := range v[:min(len(v), items)] {
			out = append(out, shrink(s, text, items).(string))
		}
		return out
	case []interface{}:
		out := make([]interface{}, 0, min(len(v), items))
		for _, item := range v[:min(len(v), items)] {
			out = append(out, shrink(item, text, items))
		}
		return out
	case map[string]interface{}:
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		slices.Sort(names)
		out := make(map[string]interface{}, min(len(v), items))
		for _, name := range names[:min(len(v), items)] {
			out[name] = shrink(v[name], text, items)
		}
		return out
	}
	// Any other type is what its JSON says.
	encoded, err := json.Marshal(value)
	if err != nil {
		return value
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var plain interface{}
	if err := decoder.Decode(&plain); err != nil {
		return value
	}
	return shrink(plain, text, items)
}
