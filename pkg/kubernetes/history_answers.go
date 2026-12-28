package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// stageTimes measures the stages of one answer for the debug log. It is nil,
// and costs nothing, unless debug logging is on.
type stageTimes struct {
	started, last time.Time
	stages        []string
}

func startStages() *stageTimes {
	if !logging.Enabled(slog.LevelDebug) {
		return nil
	}
	now := time.Now()
	return &stageTimes{started: now, last: now}
}

// mark records the time since the previous mark under stage.
func (times *stageTimes) mark(stage string) {
	if times == nil {
		return
	}
	now := time.Now()
	times.stages = append(times.stages, stage+"="+now.Sub(times.last).Round(time.Microsecond).String())
	times.last = now
}

func (times *stageTimes) String() string {
	if times == nil {
		return ""
	}
	return "total=" + time.Since(times.started).Round(time.Microsecond).String() + " " + strings.Join(times.stages, " ")
}

// historyView is one read of the committed history checkpoint, with the
// scope it was read under. stamp names the stored history and the authority
// it was read with: two views with the same stamp would answer every history
// read the same way.
type historyView struct {
	scope      storage.EvidenceScope
	checkpoint storage.EvidenceCheckpoint
	stamp      string
}

// revision is the commit revision the view's history belongs to, the same
// number the commit stream announces.
func (view historyView) revision() uint64 {
	return max(view.checkpoint.CommitRevision, view.checkpoint.OccurrenceRevision)
}

// sequence is the highest saved history sequence the view covers, the
// evidence sequence the commit stream announces with its revision.
func (view historyView) sequence() uint64 {
	return view.checkpoint.HighSequence
}

// historyGenerationWait bounds the checkpoint read that stamps an inventory
// answer with the history generation; a slower read leaves the stamp out
// rather than hold the answer.
const historyGenerationWait = 300 * time.Millisecond

// historyGeneration returns the history generation (revision and evidence
// sequence) committed now, read before an answer is built so the answer is
// never stamped newer than what it shows. Both are zero when no history is
// kept or it cannot be read in time.
func (service *Service) historyGeneration(ctx context.Context) (uint64, uint64) {
	if service == nil || service.evidenceStore() == nil {
		return 0, 0
	}
	read, cancel := context.WithTimeout(ctx, historyGenerationWait)
	defer cancel()
	// Some steps of the read (the stored scope pointer) do not follow the
	// context, so the wait is bounded here: a stalled store leaves the stamp
	// out and never holds the inventory answer.
	type generation struct{ revision, sequence uint64 }
	done := make(chan generation, 1)
	safego.Go("kubernetes history read", func() {
		view, err := service.readHistoryView(read)
		if err != nil {
			done <- generation{}
			return
		}
		done <- generation{view.revision(), view.sequence()}
	})
	select {
	case stamped := <-done:
		return stamped.revision, stamped.sequence
	case <-read.Done():
		return 0, 0
	}
}

// earlyHistoryView reads the checkpoint an answer's history reads and stamp
// use, waiting at most historyGenerationWait. view is nil when the read
// failed or ran out of time; down is then set when the history store was slow
// or unavailable, so the answer skips its later history reads instead of
// waiting on the store again. Other failures (an authority not yet proved,
// say) leave down unset and are met again by the reads that need history.
func (service *Service) earlyHistoryView(ctx context.Context) (*historyView, error) {
	if service == nil || service.evidenceStore() == nil {
		return nil, nil
	}
	read, cancel := context.WithTimeout(ctx, historyGenerationWait)
	type outcome struct {
		view historyView
		err  error
	}
	done := make(chan outcome, 1)
	safego.Go("kubernetes history read", func() {
		defer cancel()
		view, err := service.readHistoryView(read)
		done <- outcome{view, err}
	})
	select {
	case result := <-done:
		if result.err == nil {
			return &result.view, nil
		}
		if service.historyOffForNamespaceAccess(ctx, result.err) {
			// No history is kept for this identity: nothing is down.
			return nil, nil
		}
		if ctx.Err() == nil && (errors.Is(result.err, context.DeadlineExceeded) || isHistoryStoreError(result.err)) {
			return nil, errors.Join(errHistoryTimeout, result.err)
		}
		return nil, nil
	case <-read.Done():
		if ctx.Err() != nil {
			return nil, nil
		}
		return nil, errors.Join(errHistoryTimeout, context.DeadlineExceeded)
	}
}

// readHistoryView reads the committed checkpoint once, under the same scope
// and principal checks every persisted history read makes.
func (service *Service) readHistoryView(ctx context.Context) (view historyView, err error) {
	defer safego.Catch("kubernetes history read", &err)
	ctx, cancel := context.WithTimeout(ctx, persistedHistoryReadTimeout)
	defer cancel()
	scope, checkpoint, err := service.persistedHistoryScope(ctx)
	if err != nil {
		return historyView{}, err
	}
	raw, err := json.Marshal(struct {
		Scope      storage.EvidenceScope
		Checkpoint storage.EvidenceCheckpoint
		Principal  string
	}{scope, checkpoint, service.historyPrincipal()})
	if err != nil {
		return historyView{}, err
	}
	digest := sha256.Sum256(raw)
	return historyView{scope: scope, checkpoint: checkpoint, stamp: hex.EncodeToString(digest[:])}, nil
}

// historyAnswerLimit bounds how many history answers one process keeps.
const historyAnswerLimit = 128

// historyAnswerAge bounds how long a kept answer may be served, even while the
// history it was read from stays unchanged.
const historyAnswerAge = 10 * time.Minute

// historyAnswers keeps the latest few history answers, each served again only
// while the checkpoint it was read under is unchanged: same principal, same
// authority, same commit, occurrence, prune and sequence revisions. A new
// commit, a narrowed authority or a new principal changes the stamp, so the
// next read goes to the store. Polls of an unchanged history cost one
// checkpoint read instead of a page read and an authority recheck.
type historyAnswers struct {
	mu      sync.Mutex
	entries map[string]historyAnswer
	order   []string
}

type historyAnswer struct {
	stamp string
	at    time.Time
	value any
}

func (answers *historyAnswers) find(key, stamp string) (any, bool) {
	if answers == nil || stamp == "" {
		return nil, false
	}
	answers.mu.Lock()
	defer answers.mu.Unlock()
	answer, found := answers.entries[key]
	if !found || answer.stamp != stamp || time.Since(answer.at) > historyAnswerAge {
		return nil, false
	}
	return answer.value, true
}

func (answers *historyAnswers) keep(key, stamp string, value any) {
	if answers == nil || stamp == "" {
		return
	}
	answers.mu.Lock()
	defer answers.mu.Unlock()
	if answers.entries == nil {
		answers.entries = map[string]historyAnswer{}
	}
	if _, found := answers.entries[key]; !found {
		answers.order = append(answers.order, key)
	}
	answers.entries[key] = historyAnswer{stamp: stamp, at: time.Now(), value: value}
	for len(answers.entries) > historyAnswerLimit && len(answers.order) > 0 {
		delete(answers.entries, answers.order[0])
		answers.order = answers.order[1:]
	}
}

// historyAnswers returns this process's kept history answers; nil keeps
// nothing.
func (service *Service) historyAnswers() *historyAnswers {
	if service == nil || service.changes == nil {
		return nil
	}
	service.changes.mu.Lock()
	defer service.changes.mu.Unlock()
	if service.changes.answers == nil {
		service.changes.answers = &historyAnswers{}
	}
	return service.changes.answers
}

// historyAnswerKey names one answer of this service's cluster scope.
func (service *Service) historyAnswerKey(parts ...string) string {
	scope := service.indexScope()
	return strings.Join(append([]string{scope.OrgID, scope.ClusterID, scope.CredentialID, strings.Join(service.readOrgs, ",")}, parts...), "\x00")
}

// persistedHistoryWindows reads every query from the history store under one
// checkpoint read (view) and one authority recheck after the reads, instead
// of a checkpoint read, a page read and a recheck for each. Each query keeps
// its own authority, kinds and bounds. An error that concerns one query is
// returned at its position; the others keep their pages. A recheck that fails
// fails every page that was read.
func (service *Service) persistedHistoryWindows(ctx context.Context, view historyView, queries []storage.EvidenceQuery) ([]storage.EvidencePage, []error) {
	pages, failures := make([]storage.EvidencePage, len(queries)), make([]error, len(queries))
	authorities, namespaces := make([]string, len(queries)), make([]string, len(queries))
	store := service.evidenceStore()
	read := 0
	prepared, positions := []storage.EvidenceQuery{}, []int{}
	for i, query := range queries {
		if store == nil {
			failures[i] = evidenceReadFailure(evidenceStoreSelection, storage.ErrUnsupported)
			continue
		}
		if err := ctx.Err(); err != nil {
			failures[i] = historyReadError(err)
			continue
		}
		ready, authority, namespace, err := historyAuthorityQuery(view.checkpoint, query)
		if err != nil {
			failures[i] = err
			continue
		}
		prepared, positions = append(prepared, ready), append(positions, i)
		authorities[i], namespaces[i] = authority, namespace
	}
	if len(prepared) > 0 {
		// A store that can reads every window in one transaction; any other
		// is asked once per window.
		answered, answerFailures := storage.QueryEvidenceWindows(ctx, store, view.scope, prepared)
		for j, i := range positions {
			if answerFailures[j] != nil {
				failures[i] = historyStoreFailure(answerFailures[j])
				continue
			}
			pages[i] = answered[j]
			read++
		}
	}
	if read == 0 {
		return pages, failures
	}
	// The recheck has its own bound, so reads that used up theirs still keep
	// the pages they finished.
	confirm, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistedHistoryReadTimeout)
	defer cancel()
	latest, err := service.latestHistoryAuthority(confirm, view.scope, view.checkpoint)
	for i := range queries {
		if failures[i] != nil {
			continue
		}
		switch {
		case err != nil:
			pages[i], failures[i] = storage.EvidencePage{}, err
		case historyAuthorityNarrowed(view.checkpoint.Authority, latest.Authority, namespaces[i]):
			pages[i], failures[i] = storage.EvidencePage{}, errHistoryAuthority
		default:
			service.finishHistoryPage(&pages[i], authorities[i])
		}
	}
	return pages, failures
}
