package agent

import (
	"context"

	"github.com/VersusControl/versus-incident/pkg/agent/detectemit"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// emitDetect handles one Unknown / Spike pattern in detect mode through the
// worker's DetectEmitter and returns its outcome label ("emitted" | "cached" |
// "emitted_basic" | "emitted_basic_quota" | "emitted_basic_error" |
// "send_error"), used as a stat suffix in the tick log.
func (w *Worker) emitDetect(
	ctx context.Context,
	source, signalKind, patternID, template, service string,
	frequency int,
	signals []core.Signal,
	verdict core.AgentVerdict,
	prevBaseline float64,
	score, baselineStd float64,
	explanation string,
	fullObservationSeverity ...string,
) string {
	request := DetectRequest{
		Source:       source,
		SignalKind:   signalKind,
		ConditionKey: patternID,
		Title:        template,
		Service:      service,
		Frequency:    frequency,
		Samples:      signals,
		Verdict:      verdict,
		Baseline:     prevBaseline,
		Score:        score,
		BaselineStd:  baselineStd,
		Explanation:  explanation,
	}
	if len(fullObservationSeverity) > 0 {
		request.Severity = fullObservationSeverity[0]
	}
	emitter := w.detectEmitter
	if emitter == nil {
		emitter = w.newDetectEmitter()
	}
	if help := ownTurnOnHelp(); help != "" {
		now := *emitter
		now.TurnOnAI = help
		emitter = &now
	}
	return emitter.Emit(ctx, request)
}

// newDetectEmitter wires the worker's AI bundle, live AI toggle, emitter and
// detect log into the shared emission path. The toggle and the detect log are
// read through the worker on every call, so a runtime change applies to the
// next emission. Evidence is scrubbed with the worker's redactor, the same
// rules its samples went through; without one the built-in rules apply.
func (w *Worker) newDetectEmitter() *DetectEmitter {
	ai := w.ai.DetectAI()
	if ai.Detect != nil {
		ai.Detect = guardedAgent{ai.Detect}
	}
	e := &DetectEmitter{
		AI:        ai,
		AIEnabled: w.effectiveAIEnabled,
		Emitter:   w.emitter,
		Audit:     workerDetectAudit{w: w},
	}
	r := aiSettingsResolver()
	if _, helps := r.(AITurnOnHelper); r != nil && !helps {
		e.TurnOnAI = detectemit.TurnOnAIInAdmin
	}
	if w.redactor != nil {
		e.Scrub = w.redactor.Scrub
	}
	return e
}

// guardedAgent turns a panic of an AI request into an error, so the alert goes
// out with its own text as it does when the provider fails.
type guardedAgent struct{ core.AIAgent }

func (g guardedAgent) Run(ctx context.Context, task core.AITask) (result *core.AICallResult, err error) {
	err = safego.Call("AI request for an alert", func() (err error) {
		result, err = g.AIAgent.Run(ctx, task)
		return err
	})
	return result, err
}

// workerDetectAudit records into whichever detect log the worker holds at the
// time of the call (nil records nothing).
type workerDetectAudit struct{ w *Worker }

func (a workerDetectAudit) Record(event *DetectEvent) { a.w.detect.Record(event) }

func (w *Worker) recordDetectEvent(event *DetectEvent, emission *core.DetectionEmissionResult) {
	event.StampEmission(emission)
	w.detect.Record(event)
}

func observationSeverity(observation core.Observation) string {
	if utils.SeverityRank(observation.StrongestSeverity) > 0 {
		return utils.NormalizeSeverity(observation.StrongestSeverity)
	}
	return strongestSeverity(observation.Samples)
}

// strongestSeverity is the strongest declared severity among signals; see
// detectemit.StrongestSeverity.
func strongestSeverity(signals []core.Signal) string {
	return detectemit.StrongestSeverity(signals)
}
