package detectemit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/core"
)

// A request's claim guard reaches the Emitter on the result, unchanged, on
// the same emission path as an unguarded request; the Emitter's refusal is
// a send error. A request without a guard hands on none.
func TestEmitHandsTheClaimGuardToTheEmitter(t *testing.T) {
	errStale := errors.New("claimer no longer holds its lease")
	guardCalls := 0
	guard := func(context.Context, *sql.Tx) error { guardCalls++; return errStale }

	var got func(context.Context, *sql.Tx) error
	emitter := &DetectEmitter{
		Logf: func(string, ...any) {},
		Emitter: func(_ *core.AIFinding, r core.AgentResult, _, _ string) error {
			got = r.ClaimGuard
			if r.ClaimGuard == nil {
				return nil
			}
			return r.ClaimGuard(context.Background(), nil)
		},
	}
	request := DetectRequest{Source: "prom", SignalKind: "metrics", ConditionKey: "guarded", Title: "latency", Service: "checkout",
		Frequency: 1, Verdict: core.VerdictSpike, Severity: "high", ClaimGuard: guard}

	if outcome := emitter.Emit(t.Context(), request); outcome != "send_error" {
		t.Fatalf("refused claim outcome = %q, want send_error", outcome)
	}
	if got == nil || guardCalls != 1 {
		t.Fatalf("emitter got guard %t, guard ran %d times; want the request's guard run once", got != nil, guardCalls)
	}

	request.ClaimGuard = nil
	if outcome := emitter.Emit(t.Context(), request); outcome != "emitted_basic" || got != nil {
		t.Fatalf("unguarded outcome = %q, guard handed on %t", outcome, got != nil)
	}
}

type emitContextKey struct{}

// A ContextEmitter delivers instead of Emitter and gets Emit's context.
func TestEmitPassesItsContextToTheContextEmitter(t *testing.T) {
	var got any
	plainCalls := 0
	emitter := &DetectEmitter{
		Logf:    func(string, ...any) {},
		Emitter: func(*core.AIFinding, core.AgentResult, string, string) error { plainCalls++; return nil },
		ContextEmitter: func(ctx context.Context, _ *core.AIFinding, _ core.AgentResult, _, _ string) error {
			got = ctx.Value(emitContextKey{})
			return nil
		},
	}
	ctx := context.WithValue(t.Context(), emitContextKey{}, "caller")
	outcome := emitter.Emit(ctx, DetectRequest{Source: "prom", SignalKind: "metrics", ConditionKey: "ctx", Title: "latency",
		Service: "checkout", Frequency: 1, Verdict: core.VerdictSpike, Severity: "high"})
	if outcome != "emitted_basic" || got != "caller" || plainCalls != 0 {
		t.Fatalf("outcome=%q context value=%v plain emitter calls=%d; want the context emitter with the caller's context", outcome, got, plainCalls)
	}
}

// A delivery the caller's deadline ended is retried by the caller: it is not
// logged as a failed send at the default level.
func TestEmitEndedByItsContextIsNotASendFailure(t *testing.T) {
	var lines []string
	ctx, cancel := context.WithCancel(t.Context())
	emitter := &DetectEmitter{
		Logf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) },
		ContextEmitter: func(ctx context.Context, _ *core.AIFinding, _ core.AgentResult, _, _ string) error {
			cancel()
			return fmt.Errorf("claim: %w", ctx.Err())
		},
	}
	outcome := emitter.Emit(ctx, DetectRequest{Source: "prom", SignalKind: "metrics", ConditionKey: "ended", Title: "latency",
		Service: "checkout", Frequency: 1, Verdict: core.VerdictSpike, Severity: "high"})
	if outcome != "send_error" {
		t.Fatalf("outcome = %q, want send_error so the caller retries", outcome)
	}
	for _, line := range lines {
		if strings.Contains(line, "emit failed") {
			t.Fatalf("an ended delivery logged %q", line)
		}
	}

	lines = nil
	failing := &DetectEmitter{
		Logf: func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) },
		ContextEmitter: func(context.Context, *core.AIFinding, core.AgentResult, string, string) error {
			return errors.New("webhook answered 500")
		},
	}
	failing.Emit(t.Context(), DetectRequest{Source: "prom", SignalKind: "metrics", ConditionKey: "failed", Title: "latency",
		Service: "checkout", Frequency: 1, Verdict: core.VerdictSpike, Severity: "high"})
	if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "emit failed") }) {
		t.Fatalf("a failed send logged %q, want the emit failed line", lines)
	}
}
