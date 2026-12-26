package kubernetes

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// Tracing backend kinds a detection can report.
const (
	TraceKindTempo         = "tempo"
	TraceKindJaeger        = "jaeger"
	TraceKindZipkin        = "zipkin"
	TraceKindSigNoz        = "signoz"
	TraceKindOTelCollector = "otel-collector"
)

// Detection states.
const (
	// TraceDetectionStoreFound: at least one trace store (a backend that
	// answers trace queries) runs in the cluster.
	TraceDetectionStoreFound = "store_found"
	// TraceDetectionCollectorOnly: only collectors were found. A collector
	// forwards spans somewhere else and answers no trace query.
	TraceDetectionCollectorOnly = "collector_only"
	// TraceDetectionNone: every kind was read in full and nothing matched.
	TraceDetectionNone = "none"
	// TraceDetectionCannotCheck: a kind could not be read, so a backend may
	// exist where the detection could not look. Reason says why.
	TraceDetectionCannotCheck = "cannot_check"
)

// Reasons a detection could not check.
const (
	TraceCheckPermission  = "permission"
	TraceCheckUnavailable = "unavailable"
)

// TraceDetectionKinds are the object kinds the detection reads. Each is
// listed with the list verb the documented reader role grants.
var TraceDetectionKinds = []string{"DaemonSet", "Deployment", "Service", "StatefulSet"}

// TraceBackendMatch is one object that looks like a tracing backend.
type TraceBackendMatch struct {
	// Kind is one of the TraceKind constants.
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	// ObjectKind and Object name the matched object (for example Service
	// and tracing-tempo).
	ObjectKind string `json:"object_kind"`
	Object     string `json:"object"`
	// MatchedOn says which label or the object name matched, so a reader
	// can tell why the object was taken for a backend.
	MatchedOn string `json:"matched_on"`
	// Store is true for a backend that answers trace queries, false for a
	// collector.
	Store bool `json:"store"`
}

// TraceDetection is the result of looking for tracing backends in one
// cluster's inventory.
type TraceDetection struct {
	// State is one of the TraceDetection constants.
	State string `json:"state"`
	// Reason is set when State is cannot_check: permission or unavailable.
	Reason string `json:"reason,omitempty"`
	// TraceStoreFound is true only when a trace store matched; a collector
	// alone leaves it false.
	TraceStoreFound bool `json:"trace_store_found"`
	// Matches lists every matched object, stores first, then by namespace,
	// kind, object kind and name.
	Matches []TraceBackendMatch `json:"matches"`
	// Checked lists the object kinds read and SearchedFor the backend kinds
	// looked for, so a miss says what was checked.
	Checked     []string `json:"checked"`
	SearchedFor []string `json:"searched_for"`
	// Unreadable lists the object kinds that could not be read, each as
	// "<Kind>: <class>".
	Unreadable []string `json:"unreadable,omitempty"`
}

// Preferred returns the match a single-line summary shows: the first store,
// otherwise the first collector, otherwise nil.
func (detection TraceDetection) Preferred() *TraceBackendMatch {
	if len(detection.Matches) == 0 {
		return nil
	}
	match := detection.Matches[0]
	return &match
}

type traceSignature struct {
	kind  string
	store bool
}

// traceProducts maps a chart or product name to a backend kind. Values are
// compared with the app.kubernetes.io/name label, the chart name in the
// helm.sh/chart label, and the object name.
var traceProducts = map[string]traceSignature{
	"tempo":                   {TraceKindTempo, true},
	"tempo-distributed":       {TraceKindTempo, true},
	"tempo-query-frontend":    {TraceKindTempo, true},
	"grafana-tempo":           {TraceKindTempo, true},
	"jaeger":                  {TraceKindJaeger, true},
	"jaeger-query":            {TraceKindJaeger, true},
	"jaeger-all-in-one":       {TraceKindJaeger, true},
	"jaeger-collector":        {TraceKindJaeger, true},
	"zipkin":                  {TraceKindZipkin, true},
	"signoz":                  {TraceKindSigNoz, true},
	"opentelemetry-collector": {TraceKindOTelCollector, false},
	"otel-collector":          {TraceKindOTelCollector, false},
	"otelcol":                 {TraceKindOTelCollector, false},
}

// traceComponents maps app.kubernetes.io/component values that name a
// collector deployment mode. They survive a chart's name and fullname
// overrides.
var traceComponents = map[string]traceSignature{
	"standalone-collector":    {TraceKindOTelCollector, false},
	"agent-collector":         {TraceKindOTelCollector, false},
	"statefulset-collector":   {TraceKindOTelCollector, false},
	"otel-collector":          {TraceKindOTelCollector, false},
	"opentelemetry-collector": {TraceKindOTelCollector, false},
}

// Read states of one inventory kind, as KindReadState.State reports them.
const (
	// KindReadRead: the kind was listed cluster-wide in full.
	KindReadRead = "read"
	// KindReadDenied: the identity may not list the kind (forbidden or
	// unauthorized), and no namespace read stands in for it.
	KindReadDenied = "denied"
	// KindReadPartial: the identity lists the kind only inside the
	// namespaces it is bound to, and every one of those reads succeeded.
	// Objects in other namespaces were not seen.
	KindReadPartial = "partial"
	// KindReadFailed: the kind was not read in full for a reason other than
	// a denial: a listing that failed, was cut short, has not completed, or
	// was never attempted, or a namespace read that failed.
	KindReadFailed = "failed"
	// KindReadNotServed: the cluster does not serve the kind, so there is
	// nothing to read and nothing was missed.
	KindReadNotServed = "not_served"
)

// Classes KindReadState.Class carries for a kind that has no listing of its
// own to name.
const (
	// KindReadNotListed: the kind has never been listed.
	KindReadNotListed = "not_listed"
	// KindReadIncomplete: the kind was listed but the listing is partial or
	// has not completed.
	KindReadIncomplete = "incomplete"
)

// KindReadState is the read state of one kind in an inventory.
type KindReadState struct {
	// State is one of the KindRead state constants.
	State string `json:"state"`
	// Class names why a denied or failed kind was not read: the inventory's
	// failure class (forbidden, timeout, record_limit, ...), not_listed or
	// incomplete. A partial kind carries none.
	Class string `json:"class,omitempty"`
	// Namespace names the namespace whose read failed when a kind read only
	// inside namespaces failed in one of them.
	Namespace string `json:"namespace,omitempty"`
}

// TraceKindReadStates returns the read state of each kind DetectTraceBackends
// reads (TraceDetectionKinds), taken from an inventory snapshot or view.
// Every kind in TraceDetectionKinds has an entry.
//
// It works on both cluster-wide and namespace-scoped inventories. A
// namespace-scoped inventory records a kind read only inside namespaces with
// the namespace_scope class in the view: that kind is partial when every
// namespace read succeeded and failed when one did not. A kind missing from
// snapshot.Kinds was never listed and is failed. The function is pure.
func TraceKindReadStates(snapshot kubeindex.Snapshot) map[string]KindReadState {
	states := make(map[string]KindReadState, len(TraceDetectionKinds))
	for _, kind := range TraceDetectionKinds {
		status, ok := snapshot.Kinds[kind]
		states[kind] = kindReadState(status, ok)
	}
	return states
}

// InventoryTraceKindReadStates returns TraceKindReadStates for a stored
// inventory read, decoding the read's header the way this process's reader
// does. The header always carries the view's kind states, so a read of only
// the rows changed since an earlier one answers too. A header that does not
// decode returns an error, and the caller keeps what it held.
func InventoryTraceKindReadStates(read storage.KubernetesInventoryRead) (map[string]KindReadState, error) {
	if len(read.Head.Header) == 0 {
		return nil, fmt.Errorf("%w: stored inventory has no header", ErrIncompleteInventory)
	}
	var generation inventoryGeneration
	if err := json.Unmarshal(read.Head.Header, &generation); err != nil {
		return nil, inventoryPayloadError{err}
	}
	return TraceKindReadStates(generation.View), nil
}

// kindReadState classifies one kind's status. ok is false for a kind the
// inventory has no status for.
func kindReadState(state kubeindex.KindStatus, ok bool) KindReadState {
	if !ok {
		return KindReadState{State: KindReadFailed, Class: KindReadNotListed}
	}
	if state.Absent {
		return KindReadState{State: KindReadNotServed}
	}
	switch state.Error {
	case "forbidden", "unauthorized":
		return KindReadState{State: KindReadDenied, Class: state.Error}
	case "namespace_scope":
		if state.ScopeError != "" {
			return KindReadState{State: KindReadFailed, Class: state.ScopeError, Namespace: state.ScopeNamespace}
		}
		return KindReadState{State: KindReadPartial}
	case "":
	default:
		return KindReadState{State: KindReadFailed, Class: state.Error}
	}
	if state.ObservedAt.IsZero() {
		return KindReadState{State: KindReadFailed, Class: KindReadNotListed}
	}
	if state.State != "ready" || state.Partial {
		return KindReadState{State: KindReadFailed, Class: KindReadIncomplete}
	}
	return KindReadState{State: KindReadRead}
}

// DetectTraceBackends looks for tracing backends in an inventory snapshot.
// It reads the Service, Deployment, StatefulSet and DaemonSet records and
// the read state of those kinds from TraceKindReadStates. A kind that is
// denied, partial, failed or never listed makes the result cannot_check
// unless a trace store was found anyway: a failed read is never reported as
// none found.
//
// An object matches on, in order, its app.kubernetes.io/name label, the
// chart name in its helm.sh/chart label, its app.kubernetes.io/component
// label, then its name (equal to a product name, or ending in -<name>).
// Every matched object is returned. The function is pure and deterministic.
func DetectTraceBackends(snapshot kubeindex.Snapshot) TraceDetection {
	return DetectTraceBackendsIn(snapshot.Records, TraceKindReadStates(snapshot))
}

// DetectTraceBackendsIn is DetectTraceBackends for a caller that holds the
// records and the kind read states apart, such as a reader of the stored
// inventory that takes states from InventoryTraceKindReadStates. A kind with
// no entry in states counts as never listed.
func DetectTraceBackendsIn(records []kubeindex.Record, states map[string]KindReadState) TraceDetection {
	result := TraceDetection{Matches: []TraceBackendMatch{}, Checked: append([]string(nil), TraceDetectionKinds...), SearchedFor: []string{TraceKindTempo, TraceKindJaeger, TraceKindZipkin, TraceKindSigNoz, TraceKindOTelCollector}}
	wanted := map[string]bool{}
	for _, kind := range TraceDetectionKinds {
		wanted[kind] = true
	}
	for _, record := range records {
		if !wanted[record.Kind] {
			continue
		}
		if match, ok := matchTraceBackend(record); ok {
			result.Matches = append(result.Matches, match)
			result.TraceStoreFound = result.TraceStoreFound || match.Store
		}
	}
	sort.Slice(result.Matches, func(left, right int) bool {
		a, b := result.Matches[left], result.Matches[right]
		if a.Store != b.Store {
			return a.Store
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.ObjectKind != b.ObjectKind {
			return a.ObjectKind < b.ObjectKind
		}
		return a.Object < b.Object
	})
	permission, unavailable := false, false
	for _, kind := range TraceDetectionKinds {
		state, ok := states[kind]
		if !ok {
			state = kindReadState(kubeindex.KindStatus{}, false)
		}
		class := traceCheckReason(state)
		if class == "" {
			continue
		}
		result.Unreadable = append(result.Unreadable, kind+": "+class)
		if class == TraceCheckPermission {
			permission = true
		} else {
			unavailable = true
		}
	}
	switch {
	case result.TraceStoreFound:
		result.State = TraceDetectionStoreFound
	case unavailable:
		result.State, result.Reason = TraceDetectionCannotCheck, TraceCheckUnavailable
	case permission:
		result.State, result.Reason = TraceDetectionCannotCheck, TraceCheckPermission
	case len(result.Matches) > 0:
		result.State = TraceDetectionCollectorOnly
	default:
		result.State = TraceDetectionNone
	}
	return result
}

// traceCheckReason returns "" for a kind read in full or not served,
// permission for a kind the identity may not list everywhere (denied, or
// read only inside namespaces), and unavailable for any other state.
func traceCheckReason(state KindReadState) string {
	switch state.State {
	case KindReadRead, KindReadNotServed:
		return ""
	case KindReadDenied, KindReadPartial:
		return TraceCheckPermission
	default:
		return TraceCheckUnavailable
	}
}

func matchTraceBackend(record kubeindex.Record) (TraceBackendMatch, bool) {
	match := TraceBackendMatch{Namespace: record.Namespace, ObjectKind: record.Kind, Object: record.Name}
	pick := func(signature traceSignature, on string) (TraceBackendMatch, bool) {
		match.Kind, match.Store, match.MatchedOn = signature.kind, signature.store, on
		return match, true
	}
	if signature, ok := traceProducts[strings.ToLower(record.Labels["app.kubernetes.io/name"])]; ok {
		return pick(signature, "label app.kubernetes.io/name")
	}
	if chart := helmChartName(record.Labels["helm.sh/chart"]); chart != "" {
		if signature, ok := traceProducts[chart]; ok {
			return pick(signature, "label helm.sh/chart")
		}
	}
	if signature, ok := traceComponents[strings.ToLower(record.Labels["app.kubernetes.io/component"])]; ok {
		return pick(signature, "label app.kubernetes.io/component")
	}
	name := strings.ToLower(record.Name)
	if signature, ok := traceProducts[name]; ok {
		return pick(signature, "name")
	}
	// The longest product name that ends the object name wins, so
	// release-otel-collector is a collector, not a match on a shorter name.
	best := ""
	for product := range traceProducts {
		if strings.HasSuffix(name, "-"+product) && len(product) > len(best) {
			best = product
		}
	}
	if best != "" {
		return pick(traceProducts[best], "name")
	}
	return TraceBackendMatch{}, false
}

// helmChartName returns the chart name of a helm.sh/chart label value
// (<chart>-<version>), or "" when the value has no version suffix.
func helmChartName(value string) string {
	value = strings.ToLower(value)
	cut := strings.LastIndex(value, "-")
	if cut <= 0 || cut == len(value)-1 {
		return ""
	}
	version := strings.TrimPrefix(value[cut+1:], "v")
	if version == "" || version[0] < '0' || version[0] > '9' {
		return ""
	}
	return value[:cut]
}

// LinkedTraceSourceAnswer is the result of one test query against a trace
// data source linked to the cluster.
type LinkedTraceSourceAnswer struct {
	Source string `json:"source"`
	// Answered is true when the source returned a valid trace query answer.
	Answered bool `json:"answered"`
	// Class names why it did not answer (for example unauthorized or
	// timeout). It never carries error text.
	Class string `json:"class,omitempty"`
}

// Traces toggle states.
const (
	TraceToggleEnabled  = "enabled"
	TraceToggleDisabled = "disabled"
)

// Traces toggle reasons.
const (
	TraceToggleLinkedSourceAnswers = "linked_source_answers"
	TraceToggleStoreFound          = "trace_store_found"
	TraceToggleCollectorOnly       = "collector_only"
	TraceToggleNoBackend           = "no_backend"
	TraceToggleCannotCheck         = "cannot_check"
)

// TraceToggleGate says whether the traces learning toggle may be turned on.
type TraceToggleGate struct {
	// State is enabled or disabled.
	State string `json:"state"`
	// Reason is one of the TraceToggle reason constants.
	Reason string `json:"reason"`
	// Message is the sentence the UI and the learning status show.
	Message string `json:"message"`
	// LinkedSource is the linked trace data source the toggle names: the
	// first that did not answer its test query, otherwise the first. Null
	// when no source is linked or no answer is recorded.
	LinkedSource *TraceLinkedSource `json:"linked_source"`
}

// TraceLinkedSource is one linked trace data source and its last test
// answer. Class is the cause class when it did not answer and empty when it
// did; it never carries error text, an address or a credential.
type TraceLinkedSource struct {
	Name     string `json:"name"`
	Answered bool   `json:"answered"`
	Class    string `json:"class"`
}

// TraceClassOther stands for a cause class that does not look like one: it
// is too long or holds characters a class never has, so it may be error
// text.
const TraceClassOther = "other"

// maxTraceClassLen bounds a cause class shown as is.
const maxTraceClassLen = 32

// traceLinkedSource picks the source the toggle names from the recorded
// answers: the first that did not answer, otherwise the first. It returns
// nil for no answers.
func traceLinkedSource(linked []LinkedTraceSourceAnswer) *TraceLinkedSource {
	if len(linked) == 0 {
		return nil
	}
	pick := linked[0]
	for _, answer := range linked {
		if !answer.Answered {
			pick = answer
			break
		}
	}
	out := &TraceLinkedSource{Name: pick.Source, Answered: pick.Answered}
	if !pick.Answered {
		out.Class = safeTraceClass(pick.Class)
	}
	return out
}

// safeTraceClass returns class when it reads as a cause class: lower-case
// letters, digits, spaces, hyphens and underscores, at most
// maxTraceClassLen bytes. Anything else, such as a URL or an error message,
// becomes TraceClassOther; an empty class stays empty.
func safeTraceClass(class string) string {
	if class == "" {
		return ""
	}
	if len(class) > maxTraceClassLen {
		return TraceClassOther
	}
	for _, r := range class {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != ' ' && r != '-' && r != '_' {
			return TraceClassOther
		}
	}
	return class
}

// Enabled reports whether the gate allows the traces toggle.
func (gate TraceToggleGate) Enabled() bool { return gate.State == TraceToggleEnabled }

// TraceToggle decides the traces learning toggle. It is enabled when a
// trace store is detected in the cluster, or when a linked trace data
// source answered a test query. linked is optional: nil means no linked
// source was tested. LinkedSource names the source the UI shows next to
// the toggle. A collector alone, a detection that could not check,
// and no backend at all leave the toggle disabled with the reason.
func TraceToggle(detection TraceDetection, linked []LinkedTraceSourceAnswer) TraceToggleGate {
	gate := traceToggle(detection, linked)
	gate.LinkedSource = traceLinkedSource(linked)
	return gate
}

func traceToggle(detection TraceDetection, linked []LinkedTraceSourceAnswer) TraceToggleGate {
	for _, answer := range linked {
		if answer.Answered {
			return TraceToggleGate{State: TraceToggleEnabled, Reason: TraceToggleLinkedSourceAnswers, Message: fmt.Sprintf("The linked trace source %s is answering.", answer.Source)}
		}
	}
	switch detection.State {
	case TraceDetectionStoreFound:
		match := detection.Preferred()
		return TraceToggleGate{State: TraceToggleEnabled, Reason: TraceToggleStoreFound, Message: fmt.Sprintf("Found %s in namespace %s.", match.Kind, match.Namespace)}
	case TraceDetectionCollectorOnly:
		return TraceToggleGate{State: TraceToggleDisabled, Reason: TraceToggleCollectorOnly, Message: "Traces are collected here, but not stored in this cluster. Link the place they go to as a trace data source."}
	case TraceDetectionCannotCheck:
		message := "Versus could not look for a tracing backend. Check the cluster connection, or link a trace data source."
		if detection.Reason == TraceCheckPermission {
			message = "Versus is not allowed to look for a tracing backend. Check its Kubernetes role, or link a trace data source."
		}
		return TraceToggleGate{State: TraceToggleDisabled, Reason: TraceToggleCannotCheck, Message: message}
	default:
		return TraceToggleGate{State: TraceToggleDisabled, Reason: TraceToggleNoBackend, Message: "No tracing backend was found in this cluster. Link one as a trace data source."}
	}
}
