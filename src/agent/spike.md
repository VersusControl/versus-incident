# Spike Detection

## Concept

Some errors are normal in small numbers. A few declined cards an hour is just
business. Fifty a second is an outage. Once a pattern is **known**, the agent
stops reporting it, so spike detection answers the question the known check
cannot: **"This error is normal, but why is it happening so much more than
usual?"**

For every pattern, the agent learns two things while it runs:

- its **normal rate**, for example `1.5/s`;
- how much that rate usually **wobbles**, for example by `0.3/s`.

When the current rate jumps far above normal, measured in those wobbles, the
pattern is flagged as a **spike**, even though it is known. Because the bar is
measured against each pattern's own wobble, it works the same for a quiet
pattern and a busy one.

![Before and after spike detection: on the left, a known declined-card pattern ticking along at about 1.5 per second and then jumping to 6 per second, which the known check alone would ignore; on the right, the Decisions → Spike row for that pattern, and the Detect tab side panel showing why it tripped: seen 6 times a second, usually 1.5 times a second](../docs/images/sre-spike-concept.svg)

A few guards keep spikes meaningful:

- a spike needs at least a few matching lines in one read, so two stray lines
  never page;
- a pattern must have been seen enough times before its normal is trusted;
- one spike does not raise the normal, so the next spike is still caught;
- the agent also keeps a separate normal for each hour of the day, so a nightly
  batch job can be normal at 2 a.m. and still raise a spike at 2 p.m.

## Example

`checkout-api` logs `payment declined for order <*> (card_expired)` at about
`1.5/s`, give or take `0.3/s`. The pattern has been known for weeks.

At 14:05 a bad deploy breaks card validation and the rate jumps to `6.0/s`.
The jump is 15 times the usual wobble, far past the default bar of 3, so the
agent flags a spike.

- In **shadow** mode, the spike is recorded as a would-have-alerted entry.
- In **detect** mode, it becomes an incident, sent through your channels.
  Its title starts with "Spike in checkout-api:" and its summary starts with:

  ```text
  Seen 6 times a second, usually 1.5 times a second (4 times as often), in the last check.
  ```

## What you see in the UI

Open **AI → Decisions** and select the **Spike** tab. It lists spikes from both
modes; the Kind column says whether a row came from Detect or from Shadow.

To see why a detect spike fired, open it on the **Detect** tab: the side panel
shows the same sentence under "Why it tripped". Shadow entries do not store it.

![AI → Decisions, Spike tab: two checkout-api rows for the same declined-card pattern from loki:quickstart-loki. The Detect row has 90 signals, 3 hours ago, and the Shadow row has 180 signals, 7 days ago](../docs/images/sre-spike-ui-dark.png)

Open a pattern from **Agent Learning → Logs**. Under "What's normal" it shows
three rates, and the one the agent compares against is marked "In use":

- **Usual rate**: the rate lately, with its wobble, for example
  `≈ 1.5/s, usually ± 0.3/s`.
- **All-time average**: the average since the agent first saw the pattern.
- **Time of day**: the usual rate for each hour, in UTC. An hour reads `—` until
  the agent has data for it, so the grid fills in over the first day.

![The page of the checkout-api declined-card pattern. Under What's normal: Usual rate about 1.5/s, usually ± 0.3/s, marked In use; All-time average about 1.0/s; and Time of day, with a rate for each hour from 0.4 at night to 1.7 at 10h UTC](../docs/images/sre-spike-normal-ui-dark.png)

## Turn it on

Spike detection is on by default in shadow and detect mode. The defaults suit
most setups:

```yaml
agent:
  catalog:
    spike_z: 3.0                 # how many wobbles above normal counts as a spike
    spike_min_frequency: 5       # lines needed in one read before a spike can fire
    spike_min_baseline_count: 20 # sightings needed before the normal is trusted
    spike_sustain_ticks: 1       # reads in a row that must spike (1 = fire at once)
    spike_abs_ceiling: 0         # always fire at this many lines in one read (0 = off)
```

| Setting | Raise it when | Lower it when |
|---|---|---|
| `spike_z` | You get too many spike alerts. | You miss real surges. |
| `spike_min_frequency` | Quiet patterns spike on small bursts. | Low-traffic services never spike. |
| `spike_min_baseline_count` | New patterns spike before their normal settles. | A low-traffic service needs spikes sooner. |
| `spike_sustain_ticks` | One-off bursts raise alerts. | You want the first spiking read to fire. |

`spike_abs_ceiling` is a safety net: set it, for example to `1000`, to always
fire when one read sees that many lines, even for a pattern still warming up.

### Choose which rate to compare against

Open **Settings → Agent → Spikes**, pick a rate in **Compare log volume with**
and click **Save**. It applies to every log pattern:

| Option | Compares the current rate against |
|---|---|
| **Usual rate** | The rate lately. The newest checks count most. |
| **All-time average** | The average since the agent first saw the pattern. Every check counts the same. |
| **Time of day** | The usual rate for the current hour, in UTC. An hour with fewer than 5 checks uses the usual rate. |

A change takes effect at once, with no restart.

## Reference

- [Configuration](./configuration.md): every `agent.catalog` key.
- [Shadow Mode](./shadow-mode.md) and [AI Detect Mode](./ai-detect-mode.md): where
  spikes appear.
- [Catalog](./catalog.md): the learned normal stored for each pattern.
