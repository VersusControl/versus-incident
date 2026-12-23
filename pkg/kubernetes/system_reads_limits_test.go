package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/kubernetes/breaklogs"
)

func TestSystemReadsWarnOnceForANamedNamespaceOutOfScope(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, []string{"kube-system"}), nil)
	lines := []string{}
	fixture.reads.warn = func(key, cause, format string, args ...any) {
		lines = append(lines, cause+": "+fmt.Sprintf(format, args...))
	}
	admission, err := fixture.reads.admit(t.Context(), "prod", SystemReadLaneMetrics, systemReadPodMetrics)
	if err != nil {
		t.Fatal(err)
	}
	if ok, reason := fixture.reads.allowNamespace(t.Context(), admission, "kube-system", true); ok || reason != SystemReadRefusedOutOfScope {
		t.Fatalf("named excluded namespace: ok=%v reason=%q", ok, reason)
	}
	if ok, _ := fixture.reads.allowNamespace(t.Context(), admission, "kube-system", false); ok {
		t.Fatal("excluded namespace allowed")
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "prod") || !strings.Contains(lines[0], "kube-system") || !strings.HasPrefix(lines[0], SystemReadRefusedOutOfScope) {
		t.Fatalf("warnings = %q", lines)
	}
}

// One call has a time limit for all its namespaces: a namespace that never
// answers ends the call at the limit, and the rest are skipped.
func TestSystemReadsCallStopsAtItsTimeLimit(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn([]string{"alpha", "bravo", "charlie"}, nil), func(kube *systemReadsKube, _ *Service) {
		kube.pods = map[string][]string{"alpha": {"api-1"}, "bravo": {"api-2"}, "charlie": {"api-3"}}
		kube.hang = map[string]bool{"/apis/metrics.k8s.io/v1beta1/namespaces/bravo/pods": true}
	})
	fixture.reads.callTimeout = 300 * time.Millisecond
	started := time.Now()
	metrics, err := fixture.reads.PodMetrics(t.Context(), "prod")
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the call ran %s past its limit", elapsed)
	}
	if err != nil || !metrics.Partial || metrics.NamespacesSkipped != 1 || len(metrics.Pods) != 1 {
		t.Fatalf("metrics = %+v, %v; want alpha's Pod and charlie skipped", metrics, err)
	}
	if counter := fixture.counter(t, systemReadPodMetrics); counter.NamespacesSkipped != 1 || counter.Causes[SystemReadTimeout] != 1 {
		t.Fatalf("counters = %+v", counter)
	}
}

func TestSystemReadsCallTimeLimitIsSixtySecondsAtMost(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), nil)
	if systemReadCallTimeout != 60*time.Second || fixture.reads.callTimeout != systemReadCallTimeout {
		t.Fatalf("call limit = %s", fixture.reads.callTimeout)
	}
}

// A forbidden read is counted by cause and warned about once per cluster and
// read; a later success clears it.
func TestSystemReadsForbiddenReadIsCountedAndWarnedOnce(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.status = http.StatusForbidden
	})
	warned, cleared := []string{}, []string{}
	fixture.reads.warn = func(key, cause, format string, args ...any) {
		warned = append(warned, key+" "+cause+" "+fmt.Sprintf(format, args...))
	}
	fixture.reads.clear = func(key string) { cleared = append(cleared, key) }
	for range 2 {
		if _, err := fixture.reads.WarningEvents(t.Context(), "prod"); err == nil {
			t.Fatal("a forbidden read succeeded")
		}
	}
	counter := fixture.counter(t, systemReadWarningEvents)
	if counter.Causes[SystemReadForbidden] != 2 {
		t.Fatalf("counters = %+v", counter)
	}
	if len(warned) != 2 || !strings.Contains(warned[0], "prod/warning_events forbidden") || !strings.Contains(warned[0], "grant list on events") || strings.Contains(warned[0], systemReadCanary) {
		t.Fatalf("warnings = %q", warned)
	}
	fixture.kube.mu.Lock()
	fixture.kube.status = 0
	fixture.kube.mu.Unlock()
	if _, err := fixture.reads.WarningEvents(t.Context(), "prod"); err != nil {
		t.Fatal(err)
	}
	if len(cleared) != 1 || cleared[0] != "prod/warning_events" {
		t.Fatalf("cleared = %q", cleared)
	}
	if counter := fixture.counter(t, systemReadWarningEvents); counter.Causes[SystemReadForbidden] != 2 || counter.LastCause != "" {
		t.Fatalf("counters after recovery = %+v", counter)
	}
}

// A policy that does not answer cannot hold a call past its time limit: the
// limit starts before the gate, and an unanswered policy fails the read as a
// timeout.
func TestSystemReadsCallLimitCoversABlockingPolicy(t *testing.T) {
	for name, block := range map[string]func(ctx context.Context, release <-chan struct{}){
		"policy that honours its context": func(ctx context.Context, _ <-chan struct{}) { <-ctx.Done() },
		"policy that ignores its context": func(_ context.Context, release <-chan struct{}) { <-release },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSystemReadsFixture(t, metricsOn(nil, nil), nil)
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			fixture.reads.policy = func(ctx context.Context, _ string, _ SystemReadLane, _ string) bool {
				block(ctx, release)
				return true
			}
			fixture.reads.callTimeout = 300 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), scaledTimeout(hangGuard))
			defer cancel()
			started := time.Now()
			_, err := fixture.reads.PodMetrics(ctx, "prod")
			if elapsed := time.Since(started); elapsed > 3*time.Second {
				t.Fatalf("a blocking policy held the call for %s", elapsed)
			}
			requireRefusal(t, err, SystemReadTimeout, SystemReadPolicyTimeout)
			if len(fixture.kube.seen()) != 0 {
				t.Fatal("a call whose policy did not answer reached the cluster")
			}
		})
	}
}

// A namespace that stops a call by timing out is asked last by the next call,
// so it cannot starve the namespaces after it.
func TestSystemReadsResumePastTheNamespaceThatTimedOut(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn([]string{"alpha", "bravo", "charlie"}, nil), func(kube *systemReadsKube, _ *Service) {
		kube.pods = map[string][]string{"alpha": {"api-1"}, "bravo": {"api-2"}, "charlie": {"api-3"}}
		kube.hang = map[string]bool{"/apis/metrics.k8s.io/v1beta1/namespaces/bravo/pods": true}
	})
	fixture.reads.callTimeout = 300 * time.Millisecond
	first, err := fixture.reads.PodMetrics(t.Context(), "prod")
	if err != nil || len(first.Pods) != 1 || first.Pods[0].Namespace != "alpha" {
		t.Fatalf("first call = %+v, %v", first, err)
	}
	asked := len(fixture.kube.seen())
	second, err := fixture.reads.PodMetrics(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	requests := fixture.kube.seen()[asked:]
	if len(requests) == 0 || !strings.Contains(requests[0].URL.Path, "/namespaces/charlie/") {
		t.Fatalf("the second call did not start after the namespace that timed out: %v", requests)
	}
	namespaces := map[string]bool{}
	for _, pod := range second.Pods {
		namespaces[pod.Namespace] = true
	}
	if !namespaces["charlie"] || !namespaces["alpha"] {
		t.Fatalf("second call pods = %+v", second.Pods)
	}
	if last := requests[len(requests)-1].URL.Path; !strings.Contains(last, "/namespaces/bravo/") {
		t.Fatalf("the namespace that timed out was not asked last: %s", last)
	}
}

// hangingPolicy blocks on the namespaces it is told to, ignoring its context,
// until released: the worst policy a program can pass.
type hangingPolicy struct {
	hang    func(namespace string) bool
	entered chan string
	release chan struct{}
	asked   atomic.Int32
}

func newHangingPolicy(t *testing.T, hang func(namespace string) bool) *hangingPolicy {
	policy := &hangingPolicy{hang: hang, entered: make(chan string, 16), release: make(chan struct{})}
	t.Cleanup(policy.free)
	return policy
}

func (policy *hangingPolicy) decide(_ context.Context, _ string, _ SystemReadLane, namespace string) bool {
	policy.asked.Add(1)
	if policy.hang(namespace) {
		policy.entered <- namespace
		<-policy.release
	}
	return true
}

func (policy *hangingPolicy) free() {
	select {
	case <-policy.release:
	default:
		close(policy.release)
	}
}

// countPolicyGoroutines counts every goroutine the handle starts for a policy
// call.
func countPolicyGoroutines(reads *SystemReads) *atomic.Int32 {
	started := &atomic.Int32{}
	reads.policyStarted = func() { started.Add(1) }
	return started
}

// runUntilPolicyHangs starts read, waits until the policy is blocked in it,
// then ends the read's context as its time limit would, and returns the
// read's error.
func runUntilPolicyHangs(t *testing.T, policy *hangingPolicy, read func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- read(ctx) }()
	waitFor(t, policy.entered, "the policy to be asked")
	cancel()
	return waitFor(t, done, "the read to end after its time limit")
}

// A policy that does not answer in time fails the read with class timeout and
// its own reason, wherever it is asked: never a policy refusal, and never a
// success built from what was read before it hung.
func TestSystemReadsPolicyThatDoesNotAnswerFailsTheReadAsATimeout(t *testing.T) {
	cases := []struct {
		name     string
		learning breaklogs.Learning
		hang     string
		read     func(ctx context.Context, reads *SystemReads) error
		counted  string
	}{
		{name: "cluster gate", learning: metricsOn(nil, nil), hang: "", counted: systemReadPodMetrics,
			read: func(ctx context.Context, reads *SystemReads) error {
				metrics, err := reads.PodMetrics(ctx, "prod")
				if len(metrics.Pods) != 0 {
					return fmt.Errorf("returned %d Pods", len(metrics.Pods))
				}
				return err
			}},
		{name: "namespace in a cluster-wide list", learning: metricsOn(nil, nil), hang: "shop", counted: systemReadPodMetrics,
			read: func(ctx context.Context, reads *SystemReads) error {
				metrics, err := reads.PodMetrics(ctx, "prod")
				if len(metrics.Pods) != 0 {
					return fmt.Errorf("returned %d Pods", len(metrics.Pods))
				}
				return err
			}},
		{name: "namespace of a per-namespace list", learning: metricsOn([]string{"kube-system", "shop"}, nil), hang: "shop", counted: systemReadWarningEvents,
			read: func(ctx context.Context, reads *SystemReads) error {
				events, err := reads.WarningEvents(ctx, "prod")
				if len(events.Events) != 0 {
					return fmt.Errorf("returned %d events", len(events.Events))
				}
				return err
			}},
		{name: "named namespace of a log read", learning: breaklogs.Learning{Logs: true}, hang: "shop", counted: systemReadPodLog,
			read: func(ctx context.Context, reads *SystemReads) error {
				_, err := reads.admitLog(ctx, "prod", "shop", "api-1", "app", systemReadPodLog)
				return err
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newSystemReadsFixture(t, tc.learning, nil)
			policy := newHangingPolicy(t, func(namespace string) bool { return namespace == tc.hang })
			fixture.reads.policy = policy.decide
			err := runUntilPolicyHangs(t, policy, func(ctx context.Context) error { return tc.read(ctx, fixture.reads) })
			requireRefusal(t, err, SystemReadTimeout, SystemReadPolicyTimeout)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("a policy timeout does not match context.DeadlineExceeded: %v", err)
			}
			counter := fixture.counter(t, tc.counted)
			if counter.DroppedByPolicy != 0 || counter.DroppedByScope != 0 || counter.Refusals[SystemReadRefusedPolicy] != 0 {
				t.Fatalf("a policy timeout was counted as a decision: %+v", counter)
			}
			if counter.Refusals[SystemReadPolicyTimeout]+counter.Causes[SystemReadTimeout] != 1 {
				t.Fatalf("a policy timeout was not counted once: %+v", counter)
			}
		})
	}
}

// While a policy call that outlived its time limit is still running, the next
// calls for the cluster are refused at once, with no new goroutine and no
// request to the cluster. Once it returns, the policy is asked again.
func TestSystemReadsHungPolicyRefusesTheNextCallWithoutAGoroutine(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), nil)
	policy := newHangingPolicy(t, func(namespace string) bool { return namespace == "" })
	fixture.reads.policy = policy.decide
	started := countPolicyGoroutines(fixture.reads)
	err := runUntilPolicyHangs(t, policy, func(ctx context.Context) error {
		_, err := fixture.reads.PodMetrics(ctx, "prod")
		return err
	})
	requireRefusal(t, err, SystemReadTimeout, SystemReadPolicyTimeout)

	const repeats = 5
	for range repeats {
		_, err := fixture.reads.PodMetrics(t.Context(), "prod")
		requireRefusal(t, err, SystemReadTimeout, SystemReadPolicyBusy)
		_, err = fixture.reads.WarningEvents(t.Context(), "prod")
		requireRefusal(t, err, SystemReadTimeout, SystemReadPolicyBusy)
	}
	if got := started.Load(); got != 1 {
		t.Fatalf("policy goroutines started = %d, want 1 while the first is still running", got)
	}
	if got := policy.asked.Load(); got != 1 {
		t.Fatalf("policy asked %d times while its first call was still running", got)
	}
	if requests := fixture.kube.dataRequests(); len(requests) != 0 {
		t.Fatalf("a read reached the cluster while its policy hung: %v", requests)
	}
	if counter := fixture.counter(t, systemReadPodMetrics); counter.Refusals[SystemReadPolicyBusy] != repeats {
		t.Fatalf("counters = %+v", counter)
	}

	policy.free()
	eventually(t, "the hung policy call to be released", func() bool {
		fixture.reads.mu.Lock()
		defer fixture.reads.mu.Unlock()
		return len(fixture.reads.policyHung) == 0
	})
	if _, err := fixture.reads.PodMetrics(t.Context(), "prod"); err != nil {
		t.Fatalf("read after the policy returned: %v", err)
	}
	if got := started.Load(); got < 2 {
		t.Fatalf("the policy was not asked again after its hung call returned (goroutines %d)", got)
	}
}

// A policy call that is slow but still inside its caller's time limit does
// not refuse another read of the same cluster, and a policy that answers
// fast starts one goroutine per question and refuses nothing.
func TestSystemReadsPolicyWithinItsTimeLimitRefusesNothing(t *testing.T) {
	t.Run("slow call still waiting", func(t *testing.T) {
		fixture := newSystemReadsFixture(t, metricsOn(nil, nil), nil)
		var first atomic.Bool
		policy := newHangingPolicy(t, func(namespace string) bool { return namespace == "" && first.CompareAndSwap(false, true) })
		fixture.reads.policy = policy.decide
		slow := make(chan error, 1)
		go func() {
			_, err := fixture.reads.PodMetrics(t.Context(), "prod")
			slow <- err
		}()
		waitFor(t, policy.entered, "the slow policy call to start")
		if _, err := fixture.reads.PodMetrics(t.Context(), "prod"); err != nil {
			t.Fatalf("read beside a policy call still in its time limit: %v", err)
		}
		policy.free()
		if err := waitFor(t, slow, "the slow read to finish"); err != nil {
			t.Fatalf("slow read: %v", err)
		}
	})
	t.Run("fast policy", func(t *testing.T) {
		fixture := newSystemReadsFixture(t, metricsOn([]string{"kube-system", "shop"}, nil), nil)
		started := countPolicyGoroutines(fixture.reads)
		for range 3 {
			if _, err := fixture.reads.PodMetrics(t.Context(), "prod"); err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.reads.WarningEvents(t.Context(), "prod"); err != nil {
				t.Fatal(err)
			}
		}
		if asked := len(fixture.policy.questions()); asked == 0 || int(started.Load()) != asked {
			t.Fatalf("goroutines started = %d for %d policy questions", started.Load(), asked)
		}
		counter := fixture.counter(t, systemReadPodMetrics)
		if len(counter.Refusals) != 0 || counter.Causes[SystemReadTimeout] != 0 || counter.Reads != 3 {
			t.Fatalf("counters = %+v", counter)
		}
	})
}
