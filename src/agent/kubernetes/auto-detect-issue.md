# Automatically Detect Kubernetes Issues

Open **Kubernetes** and select the cluster and namespace you want to investigate.  Use **Issues** to find affected Kubernetes resources, then **Timeline** to examine changes, crashes, and logs around the break.

> If the cluster is not available, see [Configuration](configuration.md). For more than one cluster, see [Multi Cluster](multi-cluster.md).

Review an example: in the `shop` namespace, the **Deployment** `checkout` is in CrashLoopBackOff, with OOMKilled terminations and restarts. An image update from `v41` to `v42`, a ConfigMap change, and a scaling change precede the break.

## Triage In Issues

Open **Issues** to review the severity, resource kind, namespace/name, issue description, affected count, and break or first-seen time. Start with critical issues, then examine warnings such as unavailable Pods or a stalled rollout.

![Issues list with severity counts, critical shop/checkout and kube-system/node-agent, warnings for payments/ledger-api and shop/cart, and Incomplete data buttons on two rows](../../docs/images/kubernetes-auto-detect-issues-overview.png)

*Issues brings the affected workloads together before you open individual Pods.*

**Expand The Evidence**

Expand `checkout` with the row's chevron. Review the preceding changes and how long before or after the break each was recorded. On a narrow screen, **more changes** opens the focused Timeline instead of listing every change in the row.

![Expanded shop/checkout issue showing the HPA, ConfigMap and image changes 2 to 4 minutes before the break, OOMKilled on 6 pods, Error exit 1 on 1 pod, and restart and warning-event counts](../../docs/images/kubernetes-auto-detect-issues-details.png)

*The expanded row connects workload identity, change timing, and crash evidence without declaring a cause.*

## Alerts

**Alert on new issues** is off by default for each cluster and requires continuous change capture. **Critical** sends critical issues only; **Warning** sends warning and critical issues.

![Issues with Alert on new issues switched on and Critical selected, noting that Critical sends critical issues only](../../docs/images/kubernetes-auto-detect-issue-alerts.png)

*Synthetic demonstration data: alerts are enabled for critical issues only; warning issues remain visible in the list.*

Alerts use your configured notification channels and on-call routing. With `public_host` configured, alert links open the issue's **Timeline** or **DevOps Agent** investigation. The agent link prefills context without sending a message.

![Kubernetes issue alert delivery from detection through notification channels to Timeline or DevOps Agent](../../docs/images/kubernetes-issue-alert-flow.svg)

*Delivery connects a newly detected issue to notification channels and investigation context.*

## Reconstruct The Incident In Timeline

The existing Timeline time selector supports **15m**, **1h**, **6h**, **24h**,
**7d**, **30d**, **90d**, and **All retained**. Namespace, kind and resource
filters still narrow the history; the resource drawer also supports retained
ranges. A time range selects captured evidence, not a retention policy.

Issues and Timeline evidence is captured even without an open browser or enabled
issue alerts. File and PostgreSQL storage preserve new captures across restarts;
coverage depends on capture mode, permissions, uptime and the
[storage policy](configuration.md#history-storage). Missing intervals do not mean
nothing failed.

Current Issues and active broken-workload counts describe the current snapshot.
Historical issue observations may include repeated observations and resolved
occurrences; historical totals are not current active counts. History remains
subject to current product permissions and Kubernetes cluster/namespace authority.

![Timeline Breaks and changes list for the shop namespace over one hour: three changes and one break, newest first, with All and Breaks only](../../docs/images/kubernetes-auto-detect-timeline-overview.png)

*The list shows when changes and breaks occurred across the selected scope.*

### Read Lanes And Markers

Each lane identifies a resource kind, name, and namespace. Change markers, crash markers, the **break** line, and **now** share a time axis. Select a marker or its label to inspect details; closely spaced events may be grouped together.

![Timeline focused on Deployment shop/checkout with change markers, the break line, the suspect window, crash markers, the log window, and the Log lines lane](../../docs/images/kubernetes-auto-detect-timeline-focus.png)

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

![Logs at break with one Pod and Previous container selected, Errors and Warnings filters, search, Top messages, Sources, and Captured crash evidence with an Incomplete data button](../../docs/images/kubernetes-auto-detect-log-filters.png)

*Narrow the logs to the Pods, container output, and messages relevant to the failure.*

| Control or detail | How to use it | What it helps answer |
| --- | --- | --- |
| **All pods** and Pod chips | Select one or more Pods, or return to all available Pods. | Is the failure isolated to one replica? |
| **Merged**, **Previous container**, **Current** | Choose the available container output to examine. | Did the message come before the restart or from the replacement container? |
| **Errors** and **Warnings** | Toggle the severity filter; select it again to clear it. | Which messages deserve a closer look? |
| **Search in window** | Search within the selected log interval. Clear it to restore other messages. | Are timeout, memory, or startup messages present? |
| **Top messages in window** | Review repeated message patterns and their counts. | Is one failure repeated, or are there several distinct symptoms? |
| **Load more logs** | Load the next page with the current window and filters. | Are matching lines still waiting to be loaded? |
| **Expand logs** | Open the larger log viewer. | Do long messages need more room? |

### Handle Missing History

Open **Log coverage tip** when the lightbulb appears. It explains why part of the requested interval is unavailable, such as repeated restarts, a deleted Pod, rotated logs, a late capture, or missing read permission. Kubernetes may retain only the last previous container's output; selecting an older crash cannot recreate logs that are no longer available.

![Logs at break with the coverage tip open: some logs are not available from Kubernetes because the container restarted more than once since the break, with Link a source in cluster settings](../../docs/images/kubernetes-auto-detect-break-logs.png)

*Check the coverage tip before treating missing messages as evidence that nothing failed.*

The tip shows **Link a source in cluster settings** only when a linked source can help. When no open gap can be filled by a linked source, the tip instead reads "This gap includes restarts Kubernetes didn't report, so a linked log source can't fill it." and the action is hidden; see [Linked Source And Ingestion Delays](#linked-source-and-ingestion-delays).

**Link a source in cluster settings** opens this cluster's Settings view. You can also open it with the **Settings** gear at the far right of the Kubernetes tab bar. Under Log capture at break, select a configured log source, check its Kubernetes field mapping and workload scope, then use **Test link** and **Save**.

A successful preview does not guarantee complete incident history. See [linked-source settings](configuration.md#linked-break-log-source).

![Cluster Settings view with a linked Loki source, its read order at break, namespace, Pod and container label mapping, Test link, and the ingestion delay override](../../docs/images/kubernetes-auto-detect-agent-link.png)

*Link a log source in Settings only when the incident window needs more history.*

### Linked Source And Ingestion Delays

For gaps in stored evidence, Versus queries the linked source for the selected
break's fixed window. A deleted Pod can contribute lines when previously captured
identity proves its UID and lifetime. Never-observed Pods and unresolved
same-name UID reuse remain gaps; a matching name alone is not proof.

Linked lines are accepted only inside a container lifetime Kubernetes reported.
Versus reads these lifetimes from the live Pod status or from stored Pod history.
They include later restarts after the captured one, so a linked source can fill
a gap left by repeated restarts.

A linked source can't fill a gap from a restart that no Pod listing saw, or a
gap where a linked read already returned lines outside every reported lifetime
and Versus refused them. When every open gap is of this kind, the tip reads
"This gap includes restarts Kubernetes didn't report, so a linked log source
can't fill it." and shows no **Link a source in cluster settings** action. If any open gap can still
be filled, the tip keeps the action. If Kubernetes reports that lifetime later,
the offer returns.

**Waiting for ingestion** uses the window end plus the source's estimated delay:
Loki **30s**; Elasticsearch, SigNoz and Graylog **60s**; CloudWatch Logs and Splunk
**120s**. This is not a watermark or a guarantee that ingestion has finished.
The optional [delay override](configuration.md#linked-break-log-source) changes
the estimate.

While the panel is open and visible, pending ingestion retries automatically
after **15s**, then **30s**, then **60s** intervals, for at most **5 minutes**.
Closing stops retries; reopening starts a fresh budget. Arriving lines merge
without resetting filters, Pod/container selection or scroll. Expanding and
closing the larger viewer also preserve scroll. An empty response after the
estimated ready time stops pending retries, but does not prove the source has
finished ingesting; stored excerpts remain.

Each linked query is bounded to **3 logical calls** and **6,000 returned lines**,
with up to **2,000 lines per call**. Provider page and lifecycle-request limits
apply separately and may return less. Time-splitting truncated results does not
remove those limits: remaining coverage is partial, with budget gaps, not a
complete archive.

Background settling saves only a bounded break-window excerpt, with at most
**2 attempts per occurrence** and **2 concurrent settles per deployment**.
It uses capture ownership and file/PostgreSQL atomic safeguards; it does not
continuously write every container's log stream. Excerpts and identity metadata
share the [24-hour break-evidence limits](configuration.md#break-log-evidence-limits),
independent of longer Timeline history or the linked source's retention.

## Check The Workload Now

Use **Open live logs** to open the workload drawer's **Logs** tab. The workload logs view reads the last hour, up to 500 lines per Pod: it is a bounded snapshot, not a continuously streaming tail, and its status shows **Ended** once the snapshot has been read.

![Logs tab of Deployment checkout in shop, status Ended, with All pods, Current output and Since 1h selected](../../docs/images/kubernetes-auto-detect-live-logs.png)

*Compare recent workload output with the messages captured around the break.*

Use **Ask chat** from **Logs at break** to carry the workload and selected time window into an investigation. For example: "Compare checkout's OOMKilled evidence with the v41 to v42 image change and available logs in this window. What should I verify next, and what evidence is missing?" This supplies investigation context.

Keep the distinction between what was observed, what may explain it, and what you verified after remediation. This makes the investigation useful even when some historical evidence is unavailable.

### Preparation and snapshot freshness

The first preparation panel follows cluster-wide sync progress, including resource
types still pending after the core snapshot is published. Completed phases stay
visible; absent progress means waiting, not successful work. The single bottom
bar measures resolved resource-type checks (including absent APIs and permission
gaps), not successful record counts or an estimated startup duration. Optional
CPU/memory availability does not hold back the first ready publication. Reloads
and restarts preserve the cluster’s first-ready marker; later syncs stay quiet.
**Snapshot Ns ago** is the age of the data, not how long sync took. The Overview
Live logs card occupies the full panel width even when no lines have arrived.
