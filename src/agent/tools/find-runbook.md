# Find Runbook Tool

Your team already wrote down how to fix things. The runbooks live in a
repo, a wiki, a folder somewhere — and during an incident, nobody can
find the right one fast enough. The `find_runbook` tool puts those
runbooks in front of the analyze agent so its findings cite *your* real
remediation steps instead of generic advice the model invented.

During an investigation the agent embeds a short query derived from the
incident, runs a similarity search over a corpus of Markdown runbooks you
provide, and returns the best-matching excerpts. When an incident looks
like connection-pool exhaustion on `api`, the agent can pull your
"Postgres connection pool exhausted" runbook and ground its analysis in
the exact `SELECT` and `pg_terminate_backend` steps your team trusts.

> **Warning:** This tool is search-only. It reads and ranks runbooks. It
> never executes a remediation, triggers on-call, or sends a
> notification. The agent reads your runbook; a human still runs it.

## What you need

- **AI turned on**, with an API key (`ollama` needs none). Runbook search uses the
  same key as the other AI features. See [AI settings](../configuration.md).
- **An embedding model** from `openai`, `gemini` or `ollama`, or from the
  OpenAI-compatible server set in `agent.ai.base_url`. Claude, DeepSeek and Qwen
  can't be used for runbook search.

_Enterprise:_ to use Claude, DeepSeek or Qwen for the other AI features, choose it
in Admin > AI provider. Keep `openai` or `gemini` with its key in the config file;
runbook search uses that one.

Without an embedding model, analyses run without your runbooks.

## What the agent sees

The agent calls the tool with a natural-language query and gets back
ranked runbook matches:

| Argument | Type | Default | Notes |
|---|---|---|---|
| `query` | string | *(required)* | Natural-language description of the problem, e.g. `"postgres connection pool exhausted on the api service"`. |
| `service` | string | *(all)* | Restrict matches to one service (case-insensitive exact match). |
| `limit` | integer | `5` | Cap the number of matches returned. Capped at `20`. |

Each match carries the runbook's `id`, `title`, `service`, a similarity
`score`, and a bounded `excerpt` of the body so the agent can read the
relevant steps without pulling the whole document.

## In the analysis flow

Here's how the tool shows up during a real investigation. An incident
fires on the `api` service:

> **Incident:** `api` — `FATAL: remaining connection slots are reserved
> for non-replication superuser connections`, error rate climbing.

The analyze agent decides it needs your team's remediation steps and
emits a `find_runbook` call. The arguments are derived from the incident
— and the query is scrubbed through the redactor **before** it is
embedded:

```json
{
  "tool": "find_runbook",
  "args": {
    "query": "postgres connection slots reserved, pool exhausted on api",
    "service": "api",
    "limit": 3
  }
}
```

The tool embeds the query, runs the similarity search, and returns the
standard envelope. `found` is `true` because at least one runbook
matched:

```json
{
  "tool": "find_runbook",
  "found": true,
  "data": {
    "count": 1,
    "service": "api",
    "matches": [
      {
        "id": "postgres-pool-exhausted.md",
        "title": "Postgres connection pool exhausted",
        "service": "api",
        "score": 0.89,
        "excerpt": "1. Check active connections: SELECT count(*) FROM pg_stat_activity; 2. Terminate stuck idle-in-transaction sessions. 3. Roll back the most recent api deploy if the leak is app-side.",
        "source": "postgres-pool-exhausted.md"
      }
    ]
  }
}
```

The agent folds those steps into its conclusion, and the call — its
arguments and what it returned — is recorded in the **Tool calls** section
of the analysis result so you can audit exactly which runbook grounded
the finding.

> **Note:** When nothing matches (or the corpus is empty), the tool
> returns `found: false` with an empty `matches` list. The analysis still
> completes — it just proceeds without runbook grounding.

## Setup

### 1. Turn on AI and choose an embedding model

Set `AGENT_AI_ENABLE=true` and `AGENT_AI_API_KEY`. Then name the embedding model
in `tools.yaml`, and restart Versus:

```yaml
tools:
  find_runbook:
    embedding_model: text-embedding-3-small
```

### 2. Upload your runbooks

1. Go to AI > Connectors & Tools and open **Find runbook**.
2. Click **Open tool**. The Runbooks page opens.
3. Click **Upload .md** and choose one or more Markdown files, up to 1 MiB each.

The agent can search them right away, without a restart. On the same page you can
view or delete a runbook. Uploading a file with the same name replaces the old one.

The Searchable column shows "Yes" when the agent can find a runbook. If it shows
"Not yet", check that AI is on and `embedding_model` is set. The runbook becomes
searchable the next time the agent searches or you upload a file.

If the page says "Runbooks are off", turn on the agent and its AI, then restart
Versus.

### Load runbooks from a folder

To keep runbooks in Git or deploy them with Versus, put the `*.md` files in the
`runbooks/` folder of the data directory:

```text
data/
└── runbooks/
    ├── postgres-pool-exhausted.md
    ├── redis-oom.md
    └── api-5xx-spike.md
```

Mount the folder into the data directory, `/app/data`:

```bash
docker run -d --name versus-incident \
  -p 3000:3000 \
  -v "$PWD/config:/app/config" \
  -v versus-data:/app/data \
  -v "$PWD/data/runbooks:/app/data/runbooks:ro" \
  -e AGENT_ENABLE=true \
  -e AGENT_MODE=detect \
  -e AGENT_AI_ENABLE=true \
  -e AGENT_AI_API_KEY=sk-... \
  ghcr.io/versuscontrol/versus-incident:latest
```

Versus loads new and edited files each time it starts. The log shows how many:

```text
agent: find_runbook: ingested 6 runbook(s) from data/runbooks
agent: find_runbook enabled model=text-embedding-3-small runbooks=6
```

To remove a runbook, delete it on the Runbooks page and delete its file too.
Otherwise it comes back at the next start.

Runbooks added while AI is off become searchable once AI is on.

## Runbook format

A runbook is just a Markdown file. Optional YAML front-matter enriches the
record; without it, the title is derived from the first `#` heading or
the filename.

```markdown
---
title: Postgres connection pool exhausted
service: api
tags: [database, postgres]
---
# Postgres connection pool exhausted

1. Check active connections: `SELECT count(*) FROM pg_stat_activity;`
2. Terminate stuck idle-in-transaction sessions.
3. Roll back the most recent api deploy if the leak is app-side.
```

Front-matter fields, all optional:

| Field | Type | Purpose |
|---|---|---|
| `title` | string | Display title. Falls back to the first `#` heading, then the filename. |
| `service` | string | Single service this runbook applies to. Feeds the `service` filter. |
| `services` | list | Multiple services, when one runbook covers several. |
| `tags` | list | Free-form labels for organization. |

> **Tip:** Set `service` (or `services`) so the agent can scope matches.
> When an incident is on `api`, a `service: api` filter keeps the search
> focused on the runbooks that actually apply.

## What is sent to the AI provider

- **Your runbooks**, as written. Keep passwords and keys out of them.
- **The search query**, which can hold text from the incident. Versus masks
  secrets in it first, and also in the excerpts the agent gets back.

To keep both inside your own network, set `agent.ai.provider` to `ollama`, or
point `agent.ai.base_url` at an OpenAI-compatible server there.

## Prepare runbooks before Versus starts (optional)

Use this in a CI pipeline, or when you build an image for a network without
internet access. You need Go and a clone of the repository:

```bash
git clone https://github.com/VersusControl/versus-incident.git
cd versus-incident
```

1. Put your `*.md` files in `data/runbooks/`.
2. Set `embedding_model` in `config/tools.yaml`.
3. Run the command with AI turned on:

   ```bash
   AGENT_AI_ENABLE=true AGENT_AI_API_KEY=sk-... \
     go run ./cmd/runbook-ingest -config config/config.yaml
   ```

It prints how many runbooks it prepared, and saves them in the storage set in
that config file. With file storage, that is the `data/` folder: ship it with
Versus. With AI off, the command stops with an error and sends nothing.

The command reads the AI settings from the config file and environment variables
only. _Enterprise_ settings saved in Admin > AI provider don't apply to it.

---

Back to the [Tool Reference](./overview.md).
