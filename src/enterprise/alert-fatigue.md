# Alert Fatigue

_Enterprise_

## Concept

When the same low-priority alert fires again and again, on-call stops reading
alerts. Alert fatigue marks an alert that repeats as spam and holds the repeats
back. The first one still reaches your channels, and every repeat is recorded so
you can review it. If an alert is not noise, click **Not spam** and its repeats
are always sent.

The rules:

- Always sent: critical and high alerts, and the message that such a problem is
  resolved.
- What is held back: the same alert again within 10 minutes, when everyone it
  goes to already got it. So is an alert that a person marked as spam, and one
  that belongs to a problem its channels already know, if you turn on
  [alert groups or dependencies](#alert-groups).
- How long a spam mark lasts: a mark Versus made ends when the alert stays away
  for 10 minutes, and after a day at the latest. A mark made by a person lasts
  until someone clicks **Not spam**.
- Which alerts: those your tools send to Versus and the findings Versus raises
  itself, such as a Kubernetes issue that keeps coming back.
- Where repeats go: nowhere, by default. You can send them to a separate fatigue
  channel instead, such as a `#alert-noise` Slack channel.
- How long the list keeps an alert: 30 days after it was last seen, or less when
  there are very many. Alerts a person marked stay in the list.

It is off until an admin turns it on, and it needs Postgres.

![Before: alert fatigue off, the alerts channel in Slack gets five identical DiskSpaceLow warning messages; after: alert fatigue on, one message is sent, the next four are held back, and the Repeating alerts table shows one row with WARN, 5 repeats, Spam and Not sent; critical and high alerts are always sent](../docs/images/alert-fatigue-concept.svg)

## Example

Prometheus sends a warning `DiskSpaceLow` alert for the same disk five times in
a few minutes.

- **Off:** five Slack messages.
- **On:** one Slack message. The next four are held back. **AI → Alert
  fatigue** shows one row: severity WARN, 5 repeats, status Spam and
  "Not sent" under **Sent to**.

If the same disk alert comes in as critical, it is sent every time.

## What you see in the UI

Open **AI → Alert fatigue**.

![The Alert fatigue screen with the feature on: Noise analytics shows 1 alert tracked and 1 suppressed, and the Repeating alerts table has one WARN row with 5 repeats, status Spam, Sent to: Not sent](../docs/images/quickstart-webhook-alert-fatigue-dark.png)

| Part | What it shows |
|---|---|
| **Enable alert fatigue** | The master switch. |
| **Review alerts before they are marked as spam** | When on, a repeating alert is still sent until you click **Confirm spam**, and alert groups and dependencies hold nothing back. |
| **Noise analytics** | For the last 7 or 30 days: how many alerts were tracked, the share marked as spam, how many went to the fatigue channel or were not sent, how many you marked not spam, and the share of spam marks undone. |
| **Noisiest services** | The services whose alerts repeat most. Click one to see its alerts that are still sent. |
| **Repeating alerts** | One row per alert, with its service, severity, priority, number of repeats, status and where its repeats were sent. Use the tabs above the table to filter by status. |

Click **Details** on a row to open **Alert details**. It shows the alert's
content and what raised or lowered its priority. For an alert marked as spam,
**Spam mark** says who marked it and how long that lasts.

The content is shown as the sender sent it, to everyone who can open this page.
Keep passwords, tokens and other secrets out of your alerts.

For a repeating alert, the content is from when the alert last changed. The
repeat count and **Last seen** are always current.

**Sent to** shows what happened to the latest repeat that was held back:

| Sent to | Meaning |
|---|---|
| Not sent | It was held back and only recorded. |
| Slack, or another channel | It went to your fatigue channel. |
| Sending to Slack failed | The fatigue channel did not accept it. Check the channel's settings. |

| Status | Meaning | Actions |
|---|---|---|
| Tracking | Recorded and still sent. | **Mark as spam** |
| Spam | Repeats are held back. | **Not spam** |
| Spam mark ended | Versus's own mark has ended. The alert is sent when it comes again. | **Mark as spam**, **Not spam** |
| Pending review | A repeat waiting for your review. Still sent. | **Confirm spam**, **Not spam** |
| Not spam | A person marked it as not spam. It is always sent. | **Mark as spam** |
| Outdated | Recorded by an earlier version of Versus. Its mark no longer does anything. | When the alert comes again, mark its new entry. |

An alert that can't be marked as spam shows **Always sent** in place of the
button. If it was marked as spam earlier, its status also says **Still sent**.

## Turn it on

1. Run the Enterprise image with a license key and Postgres storage.
2. Sign in as an owner or admin.
3. Open **AI → Alert fatigue** and switch on **Enable alert fatigue**.
4. Optional: switch on **Review alerts before they are marked as spam** to
   decide on each repeating alert yourself.
5. Optional: in **Admin → Alert fatigue**, set up a fatigue channel, alert
   groups or dependencies (below).

Wait 30 seconds after you save before you test a change. Until then, repeats are
still sent.

## Try it with Docker Compose

The [Webhook Quickstart](../webhook/quickstart.md#_8-quiet-repeats-with-alert-fatigue-enterprise)
runs this example end to end. In short, from
[`examples/quickstart/webhook/`](https://github.com/VersusControl/versus-incident/tree/main/examples/quickstart/webhook):

```bash
export LICENSE_KEY=<your license key>
docker compose -f docker-compose.yml -f docker-compose.enterprise.yml up -d
docker compose -f docker-compose.yml -f docker-compose.enterprise.yml logs versus | grep -i password
```

Repeats are held back once the first alert has reached every channel it goes to, so
[set up Slack](../webhook/quickstart.md#_4-get-the-alert-in-slack-optional) before
you start and keep its variables exported in the same terminal.

Open `http://localhost:3000`. Use `localhost`, not `127.0.0.1`: turning the
feature on from `127.0.0.1` fails with `CSRF validation failed`. Sign in as
`admin`, open **AI → Alert fatigue** and switch on **Enable alert fatigue**.
Wait 30 seconds, then send the warning alert once:

```bash
curl -s -X POST http://localhost:3000/api/incidents \
  -H 'Content-Type: application/json' \
  -d @payloads/alertmanager-warning.json
```

When the message shows in Slack, send the same alert four more times:

```bash
for i in 1 2 3 4; do
  curl -s -X POST http://localhost:3000/api/incidents \
    -H 'Content-Type: application/json' \
    -d @payloads/alertmanager-warning.json
done
```

Slack keeps its one message. Refresh the screen: the **Repeating alerts** table
has one WARN row with 5 repeats. Clean up with
`docker compose -f docker-compose.yml -f docker-compose.enterprise.yml --profile alertmanager down -v`.

## Reference

The fatigue channel, alert groups and dependencies are in **Admin → Alert
fatigue** and need an owner or admin.

### When a repeat is sent again

| When | What you get |
|---|---|
| One of its channels keeps failing | Repeats go to all its channels again, so nobody misses the alert. Fix or remove the failing channel to quiet them. |
| A message is still on its way, for example because a channel asks Versus to wait | Repeats are sent until 4 copies are on their way, then at most one every 10 minutes. |
| Versus restarts, or you save the alert fatigue settings | Each ongoing problem once more. After a save, that starts 15 seconds later. |

### Alerts you mark as spam

Your mark covers the problem on every channel, for the same cluster, account and
Region. Critical and high alerts are still sent. The first "resolved" message
after you mark an alert may still be sent once.

Alerts from Kibana, Datadog, Fluent Bit and custom webhooks don't say which
problem they are about. Your mark then covers only the same alert to the same
channels. If another team gets it too, mark it there as well. These alerts are held
back only as repeats of the same alert, not through groups or dependencies.

### Fatigue channel

Switch on **Send to a channel** to send alerts marked as spam to a channel you
set up here. Pick a channel type (Slack, Telegram, Email, Microsoft Teams, Lark
or Viber) and fill in its fields; secrets are masked once saved. To stop sending
them, click **Remove channel**.

If a send to the fatigue channel fails, the row shows "Sending to Slack failed",
with the name of your channel. The repeat is not sent to your usual channels.

### Alert groups

Switch on **Group alerts by service** to send only the first of several alerts
from one service. Later alerts from that service within the **Grouping time**
join its group and are not sent. **Recent groups** lists the groups and their
alerts.

An alert more severe than the first is still sent, and critical and high alerts
are never grouped. A later alert is also sent when one of its channels didn't get
the first one.

Alerts from different clusters, accounts, Regions, or Alertmanager or Grafana
addresses are never grouped. While **Review alerts before they are marked as
spam** is on, no alerts are grouped.

| Setting | Default | Range |
|---|---|---|
| Grouping time | 5 minutes | 30 seconds to 1 hour |

### Dependencies

Switch on **Dependency suppression** to hold back alerts from a service while a
service it depends on has an open incident. Under **Dependency map**, enter the
two services, *downstream* depends on *upstream*, and click **Add edge**.

For example, `checkout` depends on `payments`. While `payments` has an open
incident, alerts from `checkout` are recorded but not sent. When it clears, new
`checkout` alerts are sent again; the ones held back are not.

The upstream incident itself, and any alert more severe than it, are still sent.
So is an alert that goes to a channel that didn't get the upstream incident, or
one from another cluster, account or Region.

While **Review alerts before they are marked as spam** is on, dependencies hold
nothing back.

| Setting | Default | Range |
|---|---|---|
| Open-incident lookback | 1 hour | 1 minute to 24 hours |

### What it never does

- It never holds back a critical or high alert, or the message that it is resolved.
- It never holds back an alert it can't check, for example while the database is
  down. That alert is sent.
- It never sends a held-back repeat later. **Not spam** applies to the
  alerts that come after it.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| **Alert fatigue is an Enterprise capability** | No `LICENSE_KEY`, or the key failed to verify. |
| `CSRF validation failed` when switching it on | You opened the UI at `127.0.0.1`. Use `http://localhost:3000`. |
| The fatigue channel card says to connect a Postgres database | Versus runs on file storage. Set `STORAGE_TYPE=postgres`. |
| A repeat was still sent | It is critical or high, or a person marked it as not spam. Or **Review alerts before they are marked as spam** is on. For other reasons, see [When a repeat is sent again](#when-a-repeat-is-sent-again). |
| An alert marked as spam was sent again | Versus made the mark, and it ended. To keep the alert quiet, click **Mark as spam**. If the row still shows only **Not spam**, click that first. |
| An alert you marked as spam still reaches another team | It doesn't say which problem it is about. Mark the other team's entry too. |
| Repeats stay on Tracking and none is held back | The alert comes less often than every 10 minutes, or one of its channels fails. Check that every [channel](../agent/channels.md) it goes to works. To quiet an alert that comes less often, click **Mark as spam**. |
| No "resolved" message for an alert | A person marked the alert as spam, or it was held back by a group or dependency, so its channels never got it. For a spam mark, click **Not spam** to get its messages again. |
| **Requires the admin role** | You are signed in as viewer or responder. |

## See also

- [Webhook Quickstart](../webhook/quickstart.md): the example above, step by step.
- [Notification Channels](../agent/channels.md)
- [SLI/SLO](./slo.md): in Detect mode, alert fatigue never holds back an incident for a missed target.
