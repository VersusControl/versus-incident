# AI Detect Mode

## Concept

Detect is the **go-live** mode. The agent judges every pattern the same way it
does in [shadow](./shadow-mode.md), but now a new pattern or a
[spike](./spike.md) becomes a **real incident**. Incidents go to your channels
(Slack, Teams, Telegram, email, and others); high and critical ones also go to
on-call when it is enabled.

Each incident explains itself: a title, the service, a severity, a short
summary, sample lines with secrets masked, and suggested next steps.

**An AI key is optional.** Detection itself does not use AI.

| | Without an AI key | With an AI key |
|---|---|---|
| Is the incident raised? | Yes | Yes |
| Summary | What was detected and up to three sample lines, with the note `This text was written without AI.` | Written by the AI from the pattern, its history and the sample lines. |
| Severity | Medium for a new pattern. A large spike, or a severity field on the log lines that reads high or critical, can raise it. | Set by the AI. |
| Next steps | Generic checks. | Specific suggestions from the AI. |

If the AI is over its hourly limit or returns an error, the agent still sends
the templated incident. A real problem is never dropped because the AI is
unavailable.

![Before and after detect mode: on the left, the trained log stream where a new acme-pay timeout appears among known checkout-api lines; on the right, one incident row in the Versus UI for checkout-api with severity, summary and next steps, and the same incident delivered to Slack and Teams, with on-call reached only for a high or critical incident](../docs/images/sre-detect-concept.svg)

## Example

`checkout-api` has been in shadow for a week and the list holds only real
problems, so you switch to detect. That evening a dependency slows down and
the service logs 60 lines of:

```text
checkout error: payment processor acme-pay did not answer within 30s
```

The agent has never seen this pattern. Within one poll it raises one incident:

- **Title:** `New log message in checkout-api: …`
- **Summary:** the new pattern, how often it fired, three sample lines.
- **With an AI key:** a summary such as "checkout-api cannot reach the acme-pay
  payment processor; payments are timing out", plus next steps such as
  "check acme-pay status and recent network changes".

The error keeps coming for ten more minutes. Those repeats are added to the
same open incident instead of opening new ones; if the problem gets more
severe, Versus sends an update. Once you resolve the incident, the next
occurrence opens a new one. If the error stops for 10 minutes, its next
occurrence also opens a new incident, even when the old one is still open.

## What you see in the UI

The incident is on the **Incidents** page, on the **AI Detected** tab.

![The incident page for New log message in checkout-api: WARN and open badges, via loki:quickstart-loki, a summary with the note that it was written without AI and three sample payment processor error lines, and suggested next steps](../docs/images/quickstart-sre-incident-dark.png)

Every decision the agent made is listed in **AI → Decisions**, on the
**Detect** tab, with its service, severity, pattern and how often it was seen,
for example "60 times". The verdict is New for a pattern the agent has not seen
often enough to call normal, or Spike for one far above its usual rate.

The Outcome column shows what happened:

| Outcome | What it means |
|---|---|
| Alert sent | An alert was sent, with text written by the AI. |
| Alert sent, answer reused | The same problem was explained a short time ago, so that AI answer was used again. |
| Alert sent, AI off or not set up | An alert was sent, with text written without AI. |
| Alert sent, AI limit reached | AI reached its limit of requests for the hour, so the text was written without it. |
| Alert sent, AI failed | The AI request failed, so the text was written without it. |
| Alert not sent | Sending failed. Open the row to see the error. |
| Added to an open incident | A repeat of a problem that already has an open incident. No new alert was sent. |

Use the filters to see one group, such as "Sent without AI" or "Alert not sent".
Open a row for a short view, then click **Open full page** for the full finding
and, when AI was used, the prompt and the model's response.

![AI → Decisions, Detect tab: three checkout-api decisions, one Added to an open incident and two Alert sent, AI off or not set up. The side panel shows the acme-pay timeout alert: New, WARN, seen 60 times, usual rate 0.0/s, and a sample log line](../docs/images/sre-detect-ui-dark.png)

In Slack the incident looks like this:

![A Slack message from the Versus Agent: New log message in checkout-api, with the payment processor error, a summary saying the log message appeared N times and was written without AI, three sample lines, the learned pattern and template, and suggestions](../docs/images/quickstart-sre-slack.svg)

*An illustration of the Slack message.*

Set up channels in [Notification Channels](./channels.md).

## Turn it on

Switch the mode and restart. Learned patterns are kept.

```yaml
agent:
  enable: true
  mode: detect
```

Or set `AGENT_MODE=detect`. _Enterprise_ admins can also switch from
**Admin → Agent mode** in the UI.

To add AI summaries, set a key:

```yaml
agent:
  ai:
    enable: true
    provider: openai          # openai | deepseek | qwen | ollama | claude | gemini
    api_key: ${AGENT_AI_API_KEY}
    model: gpt-4o-mini
```

Or with environment variables: `AGENT_AI_ENABLE=true`, `AGENT_AI_API_KEY`,
and optionally `AGENT_AI_MODEL` and `AGENT_AI_PROVIDER`.

| Setting | Default | What it does |
|---|---|---|
| `agent.ai.max_calls_per_hour` | `60` | Cap on AI calls. Past the cap, incidents use the templated summary. |
| `agent.ai.cache_ttl` | `1h` | The same pattern firing again within this time reuses the last AI finding. |
| `agent.new_service_grace` | `24h` (`30m` in the Helm chart) | A service seen for the first time is learned quietly for this long before it can raise incidents. |

To see detect end to end on your machine, follow the
[AIOps SRE Quickstart](./quickstart.md).

## Tips

- **One harmless pattern keeps raising incidents?** Mark it **known** on the
  **Agent Learning → Logs** page. A known pattern only comes back if it
  [spikes](./spike.md).
- **Incidents carry a vague rule name?** Add a named [Regex](./regex.md) rule
  for that kind of line.
- **Want to see what detect would raise before it sends anything?** Stay in [Shadow Mode](./shadow-mode.md).

## Reference

- [Configuration](./configuration.md): every `agent.ai` key, providers and custom
  endpoints.
- [Notification Channels](./channels.md): where incidents are sent.
- [AI Analyze](./ai-analyze-mode.md): a deeper investigation of one incident.
