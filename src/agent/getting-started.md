# Getting Started

This guide takes you from nothing to a running agent in **training
mode**, which reading logs from a **local file**. For the complete list of data sources, please [check here](./data-sources.md).

![Training mode end to end: the agent reads a log file and keeps a Redis cursor of where it stopped, hides secrets, checks whether each line is interesting, skips the ones that are not, clusters the rest into shapes, writes them to the pattern catalog, and you review the result in the web UI](../docs/images/agent-training-mode.svg)

By the end you'll have:

- A way to look at what it learned through the admin UI.
- (Optional) A script that writes realistic test logs so you can
  play with it before pointing the agent at real data.

## Before you start

- Docker (or Podman) on your machine.
- A Redis instance the agent can reach. The agent uses Redis to
  remember where it left off in each log source between restarts.
  For a quick local test:
  `docker run -d --name versus-redis -p 6379:6379 redis:7`.
- About 5 minutes.

## 1. Make a working folder

Create a folder to hold the agent's settings, source list, and logs.
Anything in here is yours — the agent only reads it. What the agent
learns is saved in a Docker volume.

```bash
mkdir -p versus-agent/{config,logs}
cd versus-agent
```

You should end up with:

```
versus-agent/
├── config/
│   ├── config.yaml          # main settings (step 2)
│   └── agent_sources.yaml   # list of log sources (step 3)
└── logs/                    # the file the agent will read
```

## 2. Write a small config

Copy this into `config/config.yaml`. Everything not related to the
agent is turned off so you can focus on training.

```yaml
name: versus
host: 0.0.0.0
port: 3000

alert:
  debug_body: true
  # All channels off — you don't need them for training.

queue:
  enable: false

oncall:
  enable: false

redis:
  host: ${REDIS_HOST}
  port: ${REDIS_PORT}
  password: ${REDIS_PASSWORD}
  db: 0

# Shared secret for ALL admin endpoints (`/api/admin/*` and `/api/agent/*`).
gateway_secret: ${GATEWAY_SECRET}      # any string you choose

# Storage backend for the agent catalog, shadow log, and incident history.
storage:
  type: file
  file:
    max_incidents: 1000

agent:
  enable: true                # turn the agent on
  mode: training              # just watch and learn — no alerts
  poll_interval: 10s
  lookback: 5m

  redaction:
    enable: true
    redact_ips: false

  catalog:
    persist_interval: 30s
    auto_promote_after: 100   # after this many sightings, treat as known

  miner:
    similarity_threshold: 0.4
    tree_depth: 4
    max_children: 100

  regex:
    # In training, this controls "what counts as interesting?".
    # ".*" → learn from every line (good for the first run).
    # Leave the rules empty for now; you can add them later.
    default_pattern: ".*"
    rules: []
```

## 3. Write agent sources

The list of log sources lives in a sibling file `agent_sources.yaml`
next to your main `config.yaml`. For training, point it at a single local log file.

```yaml
sources:
  - name: my-app
    type: file
    enable: true
    file:
      path: /app/logs/my-app.log
      cursor_path: /app/data/my-app.cursor   # where Versus saves how far it has read
      format: text             # "text" or "json"
      from_beginning: true     # read the whole file on first start
```

## 4. Run with Docker

Mount the two config files and the logs folder from your machine, so the
agent can read your application's log file. The `versus-data` volume keeps
the learned catalog across restarts.

> **Reminder.** The agent is **off by default**. Nothing in this
> guide happens until you set `AGENT_ENABLE=true`.

```bash
docker run -d \
  --name versus-agent \
  -p 3000:3000 \
  -v "$PWD/config:/app/config:ro" \
  -v versus-data:/app/data \
  -v "$PWD/logs:/app/logs:ro" \
  -e AGENT_ENABLE=true \
  -e AGENT_MODE=training \
  -e GATEWAY_SECRET=change-me \
  -e REDIS_HOST=host.docker.internal \
  -e REDIS_PORT=6379 \
  -e REDIS_PASSWORD= \
  ghcr.io/versuscontrol/versus-incident:latest
```

> On Linux, replace `host.docker.internal` with your host IP, or
> run Redis in the same Docker network and use its container name.

Watch the logs:

```bash
docker logs -f versus-agent
```

You should see:

```
agent: starting worker mode=training sources=1 poll=10s
```

If there are no log lines yet, the agent just waits and checks
again every `poll_interval`. To give it something to read, jump to
the next section.

## 5. (Optional) Generate fake logs to test

Before pointing the agent at real production data, it's worth
checking the whole thing works end to end on your machine. The repo
has two scripts in `scripts/`:

- `generate_noisy_logs.py` — writes one batch of realistic INFO /
  WARN / ERROR lines.
- `run_noisy_logs.sh` — keeps appending fresh batches at a fixed
  interval, so the agent (which is reading the file) sees live
  traffic.

The scripts need Git to fetch and Python 3 to run. Stay in the `versus-agent`
folder and clone the repository there:

```bash
git clone https://github.com/VersusControl/versus-incident.git
```

Then, still in `versus-agent`:

```bash
# one-shot: write 2000 lines into the file the agent is reading
python3 versus-incident/scripts/generate_noisy_logs.py \
  --output ./logs/my-app.log \
  --lines 2000 --seed 42

# OR live: append 20 lines every 5 seconds, forever (Ctrl+C to stop)
versus-incident/scripts/run_noisy_logs.sh \
  --output ./logs/my-app.log \
  --interval 5 --batch 20
```

Within a few seconds you should see lines like:

```
agent: new pattern p-abc123 (source=my-app tag=default) → service=api-gateway method=GET path=<*> status=200 …
agent: tick my-app signals=20 matched=20 patterns=8 skipped_no_match=0 verdicts=map[learned:8] cursor=…
```

Each "new pattern" line is a brand-new template the agent just
added to the catalog. After a minute or two the rate of new
patterns drops sharply — that's the agent reaching steady state.

For the full reference on the helper scripts (Elasticsearch source,
makelogs, Docker auto-start, etc.) see [`scripts/README.md`][scripts]
in the repo.

[scripts]: https://github.com/VersusControl/versus-incident/tree/main/scripts

## 6. Look at what the agent learned

Open the admin UI at `http://localhost:3000` and sign in with the
gateway secret you set in step 4 (`GATEWAY_SECRET`). From the
sidebar:

- **Status** — a summary of the catalog: how many patterns the
  agent has learned and whether it's still growing.
- **Agent Learning → Logs** — every learned pattern, grouped by
  service. Open one to see its full text, first and last seen
  times, count, and the tags you add.

## 7. Switch to your real log file

Once you trust the catalog, replace the test file with the real
one:

1. Stop the agent: `docker stop versus-agent`.
2. Edit `config/agent_sources.yaml` so `file.path` points at your
   application's log file (mount it read-only into `/app/logs`). User
   `65532`, which Versus runs as, must be able to read the file.
3. Start the agent again.
4. (Optional) Click **Clear all patterns** on **Agent Learning →
   Logs** to drop what it learned from the test file.

After a few days in training, when the new-pattern rate has
flattened, switch `AGENT_MODE` to `shadow` and review the
"would-have-alerted" entries under **AI → Decisions**, on the
**Shadow** tab, for one release
cycle before going to `detect`. See
[Shadow Mode](./shadow-mode.md) for the review steps.

## Common questions

**Q: How long should I leave the agent in training?**
Until new patterns stop showing up often. For a small service it's
usually a few days; for a large setup it can be a week or two.
Watch the `agent: new pattern …` lines in stdout — when they slow
to a trickle over a full release cycle, you're ready for shadow
mode.

**Q: Does training mode send any alerts?**
No. Training only watches. The agent learns templates and saves
them to the catalog. No Slack, no email, no on-call.

**Q: Where can I see what the agent has learned?**
Open **Agent Learning → Logs**. Each pattern shows how many times
it has been seen, when it was last seen, its usual rate and its
verdict. Open one for its rule, tags and an example log line.

**Q: What if my log file rotates?**
The file reader notices rotation by comparing the file's current
size to the saved position. When the file shrinks (a fresh log
after rotation), it starts again from the beginning. No special
setup needed.

**Q: Do I need Redis?**
Yes, when the agent is on. Redis stores per-source bookmarks so
the agent picks up exactly where it left off across restarts.
Without Redis, every restart would either replay your `lookback`
window or miss entries written while the agent was down. The file
reader also writes a small bookmark file as a fallback for local
testing, but Elasticsearch and other sources rely on Redis.

**Q: My catalog is full of patterns I don't care about — how do I
clean up?**
Three ways, easiest first:

1. Make `agent.regex.default_pattern` stricter (or set it to empty
   and only use named rules) so noisy lines never reach the
   grouper.
2. Delete bad patterns one by one: open the pattern from **Agent
   Learning → Logs** and click **Delete**.
3. Start over: click **Clear all patterns** on the same page.
   You'll lose your training history.

**Q: Can I run multiple agents against the same Redis?**
Yes, as long as the source `name`s are different (bookmark keys
include the source name). Each agent should have its own data
directory so they don't conflict.

**Q: What's the smallest config I can run with?**
Roughly: root-level `gateway_secret=…`, `agent.enable=true`, plus
a `redis` block and a sibling `agent_sources.yaml` listing at least
one source. Everything else has sensible defaults.

## What's next

- [Shadow Mode](./shadow-mode.md) — the next step after training:
  review what the agent _would_ have alerted on without actually
  sending anything.
- [Configuration](./configuration.md) — every setting and
  environment variable.
- [Hiding secrets](./redaction.md), [Filter rules](./regex.md),
  [Grouping](./miner.md), [Catalog](./catalog.md) — deep dives.
- [Introduction](./agent-introduction.md) — overview and rollout
  plan.
