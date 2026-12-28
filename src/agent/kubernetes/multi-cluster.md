# Kubernetes Multi-Cluster

Connect several Kubernetes clusters to one self-hosted Versus deployment.
Use the fleet view to compare cluster health, then open a cluster's
[Harness Dashboard](/agent/connectors/kubernetes) to investigate workloads,
issues, and recent changes.

Multi-cluster connections are available in OSS and Enterprise. Enterprise
adds per-member cluster permissions within the deployment's single
organization; clusters are not assigned to separate organizations.

![Clusters page with two clusters, east and west, both Ready: each has 12 of 12 ready nodes, 19 of 28 running Pods, 26 warnings, and 3 broken; only east shows Last change 9 min ago](../../docs/images/kubernetes-multi-cluster.png)

## Setup

Configure `connectors.kubernetes` in `config.yaml`, or in an optional
`connectors.yaml` beside it. Both files use the root `connectors:` wrapper.
Set `multiple: true` and put each cluster's connection settings under `clusters`:

```yaml
connectors:
  kubernetes:
    multiple: true
    clusters:
      - cluster_id: east
        display_name: Production East
        endpoint: https://east.api.example
        ca_data: ${KUBERNETES_EAST_CA_DATA}
        change_capture: continuous
        auth:
          mode: token_file
          token_file: /run/secrets/kubernetes-east-reader-token
      - cluster_id: west
        display_name: Production West
        endpoint: https://west.api.example
        ca_data: ${KUBERNETES_WEST_CA_DATA}
        change_capture: demand
        auth:
          mode: token_file
          token_file: /run/secrets/kubernetes-west-reader-token
```

Use 1 to 16 entries. Each `cluster_id` must be unique, use lowercase letters,
digits, or hyphens, begin and end with a letter or digit, and contain at most
63 characters. API endpoints must be distinct after normalization. At most one
entry may use `auth.mode: in_cluster`. Optional `display_name` is limited to
128 bytes; the UI uses the ID when no display name is set.

Put each cluster's `auth`, network/TLS settings, and optional `actions` settings
inside its own entry. Auth modes may differ across clusters. Actions remain disabled
unless enabled on that entry and require separate actor credentials; never
reuse reader credentials for writes.

Each entry also owns its `change_capture`: east above records continuously,
while west opts out with `change_capture: demand` and collects on reads. See
[Change capture](/agent/kubernetes/configuration#change-capture) for history gaps
and effective capture modes.

To share [agent learning](agent-learning.md#customize-a-cluster) settings
(_Enterprise_) across clusters, put `anomaly_detection` beside `clusters`. Add it
inside an entry to override single settings for that cluster.

This example lets findings from the Last version layer (`version`) send alerts in
every cluster. In east, alerts start after 48 hours of learning instead of 24:

```yaml
connectors:
  kubernetes:
    multiple: true
    anomaly_detection:            # every cluster
      alert_layers: [version]
    clusters:
      - cluster_id: east
        # endpoint, ca_data and auth as above
        anomaly_detection:        # east only
          first_grace: 48h
```

See [Configuration](/agent/kubernetes/configuration) for authentication modes,
reader and actor RBAC, network restrictions, safety controls, and error codes.
The [EKS with IRSA example](/examples/eks-irsa-kubernetes-reader) shows how to
prepare an IAM-authenticated reader for an EKS entry.

For Helm, use the same `multiple`/`clusters` structure with chart keys such as
`clusterID`, `displayName`, `caData`, and `auth.tokenFile` inside each entry.
Set `changeCapture` inside each `connectors.kubernetes.clusters` entry; for a
single cluster, use `connectors.kubernetes.changeCapture`. Do not place
single-cluster fields beside `clusters`. Restart Versus after changing connector
configuration.

### Existing single-cluster setups

Omitting `multiple` is equivalent to `multiple: false`. Existing single-cluster
configuration remains valid: keep connection and authentication fields directly
under `connectors.kubernetes` and omit `clusters`.

```yaml
connectors:
  kubernetes:
    multiple: false
    endpoint: https://api.example
    ca_data: ${KUBERNETES_CA_DATA}
    auth:
      mode: token_file
      token_file: /run/secrets/kubernetes-reader-token
```

The dashboard opens directly, without a fleet selector or a required `cluster`
URL parameter.

## Fleet Health

Open **Connectors > Kubernetes** to see the fleet. Each cluster row shows its
display name, ID, Kubernetes version, and snapshot state and time. The provider
shows for Amazon EKS, Azure AKS, and Google GKE clusters.

Ready/total nodes and running/total Pods have readiness meters. Signals show
warnings, a broken count only when positive, and **Last change** only when a
valid recorded timestamp is available. An absent Last change line does not
mean no changes occurred. If the cluster doesn't report its version, the row
shows "Version unknown". On phones, scroll the cluster rows horizontally to reach the
remaining columns and actions; they do not become cards.

Health shows whether Versus can read the cluster, not whether every workload is healthy:

| Label | Meaning |
| --- | --- |
| **Failed** | Versus can't read the cluster, or at least one resource type. Open the cluster and select the sync status in the top bar to see why, fix the cause, then use **Retry**. If it says reading stopped on an internal error, Versus tries again on its own. |
| **Incomplete** | Some resource types were read only in part, or the data is out of date. |
| **Not ready** | Versus has no sync report for the cluster. If the cluster did not respond, the row says so. |
| **Preparing** | The first sync is still running. |
| **Syncing** | The cluster was ready before, and Versus is reading some resource types again. |
| **Ready** | Every resource type the connector may read is up to date. |

Clusters are listed in this order, so the ones that need action come first. Name/ID filtering appears for more than six clusters. The
catalog refreshes every 30 seconds while the page is active; successful
summaries may be cached for 30 seconds. A failing cluster does not prevent the
other configured clusters from appearing.

## Open and Switch Clusters

Select a cluster row to open its dashboard, or **Review issues** to open its
Issues tab. In the application, the fleet URL is `/agent/kubernetes`; a selected
cluster uses `/agent/kubernetes?cluster=east`, with `&view=issues` for Issues.
These are application URLs, separate from this documentation site's routes.

Use the dashboard cluster selector to switch clusters, or **Clusters** to
return to the fleet. Switching preserves the dashboard view but clears the
selected resource, its detail tab, and namespace selection from the URL.
Resource selections and cached evidence are scoped to the selected cluster;
switching does not reuse another cluster's dashboard state. In multi-cluster
mode, cluster-specific API requests require an explicit `cluster` selection.

If a cluster is removed or access is revoked, its dashboard returns to the
fleet with an unavailable notice. Unknown and unauthorized cluster IDs are
not disclosed as separate cases.

## Permissions

OSS retains gateway authentication for admin access and exposes every configured
cluster to all authenticated operators. Kubernetes RBAC still applies independently to
every connector identity.

Enterprise requires `infrastructure:view` and applies the signed-in member's
effective cluster grants, including team grants, within the self-hosted
deployment's single organization. The fleet omits clusters the member cannot
access, and direct requests for an invisible cluster return not found.
Organization identity comes from the authenticated request, not a cluster URL
parameter or a per-cluster organization assignment. If no clusters are visible,
the fleet shows **No clusters available**.

Versus permissions do not grant Kubernetes API access. Configure each reader
and actor identity's Kubernetes RBAC separately, as described in
[Configuration](/agent/kubernetes/configuration).

## Troubleshooting

| Symptom | Check |
| --- | --- |
| Configuration is rejected at startup | With `multiple: true`, move every setting except `clusters` and `anomaly_detection` into the cluster entries. Check entry count, IDs, duplicate endpoints, display-name length, and that no more than one entry uses `in_cluster`. |
| A cluster row says **The cluster did not respond.** | Check its endpoint, network/TLS restrictions, and reader credentials from the Versus runtime, then use **Retry**. Other cluster rows remain available. |
| A cluster is **Incomplete** | Open the cluster and select the sync status in the top bar to see which resource types are incomplete and why. Until it is Ready, treat the counts as incomplete. |
| A cluster link returns to the fleet, or no clusters are available | Check that the cluster is still configured. In Enterprise, also check `infrastructure:view` and the member's effective cluster grants. Unknown and unauthorized IDs both remain undisclosed. |
| An API request reports `cluster_required` | Supply the configured `cluster` ID explicitly in multi-cluster mode. |

For credential-specific failures and action safety settings, use the
[Configuration reference](/agent/kubernetes/configuration).
