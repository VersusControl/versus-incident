# Service Heatmap

## Concept

The **Service Heatmap** shows every service's recent health on one screen. It
uses what the agent already collects: log events, new and spiking patterns, and
open incidents for each service. It does not start any extra collection.

Each service gets a tile with its state, its recent log events and its active
incidents:

| State | When |
|---|---|
| **Degraded** | The service has an active incident, whatever else is going on. Open the incident first. |
| **Critical** | No incident, but recent log lines have the level `critical`. _Enterprise_: also when latency or error rate is far above its usual range. |
| **Warning** | No incident, but recent logs show a new pattern or a spike. _Enterprise_: also when latency or error rate is clearly above its usual range. |
| **Normal** | Recent logs show nothing unusual. |
| **Unknown** | No recent log lines and no active incident, so there is nothing to judge. |

For a **Critical** service, open its tile. If the details show a regression
assessment, start with its **Main contributors**: they name the measure and the
operation that moved. If not, open the service's patterns in
**Agent Learning → Logs** and look for the critical lines.

New patterns and spikes count in shadow and detect mode, once a new service's
grace period is over.

In OSS the heatmap is built from logs and incidents, and that view is complete
on its own. _Enterprise_ adds latency, error rate, throughput and regression
evidence from connected metric and trace sources.

## Example

A release goes out at 14:00. At 14:06 you open the heatmap: most tiles are
**Normal**, but `checkout-api` shows **Degraded** with one active incident, and
`jobrunner` shows **Warning** with no incident yet. You open the `checkout-api`
tile. The **Logs** view shows the new pattern behind the incident. Then you
check `jobrunner`: a known error is spiking. You know which services to look
at and what changed, before reading a single log line.

## What you see in the UI

Open **Agent Learning → Overview** and select the **Services** tab.

![Agent Learning → Overview, Services tab, with the Service Heatmap: 12 services, 2 need attention; checkout-api is Degraded with about 74 log events and 1 active incident, jobrunner is Warning with about 80 log events and no active incident, the others are Normal; above the tiles are the search box, the service and data filters, and the grid and list buttons; below the tiles, Service dependencies says that none are configured](../docs/images/sre-heatmap-ui-dark.png)

| Control | What it does |
|---|---|
| **Search services** | Find a service by name. |
| State filter | Show only the services that need attention, or all of them. |
| Data filter | Switch between all data, logs, incidents and any _Enterprise_ measures available to you. |
| **Grid** / **List** | Change the layout without changing the result. |

Select a service to open its details. **Overview** sums up impact, logs and
incidents. **Logs** shows estimated event and pattern counts, new or
unrecognized patterns, spikes, and the latest log time. Counts marked with `~`
are estimates for the current window, not lifetime totals.

A missing measure is shown as missing, never as a healthy zero.

### _Enterprise_ measures

With Versus Enterprise and a connected metric or trace source, the details also
show:

| Measure | What it shows |
|---|---|
| **Latency P99** | The learned 99th-percentile latency in milliseconds. |
| **Request error rate** | The latest learned request error ratio. |
| **Throughput** | The latest learned request rate per second. |
| **Regression** | How far latency or error rate is above its usual range, from 0 to 100. From 50 the service shows at least **Warning**, from 80 at least **Critical**. |

![Agent Learning → Overview, Services tab, with the details of the checkout service open: Critical, 0 active incidents, about 137 log events, latency P99 210.53 ms, regression assessment 84.35 out of 100 with Latency P99 (POST /checkout) as the main contributor, confidence 100%](../docs/images/service-health-enterprise-detail-dark.png)

## Turn it on

The heatmap is always on while the agent runs. It needs at least one log source;
see [Data Sources](./data-sources.md).

```yaml
agent:
  enable: true
```

To change how often it refreshes and how much recent data it looks at, open
**Settings → General → Service health**. Changes apply on the next refresh, with
no restart.

| Setting | Default | Allowed |
|---|---:|---:|
| **Interval** | 60 seconds | 30–900 seconds |
| **Window** | 300 seconds | 60–3600 seconds |

The window must be at least as long as the interval.

## Troubleshooting

Below the tiles, the page names each kind of data that needs attention, for
example "Metrics: Stale". Data that arrives normally is not listed.

When counts or states can be wrong, an **Incomplete data** icon appears next to
the page title. Hover over it to see the reason.

| You see | What to do |
|---|---|
| **Not connected** | Connect a log source in [Data Sources](./data-sources.md). |
| **Collecting** | Wait. Logs take one refresh, about a minute by default. Metrics and traces take longer, until Versus has learned what is usual. |
| **No data** | Check the source has traffic and the service name is detected correctly ([Service Detection](./service-detection.md)); widen the window if traffic is sparse. |
| **Source error** | The source did not answer. Check its address, its credentials and that it is running. |
| **Partial** | Some of the data is missing, so counts can be too low. Open the **Incomplete data** icon. If it names neither of the two reasons below, check the connection of each source. |
| The icon says the oldest logs are missing | There were more logs than the heatmap can keep. Counts are too low, and a problem from earlier in the window may not show. Set a shorter **Window** under **Timing** in the settings above. If that isn't enough, narrow or turn off log sources in `agent_sources.yaml`. |
| The icon says pattern counts are too low | Some services had more log patterns than the heatmap can keep. Log totals and states are still right. The same two steps help. |
| **Stale** | You see the last data that was read. Check the source connection and refresh. |
| A measure is missing from the data filter | Enterprise measures need a license and a connected metric or trace source. |

## Reference

- [Service Detection](./service-detection.md): how lines get a service name.
- [Spike Detection](./spike.md): what counts as a spike.
- [Configuration](./configuration.md): agent settings.
