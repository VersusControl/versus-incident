# Kubernetes Agent Learning

_Enterprise_

Agent learning watches how your workloads normally behave and reports what alert rules miss: one slow Pod among twelve, a release that logs a new error, a memory leak that takes a day to hurt. It reads your clusters' logs, events, metrics and traces, and you set no thresholds.

Each problem it reports is a **finding**. Findings only appear in the UI at first. You decide when they start sending alerts.

![Kubernetes Agent tab for the cluster production: one learning worker, the Ready to alert date, today's findings all not alerted, learning from logs, events, metrics and traces switched on, and four open findings](../../docs/images/kubernetes-learning-agent-tab.png)

*The Agent tab: what is being learned at the top, what was found below.*

## Quick start

You need:

- Versus installed with Helm and connected to your cluster: see [Kubernetes Quickstart](quickstart.md). The commands use the release `versus-incident` in the namespace `versus`.
- A Versus Enterprise license key: see [Getting Started](/enterprise/getting-started).
- A PostgreSQL database: see [PostgreSQL Storage](/configuration/postgres-storage).
- metrics-server in the cluster.
- Helm 3.14 or newer. To run without Helm, see [Run without Helm](#run-without-helm).

1. Store the license key and the database address in Secrets:

   ```bash
   export LICENSE_KEY='<your license key>'
   export POSTGRES_DSN='postgres://versus:<password>@<host>:5432/versus?sslmode=require'

   kubectl -n versus create secret generic versus-license --from-literal=license_key="$LICENSE_KEY"
   kubectl -n versus create secret generic versus-pg --from-literal=postgres_dsn="$POSTGRES_DSN"
   ```

2. Save these values as `learning-worker.yaml`. Set `tag` to the Enterprise version you run:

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
   ```

3. Apply them:

   ```bash
   helm upgrade versus-incident \
     oci://ghcr.io/versuscontrol/charts/versus-incident \
     -n versus --reset-then-reuse-values -f learning-worker.yaml
   ```

4. Wait until Versus and the learning worker are ready:

   ```bash
   kubectl -n versus rollout status deploy/versus-incident
   kubectl -n versus rollout status deploy/versus-incident-learning-worker
   ```

5. Open Versus and sign in as an owner or admin. On the first start with Enterprise, the log shows the password of the built-in `admin` account:

   ```bash
   kubectl -n versus logs deploy/versus-incident | grep -A6 "DEFAULT ADMIN CREDENTIALS"
   ```

6. Go to Connectors > Kubernetes, select your cluster, and open the **Agent** tab.
7. Switch on **Events** and **Metrics**.
8. Click **Save changes** at the bottom of the page.

Within a few minutes, both rows show the state Learning, and the Learned column starts to fill. That means it works.

In a workload with 4 or more Pods, one that behaves unlike the others can be reported after about 20 minutes. Changes from a workload's usual level are reported after about 2 hours of data. A healthy cluster may show no findings.

Findings stay in the UI until you choose which ones send alerts: see [To start alerting](#to-start-alerting).

## What Versus learns from

Learning is off until you switch it on, for each cluster separately.

| Learns from | What it learns | Needs |
| --- | --- | --- |
| Logs | Log and error rates, and new error messages, for about 24 workloads in each cluster. See [What to expect](#what-to-expect). | Nothing extra |
| Events | Kubernetes Warning events | Nothing extra |
| Metrics | CPU and memory of each workload | metrics-server |
| Traces | Latency and error rate of each operation | A linked tracing backend |

To learn only some namespaces, click **Edit scope** next to Logs. The scope applies to logs, events, metrics and traces.

![Save bar reading 1 unsaved change, with Discard and Save changes](../../docs/images/kubernetes-learning-save-bar-close-up.png)

Changes start when you click **Save changes**; the worker picks them up within about 30 seconds. If another admin saved in the meantime, both changes are kept. If together they would leave Include namespaces empty, the page asks you to save again to confirm learning all namespaces.

### When a switch is locked

![Agent learning card with the Metrics switch locked off and a Why column saying Metrics Server was not found in this cluster](../../docs/images/kubernetes-learning-metrics-locked.png)

*The Why column says what is missing.*

| Locked | Why | Fix |
| --- | --- | --- |
| Metrics | Metrics Server was not found in this cluster. Install it, then turn Metrics on. | Install metrics-server. |
| Traces | No tracing backend was found in this cluster. Link one as a trace data source. | Link a tracing backend, below. |
| Traces | Traces are collected here, but not stored in this cluster. Link the place they go to as a trace data source. | Link the backend that stores the traces, below. |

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

See more in [Traces](/agent/data-sources/traces).

## Read the Agent tab

### Learning states

| State | What it means |
| --- | --- |
| Starting, Waiting for workloads or Waiting for first read | The worker is about to read this data for the first time. |
| Learning | Working normally. It stays in this state and raises findings at the same time. |
| Paused | Something is missing. The Why column says what, or what to do. |
| Unavailable | The last read failed. The Why column says why, and the worker keeps retrying. |
| Out of date | The main Versus has stopped updating the cluster's workload list. Check that it is running. |
| Versions differ | The worker and the main Versus run different versions. Run the worker and the main Versus on the same version. |
| Off | Learning from this data is switched off. |

### Findings

Open lists what is happening now. Ended lists past findings, for at least 30 days. Click a row for its details.

To see why a finding ended, open it and hover its **Ended** label. The usual reasons are:

| Reason | What it means |
| --- | --- |
| Back to normal | The workload was back to normal for about 10 minutes. |
| Still high, and now learned as the usual level | Warning events or log errors stayed high for about 30 minutes, so that level now counts as usual. The finding ends about 45 minutes after it opened. The problem may still be there and isn't reported again at that level, so check the workload. |

![Detail panel for checkout/checkout-api: CPU of a typical Pod at 0.42 cores against a usual level of 0.11 cores, 3.8 times as high, 4 Pods running, a timeline of 8 sightings, and Usual level outlined](../../docs/images/kubernetes-learning-panel-cpu.png)

*The value, the usual value, when it was seen, and the layer that raised it (outlined). The Trend tile appears only when Trend raised the finding.*

### What to expect

- Memory is reported only when it rises. A drop is never a finding. CPU is reported in both directions by the Usual level layer.
- Node changes don't count against a DaemonSet. Warning events from a node shutting down, or from a node that joined in the last 10 minutes, are ignored for its DaemonSet Pods.
- Scaling resets part of the usual level. At a Pod count it hasn't seen, a workload's CPU and memory are learned again before they are judged.
- Logs are learned for about 24 workloads in each cluster. To choose which ones, narrow the namespaces in Edit scope; this changes which workloads are followed and doesn't add more. To cover more, [add a log source](../data-sources.md#add-a-source) and turn the main agent on. Events and Metrics don't have this limit.
- Log capture is a separate feature. It's in the cluster's Settings, behind the gear at the right of the tab bar.

## Turn findings into alerts

A finding sends an alert only when all of these are true:

| Check | Default | What to do | What you see if it fails |
| --- | --- | --- | --- |
| The agent mode is Detect | Training | Switch the mode in Admin > Agent mode | The agent is not in Detect mode, so it sends no alerts. To turn them on, choose Detect in Admin > Agent mode. |
| Its layer is in `alert_layers` | No layers | Add the layer, as shown below | Alerts are off for findings from Last version. To turn them on, add `version` to `alert_layers` in `connectors.yaml`. |
| The Ready to alert time has passed | 24 hours after learning starts | Wait, or change `first_grace` | Found while Versus was still learning this cluster, so no alert was sent. |

Each finding comes from one **layer**, a way of spotting a problem. The `alert_layers` setting lists the layers that may send alerts. It starts empty, so no finding alerts until you add a layer by its name in settings:

| Layer | Name in settings | Finds | Can start judging |
| --- | --- | --- | --- |
| Other Pods | `sibling` | One Pod that behaves unlike the other Pods of its workload | Once Pods are 10 to 20 minutes old. Comparing CPU and memory between Pods needs 4 or more. |
| Last version | `version` | A new release that is worse than the previous one, or a stalled rollout | During a rollout |
| Usual level | `baseline` | A workload away from its own usual level | After about 2 hours of data; by hour of the week after a week |
| Trend | `trend` | Memory climbing toward its limit, or a container held at its CPU limit | Memory: after 3 hours. CPU: after 15 minutes. |

![Open findings: the Pod and Rollout rows are Not alerted, the two Workload rows are Alerted](../../docs/images/kubernetes-learning-findings-open.png)

*Here only the Usual level layer may alert, so the other two findings stay Not alerted.*

### To start alerting

> **Warning:** Detect mode is shared. It also lets the agent alert on your other data sources, such as Loki or Prometheus. Check that you want those alerts before step 2.

1. Review the findings for a few days.
2. In Admin > Agent mode, choose **Detect**, then click **Turn on Detect**. Kubernetes findings still send no alerts, because `alert_layers` is empty. An AI key is optional; see [Switch the agent mode](/enterprise/getting-started#_6-switch-the-agent-mode).
3. In the cluster's **Agent** tab, find an open finding you want alerts for.
4. Hover its **Not alerted** label. It names the value to add to `alert_layers`.

   ![Findings table with one Rollout finding for payments/payment-service and the help box of its Not alerted label open: alerts are off for findings from Last version, add version to alert_layers in connectors.yaml, with a YAML example and a line for Helm](../../docs/images/kubernetes-learning-not-alerted-help.png)

   *Hover Not alerted to see what to add to your settings.*

5. Add that value to your settings. This example adds `version`.

   Without Helm, in `connectors.yaml`:

   ```yaml
   connectors:
     kubernetes:
       anomaly_detection:
         alert_layers: [version]
   ```

   With Helm, in `learning-worker.yaml`:

   ```yaml
   connectors:
     kubernetes:
       anomalyDetection:
         alert_layers: [version]
   ```

   To alert on more layers, list them all: `[version, baseline]`. If a cluster has its own `alert_layers`, add the value to that list, because it replaces the shared one.

6. Apply the change. With Helm, run the `helm upgrade` command from the [Quick start](#quick-start) again. Without Helm, save the file; the worker reads it within about 30 seconds.
7. Check the finding again. If it was seen in the last 10 minutes, its label changes to **Alerted** and it links to its incident. Otherwise, it alerts when the problem is seen again.

If the label still says Not alerted, hover it again: it shows the next check that fails. During a cluster's first 24 hours of learning, that is usually the Ready to alert time.

Each finding alerts once. Alerts open an incident and go to your notification channels; high and critical ones also page on-call, if on-call is turned on.

Crash loops and other failures on the Issues tab have their own switch and don't depend on any of this. See [Auto Detect Issue](auto-detect-issue.md#alerts).

## Customize a cluster

You only need the keys you want to change. When you have several clusters, set shared values at the top and override single settings for one cluster. A list replaces the shared list; it isn't added to it.

### Settings with Helm

Add an `anomalyDetection` block to `learning-worker.yaml`. The keys inside it are written in snake_case.

One cluster, with alerts on for Last version (`version`):

```yaml
connectors:
  kubernetes:
    enabled: true
    anomalyDetection:
      alert_layers: [version]
      namespaces:
        exclude: [kube-system, monitoring]
```

Several clusters, with alerts on for Last version everywhere, and for Trend (`trend`) as well in production:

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

Run the `helm upgrade` command from the [Quick start](#quick-start) again. Versus and the worker restart with the new settings. To go back to a default, set the key to its default value; deleting the line keeps the old value.

### Settings without Helm

Add an `anomaly_detection` block to `connectors.yaml`. For one cluster, put it directly under `kubernetes`, as in [To start alerting](#to-start-alerting). For several, with the same alerts as the Helm example:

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
| `first_grace` | `24h` | `0s` to `30d` | How long a newly learned cluster stays silent. It runs once, and doesn't restart when you switch learning off and on. |
| `alert_layers` | `[]` | `sibling` (Other Pods), `version` (Last version), `baseline` (Usual level), `trend` (Trend) | Layers that may send alerts. None of them alert during `first_grace`. |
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
| `metrics.max_pods` | `5000` | 1 to 100000 | Pods learned, for logs, events, metrics and traces. |
| `metrics.max_workloads` | `2000` | 1 to 50000 | Workloads learned, for logs, events, metrics and traces. The Usual level layer stops at 2,000. |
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

Raise a value for fewer findings, except where noted. Shares are fractions: `0.25` means 25%. In the keys, `sibling` is the Other Pods layer, `version` is Last version, and `baseline` is Usual level.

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

## Run the learning worker

### Run without Helm

Learning runs in its own process, the learning worker. Run it as a second container from the same Enterprise image, with the same environment and config files as your main Versus. Add one variable, `VERSUS_ROLE`:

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

Mount `agent_sources.yaml` the same way if you use data sources. Check the worker from a second container on its network:

```bash
docker run --rm --network "container:$(docker compose ps -q learning-worker)" \
  busybox wget -qO- http://localhost:3000/readyz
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

## Keep a history (optional)

Learning works fully without this. A history store keeps the numbers behind it in an S3 bucket, or in an S3-compatible store such as MinIO.

| | Without history | With history |
| --- | --- | --- |
| Findings and alerts | The same | The same |
| An outage was learned as normal | Wait for the usual level to be learned again | Rebuild the CPU and memory baseline without the bad days, once you have 7 days of history |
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

A baseline is the usual level Versus has learned for each workload. Use the API to rebuild it for CPU and memory. Metrics must be switched on in the Agent tab. Run all the steps in the same terminal.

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

## Troubleshooting

| What you see | Cause | Fix |
| --- | --- | --- |
| Learning is not running | No worker has started | Set `learningWorker.enabled: true`, then check the logs: `kubectl -n versus logs deploy/versus-incident-learning-worker`. |
| Needs a Postgres database | Versus uses file storage | Switch to PostgreSQL. |
| `helm upgrade` fails with a `learningWorker.enabled=true needs` message | The image, license or storage setting is missing | The message names the value to set. |
| Waiting for a learning worker | Each worker takes at most 8 clusters, or the cluster's settings are invalid | Hover the warnings icon for the reason. Add a replica, or fix the settings. |
| Status is out of date | The worker stopped reporting | Check that its pod is running, and read its log. |
| Traces is Paused with "Found tempo in namespace monitoring. Link it as a trace data source to learn from it." | The backend was found but not linked | [Link a tracing backend](#link-a-tracing-backend). |
| Traces is Unavailable with "Cannot read traces from tempo: …" | The linked backend didn't answer or refused the request. The text after the name says which, and what to check. | Check the data source's address and token, and that the worker can reach it. |
| Every finding is Not alerted | One of the alert checks fails | Hover the Not alerted label to see which one, then see [To start alerting](#to-start-alerting). |
| A settings change has no effect | The block has an unknown key or a value out of range | Look for `has invalid anomaly settings` in the worker's log. It names the key. Until you fix it, the cluster isn't learned after a restart, which includes every Helm change. Without a restart, the last valid settings stay in use. |
| A layer says Too few Pods | The workload has too few Pods to compare | Nothing to fix. The other layers still watch it. |

## See also

- [Auto Detect Issue](auto-detect-issue.md): crashes, failed rollouts and the changes before them
- [Multi-Cluster](multi-cluster.md): connect more clusters
- [Shadow Mode](/agent/shadow-mode) and [AI Detect Mode](/agent/ai-detect-mode): what the agent modes do
