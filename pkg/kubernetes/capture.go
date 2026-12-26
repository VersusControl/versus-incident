package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

type CaptureStatus struct {
	EvidenceMode  string     `json:"evidence_mode,omitempty"`
	EvidenceError string     `json:"evidence_error,omitempty"`
	Mode          string     `json:"mode"`
	Reason        string     `json:"reason,omitempty"`
	LastCycleAt   *time.Time `json:"last_cycle_at,omitempty"`
	Behind        bool       `json:"behind"`
	// ProofSince is when requests started failing because a renewed
	// credential could not be proved; set only with a proof reason.
	ProofSince   *time.Time                   `json:"proof_since,omitempty"`
	Verification *projectedVerificationStatus `json:"verification,omitempty"`
	// HistorySave is present only on pages served from saved history, and only
	// while the published capture has not reached it: the cluster was read, so
	// live pages stay current, but saved history ends at the last checkpoint.
	HistorySave *HistorySaveStatus `json:"history_save,omitempty"`
}

// HistorySaveStatus tells a history reader that the data it was served is the
// last committed history, not a failure of the read itself. It carries only a
// fixed code and the committed time, never the storage error.
type HistorySaveStatus struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Action    string `json:"action"`
	Retryable bool   `json:"retryable"`
	// SavedThrough is the time of the last committed history checkpoint.
	SavedThrough *time.Time `json:"saved_through,omitempty"`
}

// defaultHistorySaveGrace is how long a published capture may wait for its
// history save before readers are told history is behind. A healthy save
// follows publication within seconds, so this never flags a save in flight.
const defaultHistorySaveGrace = time.Minute

func historySaveStatus(rejected bool, savedThrough time.Time) *HistorySaveStatus {
	status := &HistorySaveStatus{Code: "history_save_delayed", Message: "The cluster was read, but the latest capture has not been saved to history yet.", Action: "Saved history catches up once the history store accepts writes again.", Retryable: true}
	if rejected {
		status = &HistorySaveStatus{Code: "history_save_rejected", Message: "The cluster was read, but the history store rejected the latest capture.", Action: "Check the Versus server logs; saved history does not advance until the store accepts the capture."}
	}
	if !savedThrough.IsZero() {
		at := savedThrough.UTC()
		status.SavedThrough = &at
	}
	return status
}

// permanentPreparationFailure reports a capture that could not be prepared for
// saving for a reason a retry of the same capture cannot fix: over the
// store's limits, invalid in itself, holding text the store cannot keep, or a
// store that cannot save history at all. Every other preparation failure is
// transient and reads as delayed.
func permanentPreparationFailure(class string) bool {
	switch class {
	case "storage_rejected", "storage_limit", "invalid_evidence", "storage_unsupported":
		return true
	}
	return false
}

// historySaveRejectionKey names the stored note that the store refused one
// published capture, so every replica gives the same answer as the owner.
func historySaveRejectionKey(scope Scope) string {
	return "kubernetes/history-save/" + logIdentity(scope.OrgID+"\x00"+scope.ClusterID+"\x00"+scope.CredentialID)
}

// historySaveNoteReadTimeout bounds the read of the stored refusal note a
// history page makes; the page's own history read has a bound of the same
// size.
var historySaveNoteReadTimeout = persistedHistoryReadTimeout

type historySaveRejection struct {
	Batch string `json:"batch"`
	// Expected is the saved checkpoint the refused capture was to follow.
	// Older notes carry none.
	Expected string `json:"expected,omitempty"`
}

// recordHistorySaveRejection stores which published capture the history store
// refused, and the saved checkpoint it was to follow. A store outage usually
// fails this write as well; readers then fall back to reporting a delay,
// which is the honest answer for an outage.
func (service *Service) recordHistorySaveRejection(batchID, expected string) {
	service.changes.mu.Lock()
	provider := service.changes.provider
	service.changes.mu.Unlock()
	if provider == nil {
		return
	}
	payload, err := json.Marshal(historySaveRejection{Batch: batchID, Expected: expected})
	if err == nil {
		err = provider.WriteBlob(historySaveRejectionKey(service.scope), payload)
	}
	if err != nil {
		logging.Debugf("kubernetes: history save rejection note deferred")
	}
}

// historySaveWasRejected reports whether the store refused the published
// capture pending, or refused a capture that was to follow the checkpoint
// still saved. The note names only the latest refusal, and a replica's
// published capture can lag the owner's: while the saved checkpoint is the one
// the refused capture expected, history is stuck behind it, and every replica
// with an unsaved capture reports it alike. No clock of another replica is
// compared; once the checkpoint moves on, the note no longer applies to other
// captures.
func (service *Service) historySaveWasRejected(ctx context.Context, pending storage.EvidenceBatch, checkpointID string) bool {
	service.changes.mu.Lock()
	provider := service.changes.provider
	service.changes.mu.Unlock()
	if provider == nil {
		return false
	}
	// A history page asks this on every read, under the page's own request.
	// The note is read within a short bound too: a store that cannot answer
	// in time, such as one whose connections all wait on another table,
	// reads as no refusal, so the page reports a delay and keeps answering.
	ctx, cancel := context.WithTimeout(ctx, historySaveNoteReadTimeout)
	defer cancel()
	raw, err := storage.ReadBlobContext(ctx, provider, historySaveRejectionKey(service.scope))
	if err != nil || len(raw) == 0 {
		return false
	}
	var note historySaveRejection
	if json.Unmarshal(raw, &note) != nil {
		return false
	}
	return note.Batch == pending.ID || note.Expected != "" && note.Expected == checkpointID
}

type captureLoop struct {
	mu            sync.Mutex
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
	owner         string
	owned         bool
	ownedContext  context.Context
	status        CaptureStatus
	next          map[string]time.Time
	success       map[string]time.Time
	completed     map[string]time.Time
	backoff       time.Time
	gapFrom       map[string]time.Time
	leaseTTL      time.Duration
	renewInterval time.Duration
	// retries counts, per kind, the capture passes in a row that found the
	// kind's inventory not moved: still warming, never listed, or not listed
	// again since its last capture. Such a kind is asked again after a delay
	// that doubles up to its cadence, instead of on every pass.
	retries map[string]int
	// heldAt is the published inventory revision a retrying kind last saw. A
	// capture pass reads only published inventory, so nothing can move for
	// the kind until a new publication; one cuts its delay short.
	heldAt map[string]string
	// now reads the loop's clock; nil reads the real clock. Tests set it to
	// run many capture passes without waiting for them.
	now func() time.Time
}

// captureRetryBase is the first delay before a kind whose inventory did not
// move is captured again.
const captureRetryBase = time.Second

// retryLocked schedules the next capture of a kind whose inventory did not
// move, doubling the delay on each pass in a row up to the kind's cadence.
// The caller holds loop.mu.
func (loop *captureLoop) retryLocked(kind string, now time.Time, cadence time.Duration) {
	if loop.retries == nil {
		loop.retries = map[string]int{}
	}
	delay := min(captureRetryBase, cadence)
	for range loop.retries[kind] {
		if delay >= cadence {
			break
		}
		delay *= 2
	}
	loop.retries[kind]++
	loop.next[kind] = now.Add(min(delay, cadence))
}

// settledLocked ends the retry delay of a kind whose inventory moved, or
// whose state is a settled one with its own cadence. The caller holds
// loop.mu.
func (loop *captureLoop) settledLocked(kind string) {
	delete(loop.retries, kind)
	delete(loop.heldAt, kind)
}

func (loop *captureLoop) clock() time.Time {
	if loop == nil || loop.now == nil {
		return time.Now().UTC()
	}
	return loop.now().UTC()
}

var captureCadences = map[string]time.Duration{
	"Pod": 30 * time.Second, "Deployment": 30 * time.Second, "ReplicaSet": 30 * time.Second, "StatefulSet": 30 * time.Second, "DaemonSet": 30 * time.Second, "Event": 30 * time.Second,
	"ControllerRevision": 30 * time.Second,
	"Job":                time.Minute, "CronJob": time.Minute, "Node": time.Minute,
	"ConfigMap": 5 * time.Minute, "Secret": 5 * time.Minute, "HorizontalPodAutoscaler": 5 * time.Minute,
}

func (service *Service) indexScope() kubeindex.Scope {
	return kubeindex.Scope{OrgID: service.scope.OrgID, ClusterID: service.scope.ClusterID, CredentialID: service.scope.CredentialID}
}

func (service *Service) SetCaptureMode(mode string) error {
	if service == nil {
		return ErrInvalidArguments
	}
	if mode == "" {
		mode = "continuous"
	}
	if mode != "continuous" && mode != "demand" {
		return ErrInvalidArguments
	}
	service.captureMode = mode
	return nil
}

func (service *Service) CaptureStatus() CaptureStatus {
	service.changes.mu.Lock()
	loop := service.changes.captures[service.indexScope()]
	service.changes.mu.Unlock()
	if loop == nil {
		return service.withEvidenceStatus(service.effectiveCaptureStatus())
	}
	loop.mu.Lock()
	status := loop.status
	loop.mu.Unlock()
	if status.LastCycleAt != nil {
		at := *status.LastCycleAt
		status.LastCycleAt = &at
	}
	// A proof outage pauses requests while the loop runs; the status names
	// it, and since when, unless the loop already has a reason of its own.
	if reason, since := service.proofStatus(); reason != "" && status.Reason == "" {
		status.Reason, status.ProofSince = reason, nil
		if !since.IsZero() {
			status.ProofSince = &since
		}
	}
	return service.withEvidenceStatus(status)
}

func (service *Service) StartCapture(parent context.Context) {
	if service == nil || service.client == nil || service.changes == nil || parent == nil {
		return
	}
	service.startInventory(parent)
	if service.identity.ctx.Err() != nil {
		return
	}
	effective := service.effectiveCaptureStatus()
	service.changes.mu.Lock()
	if service.changes.stopped[service.indexScope()] {
		service.changes.mu.Unlock()
		return
	}
	if service.changes.lifecycle == nil {
		service.changes.lifecycle = parent
	}
	scope := service.indexScope()
	if service.changes.captures[scope] != nil {
		service.changes.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	if service.identity != nil {
		cancelScope := cancel
		stopIdentity := context.AfterFunc(service.identity.ctx, cancelScope)
		cancel = func() { stopIdentity(); cancelScope() }
	}
	loop := &captureLoop{ctx: ctx, cancel: cancel, done: make(chan struct{}), owner: uuid.NewString(), next: map[string]time.Time{}, success: map[string]time.Time{}, completed: map[string]time.Time{}, gapFrom: map[string]time.Time{}, status: effective}
	service.changes.captures[scope] = loop
	_, settleStorage := service.changes.provider.(storage.BlobCAS)
	service.changes.mu.Unlock()
	if effective.Mode == "demand" {
		if settleStorage && effective.Reason == "" {
			safego.Go("kubernetes break logs", func() { service.runDemandBreakSettles(loop) })
		} else {
			close(loop.done)
		}
		if effective.Reason != "" {
			service.logDemandCapture(effective.Reason)
		}
		return
	}
	safego.Go("kubernetes history capture", func() { service.capture(loop) })
}

func (service *Service) effectiveCaptureStatus() CaptureStatus {
	if service.captureMode == "demand" {
		return CaptureStatus{Mode: "demand"}
	}
	rotating := false
	if service.client != nil {
		if source, ok := service.client.credentials.(interface{ rotating() bool }); ok {
			rotating = source.rotating()
		}
	}
	service.identity.mu.Lock()
	known := service.identity.known
	service.identity.mu.Unlock()
	proofReason, proofSince := service.proofStatus()
	if rotating && !known {
		status := CaptureStatus{Mode: "demand", Reason: "stable_principal_unverified"}
		if proofReason != "" {
			status.Reason = proofReason
		}
		if source, ok := service.client.credentials.(*tokenFileSource); ok && source.verifier != nil {
			verification := source.verifier.verificationStatus()
			status.Verification = &verification
		}
		return status
	}
	service.changes.mu.Lock()
	_, atomicStorage := service.changes.provider.(storage.BlobCAS)
	service.changes.mu.Unlock()
	if !atomicStorage {
		return CaptureStatus{Mode: "demand", Reason: "atomic_storage_unavailable"}
	}
	status := CaptureStatus{Mode: "continuous", Behind: true}
	if proofReason != "" {
		// A proof outage pauses requests without changing the mode; the
		// status names the proof as the cause, and since when.
		status.Reason = proofReason
		if !proofSince.IsZero() {
			since := proofSince
			status.ProofSince = &since
		}
	}
	return status
}

// logDemandCapture says why a cluster saves history only on demand. Storage
// without atomic writes is a setting to fix and warns; a rotating credential
// whose identity is not verified yet is the normal start of such a credential,
// so it stays at debug.
func (service *Service) logDemandCapture(reason string) {
	if reason != "atomic_storage_unavailable" {
		logging.Debugf("kubernetes: capture using demand mode: %s", reason)
		return
	}
	problems().Fail(slog.LevelWarn, problemKey(service.scope.OrgID, service.scope.ClusterID, "capture_mode"), reason, "kubernetes: cluster %q saves history only on demand reason=%s (storage without atomic writes); set STORAGE_TYPE to postgres or file to save history continuously", service.scope.ClusterID, reason)
}

func (service *Service) StopCapture() {
	if service == nil || service.changes == nil {
		return
	}
	service.changes.mu.Lock()
	scope := service.indexScope()
	service.changes.stopped[scope] = true
	inventory := service.changes.inventories[scope]
	if inventory != nil && inventory.cancel != nil {
		inventory.cancel()
	}
	loop := service.changes.captures[scope]
	logDone := service.changes.logDone[scope]
	var alertDone chan struct{}
	if window := service.changes.issueAlerts[scope]; window != nil && window.active {
		alertDone = window.done
		if window.cancel != nil {
			window.cancel()
		}
	}
	if cancel := service.changes.logCancel[scope]; cancel != nil {
		cancel()
	}
	refreshes := []*indexRefreshCall{}
	for key, call := range service.changes.refreshes {
		if key.scope == scope {
			call.cancel()
			refreshes = append(refreshes, call)
		}
	}
	for call := range service.changes.fallbacks[scope] {
		call.cancel()
		refreshes = append(refreshes, call)
	}
	service.changes.mu.Unlock()
	if inventory != nil && inventory.done != nil {
		<-inventory.done
	}
	if loop != nil {
		loop.cancel()
	}
	service.stopUsageInterestWorker()
	if loop != nil {
		<-loop.done
	}
	for _, refresh := range refreshes {
		<-refresh.done
	}
	if logDone != nil {
		<-logDone
	}
	if alertDone != nil {
		<-alertDone
	}
}

func (registry *ServiceRegistry) StartCapture(ctx context.Context) {
	if registry == nil || ctx == nil {
		return
	}
	registry.mu.Lock()
	if registry.closed || registry.captureContext != nil {
		registry.mu.Unlock()
		return
	}
	registry.captureContext = ctx
	context.AfterFunc(ctx, func() { safego.Do("kubernetes connector stop", registry.Close) })
	services := []*Service{}
	for _, entry := range registry.entries {
		if entry.Service == nil {
			continue
		}
		entry.Service.changes.mu.Lock()
		if !entry.Service.changes.evidenceEnabled {
			entry.Service.changes.stores = make(map[kubeindex.Scope]*kubechanges.Store)
		}
		entry.Service.changes.evidenceEnabled = true
		entry.Service.changes.mu.Unlock()
		services = append(services, entry.Service)
		r := entry.Service.recovery
		if r == nil {
			r = &clusterRecovery{cluster: entry.Info.ID}
			entry.Service.recovery = r
			registry.recoveries[entry.Info.ID] = r
		}
		child, cancel := context.WithCancel(ctx)
		r.cancel, r.done = cancel, make(chan struct{})
		safego.Go("kubernetes cluster recovery", func() {
			defer close(r.done)
			safego.Loop(child, "kubernetes cluster recovery", func() { registry.superviseCluster(child, entry.Info.ID, r) })
		})
	}
	sweep, stopSweep := context.WithCancel(ctx)
	registry.stopSweep = stopSweep
	registry.mu.Unlock()
	for _, service := range services {
		service.StartCapture(ctx)
	}
	safego.Go("removed cluster cleanup", func() {
		safego.Loop(sweep, "removed cluster cleanup", func() { registry.sweepRemovedClusters(sweep, removedClusterSweepEvery) })
	})
}

func (registry *ServiceRegistry) Close() {
	_ = registry.CloseContext(context.Background())
}

func (registry *ServiceRegistry) CloseContext(ctx context.Context) error {
	if registry == nil {
		return nil
	}
	select {
	case <-registry.startClose():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startClose starts the shutdown on the first call and returns the channel
// closed at its end.
func (registry *ServiceRegistry) startClose() <-chan struct{} {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.closeDone == nil {
		registry.closed = true
		// Stop the background resolves and token refreshes, and record no
		// failure from anything still finishing.
		if registry.stopLifetime != nil {
			registry.stopLifetime()
		}
		if registry.stopSweep != nil {
			registry.stopSweep()
		}
		for _, r := range registry.recoveries {
			r.close()
		}
		for _, entry := range registry.entries {
			if entry.Service == nil {
				continue
			}
			entry.Service.recovery.close()
			if entry.Service.client != nil {
				if source, ok := entry.Service.client.credentials.(interface{ closeSource() }); ok {
					source.closeSource()
				}
			}
		}
		recoveryDone := []chan struct{}{}
		for _, r := range registry.recoveries {
			if r.cancel != nil {
				r.cancel()
				recoveryDone = append(recoveryDone, r.done)
			}
		}
		services := make([]*Service, 0, len(registry.services))
		for _, service := range registry.services {
			services = append(services, service)
		}
		// Set once nothing before the wait can fail any more: a second Close
		// waits for this channel.
		done := make(chan struct{})
		registry.closeDone = done
		safego.Go("kubernetes connector stop", func() {
			defer close(done)
			for _, done := range recoveryDone {
				<-done
			}
			var workers sync.WaitGroup
			for _, service := range services {
				workers.Add(1)
				safego.Go("kubernetes collection stop", func() {
					defer workers.Done()
					service.StopCapture()
				})
			}
			workers.Wait()
		})
	}
	return registry.closeDone
}

func (registry *ServiceRegistry) DeregisterCluster(clusterID string) {
	if registry == nil {
		return
	}
	registry.mu.Lock()
	var recoveryDone chan struct{}
	if r := registry.recoveries[clusterID]; r != nil && r.cancel != nil {
		r.cancel()
		recoveryDone = r.done
	}
	delete(registry.recoveries, clusterID)
	services := []*Service{}
	for key, service := range registry.services {
		if service.scope.ClusterID == clusterID {
			services = append(services, service)
			delete(registry.services, key)
		}
	}
	entries := registry.entries[:0]
	for _, entry := range registry.entries {
		if entry.Info.ID != clusterID {
			entries = append(entries, entry)
		}
	}
	registry.entries = entries
	registry.mu.Unlock()
	if recoveryDone != nil {
		<-recoveryDone
	}
	for _, service := range services {
		service.StopCapture()
	}
}

func (service *Service) capture(loop *captureLoop) {
	defer close(loop.done)
	safego.Loop(loop.ctx, "kubernetes history capture", func() { service.captureUntilStopped(loop) })
}

func (service *Service) captureUntilStopped(loop *captureLoop) {
	store := service.changeStore()
	defer func() {
		// The loop has ended, so the release runs past its context. It is
		// not fenced: a stopped service admits no commit, and the release
		// only clears a lease this owner holds, so it never touches another
		// holder's.
		if err := store.ReleaseLeaseContext(context.WithoutCancel(loop.ctx), loop.owner); err != nil {
			logging.Debugf("kubernetes: capture lease release unavailable")
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	leaseTTL, renewInterval := loop.leaseTTL, loop.renewInterval
	if leaseTTL <= 0 {
		leaseTTL = 90 * time.Second
	}
	if renewInterval <= 0 {
		renewInterval = 20 * time.Second
	}
	for loop.ctx.Err() == nil {
		var leaseExpires time.Time
		if err := service.commitCredential(loop.ctx, func(ctx context.Context) error {
			now := time.Now().UTC()
			leaseExpires = now.Add(leaseTTL)
			return store.ClaimLeaseContext(ctx, loop.owner, now, leaseTTL)
		}); err == nil {
			service.captureOwned(loop, store, leaseTTL, renewInterval, leaseExpires, ticker.C)
			if err := service.releaseCaptureLease(loop.ctx, store, loop.owner); err != nil {
				logging.Debugf("kubernetes: capture lease release unavailable")
			}
			loop.mu.Lock()
			loop.owner = uuid.NewString()
			loop.next = map[string]time.Time{}
			loop.success = map[string]time.Time{}
			loop.completed = map[string]time.Time{}
			loop.retries, loop.heldAt = nil, nil
			loop.mu.Unlock()
		}
		select {
		case <-loop.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// releaseCaptureLease releases this loop's capture lease under the credential
// epoch fence while the loop runs. A release refused or cancelled because the
// epoch was retired leaves the lease to expire, the safe side. The release
// only ever clears a lease this owner holds, never another holder's.
func (service *Service) releaseCaptureLease(ctx context.Context, store *kubechanges.Store, owner string) error {
	if ctx.Err() != nil {
		// The loop is shutting down, not retired: release now so a successor
		// need not wait out the lease. It still clears only this owner's.
		return store.ReleaseLeaseContext(context.WithoutCancel(ctx), owner)
	}
	return service.commitCredential(ctx, func(ctx context.Context) error { return store.ReleaseLeaseContext(ctx, owner) })
}

func (service *Service) captureOwned(loop *captureLoop, store *kubechanges.Store, leaseTTL, renewInterval time.Duration, leaseExpires time.Time, ticks <-chan time.Time) {
	ownedContext, cancelOwned := context.WithCancel(loop.ctx)
	defer cancelOwned()
	leaseTimer := time.AfterFunc(time.Until(leaseExpires), cancelOwned)
	defer leaseTimer.Stop()
	ownedContext = captureReadContext(ownedContext, loop.owner)
	loop.mu.Lock()
	loop.owned = true
	loop.ownedContext = ownedContext
	loop.mu.Unlock()
	defer func() {
		loop.mu.Lock()
		defer loop.mu.Unlock()
		loop.owned = false
		loop.ownedContext = nil
	}()
	now := time.Now().UTC()
	if service.evidenceStore() == nil {
		if previous, err := store.ReadWindow(now.Add(-24*time.Hour), now, now); err == nil {
			loop.mu.Lock()
			for kind, interval := range previous.Coverage {
				loop.gapFrom[kind] = interval.To
			}
			loop.mu.Unlock()
		}
	}
	renewDone := make(chan struct{})
	safego.Go("kubernetes capture lease", func() {
		defer close(renewDone)
		// A lease nobody renews must not be used.
		defer cancelOwned()
		renew := time.NewTicker(renewInterval)
		defer renew.Stop()
		for {
			select {
			case <-ownedContext.Done():
				return
			case <-renew.C:
				attemptedRenewal := false
				if err := service.commitCredential(ownedContext, func(ctx context.Context) error {
					attemptedRenewal = true
					now := time.Now().UTC()
					leaseExpires = now.Add(leaseTTL)
					return store.RenewLeaseContext(ctx, loop.owner, now, leaseTTL)
				}); err != nil {
					loop.mu.Lock()
					loop.status.Behind = true
					loop.mu.Unlock()
					if attemptedRenewal || ownedContext.Err() != nil || errors.Is(err, ErrCredentialUnavailable) || errors.Is(err, kubechanges.ErrLeaseLost) {
						cancelOwned()
						return
					}
					continue
				}
				leaseTimer.Reset(time.Until(leaseExpires))
			}
		}
	})
	usageDone := make(chan struct{})
	safego.Go("kubernetes usage history", func() { service.runUsageSampler(ownedContext, usageDone) })
	settleDone := make(chan struct{})
	owner := loop.owner
	safego.Go("kubernetes break logs", func() { service.runBreakSettles(ownedContext, owner, settleDone) })
	defer func() {
		cancelOwned()
		<-renewDone
		<-usageDone
		<-settleDone
	}()
	for {
		service.captureTick(loop, func(due []string) {
			_, _, err := service.IndexSnapshot(context.WithValue(ownedContext, cachedCaptureContextKey{}, true), due...)
			if err != nil && !errors.Is(err, context.Canceled) {
				loop.mu.Lock()
				loop.status.Behind = true
				loop.mu.Unlock()
			}
		})
		select {
		case <-ownedContext.Done():
			return
		case <-ticks:
		}
	}
}

// captureTick runs one pass of the capture loop: it captures the kinds that
// are due, if any, and reports whether it ran a capture cycle. A kind waiting
// out a retry delay is due early once the inventory publishes again.
func (service *Service) captureTick(loop *captureLoop, capture func(due []string)) bool {
	revision := service.publishedInventoryRevision()
	now := loop.clock()
	loop.mu.Lock()
	due := []string{}
	if !now.Before(loop.backoff) {
		for kind := range captureCadences {
			held, waiting := loop.heldAt[kind]
			if !now.Before(loop.next[kind]) || waiting && held != revision {
				due = append(due, kind)
			}
		}
	}
	loop.mu.Unlock()
	if len(due) == 0 {
		return false
	}
	capture(due)
	// Stamp the kinds still retrying with the revision read before the pass:
	// a publication made during the pass then still counts as new.
	loop.mu.Lock()
	for _, kind := range due {
		if loop.retries[kind] == 0 {
			delete(loop.heldAt, kind)
			continue
		}
		if loop.heldAt == nil {
			loop.heldAt = map[string]string{}
		}
		loop.heldAt[kind] = revision
	}
	loop.mu.Unlock()
	return true
}

// publishedInventoryRevision is the revision of the inventory generation this
// scope serves, or "" before the first one.
func (service *Service) publishedInventoryRevision() string {
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	if cache == nil {
		return ""
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.generation.Revision
}

func (service *Service) captureState() *captureLoop {
	service.changes.mu.Lock()
	defer service.changes.mu.Unlock()
	return service.changes.captures[service.indexScope()]
}

func (service *Service) captureCycle(store *kubechanges.Store, deltas <-chan kubeindex.Delta, snapshot kubeindex.Snapshot, kinds []string, started time.Time, expectedOwner ...string) error {
	return service.captureCycleWithCrashes(store, deltas, snapshot, kinds, started, nil, expectedOwner...)
}

func (service *Service) captureCycleWithCrashes(store *kubechanges.Store, deltas <-chan kubeindex.Delta, snapshot kubeindex.Snapshot, kinds []string, started time.Time, crashes *crashCaptureBatch, expectedOwner ...string) error {
	return service.captureCycleWithCrashesContext(context.Background(), store, deltas, snapshot, kinds, started, crashes, expectedOwner...)
}

// captureCycleWithCrashesContext is captureCycleWithCrashes with its store
// writes stopping when ctx ends, as a commit's do when its epoch is retired.
func (service *Service) captureCycleWithCrashesContext(ctx context.Context, store *kubechanges.Store, deltas <-chan kubeindex.Delta, snapshot kubeindex.Snapshot, kinds []string, started time.Time, crashes *crashCaptureBatch, expectedOwner ...string) error {
	loop := service.captureState()
	now := loop.clock()
	continuous := loop != nil && loop.status.Mode == "continuous"
	if continuous {
		loop.mu.Lock()
		owned := loop.owned && loop.ctx.Err() == nil && (loop.ownedContext == nil || loop.ownedContext.Err() == nil) && (len(expectedOwner) == 0 || expectedOwner[0] != "" && expectedOwner[0] == loop.owner)
		loop.mu.Unlock()
		if !owned {
			return kubechanges.ErrLeaseLost
		}
	}
	collected, gaps := drainIndexChanges(service.scope.ClusterID, deltas, started, now, continuous)
	collected = append(collected, kubechanges.Reconstruct(service.scope.ClusterID, snapshot.Records, now)...)
	byUID := make(map[string]kubeindex.Record, len(snapshot.Records))
	for _, record := range snapshot.Records {
		byUID[record.UID] = record
	}
	for i := range collected {
		record, exists := byUID[collected[i].UID]
		if !exists {
			record, exists = byUID[collected[i].RootUID]
		}
		if exists {
			collected[i].RootUID = kubebreaks.Root(record, byUID).UID
		}
	}
	partial := false
	for kind, state := range snapshot.Kinds {
		if state.Partial && !(kind == "Secret" || kind == "ControllerRevision") {
			partial = true
		}
	}
	events, crashGaps, podRead := crashes.resolve(snapshot, now)
	broken, deferredRoots := classifyReadyBreaks(snapshot, now)
	if loop == nil || loop.status.Mode == "demand" {
		owner := ""
		var ownedContext context.Context
		if loop != nil {
			loop.mu.Lock()
			if loop.owned && loop.ownedContext != nil && loop.ownedContext.Err() == nil {
				owner, ownedContext = loop.owner, loop.ownedContext
			}
			loop.mu.Unlock()
		}
		if err := service.commitLegacyCapture(ctx, store, collected, gaps, nil, owner, now, events, crashGaps, podRead); err != nil {
			return err
		}
		service.rememberBreaks(broken, "", now, partial, deferredRoots...)
		service.enqueueBreakLogs(snapshot, owner, ownedContext)
		return nil
	}
	loop.mu.Lock()
	defer loop.mu.Unlock()
	if !loop.owned || loop.ctx.Err() != nil || loop.ownedContext != nil && loop.ownedContext.Err() != nil || len(expectedOwner) > 0 && (expectedOwner[0] == "" || expectedOwner[0] != loop.owner) {
		return kubechanges.ErrLeaseLost
	}
	coverage := map[string]kubechanges.Gap{}
	success := map[string]time.Time{}
	behind := false
	if loop.next == nil {
		loop.next = map[string]time.Time{}
	}
	if loop.success == nil {
		loop.success = map[string]time.Time{}
	}
	if loop.completed == nil {
		loop.completed = map[string]time.Time{}
	}
	if loop.gapFrom == nil {
		loop.gapFrom = map[string]time.Time{}
	}
	for _, kind := range kinds {
		cadence, tracked := captureCadences[kind]
		if !tracked {
			continue
		}
		state := snapshot.Kinds[kind]
		pages := max(1, (state.Records+kubernetesIndexPageSize-1)/kubernetesIndexPageSize)
		stretched := time.Duration(float64(pages) / 2 * 1.5 * float64(time.Second))
		stretched = max(stretched, time.Duration(float64(now.Sub(started))*1.5))
		cadence = max(cadence, stretched)
		if state.State != "ready" || state.Partial {
			if !(kind == "Secret" && state.Error == "forbidden" || kind == "ControllerRevision" && (state.Error == "forbidden" || state.Error == "not_found")) {
				behind = true
			}
			if state.Error == "syncing" || state.State == "" || state.State == "warming" {
				loop.retryLocked(kind, now, service.collectionCadence(cadence))
			} else {
				loop.next[kind] = now.Add(service.collectionCadence(cadence))
				loop.settledLocked(kind)
			}
			continue
		}
		observed := state.ObservedAt
		if observed.IsZero() {
			observed = now
		}
		previous := loop.success[kind]
		checkpoint := maxTime(previous, loop.gapFrom[kind])
		if !checkpoint.IsZero() && !observed.After(checkpoint) {
			if previous.IsZero() || checkpoint.After(previous) {
				success[kind] = checkpoint
				loop.next[kind] = now.Add(service.collectionCadence(cadence))
				loop.settledLocked(kind)
			} else {
				// Not listed again since its last capture: nothing new to
				// save until the inventory lists it again.
				loop.retryLocked(kind, now, service.collectionCadence(cadence))
			}
			continue
		}
		loop.next[kind] = now.Add(service.collectionCadence(cadence))
		loop.settledLocked(kind)
		if previous.IsZero() {
			coverage[kind] = kubechanges.Gap{From: observed, To: observed}
			if old := loop.gapFrom[kind]; !old.IsZero() {
				gaps = append(gaps, kubechanges.Gap{From: old, To: observed})
				coverage[kind] = kubechanges.Gap{From: old, To: observed}
			}
		} else {
			if observed.Sub(previous) > 2*cadence {
				gaps = append(gaps, kubechanges.Gap{From: previous, To: observed})
			}
			coverage[kind] = kubechanges.Gap{From: previous, To: observed}
		}
		success[kind] = observed
	}
	if err := service.commitLegacyCapture(ctx, store, collected, gaps, coverage, loop.owner, now, events, crashGaps, podRead); err != nil {
		loop.status.Behind = true
		return err
	}
	service.rememberBreaks(broken, "", now, partial, deferredRoots...)
	service.evaluateIssueAlertsWithDeferred(broken, deferredRoots, loop.owner, now, alertBaselinePartial(snapshot), alertKindsSettled(snapshot), alertListedKinds(snapshot))
	service.enqueueBreakLogs(snapshot, loop.owner, loop.ownedContext)
	for kind, at := range success {
		loop.success[kind] = at
	}
	if loop.completed == nil {
		loop.completed = map[string]time.Time{}
	}
	for kind := range success {
		loop.completed[kind] = now
	}
	for kind := range success {
		delete(loop.gapFrom, kind)
	}
	if len(success) > 0 {
		loop.status.LastCycleAt = &now
	}
	loop.status.Behind = behind
	return nil
}

func drainIndexChanges(cluster string, deltas <-chan kubeindex.Delta, started, now time.Time, continuous ...bool) ([]kubechanges.Change, []kubechanges.Gap) {
	result := []kubechanges.Change{}
	gaps := []kubechanges.Gap{}
	for deltas != nil {
		select {
		case delta, open := <-deltas:
			if !open {
				deltas = nil
				continue
			}
			if delta.Resync {
				gaps = append(gaps, kubechanges.Gap{From: started, To: now})
				continue
			}
			if len(continuous) > 0 && continuous[0] {
				result = append(result, kubechanges.DetectContinuous(cluster, delta, now)...)
			} else {
				result = append(result, kubechanges.DetectAll(cluster, delta, now)...)
			}
		default:
			deltas = nil
		}
	}
	return result, gaps
}

func (service *Service) commitLegacyCapture(ctx context.Context, store *kubechanges.Store, collected []Change, gaps []kubechanges.Gap, coverage map[string]kubechanges.Gap, owner string, now time.Time, events []kubechanges.CrashEvent, crashGaps []kubechanges.Gap, podRead bool) error {
	if service.evidenceStore() != nil {
		return nil
	}
	return store.CommitCaptureContext(ctx, collected, gaps, coverage, owner, now, events, crashGaps, podRead)
}

func (service *Service) withEvidenceStatus(status CaptureStatus) CaptureStatus {
	service.changes.mu.Lock()
	enabled := service.changes.evidenceEnabled
	cache := service.changes.inventories[service.indexScope()]
	provider := service.changes.provider
	service.changes.mu.Unlock()
	if !enabled {
		return status
	}
	status.EvidenceMode = "unsupported"
	if store, ok := provider.(storage.EvidenceStore); ok {
		status.EvidenceMode = store.EvidencePolicy().Mode
	}
	if cache != nil {
		cache.mu.RLock()
		status.EvidenceError = cache.generation.EvidenceFailure
		cache.mu.RUnlock()
	}
	return status
}

// historyCapture is the capture status for a page served from saved history.
// Whether history is behind is decided from shared state only: the published
// generation names the cluster's latest listing and the capture waiting to be
// saved, and the checkpoint the page was read against names the last one
// saved. Every replica reads the same two, so the lease holder and the others
// give the same answer, and a save by any holder clears it on all of them. A
// replica that cannot read the checkpoint fails the page itself.
func (service *Service) historyCapture(checkpoint storage.EvidenceCheckpoint) *CaptureStatus {
	return service.historyCaptureContext(context.Background(), checkpoint)
}

// historyCaptureContext is historyCapture for a page's request: the stored
// refusal note it may read is read under ctx.
func (service *Service) historyCaptureContext(ctx context.Context, checkpoint storage.EvidenceCheckpoint) *CaptureStatus {
	status := service.CaptureStatus()
	service.changes.mu.Lock()
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	if cache == nil {
		return &status
	}
	cache.mu.RLock()
	var pending storage.EvidenceBatch
	if batch := cache.generation.EvidenceBatch; batch != nil {
		pending = storage.EvidenceBatch{ID: batch.ID, At: batch.At, Generation: batch.Generation}
	}
	failure := cache.generation.EvidenceFailure
	listedAt := captureMoment(cache.generation.View)
	cache.mu.RUnlock()
	// The capture could not be prepared for saving at all, whatever the reason,
	// so the published capture carries no save and history stops at the
	// checkpoint. Readers are always told; a refusal that a retry cannot fix
	// reads as rejected, anything else as delayed.
	if pending.ID == "" && failure != "" {
		status.Behind = true
		status.HistorySave = historySaveStatus(permanentPreparationFailure(failure), checkpoint.At)
		return &status
	}
	grace := service.historySaveGrace
	if grace <= 0 {
		grace = defaultHistorySaveGrace
	}
	// A capture fenced by an explicit journal deletion is never saved, and is
	// not measured against the checkpoint it no longer follows; a capture the
	// checkpoint names is already saved.
	if pending.ID != "" && pending.Generation != checkpoint.Generation || pending.ID != "" && pending.ID == checkpoint.ID {
		return &status
	}
	if checkpoint.At.IsZero() {
		// Nothing is saved yet: the first capture is late once it has waited
		// past the grace.
		if pending.ID == "" || time.Since(pending.At) < grace {
			return &status
		}
		status.Behind = true
		status.HistorySave = historySaveStatus(service.historySaveWasRejected(ctx, pending, checkpoint.ID), checkpoint.At)
		return &status
	}
	// History is behind once the cluster has been read well past the last
	// saved capture, by one measure on every replica: saves are failing or
	// held back, whichever replica holds the lease and whether or not the
	// published generation carries a capture right now. A cluster that is not
	// being read leaves nothing new to save, so it never reads as behind.
	if pending.At.After(listedAt) {
		listedAt = pending.At
	}
	// The store refused the published capture for good, as the stored
	// rejection note says: it is never saved, so history is behind now. The
	// same holds with no capture published right now, on a replica that read
	// the cluster past the checkpoint a refused capture was to follow.
	rejected := (pending.ID == "" || pending.At.After(checkpoint.At)) && listedAt.After(checkpoint.At) && service.historySaveWasRejected(ctx, pending, checkpoint.ID)
	if !rejected && listedAt.Sub(checkpoint.At) <= grace+service.historySaveCadence() {
		return &status
	}
	status.Behind = true
	status.HistorySave = historySaveStatus(rejected, checkpoint.At)
	return &status
}

// historySaveCadence is the longest a healthy scope goes between saved
// captures: a capture is prepared each time the most frequently listed kinds
// are published, and one publication is skipped while the previous save
// still runs.
func (service *Service) historySaveCadence() time.Duration {
	return 2 * service.collectionCadence(captureCadences["Pod"])
}
