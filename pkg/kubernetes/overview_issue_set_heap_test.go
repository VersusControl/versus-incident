package kubernetes

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
)

// productionFleetGeneration is a ready generation the size of a busy cluster:
// in each namespace, broken crash-looping standalone pods (each its own root)
// and healthy pods. Every UID carries the revision, so each generation's roots
// are all new, the worst case for anything kept per root.
func productionFleetGeneration(revision string, at time.Time, namespaces, broken, healthy int) inventoryGeneration {
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: at, CompletedAt: at}
	}
	records := []kubeindex.Record{{Kind: "Namespace", Name: "kube-system", UID: "physical"}}
	for n := 1; n <= namespaces; n++ {
		namespace := fmt.Sprintf("team-%02d", n)
		for position := 0; position < broken; position++ {
			name := fmt.Sprintf("broken-%02d", position)
			records = append(records, kubeindex.Record{Kind: "Pod", Namespace: namespace, Name: name, UID: revision + "-" + namespace + "-" + name, Phase: "Running", ReadyStatus: "False", ReadyTransitionAt: at.Add(-time.Duration(position+1) * time.Minute), Containers: []kubeindex.ContainerState{{Name: "app", WaitingReason: "CrashLoopBackOff", RestartCount: 2}}})
		}
		for position := 0; position < healthy; position++ {
			name := fmt.Sprintf("healthy-%03d", position)
			records = append(records, kubeindex.Record{Kind: "Pod", Namespace: namespace, Name: name, UID: revision + "-" + namespace + "-" + name, Phase: "Running", ReadyStatus: "True", Containers: []kubeindex.ContainerState{{Name: "app", Ready: true}}})
		}
	}
	return inventoryGeneration{Revision: revision, View: kubeindex.Snapshot{Kinds: kinds, Records: records}}
}

// A long-running server replaces its Overview issue set on every capture
// cycle and keeps answers for a bounded number of reads, so its heap does not
// grow with uptime. 500 compressed capture cycles at the size of a busy
// cluster (12 namespaces, 84 broken roots and 1,020 healthy pods, every root
// new each cycle), each followed by the Overview's broken-issue read with
// changes, must leave the live heap within a few MiB of where it was after
// the first 50 cycles.
func TestOverviewIssueSetHeapStaysFlatOverManyCycles(t *testing.T) {
	if testing.Short() {
		t.Skip("500 production-size capture cycles")
	}
	service, _, _ := reviewHistoryService(t)
	reviewHistoryCycle(t, service)
	at := time.Now().UTC()
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	var baseline uint64
	series := []string{}
	for cycle := 1; cycle <= 500; cycle++ {
		generation := productionFleetGeneration(fmt.Sprintf("cycle-%03d", cycle), at.Add(time.Duration(cycle)*30*time.Second), 12, 7, 85)
		service.captureIssueSet(generation)
		page, err := service.Issues(pinInventory(t.Context(), generation), IssueOptions{Broken: true, Limit: 5, IncludeChanges: true})
		if err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
		if len(page.Items) != 5 || page.Total != 84 {
			t.Fatalf("cycle %d: %d rows of %d broken, want 5 of 84", cycle, len(page.Items), page.Total)
		}
		if cycle%50 == 0 {
			now := heap()
			if cycle == 50 {
				baseline = now
			}
			series = append(series, fmt.Sprintf("%d:%.1fMiB", cycle, float64(now)/(1<<20)))
		}
	}
	final := heap()
	t.Logf("live heap after GC by cycle: %v", series)
	service.changes.mu.Lock()
	sets, seen := len(service.changes.issueSets), len(service.changes.firstSeen[service.indexScope()])
	service.changes.mu.Unlock()
	if sets != 1 || seen != 84 {
		t.Fatalf("after 500 cycles: %d issue sets, %d first-seen roots; want 1 and the 84 current roots", sets, seen)
	}
	const allowed = 4 << 20
	if final > baseline+allowed {
		t.Fatalf("live heap grew %.1f MiB from cycle 50 to cycle 500 (%v), want at most %d MiB", float64(final-baseline)/(1<<20), series, allowed>>20)
	}
}
