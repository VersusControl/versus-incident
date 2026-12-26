package detectemit

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/VersusControl/versus-incident/pkg/core"
)

// HeuristicMarker is stamped into every deterministic Summary so an operator
// reading the incident is never misled into thinking an AI model analyzed it.
// It is the honesty contract of the AI-free detect path.
const HeuristicMarker = "This text was written without AI."

// TemplatedFinding builds a core.AIFinding from a brain verdict WITHOUT
// calling any AI. It is the templated alert the worker sends whenever AI is
// off, quota-limited, or errors, so a brain-detected anomaly is never silently
// dropped. It fills the same detect-mode fields the AI path fills (Title,
// Summary, Severity, Category, Suggestions, SampleIDs) using only data already
// on the AgentResult plus the worker's deviation score/std. Confidence stays 0,
// which is none: it is a model's rating of its own text.
//
// It is pure: no I/O, no clock, no globals — every output is a function of its
// inputs, which makes it fully unit-testable and reproducible.
//
// Redaction guarantee: it only ever reads already-redacted sample Messages via
// SampleMessages; it never touches Signal.Raw.
func TemplatedFinding(
	result core.AgentResult,
	verdict core.AgentVerdict,
	service string,
	score, baselineStd float64,
	explanation string,
) *core.AIFinding {
	svc := resolveSubjectService(result, service)
	sigma := deviationSigma(score, baselineStd)

	f := &core.AIFinding{
		Title:       deterministicTitle(result, verdict, svc, score),
		Summary:     deterministicSummary(result, verdict, svc, explanation),
		Severity:    severityFromSigma(baselineStd, sigma),
		Category:    "anomaly",
		Suggestions: []string{templatedSuggestion(result)},
		SampleIDs:   deterministicSampleIDs(result),
	}

	// Honour an operator-declared severity as a floor exactly as the AI path
	// does. This makes the builder self-consistent for unit tests; send() also
	// applies the same clamp, so the two never disagree.
	clampSeverityFloor(f, result.RuleSeverity)
	return f
}

// TurnOnAIInConfig says how to have AI write these texts where AI is set up in
// the config file.
const TurnOnAIInConfig = "To have AI explain alerts like this one, set agent.ai.enable to true and agent.ai.api_key to your AI provider's key in config.yaml."

// TurnOnAIInAdmin says the same where AI is set up in the app.
const TurnOnAIInAdmin = "To have AI explain alerts like this one, turn on AI and add your AI provider's key in Admin > AI provider."

// templatedSuggestion is the next step that fits any detection. It names the
// sample signals only when the alert lists some.
func templatedSuggestion(result core.AgentResult) string {
	if len(SampleMessages(result.SampleSignals, 1)) > 0 {
		return "Read the sample signals in this alert, then check what was deployed or changed just before it."
	}
	return "Check what was deployed or changed just before this alert."
}

// plainObservation says what was detected when the detector gave no
// explanation of its own.
func plainObservation(result core.AgentResult, verdict core.AgentVerdict, svc string) string {
	times := fmt.Sprintf("%d times", result.Frequency)
	if result.Frequency == 1 {
		times = "once"
	}
	logs := isLogs(result)
	switch {
	case verdict == core.VerdictUnknown && logs:
		return fmt.Sprintf("A log message not seen before appeared %s in %s.", times, svc)
	case verdict == core.VerdictUnknown:
		return fmt.Sprintf("Something not seen before was measured in %s.", svc)
	case logs:
		return fmt.Sprintf("A log message appeared more often than usual in %s: %s.", svc, times)
	}
	return fmt.Sprintf("A measured value of %s is far from its usual level.", svc)
}

// deviationSigma returns the deviation magnitude in standard deviations. The
// brains already report the verdict score as a z-score against the learned
// baseline, so the magnitude is |score|; dividing by the spread again would
// scale it by 1/std. A non-positive baselineStd means the dispersion is
// unknown (e.g. a log novelty verdict with no learned spread), signalled by a
// zero sigma so callers treat it as indeterminate.
func deviationSigma(score, baselineStd float64) float64 {
	if baselineStd <= 0 {
		return 0
	}
	return math.Abs(score)
}

// severityFromSigma maps deviation magnitude to a canonical severity. With an
// unknown dispersion (baselineStd<=0) there is no honest magnitude, so it
// defaults to medium. Otherwise: >=5 critical, >=3 high, else medium.
func severityFromSigma(baselineStd, sigma float64) string {
	if baselineStd <= 0 {
		return "medium"
	}
	switch {
	case sigma >= 5:
		return "critical"
	case sigma >= 3:
		return "high"
	default:
		return "medium"
	}
}

// resolveSubjectService picks the incident's service label, staying robust when
// the observation carries no discovered service: it falls back to the first
// sample signal's Source, then the pattern id, then a generic placeholder.
func resolveSubjectService(result core.AgentResult, service string) string {
	if service != "" {
		return service
	}
	for _, s := range result.SampleSignals {
		if s.Source != "" {
			return s.Source
		}
	}
	if readable(result.PatternID) {
		return result.PatternID
	}
	return "unknown-service"
}

// titleSubject picks the most descriptive label available for the anomaly: the
// logical signal name a metric/trace source stamps, then the pattern template,
// then the pattern id.
func titleSubject(result core.AgentResult) string {
	for _, s := range result.SampleSignals {
		if s.Fields != nil {
			if v, ok := s.Fields[core.FieldSignal].(string); ok && v != "" {
				return v
			}
		}
	}
	if result.Template != "" {
		return result.Template
	}
	if readable(result.PatternID) {
		return result.PatternID
	}
	return "anomaly"
}

// readable reports whether an ID can be shown. The ID of a metric or a trace
// joins its parts with a character that has no form.
func readable(id string) bool {
	return id != "" && !strings.ContainsFunc(id, unicode.IsControl)
}

// maxTitleSubjectBytes bounds the message or signal name in a title.
const maxTitleSubjectBytes = 120

// deterministicTitle says what happened, in which service, and to what. The
// numbers are in the summary.
func deterministicTitle(result core.AgentResult, verdict core.AgentVerdict, svc string, score float64) string {
	what := "Spike"
	switch {
	case verdict == core.VerdictUnknown && isLogs(result):
		what = "New log message"
	case verdict == core.VerdictUnknown:
		what = "New signal"
	case score < 0:
		what = "Drop"
	}
	return fmt.Sprintf("%s in %s: %s", what, svc, shortSubject(titleSubject(result)))
}

func isLogs(result core.AgentResult) bool {
	return result.SignalKind == "" || result.SignalKind == "logs"
}

// shortSubject is a title's subject on one line, cut after a whole word where
// it has one in the second half.
func shortSubject(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxTitleSubjectBytes {
		return s
	}
	cut := truncateUTF8(s, maxTitleSubjectBytes)
	if s[len(cut)] != ' ' {
		if i := strings.LastIndexByte(cut, ' '); i >= maxTitleSubjectBytes/2 {
			cut = cut[:i]
		}
	}
	return strings.TrimSpace(cut) + "…"
}

// displayUnit is what a metric or trace value is multiplied by and followed
// with, to read as the Agent Learning view shows it: a unit the source stated
// is kept as is ("Percent" reads "%"); otherwise the golden-signal name
// decides. Error rates are 0–1 fractions shown as percent, metric latencies
// are seconds shown as milliseconds (trace latencies are already
// milliseconds), and traffic is requests a second.
func displayUnit(signalKind string, samples []core.Signal) (scale float64, unit string) {
	isTrace := signalKind == "traces"
	signal := ""
	for _, s := range samples {
		if s.Fields == nil {
			continue
		}
		if v, ok := s.Fields[core.FieldSignal].(string); ok && signal == "" {
			signal = v
		}
		if v, ok := s.Fields[core.FieldUnit].(string); ok && unit == "" {
			unit = strings.TrimSpace(v)
		}
	}
	if strings.EqualFold(unit, "percent") {
		return 1, "%"
	}
	if unit != "" {
		return 1, " " + unit
	}
	name := strings.ToLower(strings.TrimSpace(signal))
	switch {
	case strings.HasPrefix(name, "saturation") || strings.HasPrefix(name, "gauge:"):
		return 1, ""
	case strings.Contains(name, "error"):
		return 100, "%"
	case strings.Contains(name, "latency") || strings.Contains(name, "p99") || strings.Contains(name, "duration"):
		if isTrace {
			return 1, " ms"
		}
		return 1000, " ms"
	case strings.Contains(name, "rate") || strings.Contains(name, "rps") ||
		strings.Contains(name, "request") || strings.Contains(name, "traffic") ||
		strings.Contains(name, "throughput"):
		return 1, " requests a second"
	default:
		return 1, ""
	}
}

// deterministicSummary renders a templated one-liner, the honesty marker, and
// up to three ALREADY-REDACTED sample messages. It never reads Signal.Raw.
func deterministicSummary(
	result core.AgentResult,
	verdict core.AgentVerdict,
	svc string,
	explanation string,
) string {
	var b strings.Builder
	line := explanation
	if line == "" {
		line = plainObservation(result, verdict, svc)
	}
	b.WriteString(line)
	b.WriteString("\n")
	b.WriteString(HeuristicMarker)

	if samples := SampleMessages(result.SampleSignals, 3); len(samples) > 0 {
		b.WriteString("\nSample signals:")
		for _, s := range samples {
			b.WriteString("\n- ")
			b.WriteString(truncateString(s, 200))
		}
	}
	return b.String()
}

// deterministicSampleIDs returns traceability ids for the finding. The pattern
// id is the stable anchor; sample signals carry no stable id of their own, so
// the pattern id is the sole entry when present.
func deterministicSampleIDs(result core.AgentResult) []string {
	if result.PatternID == "" {
		return nil
	}
	return []string{result.PatternID}
}

// MaxSummaryEvidenceLines caps how many evidence items the templated summary lists.
// MaxSummaryEvidenceLines is how many evidence items a templated summary
// lists before its closing "… N more" line.
const MaxSummaryEvidenceLines = 10

// addSubjectAndEvidence copies a request's subject and already-scrubbed
// evidence into a finding. The subject always replaces the finding's own, so
// an empty request subject clears one a model reply may carry. For a
// templated finding (inSummary) both are also added to the summary text.
// With no subject and no evidence the text and evidence are unchanged.
// total is how many evidence items the request held before any were left
// out; the summary's closing count is taken from it.
func addSubjectAndEvidence(f *core.AIFinding, subject core.FindingSubject, evidence []core.EvidenceItem, total int, inSummary bool) {
	if f == nil {
		return
	}
	f.Subject = subject
	if subject.IsZero() && len(evidence) == 0 {
		return
	}
	if len(evidence) > 0 {
		// Clip first: never write into a backing array the cache or the
		// model's result may share.
		f.Evidence = append(slices.Clip(f.Evidence), evidence...)
	}
	if !inSummary {
		return
	}
	// What the summary states already is not said again.
	stated := func(item core.EvidenceItem) bool { return statedIn(f.Summary, item) }
	if left := slices.DeleteFunc(slices.Clone(evidence), stated); len(left) < len(evidence) {
		total -= len(evidence) - len(left)
		evidence = left
	}
	var b strings.Builder
	b.WriteString(f.Summary)
	if name := strings.TrimSpace(subject.Kind + " " + subject.Name); name != "" && !strings.Contains(f.Summary, name) {
		b.WriteString("\nSubject: ")
		b.WriteString(name)
	}
	if len(evidence) > 0 {
		b.WriteString("\nEvidence:")
		for i, item := range evidence {
			if i == MaxSummaryEvidenceLines {
				if rest := total - i; rest > 0 {
					fmt.Fprintf(&b, "\n- … %d more", rest)
				}
				break
			}
			b.WriteString("\n- ")
			b.WriteString(truncateString(item.Line(), 200))
		}
	}
	f.Summary = b.String()
}

// statedIn reports whether text already holds all an evidence item says.
func statedIn(text string, item core.EvidenceItem) bool {
	return item.Summary != "" && item.Detail == "" && strings.Contains(text, item.Summary)
}

// maxMeasuredTextBytes bounds the detector's own sentence in front of a
// summary the model wrote.
const maxMeasuredTextBytes = 2 << 10

// Bounds of what a model adds to a measured alert, so that a long reply
// leaves room for it in a chat message.
const (
	maxModelTitleBytes      = 200
	maxModelSummaryBytes    = 1200
	maxModelSuggestions     = 5
	maxModelSuggestionBytes = 300
)

// limitModelText shortens the title, summary and suggestions a model wrote.
func limitModelText(f *core.AIFinding) {
	if f == nil {
		return
	}
	short := func(s string, n int) string {
		if len(s) <= n {
			return s
		}
		return strings.TrimSpace(truncateUTF8(s, n)) + "… (shortened)"
	}
	f.Title = truncateString(f.Title, maxModelTitleBytes)
	f.Summary = short(f.Summary, maxModelSummaryBytes)
	var suggestions []string
	for _, s := range f.Suggestions[:min(len(f.Suggestions), maxModelSuggestions)] {
		suggestions = append(suggestions, short(s, maxModelSuggestionBytes))
	}
	f.Suggestions = suggestions
}

// addMeasured puts what the detector measured in front of the summary a model
// wrote: its own sentence, then the evidence that sentence does not state
// already. It comes first so that neither a long nor a misleading reply can
// push it out of a notification. The text is already redacted.
func addMeasured(f *core.AIFinding, explanation string, evidence []core.EvidenceItem, total int) {
	if f == nil {
		return
	}
	var parts []string
	if explanation != "" {
		text := truncateUTF8(explanation, maxMeasuredTextBytes)
		if text != explanation {
			text += "…"
		}
		parts = append(parts, text)
	}
	listed := 0
	for i, item := range evidence {
		if statedIn(explanation, item) {
			continue
		}
		if listed == MaxSummaryEvidenceLines {
			parts = append(parts, fmt.Sprintf("- … %d more", total-i))
			break
		}
		parts = append(parts, "- "+truncateString(item.Line(), 200))
		listed++
	}
	if len(parts) == 0 {
		return
	}
	f.Summary = strings.Join(parts, "\n") + "\n\n" + f.Summary
}
