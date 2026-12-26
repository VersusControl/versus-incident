package safegotest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// senderFields are the fields of CloudWatch, and those that senders of every kind
// use.
var senderFields = []string{"alert_name", "alerts", "commonLabels", "description", "labels", "message",
	"AWSAccountId", "AlarmArn", "AlarmDescription", "AlarmName", "Dimensions", "NewStateReason", "NewStateValue", "Region", "StateChangeTime", "Trigger"}

// A field that Versus sets or trusts is on a list, so the intake drops it when a
// sender must not set it.
func TestEveryFieldOfAnAlertIsListed(t *testing.T) {
	// The answer to a sender has a routing_notice; nothing reads one from an alert.
	names := append(slices.Clone(senderFields), "routing_notice")
	// The content of the chat page is an element of the page.
	found, err := UnlistedAlertFields("../../..", names, "pkg/common/email.go", "ui/src/pages/ChatPage.tsx")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("a sender could set these:\n%s", strings.Join(found, "\n"))
	}
}

func TestUnlistedAlertFieldsFindsEachForm(t *testing.T) {
	for _, test := range []struct{ file, text, found string }{
		{"p.go", "package p\n\nfunc f(content map[string]any) { content[\"PageLink\"] = 1 }\n", "PageLink"},
		{"p.go", "package p\n\nfunc f(content map[string]any) any { return content[\"PageLink\"] }\n", "PageLink"},
		{"p.go", "package p\n\nconst key = \"PageLink\"\n\nfunc f(content map[string]any) { content[key] = 1 }\n", "PageLink"},
		{"p.go", "package p\n\nvar content = map[string]interface{}{\"PageLink\": 1}\n", "PageLink"},
		{"p.go", "package p\n\nvar content = map[string]any{\"AckURL\": 1, \"title\": 2, \"AlarmName\": 3}\nvar kinds = map[string]bool{\"PageLink\": true}\n", ""},
		{"config/a.tmpl", "{{ if and .PageLink }}x{{ end }}", "PageLink"},
		{"config/a.tmpl", "{{ range .alerts }}{{ $.PageLink }}{{ end }}", "PageLink"},
		{"config/a.tmpl", "See .PageLink {{ $unified.PageLink }}{{ .AckURL }}", ""},
		{"ui/src/pages/A.tsx", "const a = content.PageLink;", "PageLink"},
		{"ui/src/pages/A.tsx", "const a = pickString(content, \"PageLink\", \"x\");", "PageLink"},
		{"ui/src/pages/A.tsx", "const a = pickString(agentContent, \"page_link\");", "page_link"},
		{"ui/src/pages/A.tsx", "const a = pickString(content, \"verdict\", \"summary\", \"message\", \"title\");", "title"},
		{"ui/src/lib/a.ts", "const a = pick(content, \"page_link\", isText);", "page_link"},
		{"ui/src/lib/a.ts", "const a = pickNumber(\n  content,\n  \"pageLink\",\n);", "pageLink"},
		{"ui/src/lib/a.ts", "const a = content[\"page_link\"] ?? content?.[\"summary\"];", "page_link"},
		{"ui/src/lib/a.ts", "const a = content?.page_link;", "page_link"},
		{"ui/src/lib/a.ts", "const a = turn.content.trim();", ""},
		{"ui/src/lib/a.test.ts", "const a = content.PageLink;", ""},
		{"ui/src/lib/a.d.ts", "const a = content.PageLink;", "PageLink"},
		{"config/a.tmpl", "{{ .ack_url }}", "ack_url"},
		{"config/a.tmpl", "{{ .pattern_id }}{{ .runbook_url }}", ""},
		{"p.go", "package p\n\nfunc f(content map[string]any) any { return content[\"agent_url\"] }\n", "agent_url"},
		{"p.go", "package p\n\nfunc f(content map[string]any) any { return content[\"runbook_url\"] }\n", ""},
		{"ui/tests/e2e/a.spec.ts", "const a = content.PageLink;", ""},
		{"ui/src/pages/A.test.tsx", "const a = content.PageLink;", ""},
	} {
		root := write(t, "package q\n")
		path := filepath.Join(root, filepath.FromSlash(test.file))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(test.text), 0o600); err != nil {
			t.Fatal(err)
		}
		found, err := UnlistedAlertFields(root, senderFields)
		if err != nil || (len(found) > 0) != (test.found != "") || len(found) > 0 && !strings.Contains(found[0], test.found) {
			t.Errorf("%s: %s: found %q, %v", test.file, test.text, found, err)
		}
	}
}
