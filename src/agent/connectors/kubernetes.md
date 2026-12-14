# Kubernetes Connector

Explore your Kubernetes environment in one place: cluster health and capacity, workloads, resource relationships, recent changes, Helm releases, and GitOps status.

This Kubernetes Connector supports the Harness dashboard and AI, enabling Site Reliability Engineers (SREs) to use the same cluster context within the DevOps Chat Agent. Begin with the dashboard to gain insights into a workload, and then go deeper into the details by engaging in the chat with the resource already attached.

## Get started

New to the connector? The [Kubernetes quickstart](/agent/kubernetes/quickstart)
runs Versus inside your cluster with `kubectl apply` or `helm install`, step by
step. For every setting and other auth modes, see
[Kubernetes Configuration](/agent/kubernetes/configuration).

## Harness Dashboard

Open **Connectors > Kubernetes** after connecting your cluster. The dashboard
has nine tabs; screenshots below use a synthetic cluster.

### Overview

The compact cluster header identifies the cluster and its **Snapshot**, broken
workloads, and warnings. Start with **Timeline** to review breaks and related
changes; CPU and memory capacity, inventory, and topology summaries appear below.
Usage and requests are separate; missing metrics are **Unavailable**.

![Kubernetes Overview with cluster health showing 3 broken and 2 warnings, a timeline of shop/checkout, payments/ledger-api and kube-system/node-agent, CPU and memory capacity, top pod usage, Helm releases, a Topology card with resource counts, and Service traffic](../../docs/images/kubernetes-harness-overview.png)

### Issues

Issues use the same workload rows as Overview, collapsed by default. Expand a
row to load its related changes and crash evidence. Filter by severity or
namespace and use pagination to browse more results. Select a workload name to
open details. **Timeline** focuses on that workload's break, and **Investigate**
opens Chat with its cluster and resource context. Open **Incomplete data** on a row
before interpreting incomplete history as an absence of changes.

![Issues with severity and namespace filters, shop/checkout expanded to show three preceding changes, OOMKilled on 6 pods and Error exit 1 on 1 pod, and Incomplete data buttons on the payments/ledger-api and kube-system/node-agent rows](../../docs/images/kubernetes-harness-issues.png)

### Timeline

Choose a time window, namespace, or resource kind to browse changes. From an
issue's **Timeline** action, the view focuses on that workload around its break.
Resource rows share a horizontal time axis with projected change labels, a red
**Break** line, and **Crash** groups at their actual last recorded termination
timestamps. Counts do not imply distinct crash times. The shaded suspect window
spans break minus 30 minutes through plus 2 minutes; **now** appears only when in
view. Select a marker, then **Open resource** to inspect a change. History warnings remain available through
**Incomplete data**, including when no markers are recorded in the selected window.

![Timeline focused on Deployment shop/checkout with Deployment, ConfigMap checkout-cfg and HPA checkout-hpa lanes, change markers, the break line, crash markers, the suspect window, and Logs at break below](../../docs/images/kubernetes-harness-timeline.png)

### Topology

Start with the namespace cards. Each card lists the resource kinds it holds and
marks broken workloads with a count. Select a card to open that namespace's map,
or use **Find a resource** to jump to one resource. **Map** and **List** switch
the view; the map is not paginated.

![Topology at cluster level: Find a resource search, Map and List toggle, the Filters panel with Refresh and kind counts, namespace cards with payments marking 2 broken workloads, and argocd, flux-system, inventory-only and kube-system greyed out with No shown kinds](../../docs/images/kubernetes-harness-namespaces.png)

The filter sidebar groups resource kinds and shows their counts. Ingress,
Gateway, HTTPRoute, Service, Deployment, and Pod are visible by default. Use
the eye icons to show or hide other kinds, or reveal all kinds at once.
**Refresh** in the filter panel reloads the map, and **Cluster** in the path
above it returns to the namespace cards. Scroll or use the pan arrows to move the
map, pinch or Ctrl + scroll to zoom, and **Fit all** to see every card.

Connections show which resources manage, expose, route to, or configure others.
Select a resource to open its details. ConfigMaps, Secrets and volumes that no
app uses are grouped in one **Unattached config and volumes** card; use
**Workloads** to browse every workload as a list. Kinds the connector cannot
read are greyed out with **no access** in the filter panel and are not drawn,
and a very large view draws the most relevant cards first. See
[Kubernetes Topology](/agent/kubernetes/topology) for filters, access limits
and large namespaces.

![Topology map of the shop namespace: the checkout Ingress connected by a traffic line to the checkout app with its Pod and Service, an Unattached config and volumes card, and the Cluster > Namespace shop path above the map](../../docs/images/kubernetes-harness-topology.png)

### Workloads

Search workloads and filter by kind, including Deployments, StatefulSets,
DaemonSets, Jobs, CronJobs, and Pods. Select a row to open its details. The list
scrolls within the panel and loads additional pages as requested.

![Workloads list with name search, namespace filter, kind tabs with counts, and rows showing namespace, kind and readiness](../../docs/images/kubernetes-harness-resources.png)

### Live logs

Deployment and StatefulSet details merge arriving logs across their owned Pods,
with **All pods** selected by default. Pod-name prefixes identify each line's
source; use the Pod picker to focus on one Pod and the text filter to narrow
the displayed lines. Newly owned Pods join the live view automatically, within
the stream's source limits. **Previous logs** reads a finite set of logs from
previous container instances, not a live stream. **Download** saves the retained
lines currently displayed, including active filters, rather than a complete log
archive.

![Logs tab of Deployment deploy-multi in namespace storefront, Live with All pods selected, merging lines from three Pods with Pod-name prefixes](../../docs/images/kubernetes-deployment-live-logs.png)

*Deployment live logs captured from a real local kind cluster with synthetic workloads.*

![Logs tab of StatefulSet sts-ordinals in namespace storefront, Live with All pods selected, merging lines from sts-ordinals-0, -1 and -2](../../docs/images/kubernetes-statefulset-live-logs.png)

*StatefulSet live logs captured from a real local kind cluster with synthetic workloads.*

### Nodes

Browse cluster nodes, readiness, and capacity. Select a node to inspect its
scheduled Pods across namespaces; both inventories use server pagination.

![Nodes list showing three Ready nodes (versus-docs-control-plane, versus-docs-worker, versus-docs-worker2), each with 8 cores and 7.65 GiB](../../docs/images/kubernetes-harness-nodes.png)

### Helm

Inspect release status, health, namespace, and revision. Expand a release to
view its revision history. This view shows release metadata, not chart values
or rendered manifests, and does not run Helm operations.

![Helm releases with the checkout release in shop, deployed and healthy at revision 2, expanded to show revision 2 deployed and revision 1 failed](../../docs/images/kubernetes-harness-helm.png)

### GitOps

Review discovered Argo CD and Flux applications, including sync state, health,
and revision. The **Argo Rollouts** section automatically lists detected
Rollouts and their strategy, progress, and canary weight.

If the relevant APIs are not installed or cannot be read, the page explains
what is unavailable instead of showing an empty successful result.

![GitOps applications with an Argo CD and a Flux checkout application and their sync, health and revision, plus an Argo Rollout for shop/checkout at canary step 1 of 2 with 50% weight and its stable and canary ReplicaSets](../../docs/images/kubernetes-harness-gitops.png)

### Traffic

> **Enterprise**

See observed service-to-service request rates, error rates, latency, and
bytes per second where the source provides them. Filter by namespace and time
window; check the source and freshness before interpreting a flow. Without
supported telemetry, the page shows an unavailable state rather than inventing
connections. Individual metrics remain **Unavailable** when unsupported by
the source.

![Service traffic from Istio, Fresh, with namespace and time-window filters and a shop/checkout to payments/checkout-api flow showing rate, errors and p95 latency; Bytes/s is Unavailable](../../docs/images/kubernetes-harness-traffic.png)

## Settings 

For connection settings, credentials, and permissions, see
[Configuration](/agent/kubernetes/configuration). To connect more than one
cluster, see [Multi-Cluster](/agent/kubernetes/multi-cluster).