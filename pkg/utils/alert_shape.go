package utils

import (
	"fmt"
	"reflect"
	"strconv"
)

// The functions in this file let a message template read an alert whose fields
// have another type than it expects. What does not fit becomes empty, or text,
// and never ends the template.

// Fields is v when it holds named fields, and an empty set of them otherwise.
func Fields(v interface{}) map[string]interface{} {
	switch fields := v.(type) {
	case map[string]interface{}:
		return fields
	case *map[string]interface{}:
		if fields != nil {
			return *fields
		}
	case TemplateDict:
		return fields
	}
	out := map[string]interface{}{}
	if m := reflect.ValueOf(v); m.Kind() == reflect.Map && m.Type().Key().Kind() == reflect.String {
		for _, key := range m.MapKeys() {
			out[key.String()] = m.MapIndex(key).Interface()
		}
	}
	return out
}

// ListOf is the entries of v: of a list its own, of nothing none, and of any
// other value that value.
func ListOf(v interface{}) []interface{} {
	switch list := v.(type) {
	case nil:
		return nil
	case []interface{}:
		return list
	}
	list := reflect.ValueOf(v)
	if list.Kind() != reflect.Slice && list.Kind() != reflect.Array {
		return []interface{}{v}
	}
	out := make([]interface{}, list.Len())
	for i := range out {
		out[i] = list.Index(i).Interface()
	}
	return out
}

// maxAlertEntries is how many entries of one list a template gets. The text of
// so many alerts is several times what a chat channel shows. Without it a small
// alert with a very long list would take a lot of memory.
const maxAlertEntries = 1000

// AlertEntries is the alerts of a webhook, each with named fields. An entry
// that is only a text becomes the description of an alert. Entries over
// maxAlertEntries are left out; EntriesLeftOut counts them.
func AlertEntries(v interface{}) []interface{} {
	out := make([]interface{}, 0, min(entryCount(v), maxAlertEntries))
	eachEntry(v, func(item interface{}) bool {
		if reflect.ValueOf(item).Kind() != reflect.Map {
			item = map[string]interface{}{"annotations": map[string]interface{}{"description": templateText(item)}}
		}
		out = append(out, Fields(item))
		return len(out) < maxAlertEntries
	})
	return out
}

// EntriesLeftOut is how many entries of v AlertEntries leaves out.
func EntriesLeftOut(v interface{}) int { return max(entryCount(v)-maxAlertEntries, 0) }

// EntriesNote says that a list has more alerts than the message shows, and is
// empty when AlertEntries has them all.
func EntriesNote(v interface{}) string {
	if EntriesLeftOut(v) == 0 {
		return ""
	}
	return fmt.Sprintf("This message holds %s alerts, and only the first ones are shown here. Open the incident in Versus to see them all.", thousands(entryCount(v)))
}

func thousands(n int) string {
	text := strconv.Itoa(n)
	for i := len(text) - 3; i > 0; i -= 3 {
		text = text[:i] + "," + text[i:]
	}
	return text
}

func entryCount(v interface{}) (n int) {
	eachEntry(v, func(interface{}) bool { n++; return true })
	return n
}

// eachEntry calls visit for each entry of v that is not null, as ListOf has
// them, until visit returns false.
func eachEntry(v interface{}, visit func(interface{}) bool) {
	if v == nil {
		return
	}
	if items, ok := v.([]interface{}); ok {
		for _, item := range items {
			if item != nil && !visit(item) {
				return
			}
		}
		return
	}
	list := reflect.ValueOf(v)
	if list.Kind() != reflect.Slice && list.Kind() != reflect.Array {
		visit(v)
		return
	}
	for i := range list.Len() {
		if item := list.Index(i).Interface(); item != nil && !visit(item) {
			return
		}
	}
}

// TwoDecimals is a number with two decimals, and any other value as it is.
func TwoDecimals(v interface{}) string {
	switch n := reflect.ValueOf(v); n.Kind() {
	case reflect.Float32, reflect.Float64:
		return fmt.Sprintf("%.2f", n.Float())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return fmt.Sprintf("%.2f", float64(n.Int()))
	}
	return templateText(v)
}
