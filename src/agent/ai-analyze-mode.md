# AI Analyze

## Concept

Detect tells you *that* something is wrong. **AI Analyze** helps you work out
*why*. On any incident, click **Run analysis** and the AI investigates: it
looks at the incident, related patterns, recent incidents and, through
read-only tools, your connected data. It then writes root cause hypotheses,
its confidence, and what to check next.

Analyze only reads. It never sends notifications, changes an incident, or runs a
fix. You can run it again at any time; earlier analyses stay on the incident.

## Example

At 14:07 an incident opens: `New log message in checkout-api: … acme-pay did not
answer within <*> …`. The on-call engineer has not worked on checkout before. They open
the incident and click **Run analysis**.

Seconds later the analysis is titled `checkout-api: calls to acme-pay time
out`, rated high, and points at the dependency rather than `checkout-api`
itself. It ranks three root cause hypotheses: acme-pay is slow or unreachable
(78%), a recent `checkout-api` change lowered its connection pool (34%), or the network
path to acme-pay is degraded (21%). The next steps start with "check the
acme-pay status page". The **Tool calls** section lists every lookup the AI
made, so the engineer can see exactly which evidence it used.

## What you see in the UI

Open an incident from **Incidents** and click **Run analysis**. When it
finishes, an **Analysis complete** window shows the result:

| Part | What it shows |
|---|---|
| Header | The analysis title, severity, category, how sure the AI is ("78% confident") and model. |
| Summary | A short explanation of what is going on. |
| **Root cause hypotheses** | Possible causes, each with its own likelihood and the reason for it. |
| **Evidence** | What each tool lookup and the incident itself show, in one line each. |
| **Next steps** | What to check or do first. |
| **Tool calls** | Every lookup and how long it took. Technical details holds its request and answer. |

![The Analysis complete window for checkout-api: calls to acme-pay time out, marked HIGH, Dependency and 78% confident, with a summary, three root cause hypotheses at 78%, 34% and 21%, evidence from Get related logs, List patterns and This incident, four next steps, and the start of the Tool calls (2) list](../docs/images/sre-analyze-ui-dark.png)

Expand **Tool calls** to check what the AI asked for and what it got back:

![The Tool calls (2) section of the same analysis: Get related logs and List patterns, each with how long it took and its technical details, the request and the start of the answer](../docs/images/sre-analyze-tools-ui-dark.png)

Use **View full analysis** to open it on its own page. Every analysis is also
listed under **AI → Analyses**, and earlier analyses stay on the incident.

When **Run analysis** is disabled and says "AI is off or has no key", turn on AI
and check its API key.

## Turn it on

Analyze uses the same AI settings as detect. It works in any mode and on any
incident, including webhook alerts.

```yaml
agent:
  enable: true
  ai:
    enable: true
    api_key: ${AGENT_AI_API_KEY}
    model: gpt-4o-mini        # shared with detect
    analyze:
      model: gpt-4o           # optional: a stronger model just for analyses
```

Which tools the AI may call during an analysis is set separately from Chat. See
the [Tool Reference](./tools/overview.md).

## Reference

- [Configuration](./configuration.md): the `agent.ai` and `agent.ai.analyze` keys.
- [Tool Reference](./tools/overview.md): the read-only tools and their policies.
- [DevOps Agent Chat](./devops-agent.md): ask follow-up questions in a chat.
