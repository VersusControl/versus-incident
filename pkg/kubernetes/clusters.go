package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/safego"
)

var clusterVersionPattern = regexp.MustCompile(`^v[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}([+.-][A-Za-z0-9.-]{1,96})?$`)

func (service *Service) clusterVersion(ctx context.Context) string {
	data, truncated, err := service.client.getBounded(ctx, "/version", "application/json", 4096)
	if err != nil || truncated {
		return ""
	}
	var version struct {
		GitVersion string `json:"gitVersion"`
	}
	if json.Unmarshal(data, &version) != nil || !clusterVersionPattern.MatchString(version.GitVersion) {
		return ""
	}
	if service.scrubber != nil {
		version.GitVersion = service.scrubber.Scrub(version.GitVersion)
	}
	if !clusterVersionPattern.MatchString(version.GitVersion) {
		return ""
	}
	// A version read for the cluster list also feeds first-sync progress, so
	// the sync itself never needs its own version read.
	if cache := service.inventoryCacheEntry(); cache != nil {
		cache.progress.clusterVersion(version.GitVersion)
	}
	return version.GitVersion
}

type ClusterSummary struct {
	ClusterInfo
	Version      string       `json:"version,omitempty"`
	Health       string       `json:"health"`
	Nodes        int          `json:"nodes"`
	ReadyNodes   int          `json:"ready_nodes"`
	Pods         int          `json:"pods"`
	RunningPods  int          `json:"running_pods"`
	Warnings     int          `json:"warnings"`
	Issues       *int         `json:"issues,omitempty"`
	Broken       *int         `json:"broken,omitempty"`
	LastChangeAt *time.Time   `json:"last_change_at,omitempty"`
	Sync         SyncStatus   `json:"sync"`
	ObservedAt   time.Time    `json:"observed_at"`
	Error        *ErrorDetail `json:"error,omitempty"`
}

type clusterSummaryCache struct {
	value   ClusterSummary
	expires time.Time
}

func ClusterHealth(overview Overview) string {
	if overview.Truncated || len(overview.Omitted) > 0 || len(overview.Partial) > 0 {
		return "partial"
	}
	if overview.ReadyNodes < overview.Nodes || overview.Warnings > 0 {
		return "attention"
	}
	if overview.Nodes > 0 {
		return "healthy"
	}
	return "unknown"
}

func (registry *ServiceRegistry) Summaries(ctx context.Context, orgID string, allow func(string) bool) []ClusterSummary {
	result := []ClusterSummary{}
	if registry == nil {
		return result
	}
	ctx, cancelRequest := context.WithTimeout(ctx, 4*registry.summaryTimeout)
	defer cancelRequest()
	visible := []ClusterInfo{}
	for _, info := range registry.Clusters() {
		if allow == nil || allow(info.ID) {
			visible = append(visible, info)
		}
	}
	result = make([]ClusterSummary, len(visible))
	var workers sync.WaitGroup
	for index, info := range visible {
		workers.Add(1)
		safego.Go("kubernetes cluster summary", func() {
			defer workers.Done()
			unreachable := ClusterSummary{ClusterInfo: info, Health: "unreachable", ObservedAt: time.Now().UTC(), Sync: SyncStatus{State: "unavailable"}, Error: &ErrorDetail{Code: "connector_unreachable", Message: "The cluster did not respond.", Retryable: true}}
			result[index] = unreachable
			select {
			case registry.summarySlots <- struct{}{}:
				defer func() { <-registry.summarySlots }()
			case <-ctx.Done():
				return
			}
			readCtx, cancel := context.WithTimeout(ctx, registry.summaryTimeout)
			defer cancel()
			service, err := registry.ResolveCluster(orgID, info.ID)
			if err != nil {
				result[index] = failedSummary(unreachable, registry.configuredService(info.ID).summaryFailure(err))
				return
			}
			readCtx, cancelIdentity := service.credentialContext(readCtx)
			defer cancelIdentity()
			key := orgID + "\x00" + info.ID + "\x00" + service.scope.CredentialID
			registry.mu.Lock()
			cached, ok := registry.summaries[key]
			registry.mu.Unlock()
			if ok && time.Now().Before(cached.expires) {
				if err := service.validateCredential(readCtx); err != nil {
					result[index] = failedSummary(unreachable, service.summaryFailure(err))
					return
				}
				result[index] = cached.value
				return
			}
			value := unreachable
			overview, readErr := service.Overview(readCtx)
			if readErr == nil && overview.Sync.State == "error" && overview.Sync.AgeSeconds == 0 {
				permissionFailure := false
				for _, failure := range overview.Partial {
					permissionFailure = permissionFailure || failure.Class == "forbidden" || failure.Class == "unauthorized"
				}
				if !permissionFailure {
					readErr = ErrClusterUnavailable
				}
			}
			if readErr == nil && readCtx.Err() == nil {
				value = ClusterSummary{ClusterInfo: info, Health: ClusterHealth(overview), Nodes: overview.Nodes, ReadyNodes: overview.ReadyNodes, Pods: overview.Pods, RunningPods: overview.RunningPods, Warnings: overview.Warnings, Sync: overview.Sync, ObservedAt: overview.ObservedAt}
				if overview.Sync.State == "syncing" {
					value.Health = "syncing"
				}
				value.Version = service.clusterVersion(readCtx)
				issues, issueErr := service.Issues(readCtx, IssueOptions{Limit: minimumPageSize})
				if issueErr == nil && readCtx.Err() == nil && issues.Sync.State != "syncing" && !issues.Sync.Partial && len(issues.Partial) == 0 {
					count := 0
					for _, total := range issues.Totals {
						count += total
					}
					value.Issues = &count
					broken := issues.Broken.Total
					value.Broken = &broken
					if count > 0 && (value.Health == "healthy" || value.Health == "unknown") {
						value.Health = "attention"
					}
				}
				if store := service.changeStore(); store != nil {
					if latest, err := store.Query(ChangeQuery{Limit: 1}, time.Now().UTC()); err == nil && len(latest.Items) > 0 {
						at := latest.Items[0].At
						value.LastChangeAt = &at
					}
				}
			}
			if err := service.validateCredential(readCtx); err != nil {
				result[index] = failedSummary(unreachable, service.summaryFailure(err))
				return
			}
			value = summaryWhileRecovering(value, readErr, service.recovery.credentialRejected())
			if ctx.Err() == nil && value.Error == nil && value.Sync.State != "syncing" {
				registry.mu.Lock()
				if len(registry.summaries) >= 256 {
					for cacheKey, entry := range registry.summaries {
						if time.Now().After(entry.expires) {
							delete(registry.summaries, cacheKey)
						}
					}
				}
				if len(registry.summaries) < 256 {
					registry.summaries[key] = clusterSummaryCache{value: value, expires: time.Now().Add(30 * time.Second)}
				}
				registry.mu.Unlock()
			}
			result[index] = value
		})
	}
	workers.Wait()
	return result
}

// HealthCredentialRejected is the health of a cluster whose API server
// rejected the connector's credential. It is never healthy: the cluster is
// not read until the credential is restored or rotated, and the next
// successful sync reports its normal health again.
const HealthCredentialRejected = "credential_rejected"

// failedSummary is the summary of a cluster with no current read. A
// credential the cluster rejected has its own health, so the fleet asks the
// user to fix the credential instead of offering a retry; every other cause,
// including a routine credential renewal, stays unreachable.
func failedSummary(unreachable ClusterSummary, detail *ErrorDetail) ClusterSummary {
	if detail == nil {
		return unreachable
	}
	unreachable.Error = detail
	if detail.Code == "connector_credential_unresolved" {
		unreachable.Health = HealthCredentialRejected
	}
	return unreachable
}

// summaryWhileRecovering is the summary of a cluster whose credential passed
// its check. When its read answered that the first load is under way while
// the rejection of the credential before it stands (until the first
// publication clears it), it reads as syncing, never as a cluster that did
// not respond. Any other failed read keeps its own answer.
func summaryWhileRecovering(value ClusterSummary, readErr error, rejectionStands bool) ClusterSummary {
	if value.Health != "unreachable" || !rejectionStands || !errors.Is(readErr, ErrInventoryNotReady) {
		return value
	}
	return ClusterSummary{ClusterInfo: value.ClusterInfo, Health: "syncing", ObservedAt: value.ObservedAt, Sync: SyncStatus{State: "syncing"}}
}

// summaryFailure names why a cluster has no summary when the cause is known,
// or nil for a cluster that did not respond. A connector that could not be
// built says why, and a token or proof host that gave no answer keeps its own
// retrying remedy. Only a credential the cluster rejected is named as the
// credential to restore or rotate, the same answer every other read of that
// cluster gives. A credential retired by a routine renewal is a connector
// that reconnects on its own, never a credential to fix.
func (service *Service) summaryFailure(err error) *ErrorDetail {
	var build *connectorBuildError
	switch {
	case errors.As(err, &build), IsCredentialHostFailure(err):
		detail := DiagnoseError(err)
		return &detail
	case !errors.Is(err, ErrCredentialUnavailable) && !errors.Is(err, ErrUnauthorized):
		return nil
	case errors.Is(err, ErrUnauthorized) || service.credentialRejected():
		detail := DiagnoseError(fmt.Errorf("%w: %w", ErrConnectorCredentialUnresolved, err))
		return &detail
	case service.credentialRenewing():
		detail := DiagnoseError(errConnectorReconnecting)
		return &detail
	}
	return nil
}

// configuredService is the service configured for a cluster, or nil.
func (registry *ServiceRegistry) configuredService(clusterID string) *Service {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for _, entry := range registry.entries {
		if entry.Info.ID == clusterID && entry.Err == nil {
			return entry.Service
		}
	}
	return nil
}

// credentialRejected reports whether the cluster answered this service's
// credential with a definite rejection: the retired epoch kept it, the token
// source or the API server answered its token with 401 or 403, or the
// recovery recorded the API server refusing the identity.
func (service *Service) credentialRejected() bool {
	if service == nil {
		return false
	}
	if service.identity != nil {
		service.identity.mu.Lock()
		rejection, refused := service.identity.rejection, service.identity.refused
		service.identity.mu.Unlock()
		if refused || errors.Is(rejection, ErrUnauthorized) {
			return true
		}
	}
	return service.recovery.credentialRejected()
}

// credentialRenewing reports whether the credential epoch was retired by a
// routine token renewal, which the connector rebuilds on its own.
func (service *Service) credentialRenewing() bool {
	if service == nil {
		return false
	}
	if service.identity != nil {
		service.identity.mu.Lock()
		renewal := service.identity.renewal
		service.identity.mu.Unlock()
		if renewal {
			return true
		}
	}
	return service.recovery.rebuildingForRenewal()
}
