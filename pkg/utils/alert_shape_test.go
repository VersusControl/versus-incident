package utils

import (
	"reflect"
	"strings"
	"testing"
)

func TestFieldsAndListsOfAnyValue(t *testing.T) {
	fields := map[string]interface{}{"a": 1}
	for _, tc := range []struct {
		in, want interface{}
	}{{fields, fields}, {&fields, fields}, {TemplateDict(fields), fields}, {map[string]string{"a": "b"}, map[string]interface{}{"a": "b"}}, {map[int]string{1: "b"}, map[string]interface{}{}},
		{nil, map[string]interface{}{}}, {"text", map[string]interface{}{}}, {[]interface{}{1}, map[string]interface{}{}}} {
		if got := Fields(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Fields(%v) = %v", tc.in, got)
		}
	}
	for _, tc := range []struct {
		in   interface{}
		want []interface{}
	}{{nil, nil}, {"a", []interface{}{"a"}}, {[]string{"a", "b"}, []interface{}{"a", "b"}}, {7, []interface{}{7}}, {fields, []interface{}{fields}}} {
		if got := ListOf(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ListOf(%v) = %v", tc.in, got)
		}
	}
	got := AlertEntries([]interface{}{fields, nil, "full"})
	if want := []interface{}{fields, map[string]interface{}{"annotations": map[string]interface{}{"description": "full"}}}; !reflect.DeepEqual(got, want) {
		t.Errorf("AlertEntries = %v", got)
	}
	for _, tc := range []struct {
		in         interface{}
		shown, out int
	}{{make([]int, 1000), 1000, 0}, {make([]int, 1001), 1000, 1}, {make([]interface{}, 5000), 0, 0}, {"a", 1, 0}, {nil, 0, 0}, {make([]map[string]interface{}, 2500), 1000, 1500}} {
		if shown, out, note := len(AlertEntries(tc.in)), EntriesLeftOut(tc.in), EntriesNote(tc.in); shown != tc.shown || out != tc.out || (note != "") != (out > 0) {
			t.Errorf("%T: %d entries, %d left out, note %q", tc.in, shown, out, note)
		}
	}
	for n, want := range map[int]string{7: "7", 1001: "1,001", 123456: "123,456", 1234567: "1,234,567"} {
		if got := thousands(n); got != want {
			t.Errorf("%d reads %q", n, got)
		}
	}
	for in, want := range map[interface{}]string{0.5: "0.50", 3: "3.00", "x": "x", nil: "", true: "true"} {
		if got := TwoDecimals(in); got != want {
			t.Errorf("TwoDecimals(%v) = %q", in, got)
		}
	}
}

func TestPlainTextLeavesOutTheMarkup(t *testing.T) {
	for _, tc := range []struct {
		style    MessageStyle
		in, want string
	}{
		{HTMLStyle, `<b>Down</b> a &lt; b <unknown> <a href="https://a.example/?x=1&amp;y=2">Ack</a> <pre>x</pre>`, "Down a < b <unknown> Ack: https://a.example/?x=1&y=2 x"},
		{HTMLStyle, `<a href='https://a.example'>https://a.example</a> <a href="https://b.example"></a>`, "https://a.example https://b.example"},
		{SlackStyle, "*Down* &lt;!channel&gt; &amp;lt; <https://a.example/?x=1&amp;y=2|Ack> <https://b.example>", "*Down* <!channel> &lt; Ack: https://a.example/?x=1&y=2 https://b.example"},
		{MarkdownStyle, `**Down** \*x\* &#42; &amp; [Ack](https://a.example/?x=1&y=2) [no](link)`, "Down *x* * &amp; Ack: https://a.example/?x=1&y=2 [no](link)"},
		{PlainStyle, "<b>**x**", "<b>**x**"},
	} {
		if got := PlainText(tc.style, tc.in); got != tc.want {
			t.Errorf("%q became %q, want %q", tc.in, got, tc.want)
		}
	}
	ends := strings.Repeat("<a x=", 1<<18)
	if got := PlainText(HTMLStyle, ends); got != ends {
		t.Error("text that is no link was changed")
	}
}
