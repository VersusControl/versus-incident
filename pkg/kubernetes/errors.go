package kubernetes

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var ErrClusterRequired = errors.New("kubernetes: cluster is required")
var ErrClusterNotFound = errors.New("kubernetes: cluster not found")
var ErrClusterUnavailable = errors.New("kubernetes: cluster unavailable")

// ErrInventoryNotReady reports that a read needs an inventory kind that is not
// yet fresh and complete. It is a retryable state of Versus itself, not a
// permission problem: reporting it as cluster_permission_denied sends an
// operator to change RBAC that was never the cause.
var ErrInventoryNotReady = errors.New("kubernetes: inventory not ready")

// ErrRequestTooLarge reports a request this server refuses to parse because it
// exceeds the surface's own bound. The answer is explicit and bounded, so an
// oversized request can never disappear into an intermediary's header limit.
var ErrRequestTooLarge = errors.New("kubernetes: request too large")

// ErrConnectorNotConfigured reports that this deployment has no Kubernetes
// connector at all. It is one half of a pair: the other half is
// ErrConnectorCredentialUnresolved, and answering one with the other is how a
// surface renders a setup card over a cluster that published data yesterday.
var ErrConnectorNotConfigured = errors.New("kubernetes: connector not configured")

// ErrConnectorCredentialUnresolved reports a connector that is configured but
// whose credential cannot be resolved right now — the cluster is known, its
// published data is still on disk, and only the identity that reads it is gone.
// Its cause stays attached for classification and never renders: the message a
// caller sees names no identity, path, or endpoint.
var ErrConnectorCredentialUnresolved = errors.New("kubernetes: connector credential cannot be resolved")

// connectorSetupError is a connector configuration fault found while the
// connector is built. Its text is a fixed sentence written in this package; it
// never carries a credential, a token, a file path or file contents, so it is
// safe to show to an operator together with the action that fixes it.
type connectorSetupError struct {
	text, action string
	// setting is the key to change. Only the server log names it.
	setting string
}

func (err *connectorSetupError) Error() string {
	return "kubernetes: " + err.text + " (check " + err.setting + ")"
}

// setupError returns a connector configuration fault with the action that
// fixes it.
func setupError(text, action, setting string) error {
	return &connectorSetupError{text: text, action: action, setting: setting}
}

// NewSetupError returns a connector configuration fault for a caller that
// builds the connector. The text and action must be fixed sentences: they are
// shown to operators as written. The setting is for the server log.
func NewSetupError(text, action, setting string) error { return setupError(text, action, setting) }

// connectorBuildError reports a cluster whose connector could not be built at
// start. It reads as an unavailable cluster to every caller that only tests for
// one, and keeps the build fault so the answer can say what to change. The
// fault itself is never unwrapped: a build failure is a state of this server,
// not a bad request.
type connectorBuildError struct {
	cause error
}

func (err *connectorBuildError) Error() string { return "kubernetes: connector could not be built" }

func (err *connectorBuildError) Is(target error) bool { return target == ErrClusterUnavailable }

// connectorBuildFailure wraps a connector build fault, or returns nil.
func connectorBuildFailure(err error) error {
	if err == nil {
		return nil
	}
	return &connectorBuildError{cause: err}
}

// endpointRefusedError reports an API-server address the network policy
// refused, and the setting that would allow it. The address is the one the
// operator configured or the endpoint resolved to; nothing else is carried.
type endpointRefusedError struct {
	address net.IP
	reason  string
	setting string
}

func (err *endpointRefusedError) Error() string {
	text := "kubernetes: endpoint address " + err.address.String() + " refused (" + err.reason + ")"
	if err.setting != "" {
		text += "; to allow it, set " + err.setting
	}
	return text
}

func (err *endpointRefusedError) Unwrap() error { return ErrInvalidEndpoint }

func (err *endpointRefusedError) detail() ErrorDetail {
	address := err.address.String()
	message := "Versus refused the Kubernetes API address " + address + " because it is " + err.reason + "."
	action := "This address is never allowed. Set the address of the cluster's API server in connectors.yaml, then restart Versus."
	switch err.setting {
	case "allow_loopback":
		action = "If the address is right, allow loopback addresses in connectors.yaml, then restart Versus."
	case "allow_private_networks":
		action = "If the address is right, allow private networks, or a network range that contains " + address + ", in connectors.yaml, then restart Versus."
	}
	return ErrorDetail{Code: "connector_endpoint_refused", Message: message, Action: action, Retryable: false}
}

// HelmSecretAccessDocsURL is the docs section that explains why listing Helm
// releases needs list access to Secrets.
const HelmSecretAccessDocsURL = "https://docs.versusincident.com/#/agent/kubernetes/configuration?id=helm-releases-need-secret-access"

// HelmAccessNeedsSecretList marks a Helm release answer that could not be read
// because the connector identity may not list Secrets.
const HelmAccessNeedsSecretList = "needs_secret_list"

// helmSecretAccessMessage is the sentence shown in place of an empty release
// list when Secrets cannot be listed.
const helmSecretAccessMessage = "Helm releases need list access to Secrets. Versus reads only their labels, never their contents."

// errHelmNeedsSecretList reports a Helm release read refused because the
// identity cannot list Secrets, which is where Helm stores its releases.
var errHelmNeedsSecretList = errors.Join(errors.New("kubernetes: helm releases need list access to secrets"), ErrForbidden)

const (
	// inventoryFreshness is how old the newest listing of a kind may be before
	// a read that depends on it waits for the next cycle.
	inventoryFreshness = 2 * time.Minute
	// inventoryRetryAfter is the bounded backoff hint returned with a not-ready
	// answer. The next inventory cycle is always sooner than this.
	inventoryRetryAfter = 5 * time.Second
	// restoreCheckRetryAfter is the hint while a stored inventory's restore
	// check runs: the check is retried every proof interval and a read waits
	// for it at most readerProofWait, so a read asked again a second later
	// finds the answer as soon as the cluster gives it.
	restoreCheckRetryAfter = inventoryAuthorityProbeInterval
	// forbiddenStatusLimit bounds how much of a 403 response body is read.
	forbiddenStatusLimit = 4096
)

// inventoryKindState describes one reason a read has to wait: a kind that has
// never been listed, or a listing that is too old or incomplete.
type inventoryKindState struct {
	Kind     string
	Age      time.Duration
	Listed   bool
	Complete bool
}

type inventoryNotReadyError struct {
	Kinds []inventoryKindState
}

func (err *inventoryNotReadyError) Error() string {
	return "kubernetes: inventory not ready (" + err.Summary() + ")"
}

func (err *inventoryNotReadyError) Unwrap() error { return ErrInventoryNotReady }

// RetryAfter returns the bounded hint for how long to wait before retrying.
func (err *inventoryNotReadyError) RetryAfter() time.Duration { return inventoryRetryAfter }

// Summary names the affected kinds and their age in plain words. It is bounded
// to a few kinds and carries no record names, labels, or values.
func (err *inventoryNotReadyError) Summary() string {
	const shown = 3
	phrases := make([]string, 0, shown)
	for index, kind := range err.Kinds {
		if index == shown {
			phrases = append(phrases, strconv.Itoa(len(err.Kinds)-shown)+" more")
			break
		}
		phrases = append(phrases, inventoryKindPhrase(kind))
	}
	if len(phrases) == 0 {
		return "the inventory is still loading"
	}
	return strings.Join(phrases, "; ")
}

func inventoryKindPhrase(kind inventoryKindState) string {
	name := boundedLogToken(kind.Kind)
	if !kind.Listed {
		return name + " inventory has not been listed yet"
	}
	phrase := name + " inventory is " + inventoryAgeText(kind.Age) + " old"
	if !kind.Complete {
		return phrase + " and incomplete"
	}
	return phrase
}

func inventoryAgeText(age time.Duration) string {
	switch {
	case age < time.Minute:
		return "under a minute"
	case age < time.Hour:
		return strconv.Itoa(int(age/time.Minute)) + " min"
	case age < 48*time.Hour:
		return strconv.Itoa(int(age/time.Hour)) + " h"
	default:
		return strconv.Itoa(int(age/(24*time.Hour))) + " d"
	}
}

// InventoryRetryAfter returns the bounded retry hint for a not-ready answer,
// falling back to the default when the error carries none.
func InventoryRetryAfter(err error) time.Duration {
	if isRestoreCheckPending(err) {
		return restoreCheckRetryAfter
	}
	var notReady *inventoryNotReadyError
	if errors.As(err, &notReady) {
		if hint := notReady.RetryAfter(); hint > 0 && hint <= time.Minute {
			return hint
		}
	}
	return inventoryRetryAfter
}

// permissionDeniedError reports what a real cluster 403 denied. It carries only
// the verb, resource, and namespace the API server named, plus a classification
// of the denied identity: never the response body, a token, a URL, or the
// identity itself. An IAM ARN contains the cloud account id, so the principal is
// classified rather than quoted.
type permissionDeniedError struct {
	Verb      string
	Resource  string
	Namespace string
	// Principal classifies who was denied, for example "an assumed role". It is
	// derived from the reported identity and never contains it.
	Principal string
}

func (err *permissionDeniedError) Unwrap() error { return ErrForbidden }

func (err *permissionDeniedError) Error() string { return "kubernetes: " + err.describe() }

func (err *permissionDeniedError) describe() string {
	action := "access"
	if err.Verb != "" {
		action = err.Verb
	}
	if err.Resource != "" {
		action += " on " + err.Resource
	}
	if err.Namespace != "" {
		action += " in namespace " + err.Namespace
	} else {
		action += " at cluster scope"
	}
	if err.Principal != "" {
		action += " for " + err.Principal
	}
	return action
}

var (
	deniedUserPattern      = regexp.MustCompile(`User "([^"]{1,253})" cannot`)
	deniedActionPattern    = regexp.MustCompile(`cannot ([a-z]{1,32}) resource "([^"]{1,253})"`)
	deniedNamespacePattern = regexp.MustCompile(`in the namespace "([^"]{1,63})"`)
	// deniedResourceSegment is the only shape a resource or subresource name may
	// have. A slash is handled separately because a read may name a subresource
	// such as pods/log, but two segments is the most that is ever recognised.
	deniedResourceSegment = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	// deniedNamespaceLabel is a DNS-1123 label, the only shape a namespace has.
	deniedNamespaceLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// deniedVerbs is the closed set of verbs Kubernetes reports in a denial. An
// allowlist means no other text can reach a message through the verb match.
var deniedVerbs = map[string]bool{
	"get": true, "list": true, "watch": true, "create": true, "update": true,
	"patch": true, "delete": true, "deletecollection": true,
}

// permissionDeniedFromStatus reads the bounded Kubernetes Status body of a 403
// and keeps only what it can prove: a known verb, a resource-shaped name, a
// namespace-shaped label, and a classification of the denied identity. Every
// other field of the body is dropped, so a hostile or chatty Status response
// cannot carry account ids, tokens, URLs, query strings, addresses, or payload
// text into an error message. A body that is absent, oversized, or shaped
// differently yields no detail and the caller keeps the generic answer.
func permissionDeniedFromStatus(body []byte) error {
	if len(body) == 0 || len(body) > forbiddenStatusLimit {
		return nil
	}
	var status struct {
		Kind       string `json:"kind"`
		APIVersion string `json:"apiVersion"`
		Status     string `json:"status"`
		Reason     string `json:"reason"`
		Code       int    `json:"code"`
		Message    string `json:"message"`
		Details    struct {
			Kind      string `json:"kind"`
			Namespace string `json:"namespace"`
		} `json:"details"`
	}
	if json.Unmarshal(body, &status) != nil || status.Kind != "Status" || status.APIVersion != "v1" || status.Status != "Failure" || status.Code != http.StatusForbidden || status.Reason != "Forbidden" {
		return nil
	}
	denied := &permissionDeniedError{}
	if match := deniedUserPattern.FindStringSubmatch(status.Message); match != nil {
		denied.Principal = deniedPrincipalKind(safeDeniedField(match[1], 253))
	}
	if match := deniedActionPattern.FindStringSubmatch(status.Message); match != nil {
		denied.Verb, denied.Resource = deniedVerb(match[1]), deniedResource(safeDeniedField(match[2], 253))
	}
	if match := deniedNamespacePattern.FindStringSubmatch(status.Message); match != nil {
		denied.Namespace = deniedNamespace(safeDeniedField(match[1], 63))
	}
	if denied.Resource == "" {
		denied.Resource = deniedResource(safeDeniedField(status.Details.Kind, 253))
	}
	if denied.Namespace == "" {
		denied.Namespace = deniedNamespace(safeDeniedField(status.Details.Namespace, 63))
	}
	if denied.Verb == "" && denied.Resource == "" && denied.Namespace == "" && denied.Principal == "" {
		return nil
	}
	return denied
}

// deniedVerb accepts only a verb Kubernetes itself reports for a denial.
func deniedVerb(value string) string {
	if deniedVerbs[value] {
		return value
	}
	return ""
}

// deniedResource accepts one resource name, optionally with one subresource. A
// dotted quad is refused even though it is token-shaped: an address is never a
// resource name, and a denial must never disclose one.
func deniedResource(value string) string {
	if value == "" || looksLikeAddress(value) {
		return ""
	}
	parts := strings.Split(value, "/")
	if len(parts) > 2 {
		return ""
	}
	for _, part := range parts {
		if !deniedResourceSegment.MatchString(part) || looksLikeAddress(part) {
			return ""
		}
	}
	return value
}

// looksLikeAddress reports whether a token is a dotted-quad IPv4 address.
func looksLikeAddress(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 4 {
		return false
	}
	for _, part := range parts {
		if part == "" || len(part) > 3 {
			return false
		}
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 || number > 255 {
			return false
		}
	}
	return true
}

// deniedNamespace accepts only a DNS-1123 label.
func deniedNamespace(value string) string {
	if value == "" || !deniedNamespaceLabel.MatchString(value) {
		return ""
	}
	return value
}

// deniedPrincipalKind classifies the denied identity without naming it. The raw
// value is never returned: a cloud ARN embeds the account id, and a local name
// can be a person, so neither leaves this function.
func deniedPrincipalKind(user string) string {
	switch {
	case user == "":
		return ""
	case strings.HasPrefix(user, "system:serviceaccount:"):
		return "a service account"
	case strings.HasPrefix(user, "system:node"):
		return "a node identity"
	case strings.HasPrefix(user, "system:"):
		return "a cluster component"
	case strings.HasPrefix(user, "eks:") || strings.Contains(user, "aws-iam-authenticator"):
		return "an IAM-mapped principal"
	case strings.Contains(user, ":assumed-role/"), strings.Contains(user, ":user/"):
		return "an assumed role"
	case strings.HasPrefix(user, "arn:"):
		return "a cloud principal"
	}
	return "an unknown principal"
}

// safeDeniedField keeps one API-server field bounded and free of anything that
// could steer a terminal or a format string: control runes, DEL, C1 controls,
// quotes, backslashes, and printf verbs are all dropped rather than escaped.
func safeDeniedField(value string, limit int) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > limit {
		return ""
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == '%' || r == '"' || r == '\\' || unicode.IsControl(r) {
			return ""
		}
	}
	return value
}

func DiagnoseClusterError(err error, multiple bool, clusterID string) ErrorDetail {
	detail := DiagnoseError(err)
	if multiple {
		detail.Action = strings.ReplaceAll(detail.Action, " in connectors.yaml", " for cluster "+clusterID+" in connectors.yaml")
	}
	return detail
}

// ErrorDetail is a bounded operator-facing explanation of a Kubernetes error.
// It never includes provider responses, credentials, endpoints, or raw causes.
type ErrorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Action    string `json:"action"`
	Retryable bool   `json:"retryable"`
}

type connectionError struct {
	cause error
}

func (err *connectionError) Error() string {
	return "kubernetes: connection failed"
}

func (err *connectionError) Unwrap() error {
	return err.cause
}

// kubernetesTimeout is a deadline that fired while this server waited on the
// Kubernetes API server: inside a request's round trip, or in a backoff the
// server asked for. Only this deadline is reported as a Kubernetes timeout; a
// deadline that ran out anywhere else was spent inside Versus.
type kubernetesTimeout struct{ cause error }

func (err *kubernetesTimeout) Error() string { return err.cause.Error() }
func (err *kubernetesTimeout) Unwrap() error { return err.cause }

// markKubernetesTimeout marks err as a Kubernetes timeout when it is a
// deadline; any other error is returned as it is.
func markKubernetesTimeout(err error) error {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || isKubernetesTimeout(err) {
		return err
	}
	return &kubernetesTimeout{cause: err}
}

func isKubernetesTimeout(err error) bool {
	var timeout *kubernetesTimeout
	return errors.As(err, &timeout)
}

// DiagnoseError classifies connector failures without exposing their raw cause.
func DiagnoseError(err error) ErrorDetail {
	var dnsError *net.DNSError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	var certificateError x509.CertificateInvalidError
	var throttled *ErrThrottled
	var notReady *inventoryNotReadyError
	var denied *permissionDeniedError
	var build *connectorBuildError
	var refused *endpointRefusedError
	var proofFailure *proofError
	switch {
	case errors.As(err, &proofFailure):
		// Never named a rejected credential: the credential may be fine, and
		// nothing was rebuilt.
		if proofFailure.class == "clock_skew" {
			return ErrorDetail{Code: proofFailure.Code(), Message: "Versus cannot yet prove that the renewed cluster credential belongs to the same identity, because the token's validity times disagree with this server's clock, so requests pause.", Action: "Check that this server's clock is synchronized (NTP); requests resume when the proof succeeds.", Retryable: true}
		}
		if proofFailure.class == "jwks_host_not_allowed" {
			return ErrorDetail{Code: proofFailure.Code(), Message: "Versus cannot yet prove that the renewed cluster credential belongs to the same identity, because its proof keys are published on a host outside the allowed hosts for this cloud, so requests pause.", Action: "Check that the connector's cloud environment matches the cluster's tenant; requests resume when the proof succeeds.", Retryable: true}
		}
		if proofFailure.class == "review_denied" {
			return ErrorDetail{Code: proofFailure.Code(), Message: "Versus cannot yet prove that the renewed cluster credential belongs to the same identity, because the cluster refuses its identity review, so requests pause.", Action: "Check that the cluster credential may create identity reviews (selfsubjectreviews); requests resume when the proof succeeds.", Retryable: true}
		}
		return ErrorDetail{Code: proofFailure.Code(), Message: "Versus cannot yet prove that the renewed cluster credential belongs to the same identity, so requests pause.", Action: "Check that Versus can reach the identity proof host; requests resume when the proof succeeds.", Retryable: true}
	case errors.As(err, &build):
		return connectorBuildDetail(build.cause)
	case errors.As(err, &refused):
		return refused.detail()
	case errors.Is(err, errHelmNeedsSecretList):
		return ErrorDetail{Code: "helm_needs_secret_list", Message: helmSecretAccessMessage, Action: "Grant the connector identity list on secrets to show Helm releases. See " + HelmSecretAccessDocsURL, Retryable: false}
	case errors.Is(err, errHistoryMismatch):
		return ErrorDetail{Code: "authority_mismatch", Message: "This saved event does not belong to the selected resource.", Action: "Open the event again from the history of the resource.", Retryable: false}
	case errors.Is(err, errHistoryAuthority):
		return ErrorDetail{Code: "history_authority_denied", Message: "Versus can't show this saved data, because the connector's permission to read it was denied or is not confirmed.", Action: "Check that the connector may read this resource. The data is shown again after the next successful read.", Retryable: false}
	// Checked after every denial: an error that carries a denial and an
	// unestablished history is a denial, never a reason to retry.
	case historyNotYetEstablished(err):
		return ErrorDetail{Code: "history_not_established", Message: "Versus is still confirming that it may show this saved history.", Action: "Try again after the first full read of the cluster.", Retryable: true}
	case errors.Is(err, errHistoryUpgrading):
		return ErrorDetail{Code: "history_upgrading", Message: "Saved history is being converted to the current storage format.", Action: "Retry shortly; history becomes available when the conversion finishes.", Retryable: true}
	case errors.Is(err, errHistoryTimeout):
		return ErrorDetail{Code: "history_store_timeout", Message: "The history database read timed out.", Action: "Retry the saved history read.", Retryable: true}
	case errors.Is(err, errHistoryUnavailable):
		return ErrorDetail{Code: "history_store_unavailable", Message: "The history database is temporarily unavailable.", Action: "Restore the history store and retry.", Retryable: true}
	case errors.Is(err, errConnectorReconnecting):
		return ErrorDetail{Code: "connector_reconnecting", Message: "Versus is reconnecting to the Kubernetes cluster.", Action: "Retry shortly; Versus reconnects on its own. If this lasts, check the server log for the cause.", Retryable: true}
	// The two connector states are answered before any credential or network
	// class, because a configured connector whose credential is gone still
	// unwraps to a credential fault and must not be named as one: a surface has
	// to be able to tell "nothing is configured" from "configured, credential
	// gone" to decide between a setup card and an error over the data it has.
	case errors.Is(err, ErrConnectorNotConfigured):
		return ErrorDetail{Code: "connector_not_configured", Message: "Kubernetes connector is not configured", Action: "Add a cluster in connectors.yaml, then restart Versus.", Retryable: false}
	case errors.Is(err, ErrConnectorCredentialUnresolved):
		return ErrorDetail{Code: "connector_credential_unresolved", Message: "The Kubernetes connector is configured, but its credential cannot be resolved.", Action: "Restore or rotate the connector credential, then retry. The connector recovers on the next request.", Retryable: true}
	case errors.As(err, &notReady):
		return ErrorDetail{Code: "inventory_not_ready", Message: notReady.Summary() + "; retry once the inventory finishes.", Action: "Wait for the Kubernetes inventory to finish syncing and retry.", Retryable: true}
	case errors.Is(err, ErrInventoryNotReady):
		return ErrorDetail{Code: "inventory_not_ready", Message: "The Kubernetes inventory has not finished syncing for this resource yet.", Action: "Wait for the Kubernetes inventory to finish syncing and retry.", Retryable: true}
	case errors.As(err, &denied):
		return ErrorDetail{Code: "cluster_permission_denied", Message: "Kubernetes denied " + denied.describe() + ".", Action: "Grant the connector identity the required read-only Kubernetes RBAC permissions.", Retryable: false}
	case errors.Is(err, ErrTimelineContention):
		return ErrorDetail{Code: "timeline_storage_busy", Message: "Timeline storage is busy.", Action: "Retry the current page; existing pagination remains available.", Retryable: true}
	case errors.As(err, &throttled):
		return ErrorDetail{Code: "cluster_throttled", Message: "The Kubernetes API throttled this read.", Action: "Retry after the server-requested delay.", Retryable: true}
	case errors.Is(err, ErrIndexStreamBusy):
		return ErrorDetail{Code: "stream_busy", Message: "The concurrent Kubernetes stream limit has been reached.", Action: "Close another stream and retry.", Retryable: true}
	case errors.Is(err, ErrClusterRequired):
		return ErrorDetail{Code: "cluster_required", Message: "Select a Kubernetes cluster.", Action: "Choose the cluster to read, then try again."}
	case errors.Is(err, ErrClusterNotFound):
		return ErrorDetail{Code: "cluster_not_found", Message: "The Kubernetes cluster is unavailable.", Action: "Select a visible cluster."}
	case restoreCheckTimeoutCause(err) != nil:
		// A restore check the cluster did not answer in time after a restart:
		// the cluster fault, with advice for a passing state, not the
		// connector setup.
		return ErrorDetail{Code: "connector_unreachable", Message: "The cluster did not respond.", Action: "Versus asks again in a second. If this continues, check that the cluster's API server is reachable from Versus.", Retryable: true}
	case errors.Is(err, ErrClusterUnavailable):
		return ErrorDetail{Code: "connector_unreachable", Message: "The cluster did not respond.", Action: "Check the cluster connector configuration.", Retryable: true}
	case errors.Is(err, ErrLogStreamBusy):
		return ErrorDetail{Code: "log_stream_busy", Message: "The concurrent Pod log stream limit has been reached.", Action: "Close another log stream and retry with backoff.", Retryable: true}
	case errors.Is(err, errPreviousUnavailable):
		return ErrorDetail{Code: "previous_unavailable", Message: "Previous container logs are unavailable.", Action: "Select current container logs.", Retryable: false}
	// An expired list cursor is an invalid argument too, so it must be named
	// before the general case: the client restarts the list at page 1.
	case errors.Is(err, ErrCursorExpired):
		return ErrorDetail{Code: "cursor_expired", Message: "The list changed since this page was loaded.", Action: "Reload the list from the first page.", Retryable: false}
	// Refused metrics learning is an invalid argument too; it is named first
	// so the client shows why the toggle cannot be turned on.
	case errors.Is(err, ErrMetricsNotServed):
		return ErrorDetail{Code: "metrics_not_served", Message: "Metrics learning needs Metrics Server, which was not found in this cluster.", Action: "Install Metrics Server in the cluster, then turn Metrics on.", Retryable: false}
	case errors.Is(err, ErrInvalidArguments):
		return ErrorDetail{Code: "invalid_arguments", Message: "The Kubernetes request is missing or has invalid parameters.", Action: "Check the namespace, resource ID, object name, container, and numeric limits.", Retryable: false}
	case errors.Is(err, ErrRequestTooLarge):
		return ErrorDetail{Code: "request_too_large", Message: "The log stream request is larger than this endpoint accepts.", Action: "Resume from a line timestamp instead of carrying the whole resume state in the request.", Retryable: false}
	case errors.Is(err, ErrInvalidEndpoint):
		return ErrorDetail{Code: "connector_configuration_invalid", Message: "The address of the cluster's API server is not valid or not allowed.", Action: "Check the address and the allowed networks in connectors.yaml, then restart Versus.", Retryable: false}
	case errors.Is(err, ErrTokenEndpointUnavailable):
		// Same code, so every surface still treats the cluster as unreadable;
		// only the remedy differs, because the credential may be fine.
		return ErrorDetail{Code: "credential_unavailable", Message: "The cloud token endpoint did not answer, so Kubernetes credentials are unavailable for now.", Action: "Check that Versus can reach the cloud token endpoint (DNS, egress, proxy); Versus keeps retrying and connects when it answers.", Retryable: true}
	case errors.Is(err, ErrCredentialUnavailable):
		return ErrorDetail{Code: "credential_unavailable", Message: "Kubernetes credentials are unavailable.", Action: "Set how Versus signs in to the cluster in connectors.yaml, then restart Versus. For EKS, use IRSA, Pod Identity, AWS credentials from the environment, or a named AWS profile.", Retryable: false}
	case errors.Is(err, ErrUnauthorized):
		return ErrorDetail{Code: "cluster_authentication_failed", Message: "The Kubernetes API rejected the connector credentials.", Action: "Verify the cloud identity, EKS/AKS/GKE access mapping, token audience, and credential expiry.", Retryable: false}
	case errors.Is(err, ErrForbidden):
		return ErrorDetail{Code: "cluster_permission_denied", Message: "Kubernetes denied access to this resource.", Action: "Grant the connector identity the required read-only Kubernetes RBAC permissions.", Retryable: false}
	case errors.Is(err, ErrNotFound):
		return ErrorDetail{Code: "resource_unavailable", Message: "The Kubernetes resource or optional API is unavailable.", Action: "Verify the resource ID, namespace, API group, and whether the optional API is installed.", Retryable: false}
	// A deadline is named for what the request was waiting on when it fired:
	// the history store, the Kubernetes API server, or neither. Only a
	// deadline that fired inside a Kubernetes round trip blames the cluster.
	case isStoreFailure(err):
		var stored *storeFailure
		errors.As(err, &stored)
		return DiagnoseError(historyStoreError(stored.cause))
	case isKubernetesTimeout(err):
		return ErrorDetail{Code: "request_timeout", Message: "The Kubernetes read timed out.", Action: "Check the network between Versus and the cluster's API server. If the cluster is only slow, raise the timeout in connectors.yaml.", Retryable: true}
	case errors.Is(err, context.DeadlineExceeded):
		return ErrorDetail{Code: "server_timeout", Message: "Versus did not finish this read in time.", Action: "Retry shortly. If it keeps happening, check the Versus server log for the component that is slow.", Retryable: true}
	case errors.Is(err, ErrOperationBudget):
		return ErrorDetail{Code: "operation_budget_exhausted", Message: "This read needs more work than Versus does for one request.", Action: "Choose one namespace, or ask for fewer results, then try again.", Retryable: true}
	case errors.Is(err, ErrGraphIncomplete):
		return ErrorDetail{Code: "graph_incomplete", Message: "Kubernetes could not verify every resource in the selected namespace.", Action: "Restore read-only discovery and list access for the namespace's graph resources, then retry.", Retryable: true}
	case errors.Is(err, ErrCompleteGraphLimit):
		return ErrorDetail{Code: "graph_limit_exceeded", Message: "This namespace has too many resources to show at once.", Action: "Choose a namespace with fewer resources.", Retryable: false}
	case errors.Is(err, ErrResponseTooLarge):
		return ErrorDetail{Code: "response_too_large", Message: "The cluster's answer is too large to read at once.", Action: "Choose one namespace, a narrower filter, or fewer results, then try again.", Retryable: false}
	case errors.Is(err, ErrRedirect):
		return ErrorDetail{Code: "redirect_refused", Message: "The Kubernetes endpoint attempted an HTTP redirect.", Action: "Configure the final HTTPS API-server endpoint directly; redirects are refused for credential safety.", Retryable: false}
	case errors.As(err, &unknownAuthority), errors.As(err, &hostnameError), errors.As(err, &certificateError):
		return ErrorDetail{Code: "tls_verification_failed", Message: "The Kubernetes API certificate could not be verified.", Action: "Check the certificate authority and the server name in connectors.yaml against the certificate of the API server.", Retryable: false}
	case errors.As(err, &dnsError):
		return ErrorDetail{Code: "dns_resolution_failed", Message: "The Kubernetes API hostname could not be resolved.", Action: "Check the cluster's address in connectors.yaml, and that Versus can look up its name.", Retryable: true}
	default:
		var networkError *net.OpError
		if errors.As(err, &networkError) {
			return ErrorDetail{Code: "connection_failed", Message: "Versus could not connect to the Kubernetes API.", Action: "Check the cluster's address in connectors.yaml, and the firewall rules and security groups between Versus and the cluster.", Retryable: true}
		}
		return ErrorDetail{Code: "read_failed", Message: "The Kubernetes read failed.", Action: "Check the cluster's settings in connectors.yaml and the Versus server log.", Retryable: true}
	}
}

// connectorBuildDetail explains why a connector could not be built. A fault
// this package wrote for an operator is shown as written; any other fault is
// named only by its class, because its text may come from outside this package.
func connectorBuildDetail(cause error) ErrorDetail {
	var setup *connectorSetupError
	var refused *endpointRefusedError
	switch {
	case errors.As(cause, &setup):
		return ErrorDetail{Code: "connector_configuration_invalid", Message: sentence(setup.text), Action: setup.action, Retryable: false}
	case errors.As(cause, &refused):
		return refused.detail()
	case errors.Is(cause, ErrInvalidEndpoint), errors.Is(cause, ErrCredentialUnavailable):
		return DiagnoseError(cause)
	}
	return ErrorDetail{Code: "connector_configuration_invalid", Message: "The Kubernetes connector could not be started from its configuration.", Action: "Check the cluster's settings in connectors.yaml, then restart Versus. The server log names the setting.", Retryable: false}
}

// sentence capitalizes a fixed fault text and ends it with a period.
func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return text
	}
	text = strings.ToUpper(text[:1]) + text[1:]
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return text
}
