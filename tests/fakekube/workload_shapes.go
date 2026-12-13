package fakekube

import (
	"fmt"
	"time"
)

// Workload shapes that real clusters have and that a map of owners and Pods
// must stay readable on. seedWorkloadShapes adds them next to any scenario
// (the -shapes flag), in namespaces of their own:
//
//	node-agents     a namespace that holds only a DaemonSet and its Pods
//	storefront      an Ingress, Services and six workloads: web keeps 1 live and
//	                9 older ReplicaSets; checkout is mid-rollout with 2 live
//	                ReplicaSets and 3 older ones; every Pod mounts the injected
//	                kube-root-ca.crt and istio-ca-root-cert, all six workloads
//	                use storefront-settings, and checkout and cart share
//	                checkout-flags; a bare Pod with no owner; a Pod whose
//	                ReplicaSet is not in the cluster
//	bulk            bulk-worker with 500 Pods, 12 of them broken late in name order
//	batch-reports   a CronJob with 36 Jobs (3 failed, one of them among the oldest),
//	                one Pod each
//
// The names and counts are what acceptance checks assert; change them together.
const (
	ShapesBulkPods         = 500
	ShapesBulkBrokenFirst  = 480
	ShapesBulkBroken       = 12
	ShapesCronJobJobs      = 36
	ShapesWebOldRevisions  = 9
	ShapesDaemonSetPods    = 3
	shapesSettingsConfig   = "storefront-settings"
	shapesFlagsConfig      = "checkout-flags"
	shapesBulkReplicaSet   = "bulk-worker-6c4f9d7b8"
	shapesWebLiveRevision  = 10
	shapesCheckoutRevision = 5
)

// ShapesFailedJobs are the Job indexes (0 is the oldest) that failed.
var ShapesFailedJobs = []int{2, 17, 33}

type shapeSeeder struct {
	store *Store
	now   time.Time
	err   error
}

func (s *shapeSeeder) put(resource, namespace, name string, object map[string]any) {
	if s.err == nil {
		s.err = putObject(s.store, resource, namespace, name, object)
	}
}

func (s *shapeSeeder) at(age time.Duration) string { return s.now.Add(-age).Format(time.RFC3339) }

func shapeOwner(apiVersion, kind, name string) map[string]any {
	return map[string]any{"apiVersion": apiVersion, "kind": kind, "name": name, "uid": shapeUID(kind, name), "controller": true}
}

func shapeUID(kind, name string) string { return "shape-" + kind + "-" + name }

// shapeVolumes mounts what a real Pod in an Istio mesh mounts: the token
// projection with kube-root-ca.crt, the mesh root certificate, and the app's
// own ConfigMaps.
func shapeVolumes(configs ...string) []any {
	volumes := []any{
		map[string]any{"name": "kube-api-access", "projected": map[string]any{"sources": []any{
			map[string]any{"serviceAccountToken": map[string]any{"path": "token", "expirationSeconds": 3607}},
			map[string]any{"configMap": map[string]any{"name": "kube-root-ca.crt", "items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}}}},
		}}},
		map[string]any{"name": "istiod-ca-cert", "configMap": map[string]any{"name": "istio-ca-root-cert"}},
	}
	for _, name := range configs {
		volumes = append(volumes, map[string]any{"name": name, "configMap": map[string]any{"name": name}})
	}
	return volumes
}

func shapePodSpec(node string, configs ...string) map[string]any {
	spec := map[string]any{
		"containers": []any{map[string]any{"name": "app", "image": "example.invalid/shape:v1"}},
		"volumes":    shapeVolumes(configs...),
	}
	if node != "" {
		spec["nodeName"] = node
	}
	return spec
}

func runningStatus() map[string]any {
	return map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		"containerStatuses": []any{map[string]any{"name": "app", "ready": true, "restartCount": 0, "state": map[string]any{"running": map[string]any{}}}}}
}

func (s *shapeSeeder) pod(namespace, name string, labels map[string]string, owner map[string]any, spec, status map[string]any, age time.Duration) {
	metadata := map[string]any{"uid": shapeUID("Pod", namespace+"-"+name), "labels": labels, "creationTimestamp": s.at(age)}
	if owner != nil {
		metadata["ownerReferences"] = []any{owner}
	}
	s.put("pods", namespace, name, map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": metadata, "spec": spec, "status": status})
}

// deployment writes a Deployment, one ReplicaSet per revision (replicas[i] for
// revision i+1, the last the newest) and the Pods of each live ReplicaSet.
// notReady Pods of the newest ReplicaSet run but are not ready.
func (s *shapeSeeder) deployment(namespace, name string, replicas []int, notReady int, configs ...string) {
	labels := map[string]string{"app": name, "app.kubernetes.io/name": name}
	desired, ready := 0, 0
	for _, count := range replicas {
		desired += count
	}
	ready = desired - notReady
	template := map[string]any{"metadata": map[string]any{"labels": labels}, "spec": shapePodSpec("", configs...)}
	s.put("deployments", namespace, name, map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"uid": shapeUID("Deployment", name), "labels": labels, "generation": len(replicas), "creationTimestamp": s.at(90 * 24 * time.Hour)},
		"spec":     map[string]any{"replicas": desired, "revisionHistoryLimit": 10, "selector": map[string]any{"matchLabels": labels}, "template": template},
		"status": map[string]any{"replicas": desired, "readyReplicas": ready, "availableReplicas": ready, "updatedReplicas": replicas[len(replicas)-1], "observedGeneration": len(replicas),
			"conditions": []any{map[string]any{"type": "Available", "status": "True", "reason": "MinimumReplicasAvailable"}}}})
	owner := shapeOwner("apps/v1", "Deployment", name)
	for index, count := range replicas {
		revision := index + 1
		hash := fmt.Sprintf("%s-%07x", name, 0x5c0f00+revision*7919)
		live := count
		readyHere := count
		if index == len(replicas)-1 {
			readyHere = count - notReady
		}
		s.put("replicasets", namespace, hash, map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet",
			"metadata": map[string]any{"uid": shapeUID("ReplicaSet", hash), "labels": labels, "ownerReferences": []any{owner},
				"annotations":       map[string]any{"deployment.kubernetes.io/revision": fmt.Sprint(revision)},
				"creationTimestamp": s.at(time.Duration(len(replicas)-index) * 24 * time.Hour)},
			"spec":   map[string]any{"replicas": live, "selector": map[string]any{"matchLabels": labels}, "template": template},
			"status": map[string]any{"replicas": live, "readyReplicas": readyHere, "availableReplicas": readyHere, "observedGeneration": 1}})
		rsOwner := shapeOwner("apps/v1", "ReplicaSet", hash)
		for position := 0; position < count; position++ {
			status := runningStatus()
			if index == len(replicas)-1 && position < notReady {
				status = map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "ContainersNotReady"}},
					"containerStatuses": []any{map[string]any{"name": "app", "ready": false, "restartCount": 0, "state": map[string]any{"running": map[string]any{}}}}}
			}
			s.pod(namespace, fmt.Sprintf("%s-%c%c%c%c%c", hash, 'a'+position%26, 'k'+position/26%10, 'p', 'q'+position%5, 'x'), labels, rsOwner,
				shapePodSpec(fmt.Sprintf("shapes-node-%d", position%3), configs...), status, time.Duration(len(replicas)-index)*24*time.Hour)
		}
	}
}

func seedWorkloadShapes(store *Store, now time.Time) error {
	s := &shapeSeeder{store: store, now: now.UTC().Truncate(time.Second)}
	for _, namespace := range []string{"node-agents", "storefront", "bulk", "batch-reports"} {
		s.put("namespaces", "", namespace, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"uid": shapeUID("Namespace", namespace), "labels": map[string]string{"fixture": "workload-shapes"}}, "status": map[string]any{"phase": "Active"}})
		for _, injected := range []string{"kube-root-ca.crt", "istio-ca-root-cert"} {
			s.put("configmaps", namespace, injected, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"uid": shapeUID("ConfigMap", namespace+"-"+injected)}, "data": map[string]string{"ca.crt": "synthetic"}})
		}
	}
	for index := 0; index < 3; index++ {
		s.put("nodes", "", fmt.Sprintf("shapes-node-%d", index), map[string]any{"apiVersion": "v1", "kind": "Node", "metadata": map[string]any{"uid": shapeUID("Node", fmt.Sprint(index)), "labels": map[string]string{"fixture": "workload-shapes"}},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "KubeletReady"}}}})
	}

	// node-agents: one DaemonSet, nothing else.
	agentLabels := map[string]string{"app": "log-shipper", "app.kubernetes.io/name": "log-shipper"}
	s.put("daemonsets", "node-agents", "log-shipper", map[string]any{"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"uid": shapeUID("DaemonSet", "log-shipper"), "labels": agentLabels, "generation": 1},
		"spec":     map[string]any{"selector": map[string]any{"matchLabels": agentLabels}, "template": map[string]any{"metadata": map[string]any{"labels": agentLabels}, "spec": shapePodSpec("")}},
		"status":   map[string]any{"desiredNumberScheduled": ShapesDaemonSetPods, "currentNumberScheduled": ShapesDaemonSetPods, "numberReady": ShapesDaemonSetPods, "numberAvailable": ShapesDaemonSetPods, "updatedNumberScheduled": ShapesDaemonSetPods, "observedGeneration": 1}})
	for index := 0; index < ShapesDaemonSetPods; index++ {
		s.pod("node-agents", fmt.Sprintf("log-shipper-%c%c7d2", 'b'+index, 'm'+index), agentLabels, shapeOwner("apps/v1", "DaemonSet", "log-shipper"), shapePodSpec(fmt.Sprintf("shapes-node-%d", index)), runningStatus(), 12*time.Hour)
	}

	// storefront: an Ingress to web, six workloads sharing one app ConfigMap.
	web := make([]int, ShapesWebOldRevisions+1)
	web[len(web)-1] = 3
	s.deployment("storefront", "web", web, 0, shapesSettingsConfig)
	s.deployment("storefront", "checkout", []int{0, 0, 0, 2, 2}, 1, shapesSettingsConfig, shapesFlagsConfig)
	s.deployment("storefront", "cart", []int{2}, 0, shapesSettingsConfig, shapesFlagsConfig)
	s.deployment("storefront", "search", []int{2}, 0, shapesSettingsConfig)
	s.deployment("storefront", "catalog", []int{2}, 0, shapesSettingsConfig)
	indexLabels := map[string]string{"app": "catalog-index", "app.kubernetes.io/name": "catalog-index"}
	s.put("statefulsets", "storefront", "catalog-index", map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"uid": shapeUID("StatefulSet", "catalog-index"), "labels": indexLabels, "generation": 1},
		"spec":     map[string]any{"replicas": 2, "serviceName": "catalog-index", "selector": map[string]any{"matchLabels": indexLabels}, "template": map[string]any{"metadata": map[string]any{"labels": indexLabels}, "spec": shapePodSpec("", shapesSettingsConfig)}},
		"status":   map[string]any{"replicas": 2, "readyReplicas": 2, "availableReplicas": 2, "currentReplicas": 2, "updatedReplicas": 2, "observedGeneration": 1}})
	for index := 0; index < 2; index++ {
		s.pod("storefront", fmt.Sprintf("catalog-index-%d", index), indexLabels, shapeOwner("apps/v1", "StatefulSet", "catalog-index"), shapePodSpec(fmt.Sprintf("shapes-node-%d", index), shapesSettingsConfig), runningStatus(), 40*time.Hour)
	}
	for _, name := range []string{shapesSettingsConfig, shapesFlagsConfig} {
		s.put("configmaps", "storefront", name, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"uid": shapeUID("ConfigMap", name)}, "data": map[string]string{"mode": "synthetic"}})
	}
	for _, name := range []string{"web", "checkout"} {
		s.put("services", "storefront", name, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"uid": shapeUID("Service", name)},
			"spec": map[string]any{"selector": map[string]string{"app": name}, "ports": []any{map[string]any{"port": 80}}}})
	}
	s.put("ingresses", "storefront", "storefront", map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress", "metadata": map[string]any{"uid": shapeUID("Ingress", "storefront")},
		"spec": map[string]any{"rules": []any{map[string]any{"host": "shop.example.invalid", "http": map[string]any{"paths": []any{
			map[string]any{"path": "/", "pathType": "Prefix", "backend": map[string]any{"service": map[string]any{"name": "web", "port": map[string]any{"number": 80}}}},
			map[string]any{"path": "/checkout", "pathType": "Prefix", "backend": map[string]any{"service": map[string]any{"name": "checkout", "port": map[string]any{"number": 80}}}},
		}}}}}})
	debugLabels := map[string]string{"run": "debug-shell"}
	s.pod("storefront", "debug-shell", debugLabels, nil, shapePodSpec("shapes-node-0"), runningStatus(), time.Hour)
	legacyLabels := map[string]string{"app": "legacy-runner"}
	s.pod("storefront", "legacy-runner-5f6d7-zq2xw", legacyLabels, shapeOwner("apps/v1", "ReplicaSet", "legacy-runner-5f6d7"), shapePodSpec("shapes-node-1"), runningStatus(), 30*time.Hour)

	// bulk: 500 Pods under one ReplicaSet; the broken ones sort last by name.
	bulkLabels := map[string]string{"app": "bulk-worker", "app.kubernetes.io/name": "bulk-worker"}
	bulkReady := ShapesBulkPods - ShapesBulkBroken
	bulkTemplate := map[string]any{"metadata": map[string]any{"labels": bulkLabels}, "spec": shapePodSpec("")}
	s.put("deployments", "bulk", "bulk-worker", map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"uid": shapeUID("Deployment", "bulk-worker"), "labels": bulkLabels, "generation": 1},
		"spec":     map[string]any{"replicas": ShapesBulkPods, "selector": map[string]any{"matchLabels": bulkLabels}, "template": bulkTemplate},
		"status": map[string]any{"replicas": ShapesBulkPods, "readyReplicas": bulkReady, "availableReplicas": bulkReady, "updatedReplicas": ShapesBulkPods, "unavailableReplicas": ShapesBulkBroken, "observedGeneration": 1,
			"conditions": []any{map[string]any{"type": "Available", "status": "True", "reason": "MinimumReplicasAvailable"}}}})
	s.put("replicasets", "bulk", shapesBulkReplicaSet, map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet",
		"metadata": map[string]any{"uid": shapeUID("ReplicaSet", shapesBulkReplicaSet), "labels": bulkLabels, "ownerReferences": []any{shapeOwner("apps/v1", "Deployment", "bulk-worker")}, "annotations": map[string]any{"deployment.kubernetes.io/revision": "1"}},
		"spec":     map[string]any{"replicas": ShapesBulkPods, "selector": map[string]any{"matchLabels": bulkLabels}, "template": bulkTemplate},
		"status":   map[string]any{"replicas": ShapesBulkPods, "readyReplicas": bulkReady, "availableReplicas": bulkReady}})
	s.put("services", "bulk", "bulk-worker", map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"uid": shapeUID("Service", "bulk-worker")},
		"spec": map[string]any{"selector": map[string]string{"app": "bulk-worker"}, "ports": []any{map[string]any{"port": 8080}}}})
	bulkOwner := shapeOwner("apps/v1", "ReplicaSet", shapesBulkReplicaSet)
	for index := 0; index < ShapesBulkPods; index++ {
		status, node := runningStatus(), fmt.Sprintf("shapes-node-%d", index%3)
		switch broken := index - ShapesBulkBrokenFirst; {
		case broken >= 0 && broken < 6:
			status = map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "ContainersNotReady"}},
				"containerStatuses": []any{map[string]any{"name": "app", "ready": false, "restartCount": 40 + broken,
					"state":     map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff", "message": "back-off 5m0s restarting failed container"}},
					"lastState": map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": 1, "finishedAt": s.at(2 * time.Minute)}}}}}
		case broken >= 6 && broken < 9:
			status = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "ContainersNotReady"}},
				"containerStatuses": []any{map[string]any{"name": "app", "ready": false, "restartCount": 0, "state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff", "message": "Back-off pulling image"}}}}}
		case broken >= 9 && broken < ShapesBulkBroken:
			node = ""
			status = map[string]any{"phase": "Pending", "conditions": []any{map[string]any{"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "message": "0/3 nodes are available: 3 Insufficient memory.", "lastTransitionTime": s.at(30 * time.Minute)}}}
		}
		s.pod("bulk", fmt.Sprintf("%s-w%03d", shapesBulkReplicaSet, index), bulkLabels, bulkOwner, shapePodSpec(node), status, 6*time.Hour)
	}

	// batch-reports: a CronJob that kept 36 Jobs.
	reportLabels := map[string]string{"app": "nightly-report", "app.kubernetes.io/name": "nightly-report"}
	jobTemplate := map[string]any{"spec": map[string]any{"backoffLimit": 0, "template": map[string]any{"metadata": map[string]any{"labels": reportLabels}, "spec": shapePodSpec("")}}}
	s.put("cronjobs", "batch-reports", "nightly-report", map[string]any{"apiVersion": "batch/v1", "kind": "CronJob",
		"metadata": map[string]any{"uid": shapeUID("CronJob", "nightly-report"), "labels": reportLabels},
		"spec":     map[string]any{"schedule": "0 * * * *", "successfulJobsHistoryLimit": 40, "failedJobsHistoryLimit": 5, "jobTemplate": jobTemplate},
		"status":   map[string]any{"lastScheduleTime": s.at(time.Hour)}})
	failed := map[int]bool{}
	for _, index := range ShapesFailedJobs {
		failed[index] = true
	}
	for index := 0; index < ShapesCronJobJobs; index++ {
		name := fmt.Sprintf("nightly-report-%d", 29150000+index*60)
		age := time.Duration(ShapesCronJobJobs-index) * time.Hour
		jobStatus := map[string]any{"succeeded": 1, "startTime": s.at(age), "completionTime": s.at(age - 2*time.Minute), "conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}
		podStatus := map[string]any{"phase": "Succeeded", "containerStatuses": []any{map[string]any{"name": "app", "ready": false, "restartCount": 0, "state": map[string]any{"terminated": map[string]any{"reason": "Completed", "exitCode": 0}}}}}
		if failed[index] {
			jobStatus = map[string]any{"failed": 1, "startTime": s.at(age), "conditions": []any{map[string]any{"type": "Failed", "status": "True", "reason": "BackoffLimitExceeded"}}}
			podStatus = map[string]any{"phase": "Failed", "containerStatuses": []any{map[string]any{"name": "app", "ready": false, "restartCount": 0, "state": map[string]any{"terminated": map[string]any{"reason": "Error", "exitCode": 2}}}}}
		}
		s.put("jobs", "batch-reports", name, map[string]any{"apiVersion": "batch/v1", "kind": "Job",
			"metadata": map[string]any{"uid": shapeUID("Job", name), "labels": reportLabels, "creationTimestamp": s.at(age), "ownerReferences": []any{shapeOwner("batch/v1", "CronJob", "nightly-report")}},
			"spec":     map[string]any{"completions": 1, "parallelism": 1, "backoffLimit": 0, "template": jobTemplate["spec"].(map[string]any)["template"]},
			"status":   jobStatus})
		s.pod("batch-reports", name+"-r7t2k", reportLabels, shapeOwner("batch/v1", "Job", name), shapePodSpec(fmt.Sprintf("shapes-node-%d", index%3)), podStatus, age)
	}
	return s.err
}
