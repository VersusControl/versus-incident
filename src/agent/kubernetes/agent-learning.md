# Kubernetes Agent Learning

_Enterprise_

Agent learning watches how your workloads normally behave and reports what alert rules miss: one slow Pod among twelve, a release that logs a new error, a memory leak that takes a day to hurt. It reads your clusters' logs, events, metrics and traces, and you set no thresholds.

Each problem it reports is a **finding**. Findings only appear in the UI at first. You decide when they start sending alerts.

![Kubernetes Agent tab for the cluster production: one worker, first grace ending Dec 17, 7 findings today all shadow, four lanes switched on, and four open findings](../../docs/images/kubernetes-learning-agent-tab.png)

*The Agent tab: what is being learned at the top, what was found below.*

## Before you start

| You need | Why |
| --- | --- |
| Versus already running | With Helm, the commands here use the release `versus-incident` in the namespace `versus`; change them if yours differ. See [Helm](/configuration/helm). |
| A Versus Enterprise license and image | Learning doesn't run in the open source image. See [Getting Started](/enterprise/getting-started). |
| PostgreSQL as the main storage | Learned state and findings are saved there. See [PostgreSQL Storage](/configuration/postgres-storage). |
| The Kubernetes connector | It gives read access to your clusters. See [Configuration](configuration.md). |
| metrics-server in the cluster | Only for the Metrics lane. |
| Grafana Tempo or SigNoz, added as a data source | Only for the Traces lane. See [Link a tracing backend](#link-a-tracing-backend). |

## 1. Run the learning worker

Learning runs in its own process, the learning worker, next to your main Versus.

### With Helm

1. Store the license key and the database address in Secrets:

   ```bash
   kubectl -n versus create secret generic versus-license --from-literal=license_key="$LICENSE_KEY"
   kubectl -n versus create secret generic versus-pg --from-literal=postgres_dsn="$POSTGRES_DSN"
   ```

2. Save these values as `learning-worker.yaml`. Set the tag to the Enterprise version you run:

   ```yaml
   image:
     repository: ghcr.io/versuscontrol/versus-enterprise
     tag: v1.0.0

   enterprise:
     existingSecret: versus-license

   storage:
     type: postgres
     postgres:
       dsnExistingSecret: versus-pg

   connectors:
     kubernetes:
       enabled: true

   learningWorker:
     enabled: true
     replicas: 1
   ```

3. Apply them (needs Helm 3.14 or newer):

   ```bash
   helm upgrade versus-incident \
     oci://ghcr.io/versuscontrol/charts/versus-incident \
     -n versus --reset-then-reuse-values -f learning-worker.yaml
   ```

4. Wait until the worker is ready:

   ```bash
   kubectl -n versus rollout status deploy/versus-incident-learning-worker
   ```

### Without Helm

Run a second container from the same Enterprise image, with the same environment and config files as your main Versus. Add one variable, `VERSUS_ROLE`:

```yaml
services:
  learning-worker:
    image: ghcr.io/versuscontrol/versus-enterprise:v1.0.0
    environment:
      VERSUS_ROLE: learning-worker
      LICENSE_KEY: ${LICENSE_KEY}
      STORAGE_TYPE: postgres
      POSTGRES_DSN: ${POSTGRES_DSN}
    volumes:
      - ./config.yaml:/app/config/config.yaml:ro
      - ./connectors.yaml:/app/config/connectors.yaml:ro
```

Mount `agent_sources.yaml` the same way if you use data sources. The worker has no UI, so check it from inside its container:

```bash
docker compose exec learning-worker wget -qO- http://localhost:3000/readyz
```

### Replicas and resources

| Setting | Default | When to change it |
| --- | --- | --- |
| `replicas` | `1` | Set 2 or more so another worker takes over when one stops, or when you have more than 8 clusters. Each cluster is learned by one worker at a time. |
| `resources.requests` | 50m CPU, 128Mi memory | Raise them for large clusters. |
| `resources.limits` | 500m CPU, 512Mi memory | Raise memory if the worker is OOMKilled. |

### Cloud identity

By default the worker uses the same ServiceAccount as the main pod, so it needs no extra setup. To give it its own, set `create: true`:

```yaml
learningWorker:
  serviceAccount:
    create: true
    annotations:
      eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/versus-learning-worker
```

Leave `annotations` out to copy the main ServiceAccount's annotations. On EKS, the role's trust policy must also allow the new ServiceAccount, `versus-incident-learning-worker`.

## 2. Turn learning on

Every lane is off until you turn it on, for each cluster separately.

1. Open Connectors > Kubernetes, select a cluster, then open the **Agent** tab.
2. Switch on the lanes you want:

   | Lane | What it learns | Needs |
   | --- | --- | --- |
   | Logs | Log and error rates, and new error messages, for about 24 workloads in each cluster. See [What to expect](#what-to-expect). | Nothing extra |
   | Events | Kubernetes Warning events | Nothing extra |
   | Metrics | CPU and memory of each workload | metrics-server |
   | Traces | Latency and error rate of each operation | A linked tracing backend |

3. To learn only some namespaces, click **Edit scope** next to Logs. The scope applies to all four lanes.
4. Click **Save changes** at the bottom of the page. If another admin saved in the meantime, both changes are kept; if together they would leave Include namespaces empty, the page asks you to save again to confirm learning all namespaces.

![Save bar reading 1 unsaved change, with Discard and Save changes](../../docs/images/kubernetes-learning-save-bar-close-up.png)

The worker picks up the change within about 30 seconds. If you're not sure where to start, turn on Events and Metrics.

### When a switch is locked

![Agent learning card with the Metrics switch locked off and the reason metrics-server not found in this cluster](../../docs/images/kubernetes-learning-metrics-locked.png)

*The Why column says what is missing.*

| Locked | Why | Fix |
| --- | --- | --- |
| Metrics | metrics-server not found in this cluster | Install metrics-server. |
| Traces | No tracing backend found in this cluster | Link a tracing backend, below. |
| Traces | collector found, no trace store | A collector only forwards traces. Link the backend that stores them. |
| All four | The page shows Read only, or Needs Enterprise | Ask an admin for permission to change infrastructure settings, or add the license. |

### Link a tracing backend

Add the backend as a data source and set `kubernetes_cluster` to the cluster's ID. The ID is `default` unless you changed it.

`agent_sources.yaml`:

```yaml
sources:
  - name: tempo
    type: traces          # signoz_traces for SigNoz
    enable: true
    kubernetes_cluster: default
    options:
      backend: tempo
      address: http://tempo.monitoring.svc:3200
      allow_private_networks: true   # Tempo is on a private address
```

Helm:

```yaml
agent:
  sources:
    - name: tempo
      type: traces
      enable: true
      kubernetes_cluster: default
      options:
        backend: tempo
        address: http://tempo.monitoring.svc:3200
        allow_private_networks: true   # Tempo is on a private address
```

With Helm, add this to `learning-worker.yaml` and run the `helm upgrade` command again. Without Helm, restart Versus and the worker.

The switch can unlock as soon as Versus sees Tempo in the cluster, but the lane stays Paused until you link it. The Why column names the backend to link, for example "Link tempo in monitoring as a trace data source".

If the linked backend can't be read, the lane shows Unavailable and Why gives the reason, for example "cannot read tempo: timeout". For tokens and SigNoz options, see [Traces](/agent/data-sources/traces).

## 3. Read the Agent tab

### Agent learning card

| You see | What it means |
| --- | --- |
| Workers | How many learning workers are running. |
| First grace ends | Until this time, no finding from this cluster sends an alert. It disappears once the time has passed. |
| Findings today | Findings since 00:00 UTC, split into shadow and notified. |
| Workloads learned | How much of the cluster the lane covers. Traces counts service operations instead. If some are left out, Why usually says what limits the lane; it can also show a note, such as the source Traces reads from. |
| Warnings icon next to the title | Limits the worker hit. Hover it for details. |

### Lane states

| State | What it means |
| --- | --- |
| Starting, Waiting for inventory or Waiting for first read | The worker is about to read this lane for the first time. |
| Learning | Working normally. A lane stays in this state and raises findings at the same time. |
| Paused | Something is missing. The Why column says what, or what to do. |
| Unavailable | The last read failed. The Why column says why, and the worker keeps retrying. |
| Inventory stale | The main Versus has stopped updating the cluster's workload list. Check that it is running. |
| Not in this version | The worker's version can't learn this lane. Run the worker and the main Versus on the same version. |
| Off | The lane is switched off. |

### Findings

Open lists what is happening now. Ended lists past findings, for at least 30 days. Click a row for its details.

To see why a finding ended, open it and hover its **Ended** label. The usual reasons are:

| Reason | What it means |
| --- | --- |
| back to normal | The workload was back to normal for about 10 minutes. |
| still raised; now learned as the usual level | Warning events or log errors stayed high for about 30 minutes, so that level now counts as usual. The finding ends about 45 minutes after it opened. The problem may still be there and isn't reported again at that level, so check the workload. |

![Detail panel for checkout/checkout-api: median CPU at 420m against a usual 110m, 3.82 times usual, 4 Pods, a timeline of 8 sightings, and the Baseline layer outlined](../../docs/images/kubernetes-learning-panel-cpu.png)

*The value, the usual value, when it was seen, and the layer that raised it (outlined).*

A **layer** is one way of spotting a problem. Its name is what you use later to choose which findings alert.

| Layer | Finds | Can start judging |
| --- | --- | --- |
| Sibling | One Pod that behaves unlike the other Pods of its workload | Once Pods are 10 to 20 minutes old. Comparing CPU and memory between Pods needs 4 or more. |
| Version | A new release that is worse than the previous one, or a stalled rollout | During a rollout |
| Baseline | A workload away from its own usual level | After about 2 hours of data; by hour of the week after a week |
| Trend | Memory climbing toward its limit, or a container held at its CPU limit | Memory: after 3 hours. CPU: after 15 minutes. |

### Look up

To check a workload that has no finding, click **Look up**. Enter its namespace and name to see whether each layer has learned it.

![Look up tab for payments/payment-service: Known, 1 open finding, Baseline and Sibling Learned, Version Watching rollout](../../docs/images/kubernetes-learning-lookup-result.png)

## 4. Turn findings into alerts

With the default settings, no finding ever sends an alert. Waiting for the first grace to end is not enough, because `alert_layers` starts empty.

A finding sends an alert only when all of these are true:

| Check | Default | What to do | Shadow reason if it fails |
| --- | --- | --- | --- |
| The agent mode is Detect | Training | Switch the mode in Admin > Runtime mode | Agent in shadow mode |
| Its layer is in `alert_layers` | No layers | Add the layer, as shown below | Layer in shadow |
| The cluster's first grace is over | 24 hours | Wait, or change `first_grace` | First grace |
| No linked data source has already alerted on that workload | | Nothing | Covered by a data source |

A finding that fails a check is marked Shadow: recorded, but silent. To see why, open it and hover the icon on its Shadow label.

![Open findings: the Pod and Rollout rows are Shadow, the two Workload rows are Notified](../../docs/images/kubernetes-learning-findings-open.png)

*Here only the Baseline layer may alert, so the other two findings stay Shadow.*

To start alerting:

1. Leave everything in shadow for a few days and review the findings.
2. Pick a layer whose findings you trust, and add it to `alert_layers`.

   `connectors.yaml`:

   ```yaml
   connectors:
     kubernetes:
       auth:
         mode: in_cluster
       anomaly_detection:
         alert_layers: [version]
   ```

   Helm: add this to `learning-worker.yaml`, then run the `helm upgrade` command from step 1 again.

   ```yaml
   connectors:
     kubernetes:
       anomalyDetection:
         alert_layers: [version]
   ```

   During a cluster's first 24 hours of learning, no finding sends an alert, even from a layer you add here.

3. In Admin > Runtime mode, choose **Detect**. In the "Arm detect mode?" dialog, click **Arm detect**. This needs an AI key; see [Switch the agent mode](/enterprise/getting-started#_6-switch-the-agent-mode).
4. Add more layers when you're ready.

> **Warning:** The mode is shared. Detect also lets the agent alert on your other data sources, such as Loki or Prometheus.

Alerts open an incident and use your notification channels and on-call. A finding seen in the last 10 minutes alerts as soon as the last check passes. Each finding alerts once.

Crash loops and other failures on the Issues tab have their own switch and don't depend on any of this. See [Auto Detect Issue](auto-detect-issue.md#alerts).

## 5. Customize a cluster

You only need the keys you want to change. When you have several clusters, set shared values at the top and override single settings for one cluster. A list replaces the shared list; it isn't added to it.

### With Helm

Add an `anomalyDetection` block to `learning-worker.yaml`. The keys inside it are written in snake_case.

One cluster:

```yaml
connectors:
  kubernetes:
    enabled: true
    anomalyDetection:
      alert_layers: [version]
      namespaces:
        exclude: [kube-system, monitoring]
```

Several clusters:

```yaml
connectors:
  kubernetes:
    enabled: true
    multiple: true
    anomalyDetection:             # every cluster
      alert_layers: [version]
      namespaces:
        exclude: [kube-system, monitoring]
    clusters:                     # list all your clusters
      - clusterID: production
        auth: {mode: in_cluster}
        anomalyDetection:         # production only
          first_grace: 48h
          alert_layers: [version, trend]
      - clusterID: staging
        endpoint: https://staging.example
        caData: "<base64 CA certificate>"
        auth:
          mode: eks
          eks: {clusterName: staging, region: eu-west-1}
```

Apply it with the same command as before:

```bash
helm upgrade versus-incident \
  oci://ghcr.io/versuscontrol/charts/versus-incident \
  -n versus --reset-then-reuse-values -f learning-worker.yaml
```

Versus and the worker restart with the new settings. To go back to a default, set the key to its default value; deleting the line keeps the old value.

### Without Helm

Add an `anomaly_detection` block to `connectors.yaml`. For one cluster, put it directly under `kubernetes`, as in [Turn findings into alerts](#_4-turn-findings-into-alerts). For several:

```yaml
connectors:
  kubernetes:
    multiple: true
    anomaly_detection:            # every cluster
      alert_layers: [version]
      namespaces:
        exclude: [kube-system, monitoring]
    clusters:
      - cluster_id: production
        endpoint: https://production.example
        auth: {mode: token_file, token_file: /run/k8s/production/token}
        anomaly_detection:        # production only
          first_grace: 48h
          alert_layers: [version, trend]
      - cluster_id: staging
        endpoint: https://staging.example
        auth: {mode: token_file, token_file: /run/k8s/staging/token}
```

The worker applies changes within about 30 seconds of the file changing, without a restart.

### All settings

Most clusters need only the first group. Durations look like `15m` or `7d`. Sizes look like `64KiB`.
The keys are the same with and without Helm. A dot in a key means nesting:

```yaml
anomaly_detection:   # anomalyDetection in Helm values
  logs:
    streams: 16      # logs.streams
```

#### Alerts and scope

| Key | Default | Allowed | What it changes |
| --- | --- | --- | --- |
| `first_grace` | `24h` | `0s` to `30d` | How long a newly learned cluster stays silent. It runs once, and doesn't restart when you switch lanes off and on. |
| `alert_layers` | `[]` | `sibling`, `version`, `baseline`, `trend` | Layers that may send alerts. None of them alert during `first_grace`. |
| `namespaces.include` | `[]` (all) | Up to 64 names | Learn only these namespaces. |
| `namespaces.exclude` | `[kube-system]` | Up to 64 names | Never learn these. A namespace must pass both this and the scope in the UI. |

#### Reading

| Key | Default | Allowed | What it changes |
| --- | --- | --- | --- |
| `logs.streams` | `32` | 1 to 32 | Log streams open at once. Lower it to ease load on the API server; fewer workloads are then followed. |
| `logs.comparison_share` | `0.25` | above 0, below 1 | Share of the streams kept for comparing Pods and versions. |
| `logs.stream_bytes_per_second` | `64KiB` | `1KiB` to `256KiB` | How fast one stream is read. |
| `logs.stream_burst_bytes` | `256KiB` | `1KiB` to `256KiB` | How much one stream may read at once. |
| `logs.max_patterns` | `2000` | 100 to 100000 | Log message patterns remembered. |
| `logs.skip_containers` | Common proxies and log shippers | Up to 64 names | Containers whose logs aren't learned. |
| `metrics.interval` | `60s` | `15s` to `15m` | How often CPU and memory are read. |
| `metrics.response_limit` | `16MiB` | `1MiB` to `256MiB` | Largest metrics response accepted. |
| `metrics.max_pods` | `5000` | 1 to 100000 | Pods learned, for all lanes. |
| `metrics.max_workloads` | `2000` | 1 to 50000 | Workloads learned, for all lanes. The Baseline layer stops at 2,000. |
| `events.interval` | `60s` | `15s` to `15m` | How often events are read. |

The default list of skipped containers is below. Your own list replaces it, so copy the names you want to keep:

```yaml
anomaly_detection:   # anomalyDetection in Helm values
  logs:
    skip_containers:
      [consul-dataplane, envoy, filebeat, fluent-bit, fluentd,
       istio-proxy, kuma-sidecar, linkerd-proxy, promtail, vector]
```

#### Sensitivity

Raise a value for fewer findings, except where noted. Shares are fractions: `0.25` means 25%.

| Key | Default | Allowed | What it changes |
| --- | --- | --- | --- |
| `detection.sibling_min_pods` | `4` | 3 to 1000 | Pods a workload needs before they are compared with each other. |
| `detection.sibling_score` | `3.5` | above 0, up to 100 | How far a Pod must stand out from the others. |
| `detection.sibling_min_shift` | `0.3` | 0 to 10 | Smallest CPU increase reported for one Pod. |
| `detection.sibling_memory_min_shift` | `0.5` | 0 to 10 | Smallest memory increase reported for one Pod. |
| `detection.cpu_floor_millicores` | `10` | 1 to 100000 | CPU differences smaller than this are ignored. |
| `detection.memory_floor` | `4MiB` | `1MiB` to `64GiB` | Memory differences smaller than this are ignored. |
| `detection.not_comparable_spread` | `0.25` | above 0, up to 10 | Workloads whose Pods normally differ more than this aren't compared. Lower it for fewer findings. |
| `detection.version_p_value` | `0.01` | above 0, up to 0.5 | How sure Versus must be that a release is worse. Lower it for fewer findings. |
| `detection.version_min_shift` | `0.25` | 0 to 10 | Smallest increase reported between two versions. |
| `detection.baseline_min_shift` | `0.25` | 0 to 10 | Smallest move from the usual level that is reported. |
| `detection.rollout_stall_after` | `30m` | `1m` to `24h` | How long a rollout may take before it is reported as stalled. |

## 6. Keep a history (optional)

Learning works fully without this. A history store keeps the numbers behind it in an S3 bucket, or in an S3-compatible store such as MinIO.

| | Without history | With history |
| --- | --- | --- |
| Findings and alerts | The same | The same |
| An outage was learned as normal | Wait for the baseline to relearn | Rebuild the CPU and memory baseline without the bad days, once you have 7 days of history |
| Data outside PostgreSQL | None | Workload, Pod and node names, values and counts. Never log text. |
| Cost | None | One bucket to pay for and look after, and up to 10 MiB more worker memory |

If the bucket can't be reached, history has a gap and learning continues.

With Helm, add this to `learning-worker.yaml` and run the `helm upgrade` command again:

```yaml
learningWorker:
  history:
    type: s3
    retention: 90d
    s3:
      bucket: acme-versus-history
      region: eu-west-1
```

Without Helm, save this as `workers.yaml`:

```yaml
worker:
  history:
    type: s3
    retention: 90d
    s3:
      bucket: acme-versus-history
      region: eu-west-1
```

Then add it to the worker's volumes and run `docker compose up -d`. The first lines of the worker's log then show `history=s3`; `history=off` means the file isn't mounted.

```yaml
services:
  learning-worker:
    volumes:
      - ./config.yaml:/app/config/config.yaml:ro
      - ./connectors.yaml:/app/config/connectors.yaml:ro
      - ./workers.yaml:/app/config/workers.yaml:ro
```

Keep history for 1 to 3650 days with `retention`. The worker deletes older objects itself.

On AWS, use a bucket that holds nothing else, because this policy lets the worker read and delete everything in it. Attach the policy to the worker's IAM role:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["s3:PutObject", "s3:GetObject", "s3:DeleteObject"],
      "Resource": "arn:aws:s3:::acme-versus-history/*"
    },
    {
      "Effect": "Allow",
      "Action": "s3:ListBucket",
      "Resource": "arn:aws:s3:::acme-versus-history"
    }
  ]
}
```

### MinIO

The `http` addresses below are for testing or a private network. Otherwise use `https`, so names and values aren't sent unencrypted.

With Helm, store the access key in a Secret:

```bash
kubectl -n versus create secret generic versus-history-s3 \
  --from-literal=VERSUS_HISTORY_S3_ACCESS_KEY_ID="$KEY_ID" \
  --from-literal=VERSUS_HISTORY_S3_SECRET_ACCESS_KEY="$SECRET_KEY"
```

Then use these values instead of the ones above, and run `helm upgrade` again:

```yaml
learningWorker:
  extraEnvFrom:
    - secretRef:
        name: versus-history-s3
  history:
    type: s3
    s3:
      bucket: versus-history
      endpoint: http://minio.minio.svc:9000
      pathStyle: true
```

Without Helm, add the same two variables to the worker's `environment`, and use this `workers.yaml`:

```yaml
worker:
  history:
    type: s3
    s3:
      bucket: versus-history
      endpoint: http://minio:9000
      path_style: true
```

### Rebuild a baseline

There's no button for this yet, so use the API. The Metrics lane must be on. Run all the steps in the same terminal.

1. Sign in as the built-in admin. If your team turned that account off, an owner or admin must first click **Enable default admin user** in Admin > Members & roles; its password is unchanged. Use the address you open Versus at, without a trailing slash:

   ```bash
   export VERSUS_URL=https://versus.example.com
   VERSUS_COOKIES=$(mktemp)
   (
     printf 'Admin password: '; IFS= read -rs password; echo
     printf '%s\n' "$password" |
       sed 's/[\\"]/\\&/g; s/^/{"username": "admin", "password": "/; s/$/"}/' |
       curl -c "$VERSUS_COOKIES" -H 'Content-Type: application/json' --data-binary @- \
         "$VERSUS_URL/enterprise/api/auth/local/login"
   )
   ```

   Type the password when asked. It isn't shown, and it stays out of your shell history.

2. Request a preview that leaves out the bad days. Set `cluster` to your cluster's ID:

   ```bash
   curl -b "$VERSUS_COOKIES" -H "Origin: $VERSUS_URL" -H 'Content-Type: application/json' \
     -d '{"lane": "metrics", "exclude_from": "2026-12-10T00:00:00Z", "exclude_to": "2026-12-11T00:00:00Z"}' \
     "$VERSUS_URL/api/admin/kubernetes/learning/rebuild?cluster=production"
   ```

3. Copy `id` from the answer and read the preview. Repeat until `state` is no longer queued or running:

   ```bash
   curl -b "$VERSUS_COOKIES" "$VERSUS_URL/api/admin/kubernetes/learning/rebuild/<id>?cluster=production"
   ```

4. Check the preview, using the table below. If it looks right, apply it within 30 minutes, then repeat step 3 until `state` is `applied`:

   ```bash
   curl -X POST -b "$VERSUS_COOKIES" -H "Origin: $VERSUS_URL" \
     "$VERSUS_URL/api/admin/kubernetes/learning/rebuild/<id>/apply?cluster=production"
   ```

5. Always clean up, whether or not you applied the preview. Sign out and delete the session file:

   ```bash
   curl -X POST -b "$VERSUS_COOKIES" -H "Origin: $VERSUS_URL" \
     "$VERSUS_URL/enterprise/api/auth/local/logout"
   rm -f "$VERSUS_COOKIES"
   ```

6. If you turned the built-in admin on for this, turn it off again in Admin > Members & roles. Click **Disable default admin user**. In the dialog, click **Disable default admin**. The account has full access, skips required MFA, and its first password was printed in the server's log.

| In the preview | What it tells you |
| --- | --- |
| `state` | `preview_ready` means you can apply it. If it is `refused` or `failed`, `reason` says why. |
| `coverage` | Share of the period that has history, from 0 to 1. |
| `after` | How many workloads are ready to judge, how many changed, and the largest change. |

## What to expect

- Memory is reported only when it rises. A drop is never a finding. CPU is reported in both directions by the Baseline layer.
- Node changes don't count against a DaemonSet. Warning events from a node shutting down, or from a node that joined in the last 10 minutes, are ignored for its DaemonSet Pods.
- Scaling resets part of the baseline. At a Pod count it hasn't seen, a workload's CPU and memory are learned again before they are judged.
- Logs are learned for about 24 workloads in each cluster. A cluster has at most 32 log streams, and a quarter of them are kept for comparing Pods and versions. To cover more, [link a log source](#when-a-data-source-is-linked) and turn the main agent on. Events and Metrics don't have this limit.
- Log capture is a separate feature. It's in the cluster's Settings, behind the gear at the right of the tab bar.

### When a data source is linked

If the main agent already learns from a data source linked to the cluster, the worker leaves part of the Baseline layer to it, so you don't get two alerts for one problem:

| Linked source | The main agent takes over | The worker keeps |
| --- | --- | --- |
| Metrics, such as Prometheus | The usual CPU and memory of each workload | Warning events of each workload, comparing Pods and versions, and the Trend layer |
| Logs, linked in the cluster's Settings | Usual log rates and new error messages | Comparing Pods and versions, including new errors in a release |
| Traces, such as Tempo | The usual latency and error rate of each operation | Comparing versions |

This happens only when the main agent is on (`enable: true` under `agent`) and can use the source. If it's off, or the source's settings are incomplete, the worker keeps learning everything itself.

## Troubleshooting

| What you see | Cause | Fix |
| --- | --- | --- |
| Learning worker is not running | No worker has started | Set `learningWorker.enabled: true`, then check the logs: `kubectl -n versus logs deploy/versus-incident-learning-worker`. |
| Needs Postgres main storage | Versus uses file storage | Switch to PostgreSQL. |
| `helm upgrade` fails with a `learningWorker.enabled=true needs` message | The image, license or storage setting is missing | The message names the value to set. |
| No worker owns this cluster | Each worker takes at most 8 clusters, or the cluster's settings are invalid | Hover the warnings icon for the reason. Add a replica, or fix the settings. |
| Status is stale | The worker stopped reporting | Check that its pod is running, and read its log. |
| Traces is Paused with "Link tempo in monitoring as a trace data source" | The backend was found but not linked | [Link a tracing backend](#link-a-tracing-backend). |
| Traces is Unavailable with "cannot read tempo: …" | The linked backend didn't answer or refused the request. The text after the name says which. | Check the data source's address and token, and that the worker can reach it. |
| Every finding stays Shadow | One of the four alert checks fails | Open a finding and hover its Shadow icon, then see [Turn findings into alerts](#_4-turn-findings-into-alerts). |
| A settings change has no effect | The block has an unknown key or a value out of range | Look for `has invalid anomaly settings` in the worker's log. It names the key. Until you fix it, the cluster isn't learned after a restart, which includes every Helm change. Without a restart, the last valid settings stay in use. |
| A layer says Too few replicas | The workload has too few Pods to compare | Nothing to fix. The other layers still watch it. |

## See also

- [Auto Detect Issue](auto-detect-issue.md): crashes, failed rollouts and the changes before them
- [Multi-Cluster](multi-cluster.md): connect more clusters
- [Shadow Mode](/agent/shadow-mode) and [AI Detect Mode](/agent/ai-detect-mode): what the agent modes do
- [How anomaly detection works](/in-development/kubernetes-anomaly-detection): the methods behind each layer
