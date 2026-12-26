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
has ten tabs.

### Overview

The **Cluster health** header shows when the data was last updated and how many
workloads are broken or have warnings. Start with **Timeline** to review breaks
and related changes.

Below it are CPU and memory capacity, top pod usage, Helm releases, topology, and
service traffic. "In use" is what Pods consume now; "Reserved by requests" is
what they ask for. A value the cluster doesn't report shows as "Unavailable".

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
Each resource has a row on a shared time axis, with its changes, a red **break**
line, and a cross for each group of crashes. A crash shows the time of the last
termination Kubernetes recorded.

The shaded band **Look here for the cause** runs from 30 minutes before the break
to 2 minutes after it. Select a marker, then **Open resource** to inspect a
change. Open **Incomplete data** to see which history is missing.

![Timeline focused on Deployment shop/checkout with Deployment, ConfigMap checkout-cfg and HPA checkout-hpa lanes, change markers, the break line, crash markers, the shaded Look here for the cause band, and Logs at break below](../../docs/images/kubernetes-harness-timeline.png)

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
the first 20 Pods. **Previous** shows the logs of the containers before their
last restart and doesn't update. **Download** saves the retained
lines currently displayed, including active filters, rather than a complete log
archive.

![Logs tab of Deployment deploy-multi in namespace storefront, Live with All pods selected, merging lines from three Pods with Pod-name prefixes](../../docs/images/kubernetes-deployment-live-logs.png)

![Logs tab of StatefulSet sts-ordinals in namespace storefront, Live with All pods selected, merging lines from sts-ordinals-0, -1 and -2](../../docs/images/kubernetes-statefulset-live-logs.png)

### Nodes

Browse cluster nodes, readiness, and capacity. Select a node to inspect its
scheduled Pods across namespaces; both inventories use server pagination.

![Nodes list showing three Ready nodes (versus-docs-control-plane, versus-docs-worker, versus-docs-worker2), each with 8 CPU cores and 7.65 GiB](../../docs/images/kubernetes-harness-nodes.png)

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

See the request rate, errors, P95 latency, and data rate between services.
Filter by namespace and time window, and check the source and freshness before
you interpret a flow.

An empty cell means the traffic source doesn't send that value; it doesn't mean
zero. If the page shows a message instead of the table, it tells you what
the view needs.

![Service traffic from Istio, Up to date, with namespace and time-window filters and a shop/checkout to payments/checkout-api flow showing rate, errors and p95 latency; the Data rate cell is empty](../../docs/images/kubernetes-harness-traffic.png)

## Settings 

For connection settings, credentials, and permissions, see
[Configuration](/agent/kubernetes/configuration). To connect more than one
cluster, see [Multi-Cluster](/agent/kubernetes/multi-cluster).