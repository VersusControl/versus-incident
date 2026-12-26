package utils

import (
	htmltemplate "html/template"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
)

// renderAgentTemplate renders a shipped agent template as its channel does:
// email escapes HTML, the others do not.
func renderAgentTemplate(t *testing.T, path string, content map[string]interface{}) string {
	t.Helper()
	file := filepath.Join("..", "..", path)
	var tmpl interface {
		Execute(io.Writer, any) error
	}
	var err error
	if path == AgentEmailTemplatePath {
		tmpl, err = htmltemplate.New(filepath.Base(path)).Funcs(GetTemplateFuncMaps()).ParseFiles(file)
	} else {
		tmpl, err = template.New(filepath.Base(path)).Funcs(GetTemplateFuncMaps()).ParseFiles(file)
	}
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, &content); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out.String()
}

func logDetection() map[string]interface{} {
	return map[string]interface{}{
		"AlertName": "Checkout DB timeouts", "Summary": "The pool is full.\nThis text was written without AI.",
		"Severity": "high", "Category": "database", "Confidence": 0.5, "Suggestions": []string{"Raise the pool size"},
		"PatternID": "p_abc123", "PatternTemplate": "db timeout <*>", "Frequency": 7, "Baseline": 0.0, "Verdict": "spike",
		"ServiceName": "checkout", "Source": "agent:loki-prod", "Logs": "db timeout 30s", "Status": "firing",
	}
}

// logDetectionMessages is what each shipped template prints for
// logDetection.
var logDetectionMessages = map[string]string{
	AgentSlackTemplatePath: `*🤖 Versus Agent — Checkout DB timeouts*
*🟠 Severity:* HIGH
*Service:* checkout
*Source:* agent:loki-prod
*Category:* database
*Verdict:* Spike
*Confidence:* 0.50

*Summary:*
The pool is full.
This text was written without AI.
*Frequency:* 7 (baseline 0.00)
*Pattern:* ` + "`" + `p_abc123` + "`" + `
*Template:* ` + "`" + `db timeout &lt;*&gt;` + "`" + `

*Suggestions:*
• Raise the pool size

*Sample log:*
` + "`" + `` + "`" + `` + "`" + `
db timeout 30s
` + "`" + `` + "`" + `` + "`" + `
`,
	AgentTelegramTemplatePath: `<b>🤖 Versus Agent — Checkout DB timeouts</b>

<b>🟠 Severity:</b> HIGH
<b>Service:</b> checkout
<b>Source:</b> agent:loki-prod
<b>Category:</b> database
<b>Verdict:</b> Spike
<b>Confidence:</b> 0.50

<b>Summary:</b>
The pool is full.
This text was written without AI.
<b>Frequency:</b> 7 (baseline 0.00)
<b>Pattern:</b> <code>p_abc123</code>
<b>Template:</b> <code>db timeout &lt;*&gt;</code>

<b>Suggestions:</b>
• Raise the pool size

<b>Sample log:</b>
<pre>db timeout 30s</pre>
`,
	AgentMSTeamsTemplatePath: `**🤖 Versus Agent — Checkout DB timeouts**

**🟠 Severity:** HIGH
**Service:** checkout
**Source:** agent:loki-prod
**Category:** database
**Verdict:** Spike
**Confidence:** 0.50

**Summary:**
The pool is full.
This text was written without AI.
**Frequency:** 7 (baseline 0.00)
**Pattern:** ` + "`" + `p_abc123` + "`" + `
**Template:** ` + "`" + `db timeout <*>` + "`" + `

**Suggestions:**
- Raise the pool size

**Sample log:**
` + "`" + `` + "`" + `` + "`" + `
db timeout 30s
` + "`" + `` + "`" + `` + "`" + `
`,
	AgentLarkTemplatePath: `**🤖 Versus Agent — Checkout DB timeouts**

**🟠 Severity:** HIGH
**Service:** checkout
**Source:** agent:loki-prod
**Category:** database
**Verdict:** Spike
**Confidence:** 0.50

**Summary:**
The pool is full.
This text was written without AI.
**Frequency:** 7 (baseline 0.00)
**Pattern:** ` + "`" + `p_abc123` + "`" + `
**Template:** ` + "`" + `db timeout <*>` + "`" + `

**Suggestions:**
- Raise the pool size

**Sample log:**
` + "`" + `` + "`" + `` + "`" + `
db timeout 30s
` + "`" + `` + "`" + `` + "`" + `
`,
	AgentViberTemplatePath: `🤖 Versus Agent — Checkout DB timeouts

🟠 Severity: HIGH
Service: checkout
Source: agent:loki-prod
Category: database
Verdict: Spike
Confidence: 0.50

Summary:
The pool is full.
This text was written without AI.
Frequency: 7 (baseline 0.00)
Pattern: p_abc123
Template: db timeout <*>

Suggestions:
- Raise the pool size

Sample log:
db timeout 30s
`,
	AgentEmailTemplatePath: `<!DOCTYPE html>
<html>
<head><meta charset="UTF-8"><title>Versus Agent — Checkout DB timeouts</title></head>
<body style="font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif; color:#222; max-width: 720px; margin: 0 auto; padding: 16px;">
  <h2 style="margin:0 0 8px 0;">🤖 Versus Agent — Checkout DB timeouts</h2>
  <p style="margin:0 0 16px 0;">
    <span style="display:inline-block; padding:2px 8px; border-radius:4px; background:#E67E22; color:#fff; font-weight:600;">
      HIGH
    </span>
  </p>

  <table style="border-collapse:collapse; width:100%;" cellpadding="6">
    <tr><td style="background:#f5f5f5; width:160px;"><b>Service</b></td><td>checkout</td></tr>
    <tr><td style="background:#f5f5f5;"><b>Source</b></td><td>agent:loki-prod</td></tr>
    <tr><td style="background:#f5f5f5;"><b>Category</b></td><td>database</td></tr>
    <tr><td style="background:#f5f5f5;"><b>Verdict</b></td><td>Spike</td></tr>
    <tr><td style="background:#f5f5f5;"><b>Confidence</b></td><td>0.50</td></tr>
    <tr><td style="background:#f5f5f5;"><b>Frequency</b></td><td>7 (baseline 0.00)</td></tr>
    <tr><td style="background:#f5f5f5;"><b>Pattern</b></td><td><code>p_abc123</code></td></tr>
    <tr><td style="background:#f5f5f5;"><b>Template</b></td><td><code>db timeout &lt;*&gt;</code></td></tr>
  </table>

  <h3 style="margin-top:20px;">Summary</h3>
  <p>The pool is full.<br>
  This text was written without AI.</p>
  <h3>Suggestions</h3>
  <ul>
    <li>Raise the pool size</li>
  </ul>
  <h3>Sample log</h3>
  <pre style="background:#f5f5f5; padding:12px; border-radius:4px; overflow:auto;">db timeout 30s</pre>
</body>
</html>
`,
}

// A log detection keeps every line it had: its pattern, frequency, baseline
// and confidence mean something.
func TestAgentTemplatesPrintALogDetectionInFull(t *testing.T) {
	for path, want := range logDetectionMessages {
		if got := renderAgentTemplate(t, path, logDetection()); got != want {
			t.Errorf("%s printed:\n%s\nwant:\n%s", path, got, want)
		}
	}
}

// A Kubernetes learning finding has no pattern, frequency or baseline, and a
// confidence only when a model wrote the text.
func TestAgentTemplatesLeaveOutWhatAFindingDoesNotHave(t *testing.T) {
	finding := func(summary string, confidence float64) map[string]interface{} {
		content := logDetection()
		content["Confidence"] = confidence
		content["Source"], content["PatternID"], content["PatternTemplate"], content["Logs"] = "anomaly:kubernetes:prod", "sibling|workload|shop/checkout|2026-12-10T09:00:00Z", "", ""
		content["Summary"] = summary
		return content
	}
	for path := range logDetectionMessages {
		own := renderAgentTemplate(t, path, finding("CPU is high.\nThis text was written without AI.", 0))
		written := renderAgentTemplate(t, path, finding("CPU is high.\n\nThe runbook was written without AI.", 0.8))
		for _, text := range []string{own, written} {
			for _, bad := range []string{"sibling|", "anomaly:kubernetes", "baseline", "Frequency", "Verdict", "Pattern", "Template:"} {
				if strings.Contains(text, bad) {
					t.Errorf("%s prints %q for a finding:\n%s", path, bad, text)
				}
			}
			if !strings.Contains(text, "checkout") || !strings.Contains(text, "CPU is high.") {
				t.Errorf("%s lacks the service or the summary:\n%s", path, text)
			}
		}
		if strings.Contains(own, "Confidence") || !strings.Contains(written, "Confidence") {
			t.Errorf("%s: confidence belongs only to text a model wrote:\n%s\n%s", path, own, written)
		}
	}
}

// The email shows the summary's line breaks, and markup in cluster names or
// in a model's text stays text.
func TestAgentEmailKeepsLineBreaksAndEscapesMarkup(t *testing.T) {
	content := logDetection()
	content["AlertName"] = `<img src=x onerror=alert(1)>`
	content["Summary"] = "Workload: <script>alert(1)</script>\n\nSee <a href=\"https://evil.example\">this</a><br>now"
	got := renderAgentTemplate(t, AgentEmailTemplatePath, content)
	start := strings.Index(got, "<h3 style=\"margin-top:20px;\">Summary</h3>")
	_, summary, _ := strings.Cut(got[start:], "<p>")
	summary, _, _ = strings.Cut(summary, "</p>")
	const want = "Workload: &lt;script&gt;alert(1)&lt;/script&gt;<br>\n  <br>\n  See &lt;a href=&#34;https://evil.example&#34;&gt;this&lt;/a&gt;&lt;br&gt;now"
	if summary != want {
		t.Errorf("summary\n%s\nwant\n%s", summary, want)
	}
	for _, bad := range []string{"<script", "<img", "<a href=\"https://evil"} {
		if strings.Contains(got, bad) {
			t.Errorf("the email holds the markup %q", bad)
		}
	}
	delete(content, "Summary")
	if got := renderAgentTemplate(t, AgentEmailTemplatePath, content); !strings.Contains(got, "<p>(no summary)</p>") {
		t.Errorf("an incident with no summary does not say so:\n%s", got)
	}
}
