# Kubernetes Configuration

Connect the [Kubernetes dashboard](/agent/connectors/kubernetes) and its
read-only Chat and Analyze tools to your cluster. For per-cluster settings and
fleet navigation, see [Multi-Cluster](/agent/kubernetes/multi-cluster).

## Configuration

Configure in a `connectors.yaml` file beside `config.yaml`. To easily run Versus within the existing cluster, start with the [Quickstart](/agent/kubernetes/quickstart). This page is the full reference.

## Authentication

### In-cluster ServiceAccount

```yaml
connectors:
  kubernetes:
    auth:
      mode: in_cluster
```

The projected ServiceAccount token is read for every request, so rotation does
not require a restart. The projected cluster CA is used automatically.

### Rotating token file

```yaml
connectors:
  kubernetes:
    endpoint: https://api.example
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: token_file
      token_file: /run/secrets/kubernetes-token
```

The bounded token file is read on every request.

### Static token

```yaml
connectors:
  kubernetes:
    endpoint: https://api.example
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: token
      token: ${KUBERNETES_TOKEN}
```

Keep static tokens in an environment-backed Secret.

### Client certificate

```yaml
connectors:
  kubernetes:
    endpoint: https://api.example
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: client_certificate
      client_certificate:
        certificate_file: /run/certs/client.crt
        key_file: /run/certs/client.key
```

Certificate files rotate without restart. Bounded base64 `certificate_data`
and `key_data` are also supported; do not combine file and inline forms.

### Safe kubeconfig

```yaml
connectors:
  kubernetes:
    auth:
      mode: kubeconfig
      kubeconfig:
        path: /run/kube/config
        context: production
```

The bounded parser accepts only static token, `tokenFile`, or client
certificate/key users. Relative paths resolve beside the kubeconfig.
Kubeconfig `exec` and legacy `auth-provider` entries are rejected with
instructions to use native `eks`, `aks`, or `gke` mode.

### EKS IAM

```yaml
connectors:
  kubernetes:
    endpoint: https://API_ID.eks.us-east-1.amazonaws.com
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: eks
      eks:
        cluster_name: production
        region: us-east-1
        role_arn: arn:aws:iam::123456789012:role/versus-kubernetes-reader
        profile: ""
```

Create an EKS access entry (preferred) or compatible `aws-auth` mapping for the
IAM principal, then bind least-privilege Kubernetes RBAC.

For a complete setup showing the IRSA trust, EKS access-entry group mapping,
Kubernetes ClusterRole, and Helm values together, see
[Read EKS with IRSA](/examples/eks-irsa-kubernetes-reader).

### AKS workload identity

```yaml
connectors:
  kubernetes:
    endpoint: https://cluster.example.azmk8s.io
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: aks
      aks:
        credential_mode: workload_identity
        environment: public
        server_id: api://AKS_SERVER_APP_ID
        tenant_id: TENANT_ID
        client_id: CLIENT_ID
        federated_token_file: /var/run/secrets/azure/tokens/azure-identity-token
```

`environment` is a closed enum: `public`, `government`, or `china`.
The federated token file is reopened, bounded, and permission-checked on every
refresh so projected-file rotation is observed. Projected read-only mode
`0644` is accepted; group/world write bits fail closed.

### AKS client secret

```yaml
connectors:
  kubernetes:
    endpoint: https://cluster.example.azmk8s.io
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: aks
      aks:
        credential_mode: client_secret
        environment: public
        server_id: api://AKS_SERVER_APP_ID
        tenant_id: TENANT_ID
        client_id: CLIENT_ID
        client_secret: ${KUBERNETES_AKS_CLIENT_SECRET}
```

### AKS managed identity

```yaml
connectors:
  kubernetes:
    endpoint: https://cluster.example.azmk8s.io
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: aks
      aks:
        credential_mode: managed_identity
        environment: public
        server_id: api://AKS_SERVER_APP_ID
        client_id: OPTIONAL_USER_ASSIGNED_IDENTITY_CLIENT_ID
```

Managed identity gets its token from Azure's fixed link-local IMDS endpoint.
The cluster must use Entra integration with the configured server audience. Grant the identity cluster access and Kubernetes RBAC.

### GKE credentials

```yaml
connectors:
  kubernetes:
    endpoint: https://api.gke.example
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: gke
      gke:
        credentials_file: /run/secrets/google/credentials.json
```

Leave `credentials_file` empty for Google Workload Identity through the fixed
metadata IP only. Versus does not read the well-known gcloud ADC file;
`GOOGLE_APPLICATION_CREDENTIALS` and operator-controlled `GCE_METADATA_HOST`
are rejected even when an explicit credentials file is configured.
Explicit credential files accept only Google `service_account` JSON or a
file-backed `external_account` using Google STS. Executable, URL, AWS, nested,
authorized-user, and impersonated-service-account credential sources are
rejected. External-account service account impersonation, when present, must
use the fixed `https://iamcredentials.googleapis.com/` API.
The provider requests only the `https://www.googleapis.com/auth/cloud-platform`
scope. Credential and external subject-token files are reopened, bounded, and
permission-checked on every refresh so projected-file rotation is observed;
projected read-only mode `0644` is accepted and group/world write bits fail
closed. Provide endpoint and CA separately;
this mode does not perform cluster discovery. Grant only the Google IAM needed
to access the cluster endpoint, then bind the principal through Kubernetes
RBAC.

### Identity check

EKS, AKS and GKE tokens are renewed often. After each renewal, Versus checks
that the new token belongs to the same identity before it uses the token. When
the check passes, history and continuous capture carry on across the renewal.

The check calls one host per provider. Allow outbound HTTPS to it:

| Provider | Host |
| --- | --- |
| EKS | The regional STS host Versus already uses for tokens: `sts.<region>.amazonaws.com`, or `sts.<region>.amazonaws.com.cn` in China regions. |
| AKS, `environment: public` | `login.microsoftonline.com` |
| AKS, `environment: government` | `login.microsoftonline.us` |
| AKS, `environment: china` | `login.chinacloudapi.cn` and `login.partner.microsoftonline.cn` |
| GKE | `oauth2.googleapis.com` |

Then requests pause until the check
answers again. History is kept and nothing is rebuilt. The capture status shows why:

| Reason | Meaning |
| --- | --- |
| `proof_unreachable` | Versus can't reach the check host. |
| `proof_host_not_allowed` | The AKS signing keys are on a host outside the list above. The connector's `environment` doesn't match the cluster's tenant. |
| `proof_unavailable` | The check host answered but couldn't confirm the token now, for example a server error or rate limit. |

See [Security and troubleshooting](#security-and-troubleshooting) for what to do.

## Change capture

`change_capture` defaults to `continuous`: Versus records supported changes
while running, even when nobody has the dashboard open. To opt out, set
`change_capture: demand` to collect on reads instead; idle periods and a cold
start can leave history gaps.

Add the setting to your existing single-cluster configuration:

```yaml
connectors:
  kubernetes:
    change_capture: continuous
```

With the Helm chart, set `connectors.kubernetes.changeCapture` to `continuous`
or `demand` in your values; the chart writes it to `change_capture`:

```yaml
connectors:
  kubernetes:
    enabled: true
    changeCapture: demand
```

For several clusters, set `change_capture` in each cluster entry. Settings for
agent learning (_Enterprise_) can also go beside `clusters`, to apply to all of them.
This example lets findings from the Last version layer (`version`) send alerts in
both clusters:

```yaml
connectors:
  kubernetes:
    multiple: true
    anomaly_detection:            # every cluster
      alert_layers: [version]
    clusters:
      - cluster_id: east
        change_capture: continuous
        # endpoint, ca_data and auth for east
      - cluster_id: west
        change_capture: demand
        # endpoint, ca_data and auth for west
```

See the [per-cluster example](/agent/kubernetes/multi-cluster#setup) for complete
entries. Restart Versus after configuration changes.

### Linked break-log source

Open the cluster's **Settings** gear at the far right of the Kubernetes tab bar.
Under Log capture at break, link an already configured Loki, Elasticsearch,
SigNoz, Graylog, CloudWatch Logs or Splunk source. Verify its Kubernetes field
mapping and workload scope with **Test link**, then click **Use this source**. This extends
[Logs at break](auto-detect-issue.md#linked-source-and-wait-for-logs);
it does not change current/live logs.

| Saved cluster setting | Value |
| --- | --- |
| `break_logs.linked_source` | Name of the configured log source selected in cluster Settings. |
| `break_logs.fields` | Existing per-source Kubernetes field mappings. |
| `break_logs.ingest_delay` | Optional integer seconds, **0–3600** inclusive. Leave it empty to use the usual time for the source; `0` is an explicit zero-delay estimate. |

These are saved cluster settings, not `connectors.kubernetes` YAML keys.
Use **Wait for logs (seconds)** only when needed. Built-in estimates
are **30s** for Loki, **60s** for Elasticsearch/SigNoz/Graylog, and **120s** for
CloudWatch Logs/Splunk. Readiness is the selected window end plus this delay.
It is an estimate, so some lines can arrive later. Background settling is
automatic when a source is linked.

### Break-log evidence limits

Raw break-log excerpts and identity metadata are bounded on both file and
PostgreSQL storage, separately from general Timeline history:

| Evidence | Limit |
| --- | --- |
| Raw snapshots and their metadata | **24 hours**, **2,000 snapshots**, **8 MiB serialized state including metadata**. |
| Identity history | **1 MiB** total reservation per evidence scope; **40 Pods** and **64 KiB** per namespace/root UID. |
| All identity metadata | **2 MiB** within the overall 8 MiB cap. |
| Break identity manifest | Up to **20 Pods per root occurrence**, retained within the same 24-hour horizon and metadata budget. |

Sampling or eviction of healthy and retired Pod identities leaves explicit
coverage gaps scoped to the affected root/namespace; loss markers are retained
for the 24-hour horizon. Under pressure, root markers may be coarsened to the
affected namespace. These budgets do not guarantee all-fleet identity coverage
or retention of every excerpt for a full day. Settled excerpts may outlast source
retention only within the same limits; they are not a long-term archive.

### History storage

| Backend | Kubernetes evidence policy |
| --- | --- |
| File | Per evidence scope, up to **24 hours**, **5,000 history records**, and a **4 MiB serialized evidence-state budget**. Older history is pruned to fit; active issue state is protected. If protected state still cannot fit, the commit fails rather than deleting active state. Persist the data directory to survive restarts. |
| [PostgreSQL](/configuration/postgres-storage) | Kept for **7 days** by default (`kubernetes.evidence.retention: "168h"`) and deleted by whole calendar month, so pages show at least the last 7 days and up to about 5 weeks. Set a longer value, or `"0"` to keep everything. See [How long history is kept](/configuration/postgres-storage#how-long-history-is-kept). |
| Memory | Ephemeral: evidence is lost when the process stops. |

Bounded pages, query windows and per-operation payload limits constrain work,
not PostgreSQL history retention. Choosing a longer time range cannot recover
uncaptured or file-pruned evidence.

| Symptom | What to check |
| --- | --- |
| Configured continuous capture reports effective Demand | Check the reported reason. Projected ServiceAccount tokens must be verifiable against the cluster API server. Unverified rotating or cloud identities, and unsupported storage, fall back to demand; selecting continuous alone does not guarantee coverage. |
| History has gaps or is unavailable | Check capture mode, runtime uptime, current reader permissions, and the backend's history policy above. Revoked credentials stop capture. A namespace-only reader role saves no history; see [Least privilege](/agent/kubernetes/configuration#least-privilege). Expand the history warnings rather than assuming nothing changed. |
| Multiple replicas need continuous history | Use shared PostgreSQL storage and the same connector configuration on current versions. Duplicate-free capture is verified for static readers and verified projected ServiceAccount readers, not every cloud identity. Confirm effective continuous capture on each replica. v1.4.34 and v1.4.35 replicas can run together during a rolling update; see [What happens on first start](/migration/migration-v1.4.35.md#what-happens-on-first-start). When upgrading from a version before v1.4.34, stop all old capture instances first. |
| A large cluster responds slowly | Large inventories, including around 50,000 resources, can still be slow. Retry the read. Temporarily switching to demand may help reduce background work, but is not a guaranteed fix and can leave idle history gaps. |

## Kubernetes RBAC

Versus Enterprise `infrastructure:view` controls access to the Versus UI/API.
It does not grant Kubernetes permissions. Bind the connector identity inside
Kubernetes separately. For `in_cluster`, that identity is the pod
ServiceAccount. For `eks`, it is normally the Kubernetes group assigned by the
EKS access entry.

The one-file manifest creates this role for you. So does the Helm chart once the
connector is turned on (`connectors.kubernetes.enabled: true`) with
`auth.mode: in_cluster`. Write it yourself only when you manage
RBAC outside the chart (`kubernetesReaderRBAC.external: true`) or use another
auth mode. It is the same role the chart creates by default: discovery,
resources, logs, metrics, and the optional Gateway API, Argo CD, Argo Rollouts
and Flux kinds, with read verbs only and no `secrets`.

When `auth.mode: eks` is used with an IAM role, the binding subject is normally
the Kubernetes group configured on the EKS access entry, not the pod
ServiceAccount. The [EKS with IRSA example](/examples/eks-irsa-kubernetes-reader)
shows that mapping. The ServiceAccount binding below is for `in_cluster` mode.

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: versus-kubernetes-reader
rules:
  - nonResourceURLs: ["/.well-known/openid-configuration", "/openid/v1/jwks"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["nodes", "namespaces", "pods", "services", "events", "configmaps", "serviceaccounts", "persistentvolumeclaims", "persistentvolumes"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets", "daemonsets", "replicasets", "controllerrevisions"]
    verbs: ["get", "list"]
  - apiGroups: ["batch"]
    resources: ["jobs", "cronjobs"]
    verbs: ["get", "list"]
  - apiGroups: ["discovery.k8s.io"]
    resources: ["endpointslices"]
    verbs: ["get", "list"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses", "networkpolicies"]
    verbs: ["get", "list"]
  - apiGroups: ["autoscaling"]
    resources: ["horizontalpodautoscalers"]
    verbs: ["get", "list"]
  - apiGroups: ["policy"]
    resources: ["poddisruptionbudgets"]
    verbs: ["get", "list"]
  - apiGroups: ["storage.k8s.io"]
    resources: ["storageclasses"]
    verbs: ["get", "list"]
  - apiGroups: ["apiextensions.k8s.io"]
    resources: ["customresourcedefinitions"]
    verbs: ["get", "list"]
  - apiGroups: ["metrics.k8s.io"]
    resources: ["nodes", "pods"]
    verbs: ["get", "list"]
  - apiGroups: ["gateway.networking.k8s.io"]
    resources: ["gateways", "httproutes"]
    verbs: ["get", "list"]
  - apiGroups: ["argoproj.io"]
    resources: ["applications", "rollouts"]
    verbs: ["get", "list"]
  - apiGroups: ["kustomize.toolkit.fluxcd.io"]
    resources: ["kustomizations"]
    verbs: ["get", "list"]
  - apiGroups: ["helm.toolkit.fluxcd.io"]
    resources: ["helmreleases"]
    verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: versus-kubernetes-reader
subjects:
  - kind: ServiceAccount
    name: versus-incident
    namespace: versus
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: versus-kubernetes-reader
```

### Least privilege

The default reader role grants read verbs only and **no `secrets`**. It never
changes anything in the cluster. Each grant below is a trade-off you can change.

Because the default role has no `secrets`, the chart also sets
`exclude_resources: ["secrets"]`, so Versus never tries to list Secrets. Secret
is then reported as turned off, not as a warning or a permission error.

### Where to see what is not read

On the Kubernetes page, a grey info marker sits next to **Last synced** in the
top bar, for example **1 turned off**. Hover, focus or press it to open the
sync details. They list:

- **The connector may not read:** each kind the identity may not
  read, with its reason, then **Everything else is shown.**
- **Turned off in the connector settings:** the kinds excluded by `exclude_resources`,
  for example `Turned off in the connector settings: Secret`.
- A **How to change what the connector reads** link to this page.

When the sync has failed or is incomplete, or with namespace-only access, the same
lines appear at the end of that status's details. The marker is not shown when
every kind is read.

If you write your own role without `secrets`, set the same exclusion so Secret
is not reported as permission denied:

```yaml
connectors:
  kubernetes:
    exclude_resources: ["secrets"]
```

| Reader role | What you see | History |
| --- | --- | --- |
| Default role (one-file manifest, or the chart with `connectors.kubernetes.enabled: true`) | Everything except Secrets and Helm releases. The sync details next to **Last synced** list Secret as turned off; the Helm tab says it needs Secret access. | Saved every cycle |
| Default role plus `secrets` (`kubernetesReaderRBAC.secrets: true`) | Everything, including Helm releases | Saved every cycle |
| Without the optional kinds (`kubernetesReaderRBAC.optionalKinds: false`) | Everything except Gateway, HTTPRoute, and the Argo CD, Argo Rollouts and Flux kinds | Saved every cycle |
| Namespace-only `Role`/`RoleBinding` | Live, partial view of the granted namespaces only | Not saved |

### Helm releases need Secret access

Helm stores each release in a Secret in the release namespace. To list Helm
releases, the connector identity needs `list` on `secrets`. Without it, the Helm
tab shows:

> Helm releases need list access to Secrets. Versus reads only their labels, never their contents.

The trade-off: Versus requests only the labels and metadata of those Secrets,
but Kubernetes RBAC cannot limit a `list` to metadata. A `list` grant lets the
connector identity read Secret **values** in every namespace it can list. That
is why the default role leaves it off. Grant it only if you accept that.

With the Helm chart, turn it on and upgrade. `kubernetesReaderRBAC.secrets: true`
does two things: it adds `list` on `secrets` to the reader role, and it removes
`secrets` from `exclude_resources`, so Secret is no longer listed as turned off
in the sync details next to **Last synced**.

```bash
helm upgrade versus oci://ghcr.io/versuscontrol/charts/versus-incident -n versus --reuse-values --set kubernetesReaderRBAC.secrets=true
```

If you manage the role yourself, add this rule to it, and remove `secrets` from
`exclude_resources` if you set it:

```yaml
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["list"]
```

### Optional kinds

The default role reads Gateway API Gateways and HTTPRoutes, Argo CD
Applications, Argo Rollouts, and Flux Kustomizations and HelmReleases. The
grants are harmless when those CRDs are not installed. To leave them out, set
`kubernetesReaderRBAC.optionalKinds: false` in the chart, or remove the last four
rules from your own role. Everything else is still shown.

### Namespace-only access

A namespace-only role, a `Role` and `RoleBinding` in each observed namespace
with no cluster-wide grant, gives a live, partial view of those namespaces
only. It saves **no Kubernetes history**: history needs a cluster-wide read of
Namespaces so Versus can identify the cluster. The top bar shows the namespaces
it reads; open that status for details, including any kinds not read (see
[Where to see what is not read](/agent/kubernetes/configuration#where-to-see-what-is-not-read)).
Cluster-scoped data such as
Nodes is not shown, and Workloads and Issues may need a namespace selected.
When you need history, use the cluster-wide reader role.

Set it up in three steps:

1. Turn off the chart's reader role, so it creates no cluster-wide grant.
2. Bind the connector identity with a `Role` and `RoleBinding` in each namespace.
3. Name those namespaces in `namespaces`. Versus reads them from the first sync
   on, and again after every restart.

With the Helm chart, steps 1 and 3 are one command (here for `shop` and
`payments`):

```bash
helm upgrade versus oci://ghcr.io/versuscontrol/charts/versus-incident -n versus --reuse-values --set connectors.kubernetes.enabled=true --set kubernetesReaderRBAC.external=true --set 'connectors.kubernetes.namespaces={shop,payments}'
```

In `config.yaml` or `connectors.yaml`:

```yaml
connectors:
  kubernetes:
    namespaces: ["shop", "payments"]
```

With `kubernetesReaderRBAC.external: true` the chart sets no
`exclude_resources`. If your Roles leave out `secrets`, set
`exclude_resources: ["secrets"]` too (`--set 'connectors.kubernetes.excludeResources={secrets}'`).

## Connection options

These keys apply to the single connector or to each multi-cluster entry.

| YAML key | Purpose |
| --- | --- |
| `endpoint` | Kubernetes API base URL; supply it explicitly for native cloud authentication. |
| `cluster_id` | Stable cluster identity; single-cluster mode falls back to `default` when empty. Multi-cluster mode requires a unique ID. |
| `credential_id` | Credential identity used to separate cached cluster evidence. |
| `ca_file` / `ca_data` | Trusted CA file or base64 CA data; choose one form. |
| `server_name` | Trusted TLS certificate hostname when different from the endpoint. |
| `timeout` | Request duration, such as `10s`. |
| `discovery_ttl` | Discovery cache duration, such as `5m`. |
| `allow_private_networks` | Permit private API-server addresses. |
| `endpoint_cidrs` | Explicit allowed endpoint network ranges. |
| `exclude_resources` | Resources, by plural API name such as `secrets`, that Versus never lists. They show as turned off in the connector settings, not as permission denied. |
| `namespaces` | Namespaces to read when the identity may read only inside some namespaces. See [Namespace-only access](/agent/kubernetes/configuration#namespace-only-access). |
| `allow_loopback` | Test-only loopback access; not for production. |
| `actions.enable` | Enable separately authenticated action clients; disabled by default. |
| `actions.max_replicas` | Replica ceiling for supported scale operations. |
| `actions.timeout` | Action request duration; when omitted, uses the connector timeout. |

## Helm values

Helm values use camelCase where the runtime YAML uses snake_case. For example,
`caData`, `clusterID`, `credentialID`, `discoveryTTL`, `allowPrivateNetworks`,
`endpointCIDRs`, `auth.tokenFile`, and `actions.maxReplicas` map to the keys
above. Native auth fields also use camelCase, such as `eks.clusterName`,
`eks.roleARN`, `aks.credentialMode`, and `gke.credentialsFile`.

The Kubernetes connector is off by default in the chart. Turn it on with
`--set connectors.kubernetes.enabled=true`: the connector then reads the cluster
Versus runs in, and the chart creates the read-only reader role. These are the
values that produces:

```yaml
connectors:
  kubernetes:
    enabled: true       # chart default: false
    multiple: false
    auth:
      mode: in_cluster
kubernetesReaderRBAC:
  enabled:              # empty: created automatically for in_cluster
  external: false
  optionalKinds: true
  secrets: false
```

| Value | Default | What it does |
| --- | --- | --- |
| `connectors.kubernetes.enabled` | `false` | Set `true` to turn on the Kubernetes connector (`in_cluster`) and its read-only reader role. |
| `kubernetesReaderRBAC.enabled` | empty | Empty creates the reader role whenever `auth.mode` is `in_cluster`. `true` creates it for any mode. `false` skips it. `external: true` always skips it; with `in_cluster`, the install then fails unless `external: true`. |
| `kubernetesReaderRBAC.external` | `false` | `true` means you bind the connector identity to your own role or RoleBindings. The chart creates no reader role. |
| `kubernetesReaderRBAC.optionalKinds` | `true` | Reads Gateway, HTTPRoute, Argo CD Applications, Argo Rollouts, and Flux Kustomizations and HelmReleases. |
| `connectors.kubernetes.excludeResources` | empty | Empty renders `["secrets"]` when the chart creates the reader role without `secrets`, and `[]` with `external: true` or `secrets: true`. Set a list to choose. |
| `connectors.kubernetes.namespaces` | `[]` | Namespaces to read with a namespace-only role. |
| `kubernetesReaderRBAC.secrets` | `false` | Lists Secrets so the Helm tab can show Helm releases, and drops `secrets` from the default exclusion. See [Helm releases need Secret access](/agent/kubernetes/configuration#helm-releases-need-secret-access). |

The chart defaults also include `clusterID: default`, `timeout: 10s`,
`discoveryTTL: 5m`, `actions.enable: false`, `actions.maxReplicas: 20`, and
`actions.timeout: 15s`. Keep credential values in Secrets or mounted files, not
committed values files. See [Installing with Helm](/configuration/helm) and the
complete [EKS with IRSA example](/examples/eks-irsa-kubernetes-reader).

## Network and TLS policy

Production endpoints must use HTTPS. Public addresses are allowed by default.
Private managed APIs require `allow_private_networks: true` or narrowly scoped
`endpoint_cidrs`. DNS is resolved and every address checked at connect time;
loopback is test-only, while metadata, link-local, multicast, unspecified,
redirect, proxy, userinfo, query, and non-root base endpoints are rejected.
Use the cluster CA. TLS verification defaults to the endpoint hostname; set
`server_name` only when the certificate uses a different trusted DNS name.

## Security and troubleshooting

Kubeconfig supports server, CA file/data, token/tokenFile, client certificate/key
file/data, and context selection. It rejects insecure TLS, proxy URLs, basic
auth, impersonation, every exec command, and legacy auth-provider credentials.
Cloud credential HTTP clients have deadlines, bounded bodies, no redirects or
proxy inheritance, TLS verification, and fixed production endpoints.

The admin API and Kubernetes page return a safe error code, explanation, and
next action:

Pod-log diagnostics use the same safe codes, including
`tls_verification_failed`, `dns_resolution_failed`, and
`cluster_permission_denied`, without exposing raw upstream responses or causes.

| Code | What to check |
| --- | --- |
| `credential_unavailable` | Configure the selected auth mode. For EKS, provide IRSA, Pod Identity, environment credentials, or an explicitly selected static profile. |
| `cluster_authentication_failed` | Verify cloud identity, cluster access mapping, token audience, and credential expiry. |
| `cluster_permission_denied` | Grant the connector identity the required read-only Kubernetes RBAC. |
| `tls_verification_failed` | Verify `ca_data` or `ca_file` and `server_name` against the API-server certificate. |
| `dns_resolution_failed` | Resolve the configured endpoint from the Versus container. |
| `connection_failed` | Check endpoint CIDRs, private-network access, routes, firewall rules, and security groups. |
| `request_timeout` | Check API-server reachability and control-plane latency before increasing the timeout. |
| `response_too_large` or `operation_budget_exhausted` | Narrow the namespace, resource category, selectors, search query, or result limit. |
| `connector_configuration_invalid` | Check the endpoint, network policy, CA selection, and auth-mode fields, then restart Versus. |
| `proof_unreachable` | Allow outbound HTTPS from Versus to the identity check host named in the warning. See [Identity check](#identity-check) for the host per provider. |
| `proof_host_not_allowed` | Set the AKS `environment` to the cloud of the cluster's tenant: `public`, `government`, or `china`. Restart Versus. |
| `proof_unavailable` | Usually clears on its own. Versus retries and resumes with history kept. If it lasts, check that the identity check host and the cluster API server are healthy. |

The server log shows one line when each cluster connects, and a warning that
names the cluster, the cause and what to check when a kind cannot be read or
collection fails. A failure that lasts is repeated at most every 10 minutes.
Set `LOG_LEVEL=debug` for more detail: each kind's state, capture stages,
timings and retries.
