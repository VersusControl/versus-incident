package kubernetes

import (
	"context"
	"fmt"
	"strings"
)

// Metrics toggle states. Unknown means the check could not tell whether the
// cluster serves the Metrics API; it never disables the toggle.
const (
	MetricsToggleEnabled  = "enabled"
	MetricsToggleDisabled = "disabled"
	MetricsToggleUnknown  = "unknown"
)

// Metrics toggle reasons.
const (
	MetricsToggleServed          = "served"
	MetricsToggleNotServed       = "not_served"
	MetricsToggleDiscoveryDenied = "discovery_denied"
	MetricsToggleDiscoveryFailed = "discovery_failed"
	MetricsToggleNotRead         = "not_read"
)

// MetricsNotServedMessage is the sentence shown next to a metrics toggle the
// cluster cannot back.
const MetricsNotServedMessage = "Metrics Server was not found in this cluster. Install it, then turn Metrics on."

// metricsAPIGroup is the API group metrics-server serves.
const metricsAPIGroup = "metrics.k8s.io"

// ErrMetricsNotServed refuses turning metrics learning on in a cluster that
// does not serve the Metrics API.
var ErrMetricsNotServed = fmt.Errorf("%w: metrics learning cannot be turned on: metrics-server not found in this cluster", ErrInvalidArguments)

// MetricsToggleGate says whether the metrics learning toggle may be turned on.
type MetricsToggleGate struct {
	// State is enabled, disabled or unknown.
	State string `json:"state"`
	// Reason is one of the MetricsToggle reason constants.
	Reason string `json:"reason"`
	// Message is the sentence the UI shows.
	Message string `json:"message"`
}

// Enabled reports whether the cluster is known to serve the Metrics API.
func (gate MetricsToggleGate) Enabled() bool { return gate.State == MetricsToggleEnabled }

// BlocksTurningOn reports whether the gate refuses turning the toggle on.
// Only a cluster known not to serve the Metrics API does; unknown does not.
func (gate MetricsToggleGate) BlocksTurningOn() bool { return gate.State == MetricsToggleDisabled }

// MetricsToggle decides the metrics learning toggle from the connector's last
// API discovery; discovery is nil when none was read yet. The toggle is
// enabled when the cluster serves metrics.k8s.io and disabled when discovery
// read the cluster's API groups and that group is not among them. A discovery
// that was denied, failed or has not run leaves the answer unknown.
func MetricsToggle(discovery *Discovery) MetricsToggleGate {
	if discovery == nil || len(discovery.Resources) == 0 && len(discovery.Partial) == 0 {
		return MetricsToggleGate{State: MetricsToggleUnknown, Reason: MetricsToggleNotRead, Message: "Versus looks for Metrics Server the next time it reads this cluster."}
	}
	for _, definition := range discovery.Resources {
		if definition.Group == metricsAPIGroup && definition.Available {
			return MetricsToggleGate{State: MetricsToggleEnabled, Reason: MetricsToggleServed, Message: "Metrics Server was found in this cluster."}
		}
	}
	if class, failed := metricsDiscoveryFailure(*discovery); failed {
		if class == "forbidden" || class == "unauthorized" {
			return MetricsToggleGate{State: MetricsToggleUnknown, Reason: MetricsToggleDiscoveryDenied, Message: "Versus is not allowed to look for Metrics Server. Let its Kubernetes role read API discovery."}
		}
		return MetricsToggleGate{State: MetricsToggleUnknown, Reason: MetricsToggleDiscoveryFailed, Message: "Versus could not look for Metrics Server. Check the cluster connection."}
	}
	return MetricsToggleGate{State: MetricsToggleDisabled, Reason: MetricsToggleNotServed, Message: MetricsNotServedMessage}
}

// metricsDiscoveryFailure reports whether discovery could not tell if the
// Metrics API is served, and the class of that failure: a version of the
// metrics group that could not be read, or a failure that names no
// group-version (the group list itself, or a whole discovery walk).
func metricsDiscoveryFailure(discovery Discovery) (string, bool) {
	for _, failures := range [][]PartialFailure{discovery.Partial, discovery.unlisted} {
		for _, failure := range failures {
			if failure.GroupVersion == "" || strings.HasPrefix(failure.GroupVersion, metricsAPIGroup+"~") {
				return failure.Class, true
			}
		}
	}
	return "", false
}

// metricsToggle reads the gate from the connector's cached inventory. It
// makes no cluster call of its own; an inventory that cannot be read leaves
// the answer unknown.
func (service *Service) metricsToggle(ctx context.Context) MetricsToggleGate {
	generation, err := service.readInventory(ctx)
	if err != nil {
		return MetricsToggle(nil)
	}
	return MetricsToggle(generation.Discovery)
}
