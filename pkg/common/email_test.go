package common

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
	htmlparser "golang.org/x/net/html"
)

func TestKubernetesIssueEmailHTMLRendererPreservesSignedQueries(t *testing.T) {
	targets := []string{
		"https://versus.invalid/api/ack/incident?expires=123&signature=a%2Bb%2Fc%3D&token=x%26y",
		"https://versus.invalid/agent/kubernetes?cluster=prod&view=timeline&root_uid=root%26uid&namespace=shop",
		"https://versus.invalid/agent/chat?provider=kubernetes&cluster=prod&include_changes=true&issue=pod.failed",
	}
	content := map[string]interface{}{
		"AlertKind": "kubernetes_issue", "PatternID": "kubernetes:pod.failed",
		"AlertName": `Checkout & shop <script>alert("x")</script>`, "AckURL": targets[0],
		"Links": []map[string]string{{"label": "Open timeline", "url": targets[1]}, {"label": "Investigate with DevOps Agent", "url": targets[2]}},
	}
	utils.MarkInternalAlert(content)
	provider := NewEmailProvider(config.EmailConfig{KubernetesIssueTemplatePath: "../../config/kubernetes_issue_email.tmpl"})
	rendered, err := provider.renderAlertTemplate(&m.Incident{Content: &content}, time.Now().Add(utils.MaxRenderTime))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rendered, "&amp;amp;") || strings.Contains(rendered, "<script>") || !strings.Contains(rendered, "Checkout &amp; shop") {
		t.Fatal(rendered)
	}
	document, err := htmlparser.Parse(strings.NewReader(rendered))
	if err != nil {
		t.Fatal(err)
	}
	var links []string
	var visit func(*htmlparser.Node)
	visit = func(node *htmlparser.Node) {
		if node.Type == htmlparser.ElementNode && node.Data == "a" {
			for _, attr := range node.Attr {
				if attr.Key == "href" {
					links = append(links, attr.Val)
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(document)
	if len(links) != len(targets) {
		t.Fatal(links)
	}
	for i, target := range targets {
		if links[i] != target {
			t.Fatalf("link %d changed: %q want %q", i, links[i], target)
		}
		got, _ := url.Parse(links[i])
		want, _ := url.Parse(target)
		if got.Query().Encode() != want.Query().Encode() {
			t.Fatalf("query changed: %v", got.Query())
		}
	}
}

// An email for webhook content that names the Kubernetes issue kind is
// rendered with the channel's own template; only content Versus built and
// marked gets the issue template.
func TestEmailKubernetesIssueTemplateOnlyForContentVersusBuilt(t *testing.T) {
	dir := t.TempDir()
	normal, issue := filepath.Join(dir, "email.tmpl"), filepath.Join(dir, "issue.tmpl")
	if err := os.WriteFile(normal, []byte(`channel template {{ .AlertName }}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(issue, []byte(`issue template {{ .AlertName }}`), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := NewEmailProvider(config.EmailConfig{TemplatePath: normal, KubernetesIssueTemplatePath: issue})
	var webhook map[string]interface{}
	if err := json.Unmarshal([]byte(`{"AlertKind":"kubernetes_issue","AlertName":"disk full","InternalAlert":true}`), &webhook); err != nil {
		t.Fatal(err)
	}
	built := map[string]interface{}{"AlertKind": "kubernetes_issue", "AlertName": "disk full"}
	utils.MarkInternalAlert(built)
	for content, want := range map[*map[string]interface{}]string{&webhook: "channel template disk full", &built: "issue template disk full"} {
		rendered, err := provider.renderAlertTemplate(&m.Incident{Content: content}, time.Now().Add(utils.MaxRenderTime))
		if err != nil {
			t.Fatal(err)
		}
		if rendered != want {
			t.Errorf("rendered %q for %v, want %q", rendered, *content, want)
		}
	}
}
