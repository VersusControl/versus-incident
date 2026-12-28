# SLI/SLO

_Enterprise_

## Concept

An **SLI** (service level indicator) is one number that says how healthy a
service is, such as the share of requests that succeed. An **SLO** (service
level objective) is the target for that number, such as "99.9% of requests
succeed over 30 days". The room you have below the target is the **error
budget**.

Versus helps in two ways:

- **It proposes SLIs and SLOs.** On a schedule, an AI advisor reviews what
  Versus has learned about each service (metrics, traces, log patterns and
  recent incidents) and proposes up to five SLIs per service, each with a
  target and the reason for it.
- **It watches the error budget.** With a Prometheus source, Versus sets an
  automatic target for each service from its last 24 hours, between 90% and
  99.9%. In Detect mode, it raises an incident when too many requests fail or
  are too slow for the target, even before you adopt anything.

When you **adopt** a proposal, your target replaces the automatic one, and
incidents are based on it. A proposal you have not adopted raises nothing by
itself.

![Learned signals feed a proposed SLI and SLO for payments, marked Adopt first; before you adopt, Versus watches an automatic target and raises incidents based on it; clicking Adopt replaces it with your target, and Use the automatic target goes back; a week later a bad deploy makes 20% of payments fail and Versus raises one critical incident, Too many failed requests on payments](../docs/images/slo-concept.svg)

## Example

The advisor reviews `payments` and proposes:

| Indicator | Type | Target | Window | Rationale |
|---|---|---|---|---|
| Payments availability | `availability` | 99% | 30 days | About 99.5% of requests succeeded over the last 14 days with no incidents, so 99% leaves headroom. |

You agree and click **Adopt**. A week later a bad deploy makes 20% of payment
requests fail. Within the hour, Versus in Detect mode raises one critical
incident:

```text
Too many failed requests on payments
```

Its summary says how bad it is and what the target allows:

```text
15% of requests failed in the last hour, and 20% in the last 5 minutes. The target is 99%, so up to 1% of requests may fail in 30 days.
```

## What you see in the UI

Open **AI → SLIs/SLOs** (the page is titled **SLI/SLO auto-define**). Each
service has a card:

| Part | What it shows |
|---|---|
| Header | The service, the version of its targets and when they were generated. The most urgent service is marked **Adopt first**. |
| Summary | One paragraph on the service's health and what to adopt. |
| Each target | Its name, its type (such as availability or latency), the target with its window, for example "99% over 30 days", and how confident Versus is in it. **Target missed** appears when the service does worse than the target. |
| Now | How the service does today and how far it is from the target, for example "99.5% of requests succeed. The target is met, with 0.5 percentage points to spare." |
| Error budget | How much may go wrong, and how much of it the current rate uses, for example "Up to 1% of requests may fail in 30 days, the same as a full outage of 7h 12m." |
| Alerts | What has to happen for an incident, in numbers for this target. |
| How to measure | The query behind the target, with a **Copy** button. |
| Why | The reason for the target and the data it is based on. |
| **Adopt** | Makes this target the one Versus watches. An adopted target shows **Adopted**, and **Use the automatic target** goes back to the one Versus worked out. |

Admins also see **Enable SLI/SLO auto-define** and **Review cadence** at
the top of the page.

![AI → SLIs/SLOs with auto-define on and a 24h review cadence: the payments card, version 1, is marked Adopt first and recommends Payments availability, 99% over 30 days, and Payments latency, 99.5% of requests under 250 ms over 30 days, each with an Adopt button; the checkout card below is Low priority](../docs/images/slo-ui-dark.png)

*Recommended SLOs for two services.*

### When Versus raises an incident

To get SLO alerts, choose **Detect** in **Admin → Agent mode**. This also turns
on the agent's other alerts.

| Agent mode | When a target is missed |
|---|---|
| Training | Versus works out targets but sends no SLO alerts. |
| Shadow | Versus sends no SLO alerts. It lists the ones it would have sent in **AI → Decisions**, on the **Shadow** tab, as a Spike with the source "SLO alert": one entry per service and indicator. |
| Detect | Versus raises an incident, sends it to your channels and pages on-call, if on-call is turned on. |

A new mode counts from the next check, within 5 minutes. A failure that is still
going on when you switch to Detect is sent once. If you leave Detect while an
incident is open, you get no more messages about it, and it stays open until you
close it.

Versus checks the target it watches for each service, yours or the automatic
one. In Detect mode, for a target of 99% of requests, it raises an incident when either of these
is true:

| Alert | Severity | When |
|---|---|---|
| Fast | Critical | More than 14.4% of requests fail over 1 hour, and also over the last 5 minutes. |
| Slow | High | More than 6% of requests fail over 6 hours, and also over the last 30 minutes. |

A stricter target lowers these limits. The **Alerts** row shows the exact
numbers for each proposal.

The incident is titled "Too many failed requests on" the service, or "Too many
slow requests on" it for a latency target. A service can have one of each.

| What happens next | What you get |
|---|---|
| The failure goes on | The same incident, with no new message. |
| It gets worse, from high to critical | The same incident, and a new message. |
| It recovers and fails again later | A new incident. |

You can adopt availability and latency targets that Versus can measure in your
Prometheus metrics. For any other target, the card explains why Versus can't
track it; set it up in your own alerting tool, with the query when one is shown.

## Turn it on

1. Run the Enterprise image with a license key that includes the
   `intelligence` entitlement.
2. Turn AI on with a key in **Admin → AI provider** (see
   [Getting Started](./getting-started.md#_5-add-an-ai-key-optional)). Until
   then the enable switch stays greyed out.
3. On the **SLIs/SLOs** page, switch on **Enable SLI/SLO auto-define**. Set the
   **Review cadence** if 24 hours does not suit you.
4. To get alerts for missed targets, add a [Prometheus source](./metrics/prometheus.md).
   They start with the automatic targets, before you adopt anything.
5. In **Admin → Agent mode**, choose **Detect**. In Training and Shadow, SLO
   alerts are not sent.
6. For availability targets, check that your request counter has one of the labels
   below. Without one, Versus can't tell which requests failed and doesn't
   measure availability.

| Label on the request counter | A request counts as failed when it is |
|---|---|
| `code`, `status`, `status_code` or `response_code` | a 5xx code, or a word such as `error` or `failed` |
| `result` or `outcome` | `error`, `failed`, `failure` or `server_error` |
| `error` | `true` |
| `success` | `false` |

The first proposals appear after the next review, within one cadence. A service
with too little learned data shows **No recommendations yet**.

## Reference

| Setting | Default | Notes |
|---|---|---|
| Enable SLI/SLO auto-define | off | Admin only. Needs AI on with a key. |
| Review cadence | `24h` | How often each service is reviewed. At least `1h`. Takes effect without a restart. |
| SLIs per service | up to 5 | |
| Window | 30 days | Between 1 and 90 days. |

- The advisor sees only summaries: learned baselines, log pattern templates and
  an incident summary, with secrets masked. It never sees raw logs or raw
  metric series.
- Adopting, reverting and settings changes are admin actions and are recorded
  in the audit trail.
- In [High Availability](./ha/overview.md), one replica runs the reviews and
  the target checks, so you are paged once.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| The page shows the **Enterprise capability** card | No `LICENSE_KEY`, or the key lacks the `intelligence` entitlement. |
| An AI-off banner, or the enable switch is greyed out | AI is off or has no key. Set it in **Admin → AI provider**. |
| **No recommendations yet** | The first review has not run yet, or the service has too little learned data. |
| Cadence is rejected | It must be a duration of at least `1h`, such as `2h` or `24h`. |
| No incidents for missed targets | The agent is in Training or Shadow: choose **Detect** in **Admin → Agent mode**. Or there is no Prometheus source, or no label on the request counter says which requests failed. See [Turn it on](#turn-it-on). |
| You cannot see the controls | They are admin only. Viewers and responders still see the proposals. |

## See also

- [Metrics](./metrics/overview.md) · [Traces](./traces.md)
- [AI Detect Mode](../agent/ai-detect-mode.md)
