package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// countingScrubber counts the scrubbed values that carry marker, then scrubs
// them with the fixture's scrubber.
type countingScrubber struct {
	inner  Scrubber
	marker string
	seen   atomic.Int64
}

func (scrubber *countingScrubber) Scrub(value string) string {
	if strings.Contains(value, scrubber.marker) {
		scrubber.seen.Add(1)
	}
	return scrubber.inner.Scrub(value)
}

// heldLimiter admits allowed bytes in total, then holds every waiter until
// release is closed. On release it moves the test clock forward by step, so
// a reader that waited sees the time pass. waiting counts the readers held.
type heldLimiter struct {
	mu      sync.Mutex
	allowed int
	used    int
	burst   int
	pieces  []int
	waiting atomic.Int64
	release chan struct{}
	clock   *atomic.Int64
	step    time.Duration
}

func newHeldLimiter(allowed int) *heldLimiter {
	return &heldLimiter{allowed: allowed, burst: 1 << 20, release: make(chan struct{})}
}

func (limiter *heldLimiter) Burst() int { return limiter.burst }

func (limiter *heldLimiter) WaitN(ctx context.Context, count int) error {
	limiter.mu.Lock()
	limiter.pieces = append(limiter.pieces, count)
	over := limiter.used+count > limiter.allowed
	if !over {
		limiter.used += count
	}
	limiter.mu.Unlock()
	if !over {
		return nil
	}
	limiter.waiting.Add(1)
	defer limiter.waiting.Add(-1)
	select {
	case <-limiter.release:
		if limiter.clock != nil {
			limiter.clock.Add(int64(limiter.step))
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (limiter *heldLimiter) admitted() int {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	return limiter.used
}

// drainLines takes every line already sent on the stream without waiting.
func drainLines(stream *SystemLogStream) []SystemLogLine {
	var lines []SystemLogLine
	for {
		select {
		case line, open := <-stream.Lines():
			if !open {
				return lines
			}
			lines = append(lines, line)
		default:
			return lines
		}
	}
}

// The stream rate admits bytes before the scrubber runs: while the reader
// waits, the scrubber has seen only the lines whose every byte was admitted,
// and the stream's stat counts just those bytes and the time it waited.
func TestSystemLogFollowBudgetRunsBeforeTheScrubber(t *testing.T) {
	fixture, feed := newSystemLogFixture(t, logsOn(nil, nil), nil)
	scrubber := &countingScrubber{inner: fixture.reads.scrubber, marker: "budgeted"}
	fixture.reads.scrubber = scrubber
	var clock atomic.Int64
	fixture.reads.now = func() time.Time { return time.Now().Add(time.Duration(clock.Load())) }
	line := stampedLine(time.Now(), "budgeted "+strings.Repeat("b", 60))
	limiter := newHeldLimiter(3*len(line) + len(line)/2)
	limiter.clock, limiter.step = &clock, 3*time.Second
	var asked [2]int
	fixture.reads.newLogPaceAt = func(perSecond, burst int) systemLogPace {
		asked = [2]int{perSecond, burst}
		return limiter
	}
	stream, err := fixture.reads.FollowPodLogWith(t.Context(), "prod", "shop", "api-1", "app", time.Time{}, SystemLogFollowOptions{BytesPerSecond: 64 << 10, Burst: 32})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stream.Close)
	for range 10 {
		feed.lines <- line
	}
	eventually(t, "the reader to wait on its stream rate", func() bool { return limiter.waiting.Load() == 1 })
	if asked != [2]int{64 << 10, 32} {
		t.Fatalf("stream rate made at %v, want the caller's 64 KiB/s and 32 bytes", asked)
	}
	if seen := scrubber.seen.Load(); seen != 3 {
		t.Fatalf("the scrubber saw %d lines while the reader waited after 3 admitted", seen)
	}
	if got := len(drainLines(stream)); got != 3 {
		t.Fatalf("%d lines returned before the budget admitted more, want 3", got)
	}
	if stats := stream.Stats(); stats.AdmittedBytes != uint64(3*len(line)) || stats.Throttled >= limiter.step {
		t.Fatalf("stats while waiting = %+v, want %d bytes admitted", stats, 3*len(line))
	}
	close(limiter.release)
	lines := 3
	for lines < 10 {
		waitFor(t, stream.Lines(), "the rest of the lines")
		lines++
	}
	if seen := scrubber.seen.Load(); seen != 10 {
		t.Fatalf("the scrubber saw %d lines, want 10", seen)
	}
	if stats := stream.Stats(); stats.AdmittedBytes != uint64(10*len(line)) || stats.Throttled < limiter.step {
		t.Fatalf("stats after the wait = %+v, want %d bytes and at least %s throttled", stats, 10*len(line), limiter.step)
	}
	// A burst below one line still admits it, in pieces of the burst.
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if len(limiter.pieces) < 10*len(line)/32 {
		t.Fatalf("%d waits for 10 lines of %d bytes at a 32-byte burst", len(limiter.pieces), len(line))
	}
	for _, piece := range limiter.pieces {
		if piece > 32 {
			t.Fatalf("a wait asked %d bytes of a 32-byte burst", piece)
		}
	}
}

// One limiter shared by two follows bounds the bytes both read together, not
// each one alone.
func TestSystemLogSharedLimiterBoundsTheSumOfStreams(t *testing.T) {
	feeds := map[string]*fakeLogFeed{"api-1": newFakeLogFeed(), "api-2": newFakeLogFeed()}
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.logs = func(writer http.ResponseWriter, request *http.Request) {
			for pod, feed := range feeds {
				if strings.HasSuffix(request.URL.Path, "/pods/"+pod+"/log") {
					feed.serve(writer, request)
					return
				}
			}
			writer.WriteHeader(http.StatusNotFound)
		}
	})
	line := stampedLine(time.Now(), "shared "+strings.Repeat("s", 60))
	shared := newHeldLimiter(5*len(line) + len(line)/2)
	options := SystemLogFollowOptions{Shared: shared}
	first, err := fixture.reads.FollowPodLogWith(t.Context(), "prod", "shop", "api-1", "app", time.Time{}, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.Close)
	second, err := fixture.reads.FollowPodLogWith(t.Context(), "prod", "shop", "api-2", "app", time.Time{}, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	for range 10 {
		feeds["api-1"].lines <- line
		feeds["api-2"].lines <- line
	}
	eventually(t, "both readers to wait on the shared limiter", func() bool { return shared.waiting.Load() == 2 })
	returned := len(drainLines(first)) + len(drainLines(second))
	admitted := first.Stats().AdmittedBytes + second.Stats().AdmittedBytes
	if returned != 5 || admitted != uint64(5*len(line)) || shared.admitted() != 5*len(line) {
		t.Fatalf("two streams returned %d lines and admitted %d bytes under a shared budget of 5.5 lines", returned, admitted)
	}
	close(shared.release)
	for range 15 {
		select {
		case <-first.Lines():
		case <-second.Lines():
		case <-time.After(scaledTimeout(hangGuard)):
			t.Fatal("the streams did not resume after the shared limiter released them")
		}
	}
}

// A caller's rate or burst above the ceiling is held to it, a zero burst is
// one second at the rate, and the stream limiter is a real byte rate limiter.
// With no options the follow uses the same limiter as before.
func TestSystemLogFollowRateIsHeldToTheCeiling(t *testing.T) {
	reads := &SystemReads{newLogPace: newSystemLogPace, newLogPaceAt: newSystemLogPaceAt}
	for _, test := range []struct {
		options          SystemLogFollowOptions
		perSecond, burst int
	}{
		{SystemLogFollowOptions{BytesPerSecond: 10 << 20, Burst: 10 << 20}, systemLogBytesPerSecond, systemLogBytesPerSecond},
		{SystemLogFollowOptions{BytesPerSecond: 64 << 10, Burst: 1 << 20}, 64 << 10, systemLogBytesPerSecond},
		{SystemLogFollowOptions{BytesPerSecond: 64 << 10}, 64 << 10, 64 << 10},
		{SystemLogFollowOptions{Burst: 8 << 10}, systemLogBytesPerSecond, 8 << 10},
	} {
		pace, burst := reads.logPace(test.options)
		limiter, ok := pace.(*rate.Limiter)
		if !ok || limiter.Limit() != rate.Limit(test.perSecond) || limiter.Burst() != test.burst || burst != test.burst {
			t.Fatalf("options %+v made %T at %v burst %d (wait pieces %d), want %d and %d", test.options, pace, limiter.Limit(), limiter.Burst(), burst, test.perSecond, test.burst)
		}
	}
	defaults := 0
	reads.newLogPace = func() systemLogPace { defaults++; return newSystemLogPace() }
	reads.newLogPaceAt = func(int, int) systemLogPace { t.Fatal("a follow with no options made a lowered limiter"); return nil }
	if _, burst := reads.logPace(SystemLogFollowOptions{}); defaults != 1 || burst != 0 {
		t.Fatalf("no options: default limiter made %d times, wait pieces %d", defaults, burst)
	}
	if _, burst := reads.logPace(SystemLogFollowOptions{Shared: newHeldLimiter(0)}); defaults != 2 || burst != 0 {
		t.Fatalf("a shared limiter alone changed the stream rate: wait pieces %d", burst)
	}
}

// A follow opened without options keeps its stats: every byte admitted and
// no time held at a rate it never reaches.
func TestSystemLogFollowWithoutOptionsCountsAdmittedBytes(t *testing.T) {
	fixture, feed := newSystemLogFixture(t, logsOn(nil, nil), nil)
	stream := fixture.follow(t)
	line := stampedLine(time.Now(), "plain")
	feed.lines <- line
	feed.lines <- line
	close(feed.lines)
	if lines := waitFor(t, collectLines(stream), "the stream to end"); len(lines) != 2 {
		t.Fatalf("lines = %+v", lines)
	}
	if stats := stream.Stats(); stats.AdmittedBytes != uint64(2*len(line)) {
		t.Fatalf("stats = %+v, want %d bytes", stats, 2*len(line))
	}
	var none *SystemLogStream
	if none.Stats() != (SystemLogStreamStats{}) {
		t.Fatal("a nil stream reported stats")
	}
}

// previousRunLines is a previous run of count lines with no secret, so
// scrubbing leaves each line as it is.
func previousRunLines(count int) []string {
	lines := make([]string, 0, count)
	for index := range count {
		lines = append(lines, stampedLine(previousRunAt, fmt.Sprintf("budgeted step %d of the run", index)))
	}
	return lines
}

// recordingLimiter admits every byte and records, for each wait, how many
// lines the scrubber had seen by then.
type recordingLimiter struct {
	mu       sync.Mutex
	scrubber *countingScrubber
	bytes    int
	seen     []int64
}

func (limiter *recordingLimiter) Burst() int { return 512 }

func (limiter *recordingLimiter) WaitN(_ context.Context, count int) error {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	limiter.bytes += count
	limiter.seen = append(limiter.seen, limiter.scrubber.seen.Load())
	return nil
}

// A previous-run read scrubs only the lines it keeps, and every byte it
// read was admitted by the limiter before the scrubber saw any line.
func TestSystemLogPreviousReadScrubsOnlyTheKeptTailAfterTheBudget(t *testing.T) {
	lines := previousRunLines(200)
	served := len(strings.Join(lines, ""))
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.logs = kubeletPreviousLog(lines)
	})
	scrubber := &countingScrubber{inner: fixture.reads.scrubber, marker: "budgeted"}
	fixture.reads.scrubber = scrubber
	limiter := &recordingLimiter{scrubber: scrubber}
	previous, err := fixture.reads.PreviousPodLogWith(t.Context(), "prod", "shop", "api-1", "app", SystemPreviousLogLimits{Bytes: 1000}, limiter)
	if err != nil {
		t.Fatal(err)
	}
	if seen := scrubber.seen.Load(); seen != int64(len(previous.Lines)) || seen == 0 || seen >= 200 {
		t.Fatalf("the scrubber saw %d lines for %d kept of 200", seen, len(previous.Lines))
	}
	if last := previous.Lines[len(previous.Lines)-1].Text; last != "budgeted step 199 of the run" || !previous.Truncated {
		t.Fatalf("the newest line was not kept: %q, truncated=%v", last, previous.Truncated)
	}
	limiter.mu.Lock()
	if limiter.bytes != served || slices.Max(limiter.seen) != 0 {
		t.Fatalf("limiter admitted %d of %d bytes; scrubber had seen up to %d lines during the waits", limiter.bytes, served, slices.Max(limiter.seen))
	}
	limiter.mu.Unlock()
	scrubber.seen.Store(0)
	five, err := fixture.reads.PreviousPodLog(t.Context(), "prod", "shop", "api-1", "app", SystemPreviousLogLimits{Lines: 5})
	if err != nil || len(five.Lines) != 5 || scrubber.seen.Load() != 5 {
		t.Fatalf("a five-line read returned %d lines and scrubbed %d: %v", len(five.Lines), scrubber.seen.Load(), err)
	}
}

// A previous-run read held by its limiter stops when its context ends, with
// class timeout and nothing scrubbed.
func TestSystemLogPreviousReadStopsWaitingWhenItsContextEnds(t *testing.T) {
	lines := previousRunLines(50)
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.logs = kubeletPreviousLog(lines)
	})
	scrubber := &countingScrubber{inner: fixture.reads.scrubber, marker: "budgeted"}
	fixture.reads.scrubber = scrubber
	limiter := newHeldLimiter(3*len(lines[0]) + len(lines[0])/2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := fixture.reads.PreviousPodLogWith(ctx, "prod", "shop", "api-1", "app", SystemPreviousLogLimits{}, limiter)
		done <- err
	}()
	eventually(t, "the read to wait on its limiter", func() bool { return limiter.waiting.Load() == 1 })
	cancel()
	err := waitFor(t, done, "the held read to end")
	requireRefusal(t, err, SystemReadTimeout, "")
	if seen := scrubber.seen.Load(); seen != 0 {
		t.Fatalf("the scrubber saw %d lines of a read that did not finish", seen)
	}
}

// A limiter that could never admit a byte refuses the read before any
// request is made, for a follow and for a previous-run read.
func TestSystemLogReadsRefuseALimiterWithNoBurst(t *testing.T) {
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), nil)
	empty := newHeldLimiter(1 << 20)
	empty.burst = 0
	_, err := fixture.reads.FollowPodLogWith(t.Context(), "prod", "shop", "api-1", "app", time.Time{}, SystemLogFollowOptions{Shared: empty})
	requireRefusal(t, err, SystemReadRefused, SystemReadRefusedInvalidLimiter)
	_, err = fixture.reads.PreviousPodLogWith(t.Context(), "prod", "shop", "api-1", "app", SystemPreviousLogLimits{}, empty)
	requireRefusal(t, err, SystemReadRefused, SystemReadRefusedInvalidLimiter)
	if requests := fixture.kube.logRequests(); len(requests) != 0 {
		t.Fatalf("%d log requests made with an invalid limiter", len(requests))
	}
	// A burst of one byte is valid: a chunk is admitted one byte at a time.
	single := rate.NewLimiter(rate.Inf, 1)
	stream, err := fixture.reads.FollowPodLogWith(t.Context(), "prod", "shop", "api-1", "app", time.Time{}, SystemLogFollowOptions{Shared: single})
	if err != nil {
		t.Fatal(err)
	}
	stream.Close()
}

// refusingLimiter fails every wait on its own, the way a *rate.Limiter does
// when the wait would outlast the context's deadline.
type refusingLimiter struct{}

func (refusingLimiter) Burst() int { return 1 << 20 }

func (refusingLimiter) WaitN(context.Context, int) error {
	return errors.New("rate: Wait(n) would exceed context deadline")
}

// A limiter that cannot admit the bytes within the read's time fails the
// read as a timeout, with nothing scrubbed.
func TestSystemLogPreviousReadTheLimiterCannotAdmitTimesOut(t *testing.T) {
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.logs = kubeletPreviousLog(previousRunLines(5))
	})
	scrubber := &countingScrubber{inner: fixture.reads.scrubber, marker: "budgeted"}
	fixture.reads.scrubber = scrubber
	_, err := fixture.reads.PreviousPodLogWith(t.Context(), "prod", "shop", "api-1", "app", SystemPreviousLogLimits{}, refusingLimiter{})
	requireRefusal(t, err, SystemReadTimeout, "")
	if seen := scrubber.seen.Load(); seen != 0 {
		t.Fatalf("the scrubber saw %d lines", seen)
	}
}

// Long lines are counted at the line limit they are cut to, so a previous
// run of lines longer than the limit still fills the kept bytes.
func TestSystemLogPreviousReadCountsLongLinesAtTheLineLimit(t *testing.T) {
	lines := make([]string, 0, 40)
	for index := range 40 {
		lines = append(lines, stampedLine(previousRunAt, fmt.Sprintf("budgeted %d ", index)+strings.Repeat("l", 40<<10)))
	}
	fixture, _ := newSystemLogFixture(t, logsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.logs = kubeletPreviousLog(lines)
	})
	scrubber := &countingScrubber{inner: fixture.reads.scrubber, marker: "budgeted"}
	fixture.reads.scrubber = scrubber
	previous, err := fixture.reads.PreviousPodLog(t.Context(), "prod", "shop", "api-1", "app", SystemPreviousLogLimits{})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, line := range previous.Lines {
		total += len(line.Text)
		if !line.Truncated {
			t.Fatalf("a 40 KiB line was not cut: %d bytes", len(line.Text))
		}
	}
	want := SystemPreviousLogBytes / systemLogLineBytes
	if len(previous.Lines) != want || total != SystemPreviousLogBytes || scrubber.seen.Load() != int64(want) {
		t.Fatalf("kept %d lines, %d bytes, scrubbed %d; want %d lines filling %d bytes", len(previous.Lines), total, scrubber.seen.Load(), want, SystemPreviousLogBytes)
	}
	if !strings.HasPrefix(previous.Lines[want-1].Text, "budgeted 39 ") {
		t.Fatalf("the newest line was not kept: %.20q", previous.Lines[want-1].Text)
	}
}
