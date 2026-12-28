# CloudWatch Alarm → SNS → Versus

Trigger a CloudWatch alarm when RDS CPU exceeds a threshold and fan it out to Slack and Telegram via Versus Incident.


![Diagram](../docs/images/diagram.png)

In this guide, you’ll learn how to set up a CloudWatch alarm to trigger when RDS CPU usage exceeds 80% and send an alert to Slack and Telegram.

**Prerequisites**

AWS account with access to RDS, CloudWatch, and SNS.
An RDS instance running (replace my-rds-instance with your instance ID).
Slack and Telegram API Token.

**Steps**

1. Create SNS Topic and Subscription.

2. Create CloudWatch Alarm.

3. Deploy Versus Incident with Slack and Telegram configurations.

4. Subscribe Versus to the SNS Topic.

## Create an SNS Topic

Create an SNS topic to route CloudWatch Alarms to Versus:

```bash
aws sns create-topic --name RDS-CPU-Alarm-Topic
```

## Create a CloudWatch Alarm for RDS CPU

Set up an alarm to trigger when RDS CPU exceeds 80% for 5 minutes.

```bash
aws cloudwatch put-metric-alarm \
  --alarm-name "RDS_CPU_High" \
  --alarm-description "RDS CPU utilization over 80%" \
  --namespace AWS/RDS \
  --metric-name CPUUtilization \
  --dimensions Name=DBInstanceIdentifier,Value=my-rds-instance \
  --statistic Average \
  --period 300 \
  --threshold 80 \
  --comparison-operator GreaterThanThreshold \
  --evaluation-periods 1 \
  --alarm-actions arn:aws:sns:us-east-1:123456789012:RDS-CPU-Alarm-Topic
```

Explanation:

+ `--namespace AWS/RDS`: Specifies RDS metrics.
+ `--metric-name CPUUtilization`: Tracks CPU usage.
+ `--dimensions`: Identifies your RDS instance.
+ `--alarm-actions`: The SNS topic ARN where alerts are sent.

## Versus Incident

Next, we will deploy Versus Incident and configure it with a custom template to send alerts to both Slack and Telegram. Enable SNS support in `config/config.yaml`:

```yaml
name: versus
host: 0.0.0.0
port: 3000

alert:
  debug_body: false   # true logs every alert body; turn it on only while debugging

  slack:
    enable: true
    token: ${SLACK_TOKEN}
    channel_id: ${SLACK_CHANNEL_ID}
    template_path: "/app/config/slack_message.tmpl"
  
  telegram:
    enable: true
    bot_token: ${TELEGRAM_BOT_TOKEN}
    chat_id: ${TELEGRAM_CHAT_ID}
    template_path: "/app/config/telegram_message.tmpl"

queue:
  enable: true
  sns:
    enable: true
    https_endpoint_subscription_path: /sns
```

When your RDS_CPU_High alarm triggers, SNS will send a notification to your HTTP endpoint. The message will be a JSON object wrapped in an SNS envelope. Here’s an example of what the JSON payload of `Message field` might look like:

```
{
  "AlarmName": "RDS_CPU_High",
  "AlarmDescription": "RDS CPU utilization over 80%",
  "AWSAccountId": "123456789012",
  "NewStateValue": "ALARM",
  "NewStateReason": "Threshold Crossed: 1 out of the last 1 datapoints was greater than the threshold (80.0). The most recent datapoint: 85.3.",
  "StateChangeTime": "2025-03-17T12:34:56.789Z",
  "Region": "US East (N. Virginia)",
  "OldStateValue": "OK",
  "Trigger": {
    "MetricName": "CPUUtilization",
    "Namespace": "AWS/RDS",
    "StatisticType": "Statistic",
    "Statistic": "AVERAGE",
    "Unit": "Percent",
    "Period": 300,
    "EvaluationPeriods": 1,
    "ComparisonOperator": "GreaterThanThreshold",
    "Threshold": 80.0,
    "TreatMissingData": "missing",
    "Dimensions": [
      {
        "Name": "DBInstanceIdentifier",
        "Value": "my-rds-instance"
      }
    ]
  }
}
```

Create Slack and Telegram templates, e.g. `config/slack_message.tmpl`:

```tmpl
*🚨 CloudWatch Alarm: {{ escapeSlack .AlarmName }}*
----------
Description: {{ escapeSlack .AlarmDescription }}
Current State: {{ escapeSlack .NewStateValue }}
Timestamp: {{ escapeSlack .StateChangeTime }}
----------
Investigate immediately!
```

`config/telegram_message.tmpl`:

```tmpl
🚨 <b>{{ escapeHTML (or .AlarmName "unknown") }}</b>
📌 <b>Status:</b> {{ escapeHTML (or .NewStateValue "unknown") }}
⚠️ <b>Description:</b> {{ escapeHTML (or .AlarmDescription "unknown") }}
🕒 <b>Time:</b> {{ escapeHTML (or .StateChangeTime "unknown") }}
```

Escape alert text with `escapeSlack` in Slack and `escapeHTML` in Telegram, so it
shows as text in the message.

Deploy with Docker:

```bash
docker run -d \
  -p 3000:3000 \
  -v $(pwd)/config:/app/config \
  -e SLACK_ENABLE=true \
  -e SLACK_TOKEN=your_slack_token \
  -e SLACK_CHANNEL_ID=your_channel_id \
  -e TELEGRAM_ENABLE=true \
  -e TELEGRAM_BOT_TOKEN=your_token \
  -e TELEGRAM_CHAT_ID=your_channel \
  --name versus \
  ghcr.io/versuscontrol/versus-incident
```

Versus Incident is running and accessible at:

```bash
http://localhost:3000/sns
```

For testing purposes, we can use ngrok to enable the Versus on localhost that can be accessed via the internet.

```bash
ngrok http 3000 --url your-versus-https-url.ngrok-free.app
```

This URL is available to anyone on the internet.

## Subscribe Versus to the SNS Topic

Subscribe Versus’s /sns endpoint to the topic. Replace versus-host with your deployment URL:

```bash
aws sns subscribe \
  --topic-arn arn:aws:sns:us-east-1:123456789012:RDS-CPU-Alarm-Topic \
  --protocol https \
  --notification-endpoint https://your-versus-https-url.ngrok-free.app/sns
```

### Let Versus subscribe itself

Instead of running `aws sns subscribe`, Versus can create the subscription when
it starts. Set `https_endpoint_subscription` to the public base URL of Versus,
and `topic_arn` to the topic:

```yaml
queue:
  enable: true
  sns:
    enable: true
    https_endpoint_subscription_path: /sns
    https_endpoint_subscription: https://your-versus-https-url.ngrok-free.app
    topic_arn: arn:aws:sns:us-east-1:123456789012:RDS-CPU-Alarm-Topic
```

Versus subscribes `https_endpoint_subscription` plus
`https_endpoint_subscription_path` (here `https://your-versus-https-url.ngrok-free.app/sns`)
to the topic over HTTPS. It uses the standard AWS credential chain, so the
identity Versus runs as needs `sns:Subscribe` on that topic:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": "sns:Subscribe",
      "Resource": "arn:aws:sns:us-east-1:123456789012:RDS-CPU-Alarm-Topic"
    }
  ]
}
```

Without it, the subscription is not created and the only sign is a line in the
Versus logs that starts with `Listener error: SNS subscription failed:`.

## Test the Integration

1. Simulate high CPU load on your RDS instance (e.g., run intensive queries).
2. Check the CloudWatch console to confirm the alarm triggers.
3. Verify Versus Incident receives the SNS payload and sends alerts to Slack and Telegram.

## Conclusion

By integrating CloudWatch Alarms with Versus Incident via SNS, you centralize alert management and ensure critical infrastructure issues are promptly routed to Slack, Telegram, or Email.

If you encounter any issues or have further questions, feel free to reach out!
