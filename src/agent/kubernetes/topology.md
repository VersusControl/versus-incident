# Kubernetes Topology

Open **Kubernetes** and select **Topology** (or press `g` then `p`). The map shows how your resources connect, one step at a time: first the namespaces, then the apps in one namespace, then one resource and what it links to.

> If the cluster is not available, see [Configuration](configuration.md). For more than one cluster, see [Multi-Cluster](multi-cluster.md).

The path above the map shows where you are, for example **Cluster** › Namespace `storefront` › App `web` › Deployment `web`. A resource opened from a direct link shows a shorter path, such as **Cluster** › Deployment `web`. Select any earlier step to go back to it.

## Filter What You See

The **Filters** panel on the left of the map chooses which resource kinds the map draws. It stays in place at every level.

Kinds are grouped under **Networking**, **Workloads**, **Configuration** and **Other**. Each row shows how many resources of that kind are in the current view: the whole cluster, one namespace, or the resource in focus.

| Control | What it does |
| --- | --- |
| Eye toggle on a row | Shows or hides that kind. |
| **Show all** (eye) | Shows every kind. |
| **Hide all** (crossed-out eye) | Hides every kind. |
| **Refresh** | Reloads the map now. |
| Collapse button | Folds the panel to give the map more room. Select it again to open the panel. |

By default the map shows **Ingress**, **Gateway**, **HTTPRoute**, **Service**, **Deployment** and **Pod**. Turn on **ConfigMap** or **ReplicaSet**, for example, when you need them.

Your choice is kept in the page address, so it stays as you move between levels, and a link you share opens with the same filters.

A kind Versus is not allowed to read is greyed out with **no access** and has no toggle. Resources of that kind are not drawn on the map.

![Filters panel with kinds grouped under Networking, Workloads and Configuration, counts and eye toggles, and Secret greyed out with no access](../../docs/images/kubernetes-topology-filters.png)

*Start with the default kinds, then turn on what you need.*

## See Your Namespaces

The map opens on one card per namespace. Each card shows the namespace name and its largest resource kinds with counts, for example `Pod 12 · Deployment 4`. Only the kinds shown in **Filters** are counted. A namespace with nothing to open under the current filters is greyed out and can't be selected, for example one that reads **No shown kinds**. Lines between namespaces are routes and Services that cross from one namespace to another.

Select a namespace card to see its apps.

![Namespaces level for cluster prod-eu-a with 19 namespaces and 1,814 of 2,033 resources shown: each card counts its Pods, Deployments and Services, namespaces with problems carry a red or amber dot and a count, and batch-reports, ingress-nginx, monitoring and node-agents are greyed out](../../docs/images/kubernetes-topology-namespaces.png)

*Start from the namespaces, then open the one you want to look at.*

## See The Apps In A Namespace

Inside a namespace, related resources are grouped into app cards. Ingresses, Gateways and HTTPRoutes get cards of their own, so you can see where traffic enters.

- Select an **App** card to see the resources inside that app.
- Select a resource card to focus on it.
- **Unattached config and volumes** holds the ConfigMaps, Secrets and PersistentVolumeClaims that no workload uses.

A card that would open nothing under the current filters is greyed out and can't be selected. For example, an app whose only workload is a DaemonSet stays greyed while **DaemonSet** is hidden, even if it counts Pods. Show that kind in **Filters** to open it.

A workload card shows its replicas on the line under its name:

| Workload | Line under the name | Turns red when |
| --- | --- | --- |
| Deployment, StatefulSet, ReplicaSet | `Deployment · 2/3 ready` (ready / desired replicas) | Fewer are ready than desired. |
| DaemonSet | `DaemonSet · 4/5 ready` (ready / scheduled Pods) | Fewer are ready than scheduled. |
| Job | `Job · 1/3 done` (succeeded / completions), or `Job · 2 done` when the Job sets no completions | The Job has failed Pods. A Job that is still running is not red. |

A number the cluster does not report reads 0. Open a workload to see its ReplicaSets and Pods.

![Apps level for the storefront namespace with 12 apps and 25 of 48 resources shown: the storefront Ingress routes to the web and checkout app cards, checkout shows a warning dot and 1 broken workload, and the cart, catalog, debug-shell, legacy-runner and search apps sit below with catalog-index greyed out](../../docs/images/kubernetes-topology-apps.png)

*Each app card stands for a group of related resources.*

## Large Namespaces

Every app is drawn, however many there are, and the map fits them to the screen.

- When you zoom out, app cards become plain tiles. Broken apps stay outlined in red with their names showing. Hover a tile, or zoom in, to see the other names.
- The line above the map counts what is drawn, for example `305 apps, 610 of 915 resources shown`. Hidden kinds are not counted as shown.
- In a very large view, over 5,000 cards, the line reads **Showing 5,000 of** *N*, and the most relevant cards are drawn first. Use **Find a resource** or **Filters** to reach the rest.

![The reports namespace zoomed out to 21 percent with 305 apps and 610 of 915 resources shown: the apps drawn as plain tiles, with the 4 broken apps report-007, report-042, report-137 and report-251 outlined in red and named](../../docs/images/kubernetes-topology-large-namespace.png)

*Zoom in on any part of a large namespace, or search to jump to one app.*

## Focus On One Resource

Focus shows one resource in the middle of the map, highlighted, with what it uses and what uses it, one step each way. For a workload, the map also draws what it runs.

1. Select a resource card to focus on it.
2. Select a card to open its details.
3. In the details, select **Focus here** to move the focus to that resource.

![Focus on Deployment web with ReplicaSet and ConfigMap shown in Filters and 18 of 18 resources shown: Shared config (3) and the web Service above the Deployment at 3/3 ready, its current ReplicaSet at 3/3 ready beside a 9 older revisions card, and three Running Pods below](../../docs/images/kubernetes-topology-focus.png)

*A Deployment in focus, with what configures it, what exposes it and what it runs.*

### What A Workload Runs

Under a workload in focus, the map draws the chain of what it owns. The chain follows **Filters**: a kind you hide is skipped.

| Resource in focus | What the map draws |
| --- | --- |
| Deployment | Its current ReplicaSet, or both during a rollout, then the Pods. With **ReplicaSet** hidden (the default), the Pods hang straight under the Deployment. |
| StatefulSet, DaemonSet, ReplicaSet, Job | Its Pods, and its owner above it (a ReplicaSet's Deployment, a Job's CronJob). |
| CronJob | Its recent Jobs, when **Job** is shown, then their Pods. |
| Pod | Its owners above it: ReplicaSet and Deployment, or Job and CronJob. |

- **Pods** are drawn while **Pod** is shown. Each Pod card shows its status and restarts, for example `Pod · CrashLoopBackOff · 4 restarts`.
- **Up to 30 Pods** per workload are drawn, broken ones first. The rest are one card, **+*N* more Pods**. Select it to open **Workloads**, filtered to the Pods that workload runs. A CronJob's Jobs work the same way, with **+*N* more Jobs**.
- **Older revisions:** ReplicaSets a Deployment no longer uses are one muted card, ***N* older revisions**, while **ReplicaSet** is shown.
- Pod and ReplicaSet cards show the part of the name after the workload's name, for example `7d9f6c8b5-x2k4p` under `web`. The details show the full name.
- If Versus is not allowed to read a kind in the chain, such as Pods, the map draws one **Not read** card in its place.

### Shared Config

ConfigMaps and Secrets that many workloads mount are folded into one muted card, **Shared config (*N*)**, with a single line to the resource in focus. This covers:

- the certificate bundles a cluster or service mesh puts in each namespace: `kube-root-ca.crt`, `istio-ca-root-cert` and `openshift-service-ca.crt`;
- any ConfigMap or Secret used by 5 or more workloads in the namespace.

Select the card to list its members in the details. A ConfigMap or Secret that fewer workloads use keeps its own card.

## Find A Resource

Type at least two characters in **Find a resource** above the map. The list shows up to 20 matches with their kind and namespace, exact names first. Select a match, or use the arrow keys and **Enter**, to focus on it. **Escape** closes the list.

![Find a resource search box with matches listed by name, kind and namespace](../../docs/images/kubernetes-topology-search.png)

*Search jumps straight to a resource in any namespace you can read.*

## Read A Resource's Details

At the focus level, select a card to open its details on the right side of the map. The details show:

| Field | Meaning |
| --- | --- |
| **Kind** | The resource kind. |
| **Namespace** | Where the resource lives. |
| **Health** | `ok`, `warning` or `critical`, including any Pods inside the card. |
| **Replicas** | Ready / desired for a workload, or done for a Job, as on the card. |
| **Status** and **Restarts** | For a Pod: its state, such as `Running` or `CrashLoopBackOff`, and how many times its containers restarted. |
| Folded kinds | How many ReplicaSets, Pods or Jobs the card includes. |
| Members | For **Shared config**: each ConfigMap or Secret it holds. |

![Details for Deployment web in the storefront namespace: Kind Deployment, Health ok, Replicas 3/3 ready and a Details button, beside the focused Deployment with its Service and three Running Pods, 5 of 18 resources shown](../../docs/images/kubernetes-topology-details.png)

*The details panel for the resource in focus.*

**Focus here** moves the focus to this resource; it is not shown for the resource already in focus. **Details** opens the resource's own drawer, the same one you get from **Workloads**. Close the details with the **×** button or **Escape**.

## Read Cards And Lines

**Cards**

| What you see | Meaning |
| --- | --- |
| Red dot on the icon | The card, or something inside it, is critical. |
| Amber dot on the icon | Warning. |
| Red number on the right | How many broken workloads the card holds. |
| Highlighted icon | The resource in focus. |
| Outlined card | The card whose details are open. |
| Greyed card | Nothing to open under the current filters. It can't be selected. |
| Muted card | Several resources folded into one: **Shared config**, ***N* older revisions** or **+*N* more Pods**. |
| Red replica count | Fewer replicas ready than desired, or a Job with failed Pods. |
| Dashed card with **Outside** | A resource in another namespace that a route or Service links to. |
| **Other namespaces (not readable)** | Links from namespaces you cannot read. The card shows only how many links there are, for example `Links 3`, never names from those namespaces. |

**Lines**

The key under the map lists the line styles drawn on the current view.

| Line | Meaning |
| --- | --- |
| **Traffic** (solid) | Where requests go: **Routes to** (an Ingress, Gateway or route to a Service) and **Exposes** (a Service to its Pods). |
| Thin, no key | **Owns** (a workload and what it runs, such as a Deployment and its Pods) and **Scales** (an autoscaler and its target). |
| **Config** (dashed) | **Configures** (a ConfigMap or Secret) and **Uses** (a volume claim, for example). |
| **Not read** (faint, dashed) | One end could not be read, such as **Other namespaces (not readable)**. |

Hover a line, or tap it on a touch screen, to see its label, such as `Routes to`. A line that joins several links shows a count, such as `Configures · 3`. Hovering or selecting a card shows the labels of its lines.

## Move Around The Map

| Action | How |
| --- | --- |
| Move the map | Scroll, or scroll with two fingers on a trackpad. With a mouse, hold Shift and scroll to move sideways. Or use the arrow buttons in the toolbar. On a touch screen, drag with one finger. |
| Zoom | Pinch, or hold Ctrl and scroll. Or use **Zoom in** and **Zoom out** in the toolbar. The percentage between them shows the current zoom. |
| See every card | **Fit all**. The map also fits to the screen when it opens. |
| See where you are on a large map | **Overview map** shows a small view of the whole map in a corner. It is hidden while details are open. |

The key under the map reminds you: **Scroll to move, pinch or Ctrl + scroll to zoom**. Dragging with a mouse does not move the map.

## Go Back And Forward

Every level has its own address. Your browser's **Back** and **Forward** buttons move between the levels you opened, and you can share the link to show someone the same view. Changing filters, the selected card or **Map**/**List** does not add a Back step.

## Map Or List

Use the **Map** / **List** switch next to the search box. The list shows the same cards as rows, with the same levels and actions:

| Level | Columns |
| --- | --- |
| Namespaces | **Namespace**, **Resources**, **Broken** |
| Apps | **Name**, **Kind**, **Health** |
| Focus | **Resource**, **Kind**, **Health** |

Rows the map draws dashed (not read, or outside) are shown dimmed. Rows the map greys out can't be selected. The Focus list includes the Pods under a workload, and the **+*N* more** row opens **Workloads** as the card does.

**On a phone**, Topology opens in the List view. The second column moves under each name, and details open as a sheet over the lower part of the screen. Switch to **Map** at any time.

## Download The Map

Select **Download** in the map toolbar, then **PNG image** or **SVG image**. The file holds the whole map, not only the part on screen, in your current light or dark theme. If a map is too large for a PNG, download the SVG instead.

## Live Updates

The map refreshes by itself when the cluster changes. Cards keep their place unless a card or line is added or removed.

| Message | Meaning |
| --- | --- |
| **Checking access to stored data…** | Versus is still preparing after a start. The map appears when it is ready. |
| **Couldn't refresh — showing data as of** *time* | The last refresh failed. The map you see is from that time. |
| **Couldn't load the map** | Select **Retry**. |
| **No longer in this cluster** | The resource or app was deleted. Select **Back to** to return to the namespace. |
| **No access to** *namespace* | You cannot read that namespace. Select **Back to namespaces**. |

If Versus can read only some namespaces and the namespace map is empty, the page lists the namespaces you can open as buttons.
