# Tool Reference

The AI SRE Agent uses read-only tools to gather evidence before it answers.
Open **AI → Connectors & Tools** to set them up. The page is organized as
Connectors, Data Source Tools, and Common.
Connector and data-source cards control their hidden model tools atomically;
Common tools remain individual cards. Chat and Analyze have independent
policies. Versus self-knowledge is internal and appears only as one recovery
card when a legacy child policy disabled it.

![The Connectors & Tools page, selected under AI in the sidebar, with Chat and Analyze tabs: Kubernetes shows Connection needed and Source control shows Setup needed; Loki shows Configured and Logs tools Ready; Metrics tools, Prometheus and CloudWatch Metrics show Data source needed](../../docs/images/agent-tool-catalog-dark.png)

During the one-release grouped-policy compatibility window, deployments must
retain legacy child-deny fields until every old replica has been retired. A
group change uses a legacy transition marker and child denies around the grouped
policy CAS; the two blobs are not atomically committed together. Interrupted or
conflicting transitions therefore remain disabled for both old and new replicas
and must be retried by the same requested operation before another group change.

Every tool call, including its arguments and result, is recorded with the AI
response for audit. A tool reads and ranks data; it never mutates cluster state,
runs remediation, triggers on-call, or sends a notification.

## Versus tools

The `versus` group reads state already held by Versus. These internal tools need
no external integration and are always available to an agent whose policy allows
them. The **Connectors & Tools** page can hide this group because there is nothing for an
operator to connect.

| Tool | What it returns |
|---|---|
| `get_system_overview` | Scoped incident, service, pattern, source-coverage, and detection-health summary |
| `list_services` | Observed services and their incident activity |
| `get_service` | One service and its bounded reliability context |
| `get_incident` | One incident and its bounded, redacted analysis history |
| `search_incidents` | Scoped incident history with bounded pagination |
| `list_patterns` | Learned signal patterns and their current status |
| `get_pattern` | One learned pattern with bounded, redacted samples |
| `list_analyses` | Prior AI analyses for an incident or service |
| `get_alert_decision` | The latest provider-neutral alert decision and its evidence |
| `list_capabilities` | Configured and available Versus capabilities and setup actions |
| `get_detection_health` | Configured signal coverage and dark signal categories |

## Kubernetes tools

See [Kubernetes](/agent/connectors/kubernetes) for authentication modes,
RBAC, private endpoint policy, refresh behavior, and troubleshooting.

The Kubernetes connector provides one operator card and read-only
model tools: `get_cluster_overview`, `discover_k8s_resources`,
`query_k8s_resources`, `get_k8s_resource`, `list_workloads`, `get_workload`,
`list_k8s_events`, and `get_pod_logs`.

## AWS tools

_In development — not released yet._ See [AWS Harness](../../in-development/aws-harness.md)
and the [AWS FinOps Agent](../../in-development/aws-finops-agent.md).

The AWS connector provides two operator cards, **AWS** and **AWS FinOps**. Both
need `infrastructure:view`. The tools read only what Versus already stores: the
connection state, the CloudTrail change history and the cost data from the
once-a-day refresh. They never call
AWS and never spend a paid Cost Explorer request. If an answer needs data that
has not been fetched, the tool says so and returns a link to the page. Web Chat
and the `versus-devops` command line tool get the same tools and the same
answers.

| Tool | Card | What it returns |
|---|---|---|
| `get_aws_connection` | AWS | Each account's status, last check and sync freshness, denied services with the IAM actions that fix them, regions not enabled and sync gaps |
| `get_aws_changes` | AWS | Who changed what in a window of up to 24 h, with error bursts, gaps and the likely cause of an alarm; it never says "No changes" over a gap. See [AWS Changes](../aws/changes.md) |
| `cost_breakdown` | AWS FinOps | Total, change, forecast and spend by service, account, account group, region or team |
| `cost_drivers` | AWS FinOps | What moved the cost between two periods, by cause, with owners; the drivers add up to the change |
| `cost_increases` | AWS FinOps | Detected increases with start day, monthly impact, owner and status |
| `cost_increase_detail` | AWS FinOps | One increase: where it came from, the change that likely started it, the owner rule and related savings |
| `savings_opportunities` | AWS FinOps | Savings found with monthly saving, effort, risk and owner; read-only guides |
| `budget_status` | AWS FinOps | Each budget against month-to-date cost and the forecast: on track, at risk or over budget |
| `cost_accounts` | AWS FinOps | The accounts behind the cost source with status, group, cost, change, top driver and top team |

The cost tools take an optional period (`YYYY-MM`, `mtd` or `last_30d`) and
filters for accounts, regions and teams. Versus computes every number; the
model only explains the result and cites the tool call. Actions such as
marking an increase expected, dismissing a saving, budgets, the paid refresh
and exports are not tools; they stay in the FinOps page.

## Common tools

The `common` group connects AI investigations to operational data. Each tool is
offered only when its requirement is satisfied and its Chat or Analyze policy
allows it.

### Get related logs

Reads a bounded, redacted slice of logs for a service and time window. Configure
a [log data source](../data-sources.md), then use the provider guide for details,
such as [Elasticsearch](../data-sources/elasticsearch.md),
[Loki](../data-sources/loki.md), or
[CloudWatch Logs](../data-sources/cloudwatch-logs.md).

Every returned line is scrubbed by the configured redactor before it reaches
the AI model. The default time window is 15 minutes and the maximum is 1440
minutes (24 hours). The tool returns 50 lines by default and caps the result at
200 lines.

### Find runbook

Searches indexed runbooks for operational guidance. It requires an AI embedder
and a runbook index. See [Find Runbook](./find-runbook.md) for corpus setup,
redaction, and air-gapped ingestion.

### Recent changes

Reads recent commits from configured source repositories. It requires a GitHub
integration and at least one repository. See
[Recent Changes](./recent-changes.md) for authentication and repository setup.

### Describe dependencies :id=describe_dependencies

Reads the operator-configured service dependency graph so the AI can reason
about upstream causes and downstream impact. Configure the graph in
`tools.describe_dependencies.services` as shown below.

### Describe baseline :id=describe_baseline

Reads learned expectations for one exact service and signal over a requested
current window from 5 minutes through 24 hours. Use `logs` to return up to 50
deterministically ordered log-pattern baselines, or pass an exact pattern ID as
the signal to select one pattern. The response includes expected mean and
standard deviation, observation count, confidence, last-trained time, source
family, provenance, availability, and explicit truncation metadata.

The tool requires `infrastructure:view`. It never returns raw samples, query
expressions, endpoints, or credentials. The OSS catalog does not persist a
comparable current window value, so log records return `current_value: null`
with an explicit reason instead of manufacturing a service-wide rate. Licensed
providers can append metric or trace records without replacing OSS log records;
restricted or failed extensions leave log baselines available.

## Tool configuration

Configuration for `describe_dependencies`, `recent_changes`, `find_runbook`,
and Kubernetes lives in an optional **`tools.yaml`** file
placed next to `config.yaml`. `tools.yaml` provides data and credentials; it is
not a tool allow-list.

The root of `tools.yaml` also carries two shared tool-loop knobs that apply to
every tool dispatch:

| Knob | Default | Description |
|---|---|---|
| `tool_timeout` | `20s` | Caps a single tool dispatch so one slow lookup can't consume the 2-minute analysis budget. A timeout surfaces as a tool error, never a hard failure. |
| `parallel_tools` | `false` | When the model emits several tool calls in one turn, run them concurrently instead of sequentially. The audit trail stays deterministically ordered either way. |

### Configure describe dependencies

This tool maps service relationships (upstream /
downstream) so the AI can reason about blast radius and root cause
propagation. Example: if `api` depends on `database` and the database is
failing, the AI can infer that API errors are likely downstream
consequences rather than a separate incident.

Author the service-dependency graph under
`tools.describe_dependencies.services`. Each entry has a `name` and a
`depends_on` list of upstream services. Reverse (downstream) edges are
derived automatically. With an empty `services` list the tool is not
registered.

```yaml
tools:
  describe_dependencies:
    services:
      - name: web
        depends_on:
          - api
      - name: api
        depends_on:
          - database
          - cache
      - name: worker
        depends_on:
          - database
          - queue
```

### Configure recent changes

This tool reads commit histories from your deploy repositories so the AI
can correlate an incident with a recent deploy or config change. Example:
a spike in errors appeared 5 minutes after a commit "migrate users table"
landed in the `api` repo — the AI can flag that deploy as the probable
trigger.

Configure your repositories under `tools.recent_changes.git.repos`. With
an empty `repos` list the tool is not registered.

```yaml
tools:
  recent_changes:
    git:
      repos:
        - url: https://github.com/acme/api.git
          branch: main
          service: api
```

> **See the full guide:** [`recent_changes` Tool](./recent-changes.md)
> covers arguments, the change-record shape, authentication (HTTPS tokens
> and SSH keys), failure behavior, and a Docker example.

### Configure find runbook

This tool grounds the analysis in **your team's own runbooks**. During an
investigation it embeds a short query derived from the incident, runs a
top-K similarity search over a corpus of Markdown runbooks the server
ingests for you, and returns the best-matching excerpts so the model can
cite real remediation steps instead of inventing them. It is
**search-only** — it never executes any remediation, triggers on-call, or
sends a notification.

The tool registers only when an embedding model is configured **and** a
storage backend is available, so the default community build is
unaffected.

```yaml
tools:
  find_runbook:
    embedding_model: text-embedding-3-small
```

Then upload your `*.md` runbooks on the Runbooks page.

> **See the full guide:** [`find_runbook` Tool](./find-runbook.md)
> covers setup, the runbook format, loading runbooks from a folder, and what
> is sent to the AI provider.

## Complete example

A `tools.yaml` combining the common tool integrations and shared knobs:

```yaml
tools:
  tool_timeout: 15s
  parallel_tools: true

  recent_changes:
    git:
      auth:
        token: ${GIT_TOKEN}
      repos:
        - url: https://github.com/acme/api.git
          branch: main
          service: api
        - url: https://github.com/acme/web.git
          service: web
        - url: git@github.com:acme/infra.git
          service: infra
          auth:
            ssh_key_path: /keys/infra_deploy

  describe_dependencies:
    services:
      - name: web
        depends_on: [api]
      - name: api
        depends_on: [database, cache]
      - name: worker
        depends_on: [database, queue]

  find_runbook:
    embedding_model: text-embedding-3-small

  kubernetes:
    auth:
      mode: kubeconfig
      kubeconfig:
        path: /run/kube/config
        context: production
```

## Running with Docker

Mount `tools.yaml` next to your `config.yaml` and pass secrets via
environment variables. If using SSH keys for `recent_changes`, also mount
the key file. On Linux, first make a copy of the key that Versus can read. In the
container, Versus runs as user `65532`:

```bash
mkdir -p keys
sudo install -o 65532 -g 65532 -m 0400 ~/.ssh/web_deploy keys/web_deploy
```

On macOS and Windows, a plain copy is enough.

```bash
docker run -d --name versus-incident \
  -p 3000:3000 \
  -e GATEWAY_SECRET=my-secret \
  -e AGENT_ENABLE=true \
  -e AGENT_MODE=detect \
  -e AGENT_AI_ENABLE=true \
  -e AGENT_AI_API_KEY=sk-... \
  -e GIT_TOKEN=ghp_xxxxxxxxxxxx \
  -v ./config:/app/config \
  -v versus-data:/app/data \
  -v ./keys/web_deploy:/keys/web_deploy:ro \
  ghcr.io/versuscontrol/versus-incident:latest
```

Your `./config/` directory should contain:

```
config/
├── config.yaml
├── agent_sources.yaml
└── tools.yaml              # ← analyze tool config
```

## Docker Compose

```yaml
services:
  versus:
    image: ghcr.io/versuscontrol/versus-incident:latest
    ports:
      - "3000:3000"
    environment:
      GATEWAY_SECRET: ${GATEWAY_SECRET}
      AGENT_ENABLE: "true"
      AGENT_MODE: detect
      AGENT_AI_ENABLE: "true"
      AGENT_AI_API_KEY: ${AGENT_AI_API_KEY}
      GIT_TOKEN: ${GIT_TOKEN}
    volumes:
      - ./config:/app/config
      - versus-data:/app/data
      - ./keys/web_deploy:/keys/web_deploy:ro

volumes:
  versus-data:
```

