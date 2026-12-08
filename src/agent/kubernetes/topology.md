# Kubernetes Topology

Open **Kubernetes** and select **Topology** (or press `g` then `p`). The map shows how your resources connect, one step at a time: first the namespaces, then the apps in one namespace, then one resource and what it links to.

> If the cluster is not available, see [Configuration](configuration.md). For more than one cluster, see [Multi-Cluster](multi-cluster.md).

The path above the map shows where you are, for example **Cluster** › `shop` › `checkout` › `checkout-api`. Select any earlier step to go back to it.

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

The map opens on one card per namespace. Each card shows the namespace name and its largest resource kinds with counts, for example `Pod 12 · Deployment 4`. Only the kinds shown in **Filters** are counted. A namespace that holds none of them is drawn faint with **No shown kinds**. Lines between namespaces are routes and Services that cross from one namespace to another.

Select a namespace card to see its apps.

![Namespaces level with the Filters panel on the left and one card per namespace counting the kinds shown](../../docs/images/kubernetes-topology-namespaces.png)

*Start from the namespaces, then open the one you want to look at.*

## See The Apps In A Namespace

Inside a namespace, related resources are grouped into app cards. Ingresses, Gateways and HTTPRoutes get cards of their own, so you can see where traffic enters.

- Select an **App** card to see the resources inside that app.
- Select a resource card to focus on it.
- **Unattached config and volumes** holds the ConfigMaps, Secrets and PersistentVolumeClaims that no workload uses.

A workload card includes its ReplicaSets, Pods and Jobs. The line under its name counts them, for example `Deployment · Pod 3 · ReplicaSet 1`.

![Apps level for the shop namespace with the Filters panel on the left, one app card, and the Gateway, HTTPRoute and Ingress entry-point cards that route to it](../../docs/images/kubernetes-topology-apps.png)

*Each app card stands for a group of related resources.*

## Large Namespaces

Every app is drawn, however many there are, and the map fits them to the screen.

- When you zoom out, app cards become plain tiles. Broken apps stay outlined in red with their names showing. Hover a tile, or zoom in, to see the other names.
- The line above the map counts what is drawn, for example `305 apps, 309 of 614 resources shown`. Hidden kinds are not counted as shown.
- In a very large view, over 5,000 cards, the line reads **Showing 5,000 of** *N*, and the most relevant cards are drawn first. Use **Find a resource** or **Filters** to reach the rest.

![A namespace with 305 apps drawn in full as tiles, with the broken apps outlined and named](../../docs/images/kubernetes-topology-large-namespace.png)

*Zoom in on any part of a large namespace, or search to jump to one app.*

## Focus On One Resource

Focus shows one resource in the middle of the map, highlighted, with the resources it links to around it.

1. Use **Hops** in the map toolbar to choose how far out to look: **1**, **2** or **3** steps from the resource.
2. Select a card to open its details.
3. In the details, select **Focus here** to move the focus to that resource.

![Focus on one Deployment with its neighbours one hop away and Hops set to 1](../../docs/images/kubernetes-topology-focus.png)

*Focus shows what a resource depends on and what depends on it.*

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
| **Hops** | How many steps it is from the resource in focus. |
| Folded kinds | How many ReplicaSets, Pods or Jobs the card includes. |

**Focus here** moves the focus to this resource. **Details** opens the resource's own drawer, the same one you get from **Workloads**. Close the details with the **×** button or **Escape**.

![Details panel for the Deployment in focus with Kind, Namespace, Health and its Pod count, and the Details button](../../docs/images/kubernetes-topology-details.png)

*The details panel keeps the map in view while you check one resource.*

## Read Cards And Lines

**Cards**

| What you see | Meaning |
| --- | --- |
| Red dot on the icon | The card, or something inside it, is critical. |
| Amber dot on the icon | Warning. |
| Red number on the right | How many broken workloads the card holds. |
| Highlighted icon | The resource in focus. |
| Outlined card | The card whose details are open. |
| Dashed card with **Outside** | A resource in another namespace that a route or Service links to. |
| **Other namespaces (not readable)** | Links from namespaces you cannot read. The card shows only how many links there are, for example `Links 3`, never names from those namespaces. |

**Lines**

The key under the map lists the line styles drawn on the current view.

| Line | Meaning |
| --- | --- |
| **Traffic** (solid) | Where requests go: **Routes to** (an Ingress, Gateway or route to a Service) and **Exposes** (a Service to its Pods). |
| **Owns** (thin) | **Manages** (a Deployment and its ReplicaSets) and **Scales** (an autoscaler and its target). |
| **Config** (dashed) | **Configures** (a ConfigMap or Secret) and **Uses** (a volume claim, for example). |
| **Not read** (faint, dashed) | One end could not be read, such as **Other namespaces (not readable)**. |

Hover a line, or tap it on a touch screen, to see its label, such as `Routes to`. A line that joins several links shows a count, such as `Configures · 3`. Hovering or selecting a card shows the labels of its lines.

## Move Around The Map

| Action | How |
| --- | --- |
| Move the map | Drag it, or use the arrow buttons in the toolbar. |
| Zoom | Pinch, or hold Ctrl and scroll. Or use **Zoom in** and **Zoom out** in the toolbar. The percentage between them shows the current zoom. |
| See every card | **Fit all**. The map also fits to the screen when it opens. |
| See where you are on a large map | **Overview map** shows a small view of the whole map in a corner. It is hidden while details are open. |

Scrolling without Ctrl scrolls the page, not the map.

## Go Back And Forward

Every level has its own address. Your browser's **Back** and **Forward** buttons move between the levels you opened, and you can share the link to show someone the same view. Changing hops, filters, the selected card or **Map**/**List** does not add a Back step.

## Map Or List

Use the **Map** / **List** switch next to the search box. The list shows the same cards as rows, with the same levels and actions:

| Level | Columns |
| --- | --- |
| Namespaces | **Namespace**, **Resources**, **Broken** |
| Apps | **Name**, **Kind**, **Health** |
| Focus | **Resource**, **Kind**, **Hops** |

Rows the map draws dashed (not read, or outside) are shown dimmed.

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
