package kubernetes

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

// removedClusterRetention is how long the stored inventory, break logs,
// leases and capture state of a cluster that is no longer configured outlive
// its last write. A cluster that is configured keeps its state however long
// it is offline; one removed from the configuration stops writing, and its
// state goes once it is this old. Judging the last write rather than when this process stopped seeing
// the cluster keeps the rule safe across restarts, and during a rolling
// update where a newer replica already runs a cluster this one does not know.
const removedClusterRetention = 24 * time.Hour

// removedClusterSweepEvery is how often the registry looks for them.
const removedClusterSweepEvery = time.Hour

// sweepRemovedClusters removes the rows of clusters no longer configured, at
// start and then every removedClusterSweepEvery, until ctx ends.
func (registry *ServiceRegistry) sweepRemovedClusters(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		registry.pruneRemovedClusters(ctx, removedClusterRetention)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// SetChangeStorage installs provider as every cluster service's store, and
// as the store the removed-cluster sweep prunes. The sweep needs it even
// when no service is built: a deployment whose only cluster was removed, or
// that turned the connector off, still removes what that cluster stored.
func (registry *ServiceRegistry) SetChangeStorage(provider storage.Provider) {
	if registry == nil {
		return
	}
	registry.mu.Lock()
	registry.provider = provider
	registry.mu.Unlock()
	registry.Each(func(service *Service) { service.SetChangeStorage(provider) })
}

// pruneRemovedClusters runs one sweep: for each org this registry writes, it
// asks the store to remove the state of every cluster of the org that the
// registry does not configure and that has not been written for idle. The
// orgs are the registry's write org and its services' orgs. The store is the
// one the registry and its services write to, so the prune names no blob
// namespace: each call is bound to one of those orgs, removes only rows of
// that org, and finds blobs by the digest of that org and cluster. The store
// itself refuses a malformed prune, such as a blob namespace that would leave
// its prefix. A configured cluster whose ID is empty stops the sweep: the
// store would read the keep set as missing it.
func (registry *ServiceRegistry) pruneRemovedClusters(ctx context.Context, idle time.Duration) {
	if registry == nil || ctx.Err() != nil {
		return
	}
	registry.mu.Lock()
	if registry.closed {
		registry.mu.Unlock()
		return
	}
	provider := registry.provider
	orgs := map[string]bool{registry.bootScope.Write: true}
	configured := map[string]bool{}
	for _, entry := range registry.entries {
		configured[entry.Info.ID] = true
		if entry.Service == nil || entry.Service.changes == nil {
			continue
		}
		configured[entry.Service.scope.ClusterID] = true
		orgs[entry.Service.scope.OrgID] = true
		if provider == nil {
			entry.Service.changes.mu.Lock()
			provider = entry.Service.changes.provider
			entry.Service.changes.mu.Unlock()
		}
	}
	registry.mu.Unlock()
	pruner := clusterPrunerOf(provider)
	if pruner == nil || configured[""] {
		return
	}
	keep := make([]string, 0, len(configured))
	for cluster := range configured {
		keep = append(keep, cluster)
	}
	sort.Strings(keep)
	sorted := make([]string, 0, len(orgs))
	for org := range orgs {
		if org != "" {
			sorted = append(sorted, org)
		}
	}
	sort.Strings(sorted)
	for _, org := range sorted {
		removed, err := pruner.PruneKubernetesClusters(ctx, storage.KubernetesClusterPrune{OrgID: org, Keep: keep, Idle: idle})
		registry.noteRemovedClusterSweep(org, removed, err)
	}
}

// clusterPrunerOf returns the provider's cluster pruner, with its errors
// classified the way every other store call of this package is, or nil for a
// store without one.
func clusterPrunerOf(provider storage.Provider) storage.KubernetesClusterPruner {
	if provider == nil {
		return nil
	}
	pruner, ok := storage.Unobserved(provider).(storage.KubernetesClusterPruner)
	if !ok {
		return nil
	}
	return classifiedClusterPruner{pruner}
}

type classifiedClusterPruner struct {
	inner storage.KubernetesClusterPruner
}

func (pruner classifiedClusterPruner) PruneKubernetesClusters(ctx context.Context, prune storage.KubernetesClusterPrune) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	removed, err := pruner.inner.PruneKubernetesClusters(ctx, prune)
	return removed, classifyStoreError(err)
}

// noteRemovedClusterSweep logs a failed sweep once when it starts failing;
// further failures, and sweeps that work, are debug.
func (registry *ServiceRegistry) noteRemovedClusterSweep(org string, removed int, err error) {
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, storage.ErrUnsupported)) {
		return
	}
	registry.mu.Lock()
	if registry.removedSweepFailing == nil {
		registry.removedSweepFailing = map[string]bool{}
	}
	wasFailing := registry.removedSweepFailing[org]
	registry.removedSweepFailing[org] = err != nil
	registry.mu.Unlock()
	switch {
	case err != nil && !wasFailing && !isStoreFailure(err):
		logging.Warnf("kubernetes: org %q cannot delete the stored inventory and break logs of clusters removed from the configuration (refused by the store): %s; check the cluster IDs in the kubernetes configuration, the next try is in an hour", org, utils.SafeErrorText(err))
	case err != nil && !wasFailing:
		logging.Warnf("kubernetes: org %q cannot delete the stored inventory and break logs of clusters removed from the configuration (storage unavailable): %s; check the storage connection and that its user may delete from the kubernetes tables, the next try is in an hour", org, utils.SafeErrorText(err))
	case err != nil:
		logging.Debugf("kubernetes: org %q removed-cluster cleanup still failing: %s", org, utils.SafeErrorText(err))
	default:
		logging.Debugf("kubernetes: org %q removed-cluster cleanup removed %d stored cluster states", org, removed)
	}
}
