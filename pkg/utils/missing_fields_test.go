package utils

import (
	"strings"
	"testing"
	"text/template"
)

// A field that an alert does not have is an empty text in every function that
// writes one, so a message shows nothing in its place, and default and or see
// that it is missing.
func TestAMissingFieldIsAnEmptyText(t *testing.T) {
	for body, want := range map[string]string{
		"{{ toString .x }}": "", "{{ escapeHTML .x }}": "", "{{ html .x }}": "", "{{ js .x }}": "", "{{ print .x }}": "", "{{ println .x }}": "\n",
		`{{ printf "%v" .x }}`: "", `{{ printf "%s and %v" .x "b" }}`: " and b", `{{ print "a" .x "b" }}`: "ab", `{{ .x | format "15:04" }}`: "", `{{ add "a" .x }}`: "a", "{{ add 1 2 }}": "3",
		"{{ escapeSlack .x }}": "", "{{ escapeTeams .x }}": "", "{{ escapeLark .x }}": "", "{{ codeSpan .x }}": "", "{{ codeBlock .x }}": "", "{{ larkCode .x }}": "",
		"{{ linkURL .x }}": "", "{{ slackURL .x }}": "", "{{ markdownURL .x }}": "", "{{ twoDecimals .x }}": "", "{{ verdictLabel .x }}": "",
		`{{ join (stringSlice .list) "," }}`: "a,,b",
		`{{ default .x "d" }}`:               "d", `{{ default (toString .x) "d" }}`: "d", `{{ default (escapeHTML .x) "d" }}`: "d", `{{ or (toString .x) "d" }}`: "d",
		`{{ if eq (toString .x) "critical" }}a{{ else }}b{{ end }}`: "b", `{{ upper (toString .x) }}`: "", `{{ contains (toString .x) "a" }}`: "false",
		// A value that is there stays as it is, also one that says so itself.
		"{{ toString .no }}|{{ escapeHTML .zero }}|{{ print .zero .no }}|{{ toString .said }}": "false|0|0 false|<nil>",
	} {
		var out strings.Builder
		data := map[string]interface{}{"no": false, "zero": 0, "said": "<nil>", "list": []interface{}{"a", nil, "b"}}
		if err := template.Must(template.New("t").Funcs(GetTemplateFuncMaps()).Parse(body)).Execute(&out, data); err != nil || out.String() != want {
			t.Errorf("%s is %q, %v; want %q", body, out.String(), err, want)
		}
	}
}
