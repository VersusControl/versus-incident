package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	kubebreaks "github.com/VersusControl/versus-incident/pkg/kubernetes/breaks"
	kubechanges "github.com/VersusControl/versus-incident/pkg/kubernetes/changes"
	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

type inventoryReadContextKey struct{}

type evidenceReadStage string

const (
	evidenceIdentityProof       evidenceReadStage = "identity_proof"
	evidenceBaseKindProof       evidenceReadStage = "base_kind_proof"
	evidenceNodeProof           evidenceReadStage = "node_proof"
	evidenceStoreSelection      evidenceReadStage = "store_selection"
	evidenceStoreQuery          evidenceReadStage = "store_query"
	evidenceCheckpointKindMap   evidenceReadStage = "checkpoint_kind_mapping"
	evidenceCheckpointKindProof evidenceReadStage = "checkpoint_kind_proof"
	evidenceFinalCredential     evidenceReadStage = "final_credential"
	evidencePayloadDecode       evidenceReadStage = "payload_decode"
)

// Preserve the typed cause without exposing provider errors, query values, or
// cluster objects in diagnostics. One failure emits one fixed-vocabulary stage.
type evidenceReadError struct {
	stage evidenceReadStage
	cause error
}

func (err *evidenceReadError) Error() string { return "kubernetes: historical evidence read failed" }
func (err *evidenceReadError) Unwrap() error { return err.cause }

func evidenceReadFailure(stage evidenceReadStage, err error) error {
	if err == nil {
		return nil
	}
	var previous *evidenceReadError
	if errors.As(err, &previous) {
		return err
	}
	class := errorClass(err)
	var envelope *inventoryListValidationError
	var syntax *json.SyntaxError
	var fieldType *json.UnmarshalTypeError
	switch {
	case errors.Is(err, storage.ErrUnsupported):
		class = "storage_unsupported"
	case errors.Is(err, storage.ErrNotFound):
		class = "storage_not_found"
	case errors.Is(err, storage.ErrEvidenceLimit):
		class = "storage_limit"
	case errors.Is(err, storage.ErrInvalidEvidence):
		class = "invalid_evidence"
	case errors.Is(err, storage.ErrEvidenceConflict):
		class = "evidence_conflict"
	case errors.As(err, &envelope):
		class = "invalid_list_envelope"
	case errors.As(err, &syntax), errors.As(err, &fieldType):
		class = "invalid_json"
	}
	cause := err
	for depth := 0; depth < 8; depth++ {
		next := errors.Unwrap(cause)
		if next == nil {
			break
		}
		cause = next
	}
	if stage != evidenceIdentityProof || identityProofLog.allow(class) {
		logging.Debugf("kubernetes: historical evidence failed stage=%s class=%s cause_type=%T", stage, class, utils.SafeErrorText(cause))
	}
	return &evidenceReadError{stage: stage, cause: err}
}

func pinInventory(ctx context.Context, generation inventoryGeneration) context.Context {
	return context.WithValue(ctx, inventoryReadContextKey{}, generation)
}

func (service *Service) evidenceStore() storage.EvidenceStore {
	if service == nil {
		return nil
	}
	service.changes.mu.Lock()
	enabled := service.changes.evidenceEnabled
	service.changes.mu.Unlock()
	if !enabled {
		return nil
	}
	store, _ := service.usageProvider().(storage.EvidenceStore)
	if store != nil && store.EvidencePolicy().Mode == "unsupported" {
		return nil
	}
	return store
}

func evidenceIdentity(generation inventoryGeneration) string {
	state := generation.View.Kinds["Namespace"]
	if state.State != "ready" || state.Partial {
		return ""
	}
	for _, record := range generation.View.Records {
		if record.Kind == "Namespace" && record.Name == "kube-system" {
			return record.UID
		}
	}
	return ""
}

func issueObservationBounds(view kubeindex.Snapshot) (time.Time, time.Time, bool) {
	var oldest, latest time.Time
	complete := true
	for _, kind := range []string{"Pod", "ReplicaSet", "Deployment", "StatefulSet", "DaemonSet", "Job", "Node", "Event"} {
		state := view.Kinds[kind]
		if state.State != "ready" || state.Partial || state.Absent || state.ObservedAt.IsZero() {
			complete = false
			continue
		}
		if oldest.IsZero() || state.ObservedAt.Before(oldest) {
			oldest = state.ObservedAt
		}
		if state.ObservedAt.After(latest) {
			latest = state.ObservedAt
		}
	}
	return oldest, latest, complete
}

// historyCaptureInterval is the longest production cadence of the kinds that
// bound a capture's coverage: an issue absent for longer than a few of these
// was resolved well before the capture that records it.
func historyCaptureInterval() time.Duration {
	interval := time.Duration(0)
	for _, kind := range []string{"Pod", "ReplicaSet", "Deployment", "StatefulSet", "DaemonSet", "Job", "Node", "Event"} {
		interval = max(interval, captureCadences[kind])
	}
	return interval
}

// captureMoment is the time a capture of view is saved under: the newest
// complete listing among its ready kinds. A LIST starts at ObservedAt, but
// returned objects can change while the request is in flight, so their
// evidence counts as observed by completion. A view with no ready issue kind
// yields the zero time.
func captureMoment(view kubeindex.Snapshot) time.Time {
	_, at, _ := issueObservationBounds(view)
	if at.IsZero() {
		return at
	}
	for _, state := range view.Kinds {
		if state.State != "ready" || state.Partial || state.Absent || state.ObservedAt.IsZero() {
			continue
		}
		at = maxTime(maxTime(at, state.ObservedAt), state.CompletedAt)
	}
	return at
}

// captureLeftGap reports whether history misses changes up to the previous
// generation, the one a new capture is diffed from. Its marker names the
// newest capture prepared up to it. When the history store saved a different
// one last, that capture was lost before its save (a stop, crash or takeover
// mid-save). When the capture was prepared from an earlier generation, the
// previous generation was published while it saved, and its own changes were
// never captured. Either way what changed since the saved coverage was never
// recorded, so each kind's stretch is a gap, never a silent hole. Within one
// process the previous generation is the one whose capture last saved, so
// neither holds.
func captureLeftGap(previous inventoryGeneration, checkpoint storage.EvidenceCheckpoint) bool {
	if previous.CaptureID == "" {
		return false
	}
	return previous.CaptureID != checkpoint.ID || previous.CaptureRevision != previous.Revision
}

// listedBefore reports whether the previous generation holds a listing of kind
// that a new listing can be compared with. History records only what was seen
// to change. The first generation a cluster commits has no earlier listing of
// any kind, and a kind the cluster starts serving later has none of its own, so
// the objects such a listing returns already existed: they are its baseline,
// not creations. A restarted process compares with the generation it restored
// from storage, which keeps its listings.
func listedBefore(previous kubeindex.Snapshot, kind string) bool {
	state := previous.Kinds[kind]
	return !state.ObservedAt.IsZero() && !state.Absent
}

func (service *Service) prepareEvidence(ctx context.Context, generation *inventoryGeneration, previous inventoryGeneration) error {
	store := service.evidenceStore()
	if store == nil {
		return nil
	}
	if generation.liveAuthorityOnly {
		return unverifiedInventoryAuthority(ErrInventoryNotReady)
	}
	identity := evidenceIdentity(*generation)
	if identity == "" {
		return ErrIncompleteInventory
	}
	scope := storage.EvidenceScope{OrgID: service.scope.OrgID, ClusterID: service.scope.ClusterID, ClusterUID: identity}
	checkpoint, err := store.EvidenceCheckpoint(ctx, scope)
	if err != nil {
		// The capture is published without a save, and that is a store outage.
		return storageStageFailure("journal", err)
	}
	oldest, latest, complete := issueObservationBounds(generation.View)
	if latest.IsZero() {
		return ErrIncompleteInventory
	}
	viewIdentity, _ := json.Marshal(generation.View)
	batchID := "capture:" + logIdentity(identity+"\x00"+string(viewIdentity)+"\x00"+generation.PodSampledAt.UTC().Format(time.RFC3339Nano))
	batch := storage.EvidenceBatch{ObservationHeartbeat: service.evidenceHeartbeat, ScopeBinding: service.historyScopeKey(), ID: batchID, Expected: checkpoint.ID, Generation: checkpoint.Generation, At: captureMoment(generation.View), Epoch: service.scope.CredentialID, Principal: service.historyPrincipal(), Authority: historyProofs(*generation)}
	batch.Coverage = map[string]storage.EvidenceInterval{}
	for kind, state := range generation.View.Kinds {
		if state.State != "ready" || state.Partial || state.Absent || state.ObservedAt.IsZero() {
			continue
		}
		from := checkpoint.Coverage[kind].From
		if from.IsZero() {
			from = state.ObservedAt
		}
		batch.Coverage[kind] = storage.EvidenceInterval{From: from, To: state.ObservedAt}
	}

	if complete {
		batch.CoveredThrough = oldest
		batch.CaptureInterval = historyCaptureInterval()
	}
	page, err := service.issuesSnapshot(pinInventory(ctx, *generation), IssueOptions{unpaged: true, captureOnly: true})
	if err != nil {
		return err
	}
	// The broken issues of this generation are kept for the reads that
	// follow its publication, so the Overview answers without classifying.
	service.captureIssueSet(*generation)
	if page.Sync.Partial {
		batch.CoveredThrough = time.Time{}
	}
	for _, issue := range page.Items {
		if issue.Partial {
			// A root whose evidence is partial keeps its own issues open;
			// the rest of the cluster still resolves.
			batch.HoldOpen = append(batch.HoldOpen, issue.Root.UID)
		}
		key := logIdentity(issue.Root.Namespace + "\x00" + issue.Root.Kind + "\x00" + issue.Root.UID + "\x00" + issue.Rule)
		raw, err := json.Marshal(issue)
		if err != nil {
			return err
		}
		batch.Issues = append(batch.Issues, storage.EvidenceIssue{AuthorizationKind: issueAuthorizationKind(issue), Broken: issue.Broken, LastSeen: latest, Key: key, Namespace: issue.Root.Namespace, Kind: issue.Root.Kind, UID: issue.Root.UID, Rule: issue.Rule, Payload: raw})
	}
	// A capture over the save limits is saved without its oldest, least
	// needed records rather than lost whole. What "now" needs (issues, crash
	// status and coverage gaps) is produced first and always kept; change
	// records and crash terminations are then folded into a set bounded by
	// the save limits as they are produced, so neither preparing nor
	// publishing the capture holds more history than one save may. Kept
	// records stay in capture order: changes, crashes, then gaps.
	fit := newCaptureFit(batch.Issues)
	const crashOrder, gapOrder = 1 << 40, 2 << 40
	changeObservedAt := batch.At
	var terminations []storage.EvidenceRecord
	for i, crash := range generation.Crashes {
		raw, err := json.Marshal(crash)
		if err != nil {
			return err
		}
		observed := maxTime(latest, crash.ObservedAt)
		batch.At = maxTime(batch.At, observed)
		record := storage.EvidenceRecord{AuthorizationKind: "Pod", ID: "crash:" + crash.ID, Type: "crash", At: crash.At, ObservedAt: crash.ObservedAt, Namespace: crash.Namespace, Kind: crash.RootKind, UID: crash.PodUID, RootUID: crash.RootUID, PodUID: crash.PodUID, Epoch: batch.Epoch, Payload: raw}
		if crash.Type == "termination" {
			terminations = append(terminations, record)
			continue
		}
		fit.keep(crashOrder+i, record)
	}
	gaps := 0
	if !checkpoint.At.IsZero() && oldest.Sub(checkpoint.At) > 2*time.Minute {
		raw, _ := json.Marshal(kubechanges.Gap{From: checkpoint.At, To: oldest})
		fit.keep(gapOrder+gaps, storage.EvidenceRecord{ID: "gap:" + batch.ID, Type: "coverage_gap", GapFrom: checkpoint.At, GapTo: oldest, At: oldest, ObservedAt: batch.At, Epoch: batch.Epoch, Payload: raw})
		gaps++
	}
	unsavedCapture := captureLeftGap(previous, checkpoint)
	for kind, interval := range batch.Coverage {
		prior := checkpoint.Coverage[kind]
		state := previous.View.Kinds[kind]
		// A kind with no earlier listing to compare with is a baseline: what
		// changed since its saved coverage was never seen, so the interval is
		// recorded as a gap rather than as a stretch with no changes.
		knownFailure := previous.EvidenceFailure != "" || unsavedCapture || state.State == "error" || state.Partial || !listedBefore(previous.View, kind)
		if prior.To.IsZero() || !interval.To.After(prior.To) || !knownFailure && interval.To.Sub(prior.To) <= 2*inventoryCadence(kind) {
			continue
		}
		raw, _ := json.Marshal(kubechanges.Gap{From: prior.To, To: interval.To})
		fit.keep(gapOrder+gaps, storage.EvidenceRecord{ID: "gap:" + batch.ID + ":" + kind, Type: "coverage_gap", GapFrom: prior.To, GapTo: interval.To, Kind: kind, At: interval.To, ObservedAt: batch.At, Epoch: batch.Epoch, Payload: raw})
		gaps++
	}
	byUID := map[string]kubeindex.Record{}
	for _, record := range previous.View.Records {
		byUID[record.UID] = record
	}
	for _, record := range generation.View.Records {
		byUID[record.UID] = record
	}
	changes := 0
	appendChange := func(change kubechanges.Change) error {
		if record, ok := byUID[change.UID]; ok {
			change.RootUID = kubebreaks.Root(record, byUID).UID
		}
		raw, err := json.Marshal(change)
		if err != nil {
			return err
		}
		authorizationKind := change.Kind
		if change.Type == kubechanges.WarningBurst {
			authorizationKind = "Event"
		}
		priority := 1
		if change.Source == "observed" {
			priority = 2
		}
		fit.offer(changes, storage.EvidenceRecord{AuthorizationKind: authorizationKind, Priority: priority, ID: "change:" + change.ID, Type: "change", At: change.At, ObservedAt: changeObservedAt, Namespace: change.Namespace, Name: change.Name, Kind: change.Kind, UID: change.UID, RootUID: change.RootUID, Rule: string(change.Type), Epoch: batch.Epoch, Payload: raw})
		changes++
		return nil
	}
	before := map[string]kubeindex.Record{}
	for _, record := range previous.View.Records {
		before[record.UID] = record
	}
	after := map[string]kubeindex.Record{}
	for _, record := range generation.View.Records {
		after[record.UID] = record
		state := generation.View.Kinds[record.Kind]
		if state.State != "ready" || state.Partial || !listedBefore(previous.View, record.Kind) {
			continue
		}
		old, known := before[record.UID]
		delta := kubeindex.Delta{New: &record}
		if known {
			delta.Old = &old
		}
		for _, change := range kubechanges.DetectAll(service.scope.ClusterID, delta, state.ObservedAt) {
			if err := appendChange(change); err != nil {
				return err
			}
		}
	}
	for uid, record := range before {
		if _, exists := after[uid]; exists {
			continue
		}
		state := generation.View.Kinds[record.Kind]
		if state.State != "ready" || state.Partial {
			continue
		}
		for _, change := range kubechanges.DetectAll(service.scope.ClusterID, kubeindex.Delta{Old: &record}, state.ObservedAt) {
			if err := appendChange(change); err != nil {
				return err
			}
		}
	}
	for _, change := range kubechanges.Reconstruct(service.scope.ClusterID, generation.View.Records, latest) {
		if err := appendChange(change); err != nil {
			return err
		}
	}
	for i, crash := range generation.Crashes {
		if crash.Type == "termination" {
			fit.offer(crashOrder+i, terminations[0])
			terminations = terminations[1:]
		}
	}
	var trim captureTrim
	batch.Records, trim = fit.records()
	if err = batch.Validate(); err != nil {
		return capturePreparationRefused(err)
	}
	if trim.droppedTotal() > 0 {
		logCaptureTrim(trim)
	}
	generation.EvidenceScope = scope
	generation.EvidenceBatch = &batch
	return nil
}

// capturePreparationRefused names a capture that could not be prepared for
// saving because the store would refuse it: over the store's limits or invalid
// in itself. A retry of the same capture cannot succeed, so history pages
// report it as rejected rather than as an outage.
func capturePreparationRefused(err error) error {
	if errors.Is(err, storage.ErrInvalidEvidence) && !errors.Is(err, storage.ErrEvidenceUnstorable) {
		err = fmt.Errorf("%w: %v", errInvalidCapture, err)
	}
	return storageStageFailure("journal", err)
}

func (service *Service) commitEvidence(ctx context.Context, generation inventoryGeneration) error {
	if generation.EvidenceBatch == nil || !strings.HasPrefix(generation.EvidenceBatch.ID, "capture:") {
		return nil
	}
	store := service.evidenceStore()
	if store == nil {
		return storageStageFailure("journal", storage.ErrUnsupported)
	}
	batch := *generation.EvidenceBatch
	batch.Records = append([]storage.EvidenceRecord(nil), batch.Records...)
	for i, record := range batch.Records {
		if !json.Valid(record.Payload) {
			return storageStageFailure("journal", errInvalidCapture)
		}
		// Publish semantic validity with the indexed type/source metadata.
		// A count must not classify a malformed payload as application data
		// and discover the mismatch only after page hydration.
		record = service.projectEvidence(record)
		if record.Type != "coverage_gap" {
			record.AuthorizationKind, _ = service.evidenceRecordAuthorizationKind(record)
		}
		batch.Records[i] = record
	}
	// Each store transaction is admitted by the credential epoch fence, but
	// the fence is not held while the database works: live reads and a
	// connector rebuild need it, and a slow history store must never hold
	// them. The save runs under the epoch's own context instead, so an epoch
	// that ends cancels whatever part of the save is still in flight.
	ctx, cancelEpoch := service.credentialContext(ctx)
	defer cancelEpoch()
	var fenced error
	batch.Fence = func(ctx context.Context, transaction func() error) error {
		fenced = service.commitAdmitted(ctx, "journal", transaction)
		return fenced
	}
	err := store.CommitEvidence(ctx, generation.EvidenceScope, batch)
	if errors.Is(err, storage.ErrEvidenceConflict) {
		checkpoint, readErr := store.EvidenceCheckpoint(ctx, generation.EvidenceScope)
		switch {
		case readErr != nil:
			err = readErr
		case checkpoint.Generation != batch.Generation:
			// Explicit journal deletion invalidates queued old evidence. The next
			// live capture starts normally; do not repopulate it by replaying a
			// stale batch.
			err = nil
		default:
			batch.Expected = checkpoint.ID
			if !batch.At.After(checkpoint.At) {
				// A concurrent authorized producer advanced coverage. Preserve this
				// older observation without changing current lifecycle or
				// inventing a recovery.
				batch.At, batch.HistoricalOnly = checkpoint.At, true
				batch.CoveredThrough, batch.Coverage = time.Time{}, nil
			}
			fenced = nil
			err = store.CommitEvidence(ctx, generation.EvidenceScope, batch)
		}
	}
	// An answer from inside the fence is already classified; anything the
	// store answered outside it (validation, a checkpoint read) is a storage
	// answer of this stage.
	if err != nil && (fenced == nil || !errors.Is(err, fenced)) {
		err = storageStageFailure("journal", err)
	}
	if err != nil && historySaveRejected(err) {
		service.recordHistorySaveRejection(generation.EvidenceBatch.ID, batch.Expected)
	}
	if err == nil {
		err = service.rememberHistoryScope(generation.EvidenceScope)
		service.notifyEvidenceCommit()
	}
	return err
}

func (service *Service) evidenceClusterUID(ctx context.Context) (string, error) {
	if service == nil || service.client == nil {
		return "", ErrCredentialUnavailable
	}
	var identity struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if err := service.client.GetJSON(ctx, "/api/v1/namespaces/kube-system", &identity); err != nil {
		return "", err
	}
	if identity.Metadata.UID == "" {
		return "", ErrIncompleteInventory
	}
	return identity.Metadata.UID, nil
}

// authorizeEvidence proves physical cluster identity and present read authority
// without consulting live inventory or using credential-scoped cached objects.
func (service *Service) authorizeEvidence(ctx context.Context, namespace string) (storage.EvidenceScope, error) {
	// Authorization is a bounded control read, not bulk inventory collection.
	ctx = context.WithValue(ctx, captureReadContextKey{}, nil)
	if service == nil || service.client == nil {
		return storage.EvidenceScope{}, ErrCredentialUnavailable
	}
	if err := service.validateCredential(ctx); err != nil {
		return storage.EvidenceScope{}, err
	}
	ctx, cancel := service.credentialContext(ctx)
	defer cancel()
	ctx, cancelBudget := ensureOperationBudgetRequests(ctx, 32)
	defer cancelBudget()
	uid, err := service.evidenceClusterUID(ctx)
	if err != nil {
		return storage.EvidenceScope{}, evidenceReadFailure(evidenceIdentityProof, err)
	}
	for _, id := range []string{"core~v1~pods", "apps~v1~replicasets", "apps~v1~deployments", "apps~v1~statefulsets", "apps~v1~daemonsets", "batch~v1~jobs", "core~v1~events"} {
		if err := service.authorizeEvidenceKind(ctx, namespace, id); err != nil {
			return storage.EvidenceScope{}, evidenceReadFailure(evidenceBaseKindProof, err)
		}
	}

	// Node-derived issues are cluster-scoped; namespace-filtered reads exclude them.
	if namespace == "" {
		var response struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := service.client.GetJSON(ctx, "/api/v1/nodes?limit=1", &response); err != nil {
			return storage.EvidenceScope{}, evidenceReadFailure(evidenceNodeProof, err)
		}
	}
	return storage.EvidenceScope{OrgID: service.scope.OrgID, ClusterID: service.scope.ClusterID, ClusterUID: uid}, nil
}

func (service *Service) authorizeEvidenceKind(ctx context.Context, namespace, id string) error {
	ctx, cancelIdentity := service.credentialContext(ctx)
	defer cancelIdentity()
	ctx = context.WithValue(ctx, captureReadContextKey{}, nil)
	parts := strings.Split(id, "~")
	if len(parts) != 3 {
		return ErrInvalidArguments
	}
	path := "/apis/" + parts[0] + "/" + parts[1]
	if parts[0] == "core" {
		path = "/api/" + parts[1]
	}
	if namespace != "" && id != indexedResourceIDs["Node"] && id != indexedResourceIDs["Namespace"] {
		path += "/namespaces/" + url.PathEscape(namespace)
	}
	path += "/" + parts[2] + "?limit=1"
	var response struct {
		Items []json.RawMessage `json:"items"`
	}
	return service.client.GetMetadataJSON(ctx, path, &response)
}

// A retained display owner is not a permission source. Unknown or malformed
// observations remain visible as gaps, never as authorized application data.
func (service *Service) projectEvidence(record storage.EvidenceRecord) storage.EvidenceRecord {
	if record.Type == "coverage_gap" {
		var gap kubechanges.Gap
		if json.Unmarshal(record.Payload, &gap) == nil {
			// A gap is already unavailable evidence, not an object requiring a
			// source grant. Preserve its actual interval through publication.
			return record
		}
		return unavailableEvidence(record)
	}
	sourceKind, err := service.evidenceRecordAuthorizationKind(record)
	if err == nil && (sourceKind == "Node" || sourceKind == "Namespace") && record.Namespace != "" {
		err = ErrIncompleteInventory
	}
	if err == nil {
		switch record.Type {
		case "crash":
			var value kubechanges.CrashEvent
			err = json.Unmarshal(record.Payload, &value)
			if err == nil && (!value.Valid() || value.Cluster != service.scope.ClusterID || record.ID != "crash:"+value.ID || record.Namespace != value.Namespace || record.Kind != value.RootKind || record.UID != value.PodUID || record.PodUID != value.PodUID || record.RootUID != value.RootUID || record.AuthorizationKind != "" && record.AuthorizationKind != "Pod") {
				err = ErrIncompleteInventory
			}
		case "change":
			// Typed change identity and source were checked before projection.
		case "issue_opened", "issue_observed", "issue_resolved", storage.EvidenceIssueCaughtUp:
			var value storage.EvidenceIssue
			err = json.Unmarshal(record.Payload, &value)
			if err == nil {
				var issue Issue
				err = json.Unmarshal(value.Payload, &issue)
				if err == nil && (issue.Root.UID != record.RootUID || issue.Root.Namespace != record.Namespace || issue.Root.Kind != record.Kind) {
					err = ErrIncompleteInventory
				}
			}
		case "coverage_gap":
			var value kubechanges.Gap
			err = json.Unmarshal(record.Payload, &value)
		default:
			err = ErrIncompleteInventory
		}
	}
	if err == nil {
		return record
	}
	return unavailableEvidence(record)
}

func unavailableEvidence(record storage.EvidenceRecord) storage.EvidenceRecord {
	from, to := record.At, record.At
	if record.ObservedAt.Before(from) && !record.ObservedAt.IsZero() {
		from = record.ObservedAt
	}
	if record.ObservedAt.After(to) {
		to = record.ObservedAt
	}
	raw, _ := json.Marshal(kubechanges.Gap{From: from, To: to})
	record.Type, record.Payload, record.AuthorizationKind = "coverage_gap", raw, ""
	record.Kind, record.GapFrom, record.GapTo = "", from, to
	return record
}

// A crash is observed from Pod status. Its display root can be an arbitrary
// controller owner and is not the API whose read permission authorizes it.
func (service *Service) evidenceRecordAuthorizationKind(record storage.EvidenceRecord) (string, error) {
	if record.Type == "change" {
		var change Change
		if err := json.Unmarshal(record.Payload, &change); err != nil {
			return "", err
		}
		if !change.Valid() || change.UID == "" || change.Cluster != service.scope.ClusterID ||
			record.ID != "change:"+change.ID || record.Namespace != change.Namespace || record.Name != change.Name ||
			record.Kind != change.Kind || record.UID != change.UID || record.RootUID != change.RootUID ||
			record.Rule != string(change.Type) || !storage.SameEvidenceInstant(record.At, change.At) {
			return "", ErrIncompleteInventory
		}
		kind := change.Kind
		if change.Type == kubechanges.WarningBurst {
			kind = "Event"
		}
		if record.AuthorizationKind != "" && record.AuthorizationKind != kind {
			return "", ErrIncompleteInventory
		}
		if indexedResourceIDs[kind] == "" {
			return "", storage.ErrUnsupported
		}
		return kind, nil
	}
	kind := record.AuthorizationKind
	if kind == "" {
		kind = record.Kind
		if record.Type == "crash" {
			var crash kubechanges.CrashEvent
			if err := json.Unmarshal(record.Payload, &crash); err != nil {
				return "", evidenceReadFailure(evidencePayloadDecode, err)
			}
			if !crash.Valid() || crash.Cluster != service.scope.ClusterID || record.ID != "crash:"+crash.ID || record.Namespace != crash.Namespace || record.Kind != crash.RootKind || record.UID != crash.PodUID || record.PodUID != crash.PodUID || record.RootUID != crash.RootUID {
				return "", evidenceReadFailure(evidencePayloadDecode, ErrIncompleteInventory)
			}
			kind = "Pod"
		}
	}
	if kind == "" && record.Type == "coverage_gap" {
		return "", nil
	}
	if indexedResourceIDs[kind] == "" {
		return "", evidenceReadFailure(evidenceCheckpointKindMap, storage.ErrUnsupported)
	}
	return kind, nil
}

// Present authorization denials must survive later transient source failures,
// regardless of provider traversal order or repeated memoized proof errors.
func mergeEvidenceProofError(previous, next error) error {
	priority := func(err error) int {
		switch {
		case err == nil:
			return 0
		case errors.Is(err, ErrUnauthorized):
			return 3
		case errors.Is(err, ErrForbidden):
			return 2
		default:
			return 1
		}
	}
	if priority(next) > priority(previous) {
		return next
	}
	return previous
}

func (service *Service) queryEvidence(ctx context.Context, query storage.EvidenceQuery) (storage.EvidencePage, error) {
	if err := service.checkEvidenceQuery(query); err != nil {
		return storage.EvidencePage{}, err
	}
	return service.persistedHistoryQuery(ctx, query)
}

// checkEvidenceQuery refuses a history read before any store is asked: no
// history store, or a filter or range the store must never see.
func (service *Service) checkEvidenceQuery(query storage.EvidenceQuery) error {
	if service.evidenceStore() == nil {
		return evidenceReadFailure(evidenceStoreSelection, storage.ErrUnsupported)
	}
	for _, value := range []string{query.Namespace, query.Kind, query.UID, query.RootUID, query.PodUID, query.Rule} {
		if value != "" && (!safeSegment(value) || len(value) > 256) {
			return ErrInvalidArguments
		}
	}
	if !query.Since.IsZero() && !query.Until.IsZero() && query.Since.After(query.Until) {
		return ErrInvalidArguments
	}
	return nil
}

func (service *Service) evidenceTimeline(ctx context.Context, query TimelineQuery) (TimelinePage, error) {
	kind := "timeline"
	if query.BreaksOnly {
		kind = "break"
	}
	// Gaps are kept out of the keyset, so Total and the pages it implies count
	// exactly the rows the walk shows; the page's gaps come from their own read.
	evidenceQuery := storage.EvidenceQuery{Since: query.Since, Until: query.Until, Namespace: query.Namespace, Kind: query.Kind, RootUID: query.RootUID, PodUID: query.PodUID, ResourceUID: query.ResourceUID, Type: kind, GapsApart: true, Limit: normalizePageLimit(query.Limit), Cursor: query.Cursor}
	source, err := service.queryEvidence(ctx, evidenceQuery)
	if err != nil {
		return TimelinePage{}, err
	}
	page := TimelinePage{Authority: source.Authority, CountCapped: source.CountCapped, Items: []TimelineItem{}, Gaps: []kubechanges.Gap{}, Counts: map[string]int{"change": 0, "crash": 0, "break": 0}, Next: source.Next, Since: source.Since, Until: source.Until, BreaksOnly: query.BreaksOnly, Sync: SyncStatus{State: "ready"}}
	page.Limit = normalizePageLimit(query.Limit)
	if !source.Checkpoint.PrunedThrough.IsZero() {
		page.Gaps = append(page.Gaps, kubechanges.Gap{From: query.Since, To: source.Checkpoint.PrunedThrough})
	}
	// The store keeps gaps out of this keyset, so every gap among the items is
	// a row the store counted that the read could not verify and shows only as
	// unavailable evidence. Those rows are in the store's counts but never in
	// the list.
	hidden := 0
	for _, record := range source.Items {
		item := TimelineItem{ID: record.ID, At: record.At}
		switch record.Type {
		case "change":
			var change Change
			if err = json.Unmarshal(record.Payload, &change); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			item.Type, item.Change = "change", &change
		case "crash":
			var crash kubechanges.CrashEvent
			if err = json.Unmarshal(record.Payload, &crash); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			item.Type, item.Crash = "crash", &crash
		case "issue_opened", "issue_resolved":
			var observation storage.EvidenceIssue
			if err = json.Unmarshal(record.Payload, &observation); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			var issue Issue
			if err = json.Unmarshal(observation.Payload, &issue); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			issue.FirstSeen, issue.LastSeen, issue.OccurrenceID, issue.ClosedAt = observation.FirstSeen, observation.LastSeen, observation.OccurrenceID, observation.ClosedAt
			issue.State = "open"
			if observation.ObservationOnly {
				issue.State = "observed"
			}
			if observation.ClosedAt != nil {
				issue.State = "resolved"
			}
			item.Type, item.Issue = "break", &issue
		case "coverage_gap":
			var gap kubechanges.Gap
			if err = json.Unmarshal(record.Payload, &gap); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			page.Gaps = append(page.Gaps, gap)
			hidden++
			continue
		default:
			continue
		}
		page.Items = append(page.Items, item)
		page.Counts[item.Type]++
	}
	if page.Gaps, err = appendEvidenceGaps(page.Gaps, source.Gaps); err != nil {
		return page, err
	}
	// The store counts rows before the read verifies them, so its count is
	// the list's only once every counted row was read and none was hidden.
	// The first page verifies the rest of the window, as far as the store
	// counted it. A cursor page is not recounted, so it carries no count and
	// says so; the client keeps the first page's.
	if query.Cursor == "" {
		visible, verifiedHidden, verified := page.Counts, hidden, source.Next == ""
		if !verified {
			visible, verifiedHidden, verified = service.verifyTimelineCount(ctx, evidenceQuery, source, page.Counts, hidden)
		}
		switch {
		case !verified:
			// Rows the read could not verify are counted, so no number here
			// would describe the list.
			page.Counts = map[string]int{"change": 0, "crash": 0, "break": 0}
			page.CountUnknown, page.CountCapped = true, false
		case verifiedHidden == 0:
			page.Counts = timelineStoreCounts(source.Counts)
		default:
			// Every counted row was read: the rows the list shows are the count.
			page.Counts, page.CountCapped = visible, false
		}
	} else {
		page.Counts = nil
		page.CountUnknown, page.CountCapped, page.uncounted = true, false, true
	}
	page.CrashCount, page.Total = page.Counts["crash"], page.Counts["change"]+page.Counts["crash"]+page.Counts["break"]
	if !source.Checkpoint.CoveredThrough.IsZero() {
		page.Sync.AgeSeconds = max(0, time.Since(source.Checkpoint.CoveredThrough).Seconds())
	}
	page.Gaps = mergeEvidenceGaps(page.Gaps, source.Since, source.Until)
	page.Capture = service.historyCaptureContext(ctx, source.Checkpoint)
	return page, nil
}

func (service *Service) historicalIssues(ctx context.Context, options IssueOptions) (IssuePage, error) {
	page := IssuePage{Items: []Issue{}, Totals: map[string]int{}, Broken: BrokenTotals{BySeverity: map[string]int{}}, Sync: SyncStatus{State: "ready"}}
	variant := options.Severity
	if options.Broken {
		variant += ":broken"
	}
	root, namespace := options.RootUID, options.Namespace
	if options.OccurrenceID != "" {
		root, namespace = "", ""
	}
	source, err := service.queryEvidence(ctx, storage.EvidenceQuery{Lookup: options.Context == "persisted", AuthorityNamespace: options.Namespace, OccurrenceID: options.OccurrenceID, Center: options.Center, Variant: variant, Since: options.Since, Until: options.Until, Namespace: namespace, Kind: options.Kind, RootUID: root, Type: "occurrence", Limit: normalizePageLimit(options.Limit), Cursor: options.Cursor, ItemsOnly: options.itemsOnly})
	if err != nil {
		return page, evidenceReadFailure(evidenceStoreQuery, err)
	}
	return service.historicalIssuePage(ctx, options, source)
}

// historicalOpenIssues reads, for each root, the stored occurrences of the
// last window that historicalIssues reads for that root and its namespace,
// without totals, in one history read. Page i belongs to roots[i]; an error
// of one root is returned at its position, and an error of the whole read
// alone.
func (service *Service) historicalOpenIssues(ctx context.Context, roots []storage.EvidenceSubject, since, until time.Time, limit int) ([]IssuePage, []error, error) {
	pages, failures := make([]IssuePage, len(roots)), make([]error, len(roots))
	if service.evidenceStore() == nil {
		return nil, nil, evidenceReadFailure(evidenceStoreQuery, evidenceReadFailure(evidenceStoreSelection, storage.ErrUnsupported))
	}
	if !since.IsZero() && !until.IsZero() && since.After(until) {
		return nil, nil, evidenceReadFailure(evidenceStoreQuery, ErrInvalidArguments)
	}
	valid, positions := []storage.EvidenceSubject{}, []int{}
	for i, root := range roots {
		bad := false
		for _, value := range []string{root.Namespace, root.RootUID} {
			bad = bad || value != "" && (!safeSegment(value) || len(value) > 256)
		}
		if bad {
			failures[i] = evidenceReadFailure(evidenceStoreQuery, ErrInvalidArguments)
			continue
		}
		valid, positions = append(valid, root), append(positions, i)
	}
	if len(valid) == 0 {
		return pages, failures, nil
	}
	sources, sourceFailures, err := service.persistedHistorySubjects(ctx, storage.EvidenceQuery{Since: since, Until: until, Type: "occurrence", Limit: normalizePageLimit(limit), ItemsOnly: true}, valid)
	if err != nil {
		return nil, nil, evidenceReadFailure(evidenceStoreQuery, err)
	}
	for j, i := range positions {
		if sourceFailures[j] != nil {
			failures[i] = evidenceReadFailure(evidenceStoreQuery, sourceFailures[j])
			continue
		}
		pages[i], failures[i] = service.historicalIssuePage(ctx, IssueOptions{RootUID: roots[i].RootUID, Namespace: roots[i].Namespace, Since: since, Until: until, Limit: limit, itemsOnly: true}, sources[j])
	}
	return pages, failures, nil
}

// historicalIssuePage turns one stored occurrence page into the issue page a
// read with options answers.
func (service *Service) historicalIssuePage(ctx context.Context, options IssueOptions, source storage.EvidencePage) (IssuePage, error) {
	page := IssuePage{Items: []Issue{}, Totals: map[string]int{}, Broken: BrokenTotals{BySeverity: map[string]int{}}, Sync: SyncStatus{State: "ready"}}
	var err error
	page.Authority, page.CountCapped = source.Authority, source.CountCapped
	page.Total, page.Limit = source.Total, normalizePageLimit(options.Limit)
	page.Capture = service.historyCaptureContext(ctx, source.Checkpoint)
	for _, record := range source.Items {
		if record.Type == "coverage_gap" {
			if options.Context == "persisted" || options.OccurrenceID != "" || !options.Center.IsZero() {
				return IssuePage{}, errHistoryAuthority
			}
			page.Sync.Partial = true
			page.Partial = append(page.Partial, PartialFailure{Class: "historical_evidence_unavailable"})
			continue
		}
		var observation storage.EvidenceIssue
		if err = json.Unmarshal(record.Payload, &observation); err != nil {
			return page, evidenceReadFailure(evidencePayloadDecode, err)
		}
		var issue Issue
		if err = json.Unmarshal(observation.Payload, &issue); err != nil {
			return page, evidenceReadFailure(evidencePayloadDecode, err)
		}
		if options.RootUID != "" && issue.Root.UID != options.RootUID || options.Namespace != "" && issue.Root.Namespace != options.Namespace {
			return IssuePage{}, errHistoryMismatch
		}
		if options.Broken && !issue.Broken || options.Severity != "" && issue.Severity != options.Severity {
			continue
		}
		issue.FirstSeen, issue.LastSeen, issue.OccurrenceID, issue.ClosedAt = observation.FirstSeen, observation.LastSeen, observation.OccurrenceID, observation.ClosedAt
		issue.State = "open"
		if observation.ObservationOnly {
			issue.State = "observed"
		}
		if observation.ClosedAt != nil {
			issue.State = "resolved"
		}
		page.Items = append(page.Items, issue)
		page.Totals[issue.Severity]++
		if issue.Broken {
			page.Broken.Total++
			page.Broken.BySeverity[issue.Severity]++
		}
	}
	page.Next = source.Next
	if options.Cursor != "" {
		// A cursor page is not recounted, so it carries no totals and says so;
		// the client keeps the first page's.
		page.Totals = map[string]int{}
		page.Broken = BrokenTotals{BySeverity: map[string]int{}}
		page.Total, page.CountCapped, page.CountUnknown = 0, false, true
	} else if !source.CountCapped || source.Total > 0 {
		totals := map[string]int{}
		broken := BrokenTotals{BySeverity: map[string]int{}}
		for key, count := range source.Counts {
			if severity, ok := strings.CutPrefix(key, "severity:"); ok {
				totals[severity] = count
			}
			if severity, ok := strings.CutPrefix(key, "broken:"); ok {
				broken.BySeverity[severity] = count
				broken.Total += count
			}
		}
		if len(totals) > 0 {
			page.Totals, page.Broken = totals, broken
		}
	}
	sort.SliceStable(page.Items, func(i, j int) bool { return page.Items[i].FirstSeen.After(page.Items[j].FirstSeen) })
	return page, nil
}

func (service *Service) persistedRootContext(ctx context.Context, options IssueOptions) (IssuePage, error) {
	options.Context = "persisted"
	page := IssuePage{Items: []Issue{}, Totals: map[string]int{}, Broken: BrokenTotals{BySeverity: map[string]int{}}, Sync: SyncStatus{State: "ready"}, SelectionStatus: "not_requested"}
	selecting := options.OccurrenceID != "" || !options.Center.IsZero()
	if selecting {
		page.SelectionStatus = "not_found"
	}
	// Point selectors are pushed into the occurrence index, not searched in
	// pages of journal revisions. Two rows suffice to prove center ambiguity.
	options.Since, options.Until, options.Limit = time.Unix(1, 0).UTC(), time.Now().UTC(), 2
	if !selecting {
		options.Limit = 1
	}
	{
		history, err := service.historicalIssues(ctx, options)
		if err != nil {
			return page, err
		}
		page.Sync.Partial = page.Sync.Partial || history.Sync.Partial
		page.Authority, page.Capture = history.Authority, history.Capture
		page.Partial = append(page.Partial, history.Partial...)
		for _, issue := range history.Items {
			if issue.Root.UID != options.RootUID || options.Namespace != "" && issue.Root.Namespace != options.Namespace {
				return page, ErrIncompleteInventory
			}
			if page.RootContext == nil {
				page.RootContext = &PersistedRootContext{Root: issue.Root, Occurrence: issue, Retained: true}
			}
			if !selecting {
				return page, nil
			}
			if options.OccurrenceID != "" {
				// ID is authoritative: center never permits a different occurrence.
				if issue.OccurrenceID == options.OccurrenceID {
					page.SelectedOccurrence, page.SelectionStatus = &issue, "resolved"
					return page, nil
				}
			} else if issue.BrokeAt != nil && issue.BrokeAt.Equal(options.Center) {
				if page.SelectionStatus == "resolved" {
					page.SelectedOccurrence, page.SelectionStatus = nil, "ambiguous"
				} else if page.SelectionStatus != "ambiguous" {
					page.SelectedOccurrence, page.SelectionStatus = &issue, "resolved"
				}
			}
		}
		if history.Next == "" || options.OccurrenceID != "" || !selecting || page.SelectionStatus == "ambiguous" {
			if selecting && page.Sync.Partial && page.SelectionStatus != "ambiguous" {
				page.SelectedOccurrence, page.SelectionStatus = nil, "partial"
			}
			return page, nil
		}
	}
	return page, nil
}

func (service *Service) evidenceChanges(ctx context.Context, query ChangeQuery) (ChangePage, error) {
	times := startStages()
	now := time.Now().UTC()
	if query.Cursor == "" {
		if query.Until.IsZero() {
			query.Until = now
		}
		if query.Since.IsZero() {
			query.Since = query.Until.Add(-24 * time.Hour)
		}
	}
	requested := query
	query.Since, query.Until = minuteWindow(query.Since, query.Until)
	if query.Cursor != "" {
		// A page link carries the window it was issued for: whole minutes for
		// a link of this release, the exact window for one of an earlier
		// release. The store reads that window, and the request's own window
		// must name it, exact or rounded.
		query.Since, query.Until = time.Time{}, time.Time{}
	}
	// Total counts changes only: coverage gaps, and changes this reader may not
	// see, are kept out of the keyset and arrive as the page's gaps.
	evidenceQuery := storage.EvidenceQuery{Since: query.Since, Until: query.Until, Namespace: query.Namespace, Kind: query.Kind, RootUID: query.RootUID, Name: query.Name, Rule: string(query.Type), Type: "change", GapsApart: true, Limit: normalizePageLimit(query.Limit), Cursor: query.Cursor}
	if query.Cursor == "" {
		// Whole-minute intervals that end at the window's end: an hour's
		// window, widened to whole minutes, is twelve five-minute intervals.
		evidenceQuery.Buckets = changeBuckets
		evidenceQuery.BucketWidth = max(time.Minute, (query.Until.Sub(query.Since) / changeBuckets).Round(time.Minute))
	}
	if err := service.checkEvidenceQuery(evidenceQuery); err != nil {
		return ChangePage{Items: []Change{}, Gaps: []kubechanges.Gap{}, Sync: SyncStatus{State: "ready"}, Limit: normalizePageLimit(query.Limit)}, evidenceReadFailure(evidenceStoreQuery, err)
	}
	// One checkpoint read decides whether a page read under the same history
	// and authority can answer again: polls of an unchanged minute window
	// cost that read alone.
	view, err := service.readHistoryView(ctx)
	times.mark("authority")
	if err != nil {
		return ChangePage{Items: []Change{}, Gaps: []kubechanges.Gap{}, Sync: SyncStatus{State: "ready"}, Limit: normalizePageLimit(query.Limit)}, evidenceReadFailure(evidenceStoreQuery, err)
	}
	key := ""
	if _, authority, _, authorityErr := historyAuthorityQuery(view.checkpoint, evidenceQuery); authorityErr == nil && query.Cursor == "" {
		key = service.historyAnswerKey("changes", authority, evidenceQuery.Since.Format(time.RFC3339Nano), evidenceQuery.Until.Format(time.RFC3339Nano), evidenceQuery.Namespace, evidenceQuery.Kind, evidenceQuery.RootUID, evidenceQuery.Name, evidenceQuery.Rule, strconv.Itoa(evidenceQuery.Limit), evidenceQuery.Cursor)
	}
	if kept, found := service.historyAnswers().find(key, view.stamp); key != "" && found {
		page := kept.(ChangePage).clone()
		page.Capture = service.historyCaptureContext(ctx, view.checkpoint)
		times.mark("cached")
		logging.Debugf("kubernetes: cluster %q change page answered from kept history window=%s/%s %s", service.scope.ClusterID, query.Since.Format(time.RFC3339), query.Until.Format(time.RFC3339), times)
		return page, nil
	}
	read, cancel := context.WithTimeout(ctx, persistedHistoryReadTimeout)
	source, err := service.persistedHistoryRead(read, view.scope, view.checkpoint, evidenceQuery)
	cancel()
	times.mark("page")
	page := ChangePage{Authority: source.Authority, CountCapped: source.CountCapped, Items: []Change{}, Gaps: []kubechanges.Gap{}, Next: source.Next, Sync: SyncStatus{State: "ready"}, Revision: view.revision(), EvidenceSequence: view.sequence()}
	page.Total, page.Limit = source.Total, normalizePageLimit(query.Limit)
	if err != nil {
		return page, evidenceReadFailure(evidenceStoreQuery, err)
	}
	page.setBuckets(source, evidenceQuery)
	if query.Cursor != "" && !linkWindowRequested(requested, source.Since, source.Until) {
		return ChangePage{Items: []Change{}, Gaps: []kubechanges.Gap{}, Sync: SyncStatus{State: "ready"}, Limit: normalizePageLimit(query.Limit)}, evidenceReadFailure(evidenceStoreQuery, ErrInvalidArguments)
	}
	if query.Cursor != "" {
		// A cursor page is not recounted; the client keeps the first page's count.
		page.Total, page.CountCapped, page.CountUnknown = 0, false, true
	}
	for _, record := range source.Items {
		if record.Type == "coverage_gap" {
			var gap kubechanges.Gap
			if err = json.Unmarshal(record.Payload, &gap); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			page.Gaps = append(page.Gaps, gap)
			continue
		}
		var change Change
		if err = json.Unmarshal(record.Payload, &change); err != nil {
			return page, evidenceReadFailure(evidencePayloadDecode, err)
		}
		page.Items = append(page.Items, change)
		page.resume = append(page.resume, source.ResumeAfter(record))
	}
	if page.Gaps, err = appendEvidenceGaps(page.Gaps, source.Gaps); err != nil {
		return page, err
	}
	if !source.Checkpoint.PrunedThrough.IsZero() && query.Since.Before(source.Checkpoint.PrunedThrough) {
		page.Gaps = append(page.Gaps, kubechanges.Gap{From: query.Since, To: source.Checkpoint.PrunedThrough})
	}
	page.Gaps = mergeEvidenceGaps(page.Gaps, source.Since, source.Until)
	service.historyAnswers().keep(key, view.stamp, page.clone())
	page.Capture = service.historyCaptureContext(ctx, source.Checkpoint)
	logging.Debugf("kubernetes: cluster %q change page read window=%s/%s items=%d total=%d capped=%t %s", service.scope.ClusterID, query.Since.Format(time.RFC3339), query.Until.Format(time.RFC3339), len(page.Items), page.Total, page.CountCapped, times)
	return page, nil
}

// changeBuckets is how many intervals a first change page counts its window
// in: five minutes each for the Overview's hour.
const changeBuckets = 12

// setBuckets copies the interval counts the store answered. Intervals end at
// the window's end; changes older than the first are in the total only: counted in full
// for the newest BucketsCounted intervals, unknown (null) for the older ones.
func (page *ChangePage) setBuckets(source storage.EvidencePage, query storage.EvidenceQuery) {
	if len(source.Buckets) == 0 || query.Buckets <= 0 || !query.Until.After(query.Since) {
		return
	}
	width := query.Until.Sub(query.Since) / time.Duration(len(source.Buckets))
	since := query.Since
	if query.BucketWidth > 0 {
		width, since = query.BucketWidth, query.Until.Add(-time.Duration(len(source.Buckets))*query.BucketWidth)
	}
	page.BucketsSince, page.BucketSeconds = &since, int(width/time.Second)
	page.Buckets = make([]*int, len(source.Buckets))
	unknown := len(source.Buckets) - source.BucketsCounted
	for i, count := range source.Buckets {
		if i < unknown {
			page.BucketsCapped = true
			continue
		}
		value := count
		page.Buckets[i] = &value
	}
}

// linkWindowRequested reports whether a page link's window [since, until] is
// the one the request names, exactly or widened to whole minutes. A request
// that names no bound accepts the link's.
func linkWindowRequested(request ChangeQuery, since, until time.Time) bool {
	roundedSince, roundedUntil := minuteWindow(request.Since, request.Until)
	sinceMatches := request.Since.IsZero() || since.Equal(request.Since) || since.Equal(roundedSince)
	untilMatches := request.Until.IsZero() || until.Equal(request.Until) || until.Equal(roundedUntil)
	return sinceMatches && untilMatches
}

// minuteWindow widens a history window to whole minutes: since is floored and
// until is ceiled, never floored, so polls within one minute ask for the same
// window and a change saved a moment ago is still inside it. A zero bound
// stays zero.
func minuteWindow(since, until time.Time) (time.Time, time.Time) {
	if !since.IsZero() {
		since = since.UTC().Truncate(time.Minute)
	}
	if !until.IsZero() {
		floor := until.UTC().Truncate(time.Minute)
		if floor.Before(until) {
			floor = floor.Add(time.Minute)
		}
		until = floor
	}
	return since, until
}

func (service *Service) evidenceCrashes(ctx context.Context, query kubechanges.CrashQuery) (CrashPage, error) {
	now := time.Now().UTC()
	if query.Cursor == "" {
		if query.Until.IsZero() {
			query.Until = now
		}
		if query.Since.IsZero() {
			query.Since = query.Until.Add(-24 * time.Hour)
		}
	}
	source, err := service.queryEvidence(ctx, storage.EvidenceQuery{Since: query.Since, Until: query.Until, Namespace: query.Namespace, RootUID: query.RootUID, PodUID: query.PodUID, ByObservation: true, Type: "crash", GapsApart: true, Limit: normalizePageLimit(query.Limit), Cursor: query.Cursor})
	page := CrashPage{Authority: source.Authority, CountCapped: source.CountCapped, CrashPage: kubechanges.CrashPage{Items: []kubechanges.CrashEvent{}, Gaps: []kubechanges.Gap{}, CaptureGaps: []kubechanges.Gap{}, Coverage: map[string]kubechanges.Gap{}, Since: query.Since, Until: query.Until, Next: source.Next, RetentionBasis: source.Policy.Mode}, Sync: SyncStatus{State: "ready"}, Capture: service.CaptureStatus()}
	page.Total, page.Limit = source.Total, normalizePageLimit(query.Limit)
	if err != nil {
		return page, evidenceReadFailure(evidenceStoreQuery, err)
	}
	for _, record := range source.Items {
		if record.Type == "coverage_gap" {
			var gap kubechanges.Gap
			if err = json.Unmarshal(record.Payload, &gap); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			page.CaptureGaps = append(page.CaptureGaps, gap)
			continue
		}
		var crash kubechanges.CrashEvent
		if err = json.Unmarshal(record.Payload, &crash); err != nil {
			return page, evidenceReadFailure(evidencePayloadDecode, err)
		}
		page.Items = append(page.Items, crash)
	}
	if page.CaptureGaps, err = appendEvidenceGaps(page.CaptureGaps, source.Gaps); err != nil {
		return page, err
	}
	page.CrashCount = source.Counts["crash"]
	if query.Cursor != "" {
		// A cursor page is not recounted; the client keeps the first page's count.
		page.Total, page.CrashCount, page.CountCapped, page.CountUnknown = 0, 0, false, true
	}
	page.Since, page.Until = source.Since, source.Until
	page.StartedAt = source.Checkpoint.StartedAt
	page.RetentionFrom = source.Checkpoint.PrunedThrough
	if !source.Checkpoint.PrunedThrough.IsZero() && query.Since.Before(source.Checkpoint.PrunedThrough) {
		page.Gaps = append(page.Gaps, kubechanges.Gap{From: query.Since, To: source.Checkpoint.PrunedThrough})
	}
	page.Gaps = mergeEvidenceGaps(page.Gaps, source.Since, source.Until)
	page.CaptureGaps = mergeEvidenceGaps(page.CaptureGaps, source.Since, source.Until)
	page.Capture = *service.historyCaptureContext(ctx, source.Checkpoint)
	return page, nil
}

func (service *Service) evidenceChangeWindow(ctx context.Context, since, until time.Time, namespace, kind string) (kubechanges.Page, error) {
	source, err := service.queryEvidence(ctx, issueChangeQuery(since, until, namespace, kind))
	if err != nil {
		return kubechanges.Page{Items: []Change{}, Next: source.Next, Coverage: map[string]kubechanges.Gap{}}, evidenceReadFailure(evidenceStoreQuery, err)
	}
	return changeWindowPage(source, since)
}

// issueChangeQuery is the bounded history read of one change window. Gaps are
// read apart from changes, so only changes fill the 500-row cap, and no total
// is counted: correlation reads the rows only.
func issueChangeQuery(since, until time.Time, namespace, kind string) storage.EvidenceQuery {
	return storage.EvidenceQuery{Since: since, Until: until, Namespace: namespace, Kind: kind, Type: "change", GapsApart: true, Limit: 500, ItemsOnly: true}
}

// changeWindowPage decodes one read change window.
func changeWindowPage(source storage.EvidencePage, since time.Time) (kubechanges.Page, error) {
	page := kubechanges.Page{Items: []Change{}, Next: source.Next, Coverage: map[string]kubechanges.Gap{}}
	var err error
	for _, record := range source.Items {
		if record.Type == "coverage_gap" {
			var gap kubechanges.Gap
			if err = json.Unmarshal(record.Payload, &gap); err != nil {
				return page, evidenceReadFailure(evidencePayloadDecode, err)
			}
			page.Gaps = append(page.Gaps, gap)
			continue
		}
		var change Change
		if err = json.Unmarshal(record.Payload, &change); err != nil {
			return page, evidenceReadFailure(evidencePayloadDecode, err)
		}
		page.Items = append(page.Items, change)
	}
	if page.Gaps, err = appendEvidenceGaps(page.Gaps, source.Gaps); err != nil {
		return page, err
	}
	for kind, interval := range source.Checkpoint.Coverage {
		from := interval.From
		if from.Before(source.Checkpoint.PrunedThrough) {
			from = source.Checkpoint.PrunedThrough
		}
		page.Coverage[kind] = kubechanges.Gap{From: from, To: interval.To}
	}
	if since.Before(source.Checkpoint.PrunedThrough) {
		page.Gaps = append(page.Gaps, kubechanges.Gap{From: since, To: source.Checkpoint.PrunedThrough})
	}
	page.Gaps = mergeEvidenceGaps(page.Gaps, source.Since, source.Until)
	return page, nil
}

// appendEvidenceGaps decodes the gap records a page read apart from its items.
func appendEvidenceGaps(gaps []kubechanges.Gap, records []storage.EvidenceRecord) ([]kubechanges.Gap, error) {
	for _, record := range records {
		var gap kubechanges.Gap
		if err := json.Unmarshal(record.Payload, &gap); err != nil {
			return gaps, evidenceReadFailure(evidencePayloadDecode, err)
		}
		gaps = append(gaps, gap)
	}
	return gaps, nil
}

func mergeEvidenceGaps(gaps []kubechanges.Gap, since, until time.Time) []kubechanges.Gap {
	result := []kubechanges.Gap{}
	for _, gap := range gaps {
		if gap.To.Before(since) || gap.From.After(until) {
			continue
		}
		if gap.From.Before(since) {
			gap.From = since
		}
		if gap.To.After(until) {
			gap.To = until
		}
		result = append(result, gap)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].From.Before(result[j].From) })
	merged := []kubechanges.Gap{}
	for _, gap := range result {
		if len(merged) == 0 || gap.From.After(merged[len(merged)-1].To) {
			merged = append(merged, gap)
		} else if gap.To.After(merged[len(merged)-1].To) {
			merged[len(merged)-1].To = gap.To
		}
	}
	return merged
}

// identityProofLog keeps an unreachable cluster from logging one identity
// failure per read: each class is logged at most once per interval.
var identityProofLog = &intervalLog{interval: 10 * time.Second, last: map[string]time.Time{}}

type intervalLog struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[string]time.Time
}

func (limit *intervalLog) allow(key string) bool {
	limit.mu.Lock()
	defer limit.mu.Unlock()
	now := time.Now()
	if at, seen := limit.last[key]; seen && now.Sub(at) < limit.interval {
		return false
	}
	limit.last[key] = now
	return true
}

// restoreRetryWindow is how long an unanswered restore proof stands for every
// caller before the cluster is asked again, so reads during an outage fail at
// once instead of each sending its own proof.
const restoreRetryWindow = time.Second

// restoreProvedLimit bounds how many proved stored generations one credential
// remembers.
const restoreProvedLimit = 8

// inventoryRestoreAuthority is one credential epoch's proof of stored
// inventory. A proof covers one stored generation: every kind it holds, both
// cluster-wide and in each namespace it was stored for. Stored data is served
// only for a generation this epoch proved, so neither a proof of another
// generation nor a live publication can vouch for it.
//
// The worker's proof has priority: it waits for the gate as long as its own
// budget allows and cancels a reader's proof that holds it. A reader proves
// only when the gate is free and no worker waits, so readers can never keep the
// worker's proof from running.
type inventoryRestoreAuthority struct {
	once         sync.Once
	gate         chan struct{}
	mu           sync.Mutex
	proved       []string
	unanswered   error
	unansweredAt time.Time
	// resets counts reset calls, so a proof that started before a reset cannot
	// record its result after it.
	resets uint64
	// workers counts worker proofs waiting for the gate; readerCancel stops the
	// reader proof holding it.
	workers      int
	readerCancel context.CancelFunc
	// outcome is how the latest proof of a stored generation ended, and
	// settled is closed whenever a proof ends, so readers of a scope with a
	// worker wait for its proof instead of running their own.
	outcome struct {
		revision string
		err      error
	}
	settled chan struct{}
}

// notifyLocked wakes every reader waiting for a proof to end.
func (authority *inventoryRestoreAuthority) notifyLocked() {
	if authority.settled != nil {
		close(authority.settled)
	}
	authority.settled = make(chan struct{})
}

// epoch returns the reset count a proof starting now records against.
func (authority *inventoryRestoreAuthority) epoch() uint64 {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	return authority.resets
}

// covers reports whether this epoch proved the stored generation revision.
func (authority *inventoryRestoreAuthority) covers(revision string) bool {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	return revision != "" && slices.Contains(authority.proved, revision)
}

// prove records a generation this epoch collected itself.
func (authority *inventoryRestoreAuthority) prove(revision string) {
	if authority == nil {
		return
	}
	authority.proveSince(authority.epoch(), revision)
}

// proveSince records a generation proved by a proof that started at epoch; a
// reset since then discards it. It reports whether the proof stands: false
// means a reset discarded it, and its caller must not be served as if it had
// proved anything.
func (authority *inventoryRestoreAuthority) proveSince(epoch uint64, revision string) bool {
	if authority == nil {
		return false
	}
	authority.mu.Lock()
	defer authority.mu.Unlock()
	if authority.resets != epoch {
		return false
	}
	if revision == "" {
		return true
	}
	defer authority.notifyLocked()
	authority.unanswered = nil
	if slices.Contains(authority.proved, revision) {
		return true
	}
	authority.proved = append(authority.proved, revision)
	if len(authority.proved) > restoreProvedLimit {
		authority.proved = append([]string(nil), authority.proved[len(authority.proved)-restoreProvedLimit:]...)
	}
	return true
}

// reset forgets every proof, for a denial or a different store.
func (authority *inventoryRestoreAuthority) reset() {
	if authority == nil {
		return
	}
	authority.mu.Lock()
	defer authority.mu.Unlock()
	authority.proved, authority.unanswered = nil, nil
	authority.outcome.revision, authority.outcome.err = "", nil
	authority.resets++
	authority.notifyLocked()
}

// recentUnanswered returns the last unanswered proof while it still stands.
func (authority *inventoryRestoreAuthority) recentUnanswered() error {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	if authority.unanswered != nil && time.Since(authority.unansweredAt) < restoreRetryWindow {
		return authority.unanswered
	}
	return nil
}

// settle records how a proof of revision ended: an unanswered proof stands for
// the retry window, an answered one clears it. Waiting readers wake either way.
func (authority *inventoryRestoreAuthority) settle(revision string, err error) {
	authority.mu.Lock()
	defer authority.mu.Unlock()
	defer authority.notifyLocked()
	authority.outcome.revision, authority.outcome.err = revision, err
	var unanswered restoreProofUnanswered
	if errors.As(err, &unanswered) {
		authority.unanswered, authority.unansweredAt = unanswered, time.Now()
		return
	}
	authority.unanswered = nil
}

// errWorkerPublished tells a waiting reader that the worker now holds its own
// generation, which answers the read instead of the stored one.
var errWorkerPublished = errors.New("kubernetes: worker published its own generation")

// awaitWorkerProof serves a reader of a scope whose worker restores it. It
// never sends a request: it answers with the proof the worker already made of
// this revision, or waits, within the reader's own limit, for the worker's
// proof to end or for the worker to publish its own generation.
func (authority *inventoryRestoreAuthority) awaitWorkerProof(ctx context.Context, revision string, published func() bool) error {
	for {
		if published() {
			return errWorkerPublished
		}
		authority.mu.Lock()
		if authority.settled == nil {
			authority.settled = make(chan struct{})
		}
		covered := revision != "" && slices.Contains(authority.proved, revision)
		outcome, settled := authority.outcome, authority.settled
		authority.mu.Unlock()
		if covered {
			return nil
		}
		if outcome.revision == revision && outcome.err != nil {
			return outcome.err
		}
		select {
		case <-settled:
		case <-ctx.Done():
			return restoreProofUnanswered{ErrInventoryNotReady}
		}
	}
}

// restoreProofUnanswered is a restore proof the cluster as a whole could not
// answer: the identity read failed, timed out or was throttled. It says nothing
// about the stored generation, which stays the cluster's last good inventory;
// the error reads exactly like its cause.
type restoreProofUnanswered struct{ error }

func (err restoreProofUnanswered) Unwrap() error { return err.error }

// restoreCheckPending is a read that found a stored generation whose restore
// check under the running credential has not finished: the worker has not
// proved it yet, or the read's own wait for that proof ran out. The cluster is
// warming. No stored row is served, a page answers inventory not ready without
// asking the cluster anything, and a sync report says pending, not error.
type restoreCheckPending struct{ error }

func (err restoreCheckPending) Unwrap() error { return err.error }

// restoreCheckUnfinished reports a restore check that has not finished, as
// opposed to one that ended with a verdict: a denial, a store fault or a
// cluster that failed the check keep their own error.
func restoreCheckUnfinished(err error) bool {
	var unanswered restoreProofUnanswered
	return errors.As(err, &unanswered) && unanswered.error == ErrInventoryNotReady
}

// restoreCheckOutOfTime reports a restore check that ended because its time
// or request budget ran out before the cluster answered. A cluster that
// refused the check, or a store fault, keeps its own error.
func restoreCheckOutOfTime(err error) bool {
	if err == nil || errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthorized) || isStoreFailure(err) {
		return false
	}
	return errors.Is(err, ErrOperationBudget) || errors.Is(err, context.DeadlineExceeded)
}

// restoreCheckTimedOut is a restore check that spent its time or budget
// before the cluster answered: a cluster fault. A read answers it as the
// cluster not responding (ErrClusterUnavailable), to be asked again shortly;
// the sync report names the fault that spent the budget, from cause.
type restoreCheckTimedOut struct{ cause error }

func (err restoreCheckTimedOut) Error() string {
	return "kubernetes: the cluster did not answer the restore check in time: " + err.cause.Error()
}

func (err restoreCheckTimedOut) Unwrap() error { return ErrClusterUnavailable }

// restoreCheckTimeoutCause returns the fault that spent a timed-out restore
// check's budget, or nil for any other error.
func restoreCheckTimeoutCause(err error) error {
	var timedOut restoreCheckTimedOut
	if errors.As(err, &timedOut) {
		return timedOut.cause
	}
	return nil
}

// RestoreCheckRetryAfter returns how soon a read answered because a restore
// check ran out of time should be asked again, or zero for any other error.
func RestoreCheckRetryAfter(err error) time.Duration {
	if restoreCheckTimeoutCause(err) != nil {
		return restoreCheckRetryAfter
	}
	return 0
}

// isRestoreCheckPending reports a read answered as warming because its
// stored generation's restore check has not finished.
func isRestoreCheckPending(err error) bool {
	var pending restoreCheckPending
	return errors.As(err, &pending)
}

// identityProofFailure classifies a failed identity read. When the cluster
// could not answer it, the cluster is unreachable as a whole: collecting it
// again would publish failures over the stored generation, and after a restart
// that loses the last good inventory and the listing history compares with. Any
// other failure, and every failure after the identity was answered, makes the
// stored generation unusable, so the worker collects the cluster again and a
// kind that keeps failing is reported with that kind's own error.
func identityProofFailure(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrClusterUnavailable) || errors.Is(err, ErrCredentialUnavailable) || errors.Is(err, ErrInvalidArguments) || errors.Is(err, ErrInventoryNotReady) || countsAgainstCredential(err) {
		return inventoryPayloadError{err}
	}
	// The identity read is the proof's first request, so an exhausted operation
	// budget here means its time ran out before the cluster answered.
	switch errorClass(err) {
	case "unavailable", "timeout", "throttled", "budget_exhausted", classInternalError:
		return restoreProofUnanswered{err}
	}
	return inventoryPayloadError{err}
}

// Restoring a durable payload cannot turn a locally readable but revoked static
// credential into permission to replay its old protected inventory. A live
// capture establishes its own authority; cold restores prove it independently.
func (service *Service) authorizeInventoryRestore(ctx context.Context, generation inventoryGeneration) error {
	return service.authorizeRestore(ctx, generation, restoreByWorker)
}

// restoreCaller says who asks for a stored generation and so how it may prove
// it.
type restoreCaller int

const (
	// restoreByWorker proves with priority over readers.
	restoreByWorker restoreCaller = iota
	// restoreByReader proves only when the gate is free and no worker waits,
	// within the reader's own limit.
	restoreByReader
	// restoreByCoveredOnly never proves: a scope whose worker runs is restored
	// by that worker, and its readers are served only what it proved.
	restoreByCoveredOnly
)

func (service *Service) authorizeRestore(ctx context.Context, generation inventoryGeneration, caller restoreCaller) error {
	if len(generation.View.Kinds) == 0 {
		return nil
	}
	if service.evidenceStore() == nil {
		if generationHoldsRecords(generation) && service.provesOnceCaptureStarts() {
			// The store can prove this generation, but capture has not
			// started, so nothing has proved it yet: its records are not
			// served until it is. A generation without records serves only
			// kind states, which hold nothing to withhold.
			return restoreProofUnanswered{ErrInventoryNotReady}
		}
		return nil
	}
	authority := service.inventoryRestore
	if authority == nil {
		return ErrClusterUnavailable
	}
	if caller == restoreByCoveredOnly {
		return authority.awaitWorkerProof(ctx, generation.Revision, func() bool { return false })
	}
	if authority.covers(generation.Revision) {
		return nil
	}
	// The worker's backoff already spaces its proofs; the window holds back
	// readers only.
	if caller == restoreByReader {
		if unanswered := authority.recentUnanswered(); unanswered != nil {
			return unanswered
		}
	}
	notProved := restoreProofUnanswered{ErrInventoryNotReady}
	authority.once.Do(func() { authority.gate = make(chan struct{}, 1); authority.gate <- struct{}{} })
	proofCtx := ctx
	if caller == restoreByWorker {
		authority.mu.Lock()
		authority.workers++
		if authority.readerCancel != nil {
			authority.readerCancel()
		}
		authority.mu.Unlock()
		select {
		case <-ctx.Done():
			authority.mu.Lock()
			authority.workers--
			authority.mu.Unlock()
			return ctx.Err()
		case <-authority.gate:
		}
		authority.mu.Lock()
		authority.workers--
		authority.mu.Unlock()
	} else {
		select {
		case <-authority.gate:
		default:
			return notProved
		}
		authority.mu.Lock()
		if authority.workers > 0 {
			authority.mu.Unlock()
			authority.gate <- struct{}{}
			return notProved
		}
		var cancel context.CancelFunc
		proofCtx, cancel = context.WithCancel(ctx)
		authority.readerCancel = cancel
		authority.mu.Unlock()
		defer func() {
			authority.mu.Lock()
			authority.readerCancel = nil
			authority.mu.Unlock()
			cancel()
		}()
	}
	defer func() { authority.gate <- struct{}{} }()
	if authority.covers(generation.Revision) {
		return nil
	}
	if caller == restoreByReader {
		if unanswered := authority.recentUnanswered(); unanswered != nil {
			return unanswered
		}
	}
	epoch := authority.epoch()
	err := service.proveStoredGeneration(proofCtx, generation)
	if err != nil && caller == restoreByReader && proofCtx.Err() != nil {
		if ctx.Err() == nil {
			// A worker took over the gate; its proof decides.
			return notProved
		}
		// The reader's own limit ran out before the cluster answered: that is
		// an unanswered proof, which also holds back further reader proofs.
		err = restoreProofUnanswered{err}
	}
	authority.settle(generation.Revision, err)
	if err == nil && !authority.proveSince(epoch, generation.Revision) {
		// A reset during the proof discarded it: the credential or store it
		// proved may no longer hold, so the caller fails closed as if unproved.
		return notProved
	}
	return err
}

// issueAuthorizationKind is the kind whose read authority a saved occurrence
// of issue is shown under: the events or pods the rule reads, else the kind of
// the issue's root.
func issueAuthorizationKind(issue Issue) string {
	switch {
	case strings.HasPrefix(issue.Rule, "event."):
		return "Event"
	case strings.HasPrefix(issue.Rule, "pod."):
		return "Pod"
	}
	return issue.Root.Kind
}

// readsKind reports whether the connector lists kind, and so can ever prove
// the authority its saved history is shown under. A root of any other kind, a
// custom resource that owns a Job for example, is only ever seen through what
// it owns.
func readsKind(kind string) bool {
	_, read := indexedResourceIDs[kind]
	return read
}

// errStoredGenerationUnbound reports a stored generation that carries no
// cluster identity, as one collected by an identity that may read only inside
// namespaces does. It can never be proved, so it is never restored: the
// cluster is collected again, and readers wait for that instead of being told
// the cluster is unreachable.
var errStoredGenerationUnbound = errors.Join(errors.New("kubernetes: stored inventory carries no cluster identity"), ErrInventoryNotReady)

// proveStoredGeneration proves that this credential may read everything one
// stored generation holds: the physical cluster identity, every kind it stored
// cluster-wide, and every kind it stored only for a namespace, in that
// namespace.
func (service *Service) proveStoredGeneration(ctx context.Context, generation inventoryGeneration) error {
	checks, err := storedGenerationChecks(generation)
	if err != nil {
		return err
	}
	bound, cancelIdentity := service.credentialContext(ctx)
	defer cancelIdentity()
	proofTime := 10 * time.Second
	if service.restoreProofTime > 0 {
		proofTime = service.restoreProofTime
	}
	// The identity and base proof take their own budget of requests; each
	// stored kind takes one more, so a cluster with many optional APIs is
	// never refused for holding them.
	proofCtx, cancel := withOperationBudget(bound, proofTime, restoreProofBaseRequests+len(checks), defaultOperationBytes, defaultOperationItems)
	defer cancel()
	scope, err := service.authorizeEvidence(proofCtx, "")
	if err != nil {
		// Restore callers retain their existing provider-error contract; the
		// history-query wrapper is only needed on the historical read surface.
		var read *evidenceReadError
		if errors.As(err, &read) {
			if read.stage == evidenceIdentityProof {
				return identityProofFailure(read.cause)
			}
			err = read.cause
		}
		return inventoryPayloadError{err}
	}
	expected := generation.EvidenceScope.ClusterUID
	if expected == "" {
		for _, record := range generation.View.Records {
			if record.Kind == "Namespace" && record.Name == "kube-system" {
				expected = record.UID
				break
			}
		}
	}
	if expected == "" {
		return inventoryPayloadError{errStoredGenerationUnbound}
	}
	if expected != scope.ClusterUID {
		return inventoryPayloadError{ErrClusterUnavailable}
	}
	if err = service.proveStoredKinds(proofCtx, checks); err != nil {
		return inventoryPayloadError{err}
	}
	return nil
}

// restoreProofBaseRequests is the request budget of a restore check's
// identity and base proof, before the kinds the generation holds.
const restoreProofBaseRequests = 32

// restoreProofParallel is how many kinds a restore check proves at once. A
// cluster with many optional APIs is proved in a few round trips instead of
// one per kind, while a check never opens more reads than a list cycle does.
const restoreProofParallel = 8

// storedKindCheck is one read a restore check makes: a kind or resource, in a
// namespace or cluster-wide when namespace is empty.
type storedKindCheck struct{ namespace, id string }

// storedGenerationChecks lists, in a fixed order, every read that proves this
// credential may read what one stored generation holds: every kind it stored
// cluster-wide, every optional resource, and every kind it stored only for a
// namespace, in that namespace. A kind proved cluster-wide covers every
// namespace.
func storedGenerationChecks(generation inventoryGeneration) ([]storedKindCheck, error) {
	held := map[string]bool{}
	for _, record := range generation.View.Records {
		held[record.Kind] = true
	}
	checks := []storedKindCheck{}
	checked := map[string]bool{}
	add := func(namespace, id string) {
		if namespace == "" {
			if checked[id] {
				return
			}
			checked[id] = true
		}
		checks = append(checks, storedKindCheck{namespace: namespace, id: id})
	}
	kinds := make([]string, 0, len(generation.View.Kinds))
	for kind := range generation.View.Kinds {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		state := generation.View.Kinds[kind]
		// A kind denied cluster-wide holds no cluster-wide records to prove; one
		// that still holds some is proved like any other.
		if state.Absent || (state.Error == "forbidden" || state.Error == "unauthorized") && !held[kind] {
			continue
		}
		id := indexedResourceIDs[kind]
		if id == "" {
			return nil, inventoryPayloadError{ErrInvalidArguments}
		}
		add("", id)
	}
	resources := make([]string, 0, len(generation.Resources))
	for id := range generation.Resources {
		resources = append(resources, id)
	}
	sort.Strings(resources)
	for _, id := range resources {
		add("", id)
	}
	// Records stored only for a namespace were listed with a namespace grant,
	// which a cluster-wide proof of another kind says nothing about.
	namespaces := make([]string, 0, len(generation.Namespaces))
	for namespace := range generation.Namespaces {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	for _, namespace := range namespaces {
		kinds := map[string]bool{}
		for _, record := range generation.Namespaces[namespace].Records {
			kinds[record.Kind] = true
		}
		names := make([]string, 0, len(kinds))
		for kind := range kinds {
			names = append(names, kind)
		}
		sort.Strings(names)
		for _, kind := range names {
			id := indexedResourceIDs[kind]
			if id == "" {
				return nil, inventoryPayloadError{ErrInvalidArguments}
			}
			if !checked[id] {
				add(namespace, id)
			}
		}
	}
	return checks, nil
}

// proveStoredKinds makes every check, restoreProofParallel at a time. Once a
// check fails no further check starts. A rejected credential stops the reads
// still running too, since no answer outranks it; any other failure lets them
// finish, so a denial read side by side with a transient error is never lost
// to the timing of the two. The answer is the strongest failure (rejected
// credential, then forbidden, then any other, each by the checks' order),
// and a cancellation only when nothing else failed. The answer is nil only
// when every check was read and passed: checks left unread because the
// context ended make the answer the context's error, never a proof.
func (service *Service) proveStoredKinds(ctx context.Context, checks []storedKindCheck) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failures := make([]error, len(checks))
	next := atomic.Int64{}
	var passed atomic.Int64
	var failed atomic.Bool
	var workers sync.WaitGroup
	for worker := 0; worker < min(restoreProofParallel, len(checks)); worker++ {
		workers.Add(1)
		safego.Go("kubernetes access check", func() {
			defer workers.Done()
			for {
				if failed.Load() || ctx.Err() != nil {
					return
				}
				position := int(next.Add(1) - 1)
				if position >= len(checks) {
					return
				}
				check := checks[position]
				if err := safego.Call("kubernetes access check", func() error {
					return service.authorizeEvidenceKind(ctx, check.namespace, check.id)
				}); err != nil {
					failures[position] = err
					failed.Store(true)
					if errors.Is(err, ErrUnauthorized) {
						cancel()
					}
					return
				}
				passed.Add(1)
			}
		})
	}
	workers.Wait()
	// A read stopped because another failed carries only the cancellation;
	// the failure that stopped it is the answer.
	var answer, stopped error
	for _, err := range failures {
		if err == nil {
			continue
		}
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			if stopped == nil {
				stopped = err
			}
			continue
		}
		answer = mergeEvidenceProofError(answer, err)
	}
	if answer != nil {
		return answer
	}
	if stopped != nil {
		return stopped
	}
	if int(passed.Load()) != len(checks) {
		// Some checks never ran: the context ended before a worker took them.
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	return nil
}

// provesOnceCaptureStarts reports a registry-served cluster whose store proves
// stored generations but whose proof is not enabled yet, because the registry
// has not started capture and no worker runs for the scope. The process starts
// capture before it registers any route or tool, so no request reaches this
// window today; the check keeps it closed if that order ever changes. A scope
// with a running worker is answered by that worker's own proof or publication.
func (service *Service) provesOnceCaptureStarts() bool {
	if service == nil || service.changes == nil || !service.registered {
		return false
	}
	service.changes.mu.Lock()
	enabled := service.changes.evidenceEnabled
	cache := service.changes.inventories[service.indexScope()]
	service.changes.mu.Unlock()
	if enabled || cache != nil && cache.started {
		return false
	}
	store, ok := service.usageProvider().(storage.EvidenceStore)
	return ok && store.EvidencePolicy().Mode != "unsupported"
}

// generationHoldsRecords reports whether a generation holds any object records,
// cluster-wide or read inside a namespace.
func generationHoldsRecords(generation inventoryGeneration) bool {
	if len(generation.View.Records) > 0 || len(generation.Resources) > 0 {
		return true
	}
	for _, snapshot := range generation.Namespaces {
		if len(snapshot.Records) > 0 {
			return true
		}
	}
	return false
}

// timelineStoreCounts is the store's count of a timeline window by item type.
func timelineStoreCounts(counts map[string]int) map[string]int {
	return map[string]int{"change": counts["change"], "crash": counts["crash"], "break": counts["issue_opened"] + counts["issue_resolved"]}
}

// timelineVerifyLimit is the page size of the walk that verifies a timeline
// window's count past its first page.
const timelineVerifyLimit = 500

// verifyTimelineCount reads the rest of a timeline window after its first
// page, as far as the store counted it, and counts the rows the list can show
// by type and the rows it hides. verified is false when the walk could not
// read every counted row: a read failed, or the store's count is a lower
// bound with rows hidden among those it covers.
func (service *Service) verifyTimelineCount(ctx context.Context, query storage.EvidenceQuery, first storage.EvidencePage, shown map[string]int, hidden int) (map[string]int, int, bool) {
	visible := map[string]int{}
	for kind, count := range shown {
		visible[kind] = count
	}
	read := len(first.Items)
	limit := 0
	for _, count := range first.Counts {
		limit += count
	}
	query.Limit = timelineVerifyLimit
	for cursor := first.Next; cursor != "" && read < limit; {
		query.Cursor = cursor
		page, err := service.queryEvidence(ctx, query)
		if err != nil {
			return nil, 0, false
		}
		for _, record := range page.Items {
			switch record.Type {
			case "change", "crash":
				visible[record.Type]++
			case "issue_opened", "issue_resolved":
				visible["break"]++
			case "coverage_gap":
				hidden++
			}
		}
		read += len(page.Items)
		if len(page.Items) == 0 && page.Next == cursor {
			return nil, 0, false
		}
		cursor = page.Next
	}
	return visible, hidden, read >= limit && (!first.CountCapped || hidden == 0)
}
