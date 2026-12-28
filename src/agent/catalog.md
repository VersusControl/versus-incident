# Catalog

The **catalog** is the agent's long-term memory: the set of recurring log *patterns* it has learned, plus the *services* it has discovered, plus whatever verdict you've given each one. A "pattern" here is a reusable log template like `user_id = <*> login ok in <*>` — one shape that stands in for thousands of near-identical lines (see [Miner](./miner.md) for how lines become templates).

When the agent decides whether a new signal is "normal" or "worth a look", it's asking the catalog: *have I seen this shape before, and what did we say about it?* The catalog is what turns a firehose of raw logs into a short, curatable list you can actually reason about.

## What you'll learn

- What the catalog stores.
- How entries get there.
- How you keep it clean — mark, tag, delete, rename services, and reset.
- How it relates to Service Detection and the Miner.

## What the catalog holds

Every catalog entry (one per learned pattern) carries these fields. You see them on **Agent Learning → Logs**; open a pattern for the full set:

| Field | What it means |
|---|---|
| **Pattern** | The learned shape, with `<*>` marking the parts that change. |
| **Count** | How many raw lines have matched this pattern. |
| **First seen** / **Last seen** | When the pattern first and most recently appeared. |
| **Usual rate** | How many matching lines per second are normal. A much higher rate counts as a [spike](./spike.md). |
| **Verdict** | **Known** once the pattern counts as normal, on its own or because you marked it. **Still learning** until then. |
| **Learning progress** | How close a pattern is to Known, shown while it is still learning. |
| **Rule** | Which [regex](./regex.md) rule flagged it (`default` when only the catch-all matched). |
| **Source** | The log source it was first seen in — handy for telling prod from staging. |
| **Service** | The service name read from the line by [service detection](./service-detection.md). "No service found" when the line names none. |
| **Tags** | Any free-form markers you add. |

Alongside patterns, the catalog also tracks each **service** it has discovered — its name and when it was first seen — so per-service features (like [new-service grace](./ai-detect-mode.md)) have something to work with.

The whole catalog lives in one file, `patterns.json`, in the agent's fixed `./data` directory (`/app/data` in the container). It's flushed to disk automatically every `persist_interval` (default `30s`).

## How entries get there

The catalog fills itself by **learning**. On every tick, in training, shadow, and detect mode alike:

1. A signal is [redacted](./redaction.md), then checked against the [regex pre-filter](./regex.md).
2. If it passes, the [miner](./miner.md) turns it into a template with a stable `pattern_id`.
3. The catalog records an observation for that `pattern_id` — creating the entry on first sighting, or bumping its `count`, `last seen`, and baseline on every sighting after.

A pattern keeps the service of its first line. To move it, use **Change service** on the pattern's page.

A pattern becomes **known** — meaning the agent stops treating it as new — in one of two ways:

- It's been seen at least `agent.catalog.auto_promote_after` times (**default `100`** in the shipped config). The auto-promotion is saved so you can see which patterns the agent considers baseline.
- You mark it Known by hand (below). This takes effect immediately and sticks until you change it.

## Keep the catalog clean

Use the **Logs** and **Services** pages under **Agent Learning**.

| To do this | Do this |
|---|---|
| **Mark a pattern as normal** | On **Logs**, select it and click **Mark known**. It no longer counts as new; only a surge can raise an alert. |
| **Change a verdict or tags** | Open the pattern and use the **Edit pattern** card. |
| **Move a pattern to another service** | Open the pattern and pick the service under **Change service**. |
| **Delete a pattern** | Open the pattern and click **Delete**. The agent learns it again if new log lines match it. |
| **Rename a service** | On **Services**, select a service you added and click **Rename**. |
| **Start over** | On **Logs**, click **Clear all patterns** (below). |

> **Tip:** Marking a noisy-but-benign pattern Known is almost always better than deleting it. A deleted pattern is simply re-learned the next time it appears; a Known pattern is remembered and stays quiet.

## Clear all patterns

Use **Clear all patterns** on the **Logs** page when the agent has learned from a bad source or a test flood and you want to start again. It deletes every log pattern, with its verdict and tags, and the agent learns them again from the start. Services stay.

> **Warning:** You can't undo this. To remove one pattern, use **Delete** on that pattern instead.

## How it relates to the rest of the agent

- **[Miner](./miner.md)** produces the `pattern_id` and template that each catalog entry is keyed on. Clearing the catalog also resets the miner — the two are kept in step.
- **[Service Detection](./service-detection.md)** fills the `service` field. Without it, every entry's service is empty and per-service features fall back to one global bucket.
- **[Shadow Mode](./shadow-mode.md)** reads the catalog to decide whether a signal is Known (quietly recorded) or New (surfaced for review).
- **[Detect Mode](./ai-detect-mode.md)** uses the same check to decide what can raise an incident.

## See also

- [Miner](./miner.md) — how raw lines become the templates stored here.
- [Service Detection](./service-detection.md) — where the `service` field comes from.
- [Shadow Mode](./shadow-mode.md) — labeling patterns from what the agent would have alerted on.
- [Configuration](./configuration.md) — the `agent.catalog` settings (`persist_interval`, `auto_promote_after`).

---

← Back to [AI SRE Agent overview](./agent-introduction.md)
