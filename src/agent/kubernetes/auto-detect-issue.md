# Automatically Detect Kubernetes Issues

Open **Kubernetes** and select the cluster and namespace you want to investigate.  Use **Issues** to find affected Kubernetes resources, then **Timeline** to examine changes, crashes, and logs around the break.

> If the cluster is not available, see [Configuration](configuration.md). For more than one cluster, see [Multi Cluster](multi-cluster.md).

Review an example: in the `shop` namespace, the **Deployment** `checkout` is in CrashLoopBackOff, with OOMKilled terminations and restarts. An image update from `v41` to `v42`, a ConfigMap change, and a scaling change precede the break.

## Triage In Issues

Open **Issues** to review the severity, resource kind, namespace/name, issue description, how many Pods or nodes are affected, and break or first-seen time. Start with critical issues, then examine warnings such as "Pods unavailable" or "Rollout is stuck".

![Issues list with severity counts, critical shop/checkout and kube-system/node-agent, warnings for payments/ledger-api and shop/cart, and Incomplete data buttons on two rows](../../docs/images/kubernetes-auto-detect-issues-overview.png)

*Issues brings the affected workloads together before you open individual Pods.*

**Expand The Evidence**

Expand `checkout` with the row's chevron. Review the preceding changes and how long before or after the break each was recorded. On a narrow screen, **more changes** opens the focused Timeline instead of listing every change in the row.

![Expanded shop/checkout issue showing the HPA, ConfigMap and image changes 2 to 4 minutes before the break, OOMKilled on 6 pods, Error exit 1 on 1 pod, and restart and warning-event counts](../../docs/images/kubernetes-auto-detect-issues-details.png)

*The expanded row connects workload identity, change timing, and crash evidence without declaring a cause.*

## Alerts

**Alert on new issues** is off by default for each cluster and requires continuous change capture. **Critical** sends critical issues only; **Warning** sends warning and critical issues.

![Issues with Alert on new issues switched on and Critical selected, noting that Critical sends critical issues only](../../docs/images/kubernetes-auto-detect-issue-alerts.png)

*Alerts are enabled for critical issues only; warning issues remain visible in the list.*

Alerts use your configured notification channels and on-call routing. With `public_host` configured, alert links open the issue's **Timeline** or **DevOps Agent** investigation. The agent link prefills context without sending a message.

![Kubernetes issue alert delivery from detection through notification channels to Timeline or DevOps Agent](../../docs/images/kubernetes-issue-alert-flow.svg)

*Delivery connects a newly detected issue to notification channels and investigation context.*

## Reconstruct The Incident In Timeline

Choose a time range: **15m**, **1h**, **6h**, **24h**, **7d**, **30d**,
**90d**, or **All saved**. Filter by namespace, kind or resource to narrow the
history.

Issues and Timeline evidence is captured even without an open browser or enabled
issue alerts. File and PostgreSQL storage preserve new captures across restarts;
coverage depends on capture mode, permissions, uptime and the
[storage policy](configuration.md#history-storage). Missing intervals do not mean
nothing failed.

**Issues** shows what is broken now. Timeline history can list the same problem
more than once and includes problems that are resolved, so don't read its totals
as current counts.

![Timeline Breaks and changes list for the shop namespace over one hour: three changes and one break, newest first, with All and Breaks only](../../docs/images/kubernetes-auto-detect-timeline-overview.png)

*The list shows when changes and breaks occurred across the selected scope.*

### Read Lanes And Markers

Each lane identifies a resource kind, name, and namespace. Change markers, crash markers, the **break** line, and **now** share a time axis. Select a marker or its label to inspect details; closely spaced events may be grouped together.

![Timeline focused on Deployment shop/checkout with change markers, the break line, the shaded Look here for the cause band, crash markers, the log window, and the Log lines lane](../../docs/images/kubernetes-auto-detect-timeline-focus.png)

*Focus on checkout to compare the image and configuration changes with the recorded break and terminations.*

An image-change marker can show `v41` to `v42`. Open its details and **Open resource** to inspect the resource's **Timeline** history. Compare the recorded fields' before/after values with the last known healthy version.

![Change details for the checkout image update from v41 to v42, with its time and Open resource](../../docs/images/kubernetes-auto-detect-change-compare.png)

*Compare the recorded image change before deciding whether the rollout needs further investigation.*

### Inspect A Crash

Select a crash marker to see the container, Pod, termination reason, exit code, and time. **Open pod** opens that specific Pod. **Logs before crash** selects that Pod, switches to **Previous container**, and sets the log window to the five minutes ending at the selected crash.

![Crash popover for api OOMKilled, exit 137 on checkout-removed-pod-0, with Logs before crash and Open pod actions](../../docs/images/kubernetes-auto-detect-crash-actions.png)

*Go directly from a termination to the previous container's available output.*

## Read Logs Around The Break

In a focused workload Timeline with an available break time, **Logs at break** shows a bounded window, initially five minutes before through two minutes after the break. The **Log lines** lane shows per-minute volume with errors in red. Use it to locate a burst, then read the actual messages before drawing a conclusion.

![Logs at break with one Pod and Previous container selected, Errors and Warnings filters, search, Top messages, Sources, and Crashes with an Incomplete data button](../../docs/images/kubernetes-auto-detect-log-filters.png)

*Narrow the logs to the Pods, container output, and messages relevant to the failure.*

| Control or detail | How to use it | What it helps answer |
| --- | --- | --- |
| **All pods** and Pod chips | Select one or more Pods, or return to all available Pods. | Is the failure isolated to one replica? |
| **Merged**, **Previous container**, **Current** | Choose the available container output to examine. | Did the message come before the restart or from the replacement container? |
| **Errors** and **Warnings** | Toggle the severity filter; select it again to clear it. | Which messages deserve a closer look? |
| **Search in window** | Search within the selected log interval. Clear it to restore other messages. | Are timeout, memory, or startup messages present? |
| **Top messages** | Review repeated message patterns and their counts. | Is one failure repeated, or are there several distinct symptoms? |
| **Load more logs** | Load the next page with the current window and filters. | Are matching lines still waiting to be loaded? |
| **Expand logs** | Open the larger log viewer. | Do long messages need more room? |

### Handle Missing History

When a lightbulb appears next to Logs at break, click it to open the "Some logs are missing" box. It gives the reason, such as repeated restarts, a deleted Pod, rotated logs, a late capture, or missing read permission. Kubernetes may retain only the last previous container's output; selecting an older crash cannot recreate logs that are no longer available.

![Logs at break with the Some logs are missing tip open: the container restarted more than once since the break, with Link a source in cluster settings](../../docs/images/kubernetes-auto-detect-break-logs.png)

*Open the lightbulb tip before treating missing messages as evidence that nothing failed.*

The box shows **Link a source in cluster settings** only when a linked source can help; see [Linked Source And Wait For Logs](#linked-source-and-wait-for-logs).

**Link a source in cluster settings** opens this cluster's Settings view. You can also open it with the **Settings** gear at the far right of the Kubernetes tab bar. Under Log capture at break, select a configured log source, check its Kubernetes field mapping and workload scope, then click **Test link**. Click **Use this source** to link it, or **Save** if it is already linked.

A successful preview does not guarantee complete incident history. See [linked-source settings](configuration.md#linked-break-log-source).

![Cluster Settings view with a linked Loki source, the Where Versus reads logs order, namespace, Pod and container label mapping, Test link, and Wait for logs](../../docs/images/kubernetes-auto-detect-agent-link.png)

*Link a log source in Settings only when the incident window needs more history.*

### Linked Source And Wait For Logs

When logs are missing around a break, Versus searches the linked source for the
same time window. Lines from a deleted Pod appear if Versus saw that Pod before
it was deleted; a Pod Versus never saw remains a gap.

A linked source can also fill a gap left by repeated restarts, as long as
Kubernetes reported each restart. When it didn't, the box reads "The container
restarted in this gap without Kubernetes reporting it, so a linked log source
can't fill it." and hides the link action. If Kubernetes reports the restart
later, the action returns.

While the linked source may still be receiving lines, the panel says, for example,
"Waiting for loki to receive the logs, about 20 s." It counts down to
the end of the window plus the source's usual delay:
Loki **30s**; Elasticsearch, SigNoz and Graylog **60s**; CloudWatch Logs and Splunk
**120s**. It is an estimate, so some lines can arrive later. To
change it, set [Wait for logs](configuration.md#linked-break-log-source).

While the panel is open, Versus checks again after **15s**, then **30s**, then
every **60s**, for at most **5 minutes**. Reopen the panel to start checking
again. New lines appear without changing your filters, selection or scroll
position.

Each search reads at most **6,000 lines** from the linked source. In a busier
window, the lines beyond that show as gaps. Versus keeps an excerpt of the break
window under the [break-log evidence limits](configuration.md#break-log-evidence-limits).

## Check The Workload Now

Use **Open live logs** to open the workload's **Logs** tab. It opens with the most recent lines, then adds new lines as the containers write them, with the status **Live**. To see older lines, choose a time under **Since** and select **Load**.

The view keeps following until you pause it or close the drawer. **Ended** means the containers have finished and no more lines will arrive. **Stopped** means Versus reached a reading limit: open the **More log actions** menu and select **Reload logs** to continue.

![Logs tab of Deployment checkout in shop, status Live, with All pods and Current selected and Since set to 1h](../../docs/images/kubernetes-auto-detect-live-logs.png)

*Compare recent workload output with the messages captured around the break.*

Use **Ask chat** from **Logs at break** to carry the workload and selected time window into an investigation. For example: "Compare checkout's OOMKilled evidence with the v41 to v42 image change and available logs in this window. What should I verify next, and what evidence is missing?" This supplies investigation context.

Keep the distinction between what was observed, what may explain it, and what you verified after remediation. This makes the investigation useful even when some historical evidence is unavailable.

### First sync and data age

While Versus reads the cluster for the first time, the page shows each step and
how many resource types it has read. The bar counts resource types, not the time
left. CPU and memory usage can arrive after the page opens.

**Last synced** in the top bar is the age of the data, not how long the sync took.
