# Notification Channels

Every incident Versus raises — whether the [AI SRE Agent](./agent-introduction.md)
detected it or a [webhook](../webhook/send-alerts.md) delivered it — is fanned
out to the **channels** you enable. Each channel is independent: turn on as
many as you like, give each its own message template, and override the
destination per request when you need to.

| Channel | Enable flag | Template engine | Best for |
|---|---|---|---|
| [Slack](./channels/slack.md) | `SLACK_ENABLE` | `text/template` | Team channels with an Acknowledge button |
| [Microsoft Teams](./channels/msteams.md) | `MSTEAMS_ENABLE` | `text/template` | Teams channels via Power Automate |
| [Telegram](./channels/telegram.md) | `TELEGRAM_ENABLE` | `text/template` | Group chats & bots, proxy-friendly |
| [Viber](./channels/viber.md) | `VIBER_ENABLE` | `text/template` | Viber channels or 1:1 bot messages |
| [Email](./channels/email.md) | `EMAIL_ENABLE` | `html/template` | SMTP inboxes, rich HTML formatting |
| [Lark](./channels/lark.md) | `LARK_ENABLE` | `text/template` | Lark / Feishu groups via webhook |

## How channels are configured

Channels live under the `alert:` block in `config/config.yaml`. Each one
follows the same shape — an `enable` flag, the credentials it needs, and a
`template_path` pointing at the message template:

```yaml
alert:
  slack:
    enable: true
    token: ${SLACK_TOKEN}
    channel_id: ${SLACK_CHANNEL_ID}
    template_path: "config/slack_message.tmpl"
```

Every `enable` flag is also overridable from the environment (for example
`SLACK_ENABLE=true`), so you can flip channels on per deployment without
editing YAML. See the [Configuration reference](../configuration/configuration.md) for the
full file.

## One incident, your templates

Versus renders a separate message per channel from that channel's template,
so the same incident can read one way in Slack and another in Email. All
chat channels use Go's `text/template`; Email uses `html/template`. The
template functions available everywhere are documented in
[Template Syntax](../webhook/template-syntax.md).

> **Agent incidents get their own templates.** When the AI SRE agent raises
> an incident, Versus automatically uses the `config/agent_<channel>.tmpl`
> variant if present, so detections can carry agent-specific context
> (pattern, service, next steps) without changing your webhook templates.

## Per-request overrides

Send one incident to another destination, for example by team or environment,
with a query parameter on the alert URL:

```bash
curl -X POST "http://localhost:3000/api/incidents?slack_channel_id=C0123ONCALL" \
  -H "Content-Type: application/json" \
  -d '{ "Logs": "Service down" }'
```

| Parameter | What it picks | Optional list of allowed values |
|---|---|---|
| `slack_channel_id` | A Slack channel | `alert.slack.other_channel_ids` |
| `telegram_chat_id` | A Telegram chat | `alert.telegram.other_chat_ids` |
| `viber_channel_id` | A Viber channel | `alert.viber.other_channel_ids` |
| `viber_user_id` | A Viber user | `alert.viber.other_user_ids` |
| `email_to` | One or more email addresses | `alert.email.other_recipients` |
| `email_subject` | The email subject | |
| `msteams_other_power_url` | A name under `alert.msteams.other_power_urls` | |
| `lark_other_webhook_url` | A name under `alert.lark.other_webhook_urls` | |

For more safety, set a list. An alert URL can then pick only the values in the list
and your default:

```yaml
alert:
  slack:
    other_channel_ids: ["C0123ONCALL"]
```

For any other value, the alert goes to your default destination and the incident
says which setting to change.
