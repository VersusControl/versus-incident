# Migration to v1.4.39

v1.4.39 stores every alert before it answers the sender, and after a restart it
sends the alerts that were still waiting. It also limits who can change settings
and how large a request may be.

What you must do:

1. [Back up](#back-up) your data.
2. Give Versus [at least 512 MiB of memory](#check-the-memory-limit).
3. [Check the alert URLs](#check-your-alert-urls) of your senders.
4. If you have your own message templates,
   [update them](#update-your-own-templates).
5. [Handle the incidents that wait for on-call](#handle-incidents-that-wait-for-on-call).
6. On Enterprise, [check roles, single sign-on and the audit log](#enterprise-checks).
7. [Upgrade](#upgrade). With alert fatigue, turn it off first and on again
   afterwards.
8. On PostgreSQL,
   [fill the severity of older incidents](#fill-the-severity-of-older-incidents).

Coming from a version before v1.4.37? Follow the
[v1.4.37 guide](/migration/migration-v1.4.37.md) as well.

## Before you upgrade

### Back up

With PostgreSQL:

```bash
pg_dump -Fc "$POSTGRES_DSN" > versus-before-v1.4.39.dump
```

**Check.** This lists the tables in the backup:

```bash
pg_restore --list versus-before-v1.4.39.dump | grep 'TABLE DATA'
```

With file storage, stop Versus and copy its data directory.

If you skip this, you can't get back anything that the upgrade removes, such as
old audit log entries.

### Check the memory limit

Versus needs a memory limit of at least 512 MiB. This is the default of the Helm
chart.

**Check.** Read the limit of the running server:

```bash
kubectl -n <namespace> get deployment/<versus> \
  -o jsonpath='{range .spec.template.spec.containers[*]}{.name}{": "}{.resources.limits.memory}{"\n"}{end}'
```

With `ha.enabled: true`, use `statefulset/<versus>` in place of
`deployment/<versus>`.

**Fix.** If the limit is below `512Mi`, raise it in your Helm values, or in your
own manifest:

```yaml
resources:
  limits:
    memory: 512Mi
```

Run the check again after you deploy the change. If you skip this, a flood of
requests can use up the memory and end the container.

### Check your alert URLs

Alerts go to `POST /api/incidents`. Any other address, such as `/api/incident`
or `/`, now answers `404`. Earlier versions could answer `200` there without
taking the alert.

**Check.** Send a test alert to the exact URL each sender uses:

```bash
curl -i -X POST "https://versus.example.com/api/incidents" \
  -H "Content-Type: application/json" \
  -d '{"Logs": "Test alert", "ServiceName": "upgrade-test"}'
```

The answer is `201`, and the incident is on the **Incidents** page.

**Fix.** Correct the URL in the sender. If you skip this, the sender reports a
`404` for each alert and Versus doesn't get it.

### Check the size of your alerts

Versus now limits the size of an alert request, the number of alerts in one
request, and the number of headers, cookies and query parameters. Normal
senders stay far below these limits.

**Check.** If a sender posts very large batches, compare them with the
[new settings](#new-and-changed-settings).

**Fix.** Send smaller batches or raise the setting. If you skip this, a request
over a limit gets an error, and the Versus log names the limit.

### Check the size of the incident history

This applies to file storage. Versus now keeps up to 48 MiB of incidents and
drops the oldest first.

**Check.** Look at the size of the history:

```bash
ls -lh <data dir>/incidents.json
```

**Fix.** If it is larger and you want to keep all of it, raise the limit and the
memory of the container together:

```yaml
storage:
  file:
    max_history_bytes: 100663296 # 96 MiB
```

If you skip this, the oldest incidents over the limit leave the list when
v1.4.39 starts. They are deleted from the file when the next incident is saved.

### Update your own templates

Do this if you changed a message template. The shipped templates are already
up to date.

If you mount your own copy of the config directory, copy the new shipped
templates into it, then make your changes again. Keep a copy of the old ones.

Deploy changed templates together with v1.4.39, not before. v1.4.38 can't send
messages with the new functions.

| If your template | Do this |
|---|---|
| Shows text from an alert | Put the channel's escape function before it: `escapeSlack`, `escapeHTML`, `escapeTeams` or `escapeLark`. Email does this for you. |
| Links to an address from an alert | Use `slackURL` in Slack, `markdownURL` in Teams and Lark, and `linkURL` in Telegram and email. |
| Shows a field that may be missing | The escape functions show nothing for it. To show a word instead, write `escapeSlack (default .team "unassigned")`. |
| Uses `.Links`, `.Verdict` or `.PatternID` from your sender | Rename the field in the sender and in the template. Versus sets these names itself and ignores them in a request. |

This is a Slack line before and after, with the acknowledge link:

```text
*{{ .title }}* {{ .url }}
```

```text
*{{ escapeSlack .title }}* {{ if slackURL .url }}<{{ slackURL .url }}|Open>{{ end }}
{{ if slackURL .AckURL }}<{{ slackURL .AckURL }}|Acknowledge>{{ end }}
```

**Check.** After the upgrade, send a test alert whose title holds `<b>test</b> & <https://example.com|link>`. The
message shows exactly this text. The functions for each channel are in
[Template Syntax](/webhook/template-syntax.md#escape-alert-text).

If you skip this, text in an alert can turn into a link, a mention or broken
formatting in your messages.

### Handle incidents that wait for on-call

Do this if on-call is on. Versus pages on-call when nobody acknowledges an
incident in time. Incidents that wait for this during the upgrade are not
paged.

**Check.** Open **Incidents** just before the upgrade and look for new
incidents that nobody has acknowledged.

**Fix.** Acknowledge them, or page your on-call engineer yourself. If you skip
this, nobody is paged for them.

### Enterprise checks

#### Roles

Only people with a fitting role can change something. This also covers requests
that a script sends to the API.

| Role | Can change |
|---|---|
| `owner`, `admin` | Settings, and everything a responder can. |
| `responder` | Incidents, analyses, chat and runbooks. |
| `viewer`, or no role | Nothing. |

**Check.** Open **Admin → Members & roles** and look at the role of everyone who
works on incidents.

**Fix.** Give them the `responder` role. If you skip this, they can read
incidents but get an error when they resolve or assign one.

#### Single sign-on

The token and key addresses of your identity provider must start with
`https://`, unless the issuer address itself starts with `http://`.

**Check.** Read the addresses from your provider:

```bash
curl -s https://<issuer>/.well-known/openid-configuration | grep -oE '"(token_endpoint|jwks_uri)" *: *"[^"]+"'
```

**Fix.** Change the provider to `https`. If you skip this, people can't sign in
with single sign-on; the built-in admin can.

Someone who is signing in during the upgrade sees "This sign-in expired. Sign in
again." and starts again.

Versus also refuses people whose provider says that their email address is not
verified. They verify it at the provider, then sign in again.

#### Audit log

The audit log now keeps the latest 10,000 changes, and sign-ins in a log of
their own. Very long names are cut.

**Check.** On PostgreSQL, read its size:

```sql
SELECT name, pg_size_pretty(octet_length(data)::bigint) AS size
FROM vs_blobs
WHERE name = 'audit/log' OR name LIKE 'org/%/audit/log';
```

**Fix.** If you must keep older entries, export the log:

```bash
psql "$POSTGRES_DSN" -At -c "SELECT convert_from(data, 'UTF8') FROM vs_blobs WHERE name = 'audit/log' OR name LIKE 'org/%/audit/log'" > audit-log-before-v1.4.39.json
```

The file can hold several JSON documents, one for each log.

If the log is larger than 40 MB, set the memory limit to at least 1 GiB for the
upgrade. In a test, Versus used about 450 MB to read a log of 46 MB.

**Check after the upgrade.** Change a setting, then run the size query again. A
large log is smaller. If you skip the export, entries over the limit are gone
after the first new entry.

## Upgrade

### Without alert fatigue

Deploy v1.4.39. A rolling update works.

### With alert fatigue (_Enterprise_)

Marks from v1.4.38, both spam and not spam, have no effect in v1.4.39. You mark
the alerts again.

1. List the marked alerts and keep the result:

   ```sql
   SELECT service, severity, status, decision_by, decision_at,
          COALESCE(alert_content->>'title',
                   alert_content->'commonLabels'->>'alertname',
                   alert_content->>'AlarmName',
                   fingerprint) AS alert
   FROM vs_alert_fatigue
   WHERE decision_by <> '' OR decision_at IS NOT NULL OR status = 'reclaimed';

   SELECT service, severity, last_seen
   FROM vs_alert_dependency_hold WHERE reclaimed;
   ```

2. Open **Admin → Alert fatigue**. Note whether **Same-service correlation** and
   **Dependency suppression** are on, and their times. Switching alert fatigue off
   in v1.4.38 resets them.
3. Open **AI → Alert fatigue** and switch off **Enable alert fatigue**. The switch
   is saved at once.
4. Wait 10 seconds.
5. Deploy v1.4.39 to all servers and wait until the last old one has stopped:

   ```bash
   kubectl -n <namespace> rollout status deployment/<versus>
   ```

   With `ha.enabled: true`, use `statefulset/<versus>`.
6. Open **AI → Alert fatigue** and switch on **Enable alert fatigue** again.
7. In **Admin → Alert fatigue**, set what you noted in step 2 again.
   **Same-service correlation** is now called **Group alerts by service**.
8. When an alert from your list next comes, find it under **Repeating alerts** and
   click **Mark as spam** or **Not spam**.

**Check.** Wait 30 seconds after step 7, then send a warning alert. When it has
arrived, send it again. The alert's row on the **AI → Alert fatigue** page counts a
repeat.

If you skip steps 3 to 6, an alert can be held back although nobody was told of
it, while old and new servers run side by side. If you skip steps 2 and 7, alerts
are not grouped or held back for a dependency. If you skip step 8, Versus decides
about each alert on its own.

## What happens on first start

On PostgreSQL, the first start changes the database before Versus answers
`/healthz`.

| Files | Change |
|---|---|
| `063`, `067` | One new index each, on detections and on incidents. Reads and writes go on meanwhile. |
| `066` | Two empty columns on the incidents table. |
| `068` | Two tables for alerts that wait to be sent, and one column on incidents. |
| Enterprise `0013` to `0017` | Tables for the learning worker and its findings. |
| Enterprise `0018` to `0020` | Indexes, columns and one table for alert fatigue. |

The time depends on the size of your tables. In a test with 1 million alert
fatigue rows (1.7 GB), writes to that table waited for about 1.5 seconds, and
then everything that uses it for about 5. In another test, with 2 million
incidents and 1 million detections, all changes together took about 10 seconds.

**Check before.** Read the sizes. The second query is for Enterprise:

```sql
SELECT pg_size_pretty(pg_total_relation_size('vs_incidents')) AS incidents,
       pg_size_pretty(pg_total_relation_size('vs_detection_episodes')) AS detections;
SELECT pg_size_pretty(pg_total_relation_size('vs_alert_fatigue')) AS alert_fatigue;
```

If a table has several GB, give the start more time with a
[startup probe](/migration/migration-v1.4.37.md#add-a-startup-probe). Without
it, Kubernetes can restart the Pod while an index is being built.

**Check after.** The first query returns 4 rows and, on Enterprise, the second
returns 8. The third returns no rows:

```sql
SELECT filename FROM versus_schema_migrations
WHERE left(filename, 3) IN ('063', '066', '067', '068');

SELECT filename FROM versus_enterprise_schema_migrations
WHERE left(filename, 4) BETWEEN '0013' AND '0020';

SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
WHERE NOT i.indisvalid;
```

If the third query returns an index, follow
[Full recovery](/migration/migration-v1.4.37.md#full-recovery) to drop it. Then
restart Versus.

## After you upgrade

### Fill the severity of older incidents

This applies to PostgreSQL. Incident lists read the severity and verdict from
new columns, which are empty for older incidents. Run this step after the last
old server has stopped. Versus can keep running.

**Check before.** This only reads:

```sql
SELECT
  count(*) FILTER (WHERE severity IS NULL OR verdict IS NULL) AS not_filled,
  count(*) FILTER (WHERE detection_episode_id IS NOT NULL
    AND GREATEST(array_position(ARRAY['low','medium','high','critical'], highest_observed_severity),
                 array_position(ARRAY['low','medium','high','critical'], highest_notified_severity))
        IS DISTINCT FROM array_position(ARRAY['low','medium','high','critical'], severity)
    AND COALESCE(highest_observed_severity, '') || COALESCE(highest_notified_severity, '') <> '') AS out_of_date
FROM vs_incidents;
```

**Steps.** Save this as `fill-incident-lists.sql`:

```sql
\set ON_ERROR_STOP on
SET statement_timeout = 0;

-- These functions exist only in this session.
CREATE OR REPLACE FUNCTION pg_temp.trimmed(value jsonb) RETURNS text LANGUAGE sql IMMUTABLE AS $f$
  SELECT CASE WHEN jsonb_typeof(value) = 'string' THEN NULLIF(btrim(value #>> '{}',
    E' \t\n\x0b\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'), '') END
$f$;

-- The first text found under one of the names.
CREATE OR REPLACE FUNCTION pg_temp.text_of(object jsonb, names text[]) RETURNS text LANGUAGE sql IMMUTABLE AS $f$
  SELECT pg_temp.trimmed(e.value)
  FROM jsonb_each(CASE WHEN jsonb_typeof(object) = 'object' THEN object ELSE '{}' END) e
  JOIN unnest(names) WITH ORDINALITY n(name, place) ON lower(e.key) = lower(n.name)
  WHERE pg_temp.trimmed(e.value) IS NOT NULL
  ORDER BY e.key = n.name DESC, n.place, e.key COLLATE "C"
  LIMIT 1
$f$;

-- The value under a name; kind limits it to one JSON type.
CREATE OR REPLACE FUNCTION pg_temp.child_of(object jsonb, wanted text, kind text) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $f$
  SELECT e.value
  FROM jsonb_each(CASE WHEN jsonb_typeof(object) = 'object' THEN object ELSE '{}' END) e
  WHERE lower(e.key) = lower(wanted) AND (kind IS NULL OR jsonb_typeof(e.value) = kind)
  ORDER BY e.key = wanted DESC, e.key COLLATE "C"
  LIMIT 1
$f$;

CREATE OR REPLACE FUNCTION pg_temp.severity_of(content jsonb) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $f$
DECLARE
  names  text[] := ARRAY['Severity', 'severity', 'level', 'priority'];
  found  text;
  alerts jsonb;
  dims   jsonb;
BEGIN
  found := COALESCE(
    pg_temp.text_of(content, names),
    pg_temp.text_of(pg_temp.child_of(content, 'labels', 'object'), names),
    pg_temp.text_of(pg_temp.child_of(content, 'commonLabels', 'object'), names));
  IF found IS NOT NULL THEN
    RETURN found;
  END IF;
  alerts := pg_temp.child_of(content, 'alerts', NULL);
  IF jsonb_typeof(alerts) = 'array' THEN
    IF jsonb_array_length(alerts) = 1 OR pg_temp.child_of(content, 'commonLabels', 'object') IS NULL THEN
      found := pg_temp.text_of(pg_temp.child_of(alerts -> 0, 'labels', 'object'), names);
    END IF;
  END IF;
  IF found IS NOT NULL THEN
    RETURN found;
  END IF;
  dims := pg_temp.child_of(pg_temp.child_of(content, 'Trigger', 'object'), 'Dimensions', NULL);
  IF jsonb_typeof(dims) = 'array' THEN
    SELECT d.value INTO found
    FROM (SELECT lower(pg_temp.text_of(item, '{name}')) AS name, pg_temp.text_of(item, '{value}') AS value, place
          FROM jsonb_array_elements(dims) WITH ORDINALITY x(item, place)) d
    JOIN unnest(ARRAY['severity', 'level', 'priority']) WITH ORDINALITY w(name, rank) ON w.name = d.name
    WHERE d.value IS NOT NULL
    ORDER BY w.rank, d.place
    LIMIT 1;
  END IF;
  RETURN COALESCE(found, '');
END
$f$;

-- A detection shows the highest severity seen or notified; any other incident
-- shows the one its alert carries.
CREATE OR REPLACE FUNCTION pg_temp.listed_severity(episode text, observed text, notified text, content jsonb) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $f$
DECLARE
  ranks   text[] := ARRAY['low', 'medium', 'high', 'critical'];
  highest int := GREATEST(array_position(ranks, observed), array_position(ranks, notified));
BEGIN
  IF episode IS NOT NULL AND highest IS NOT NULL THEN
    RETURN ranks[highest];
  END IF;
  RETURN left(pg_temp.severity_of(content), 64);
END
$f$;

CREATE OR REPLACE FUNCTION pg_temp.listed_verdict(content jsonb) RETURNS text LANGUAGE sql IMMUTABLE AS $f$
  SELECT left(COALESCE(pg_temp.text_of(content, '{Verdict,verdict}'), ''), 64)
$f$;

DO $do$
DECLARE
  last_id text;
  next_id text;
  changed bigint;
  total   bigint := 0;
BEGIN
  LOOP
    SELECT max(id) INTO next_id FROM (
      SELECT id FROM vs_incidents WHERE last_id IS NULL OR id > last_id ORDER BY id LIMIT 200) batch;
    EXIT WHEN next_id IS NULL;
    UPDATE vs_incidents SET
      severity = pg_temp.listed_severity(detection_episode_id, highest_observed_severity, highest_notified_severity, content),
      verdict  = pg_temp.listed_verdict(content)
    WHERE (last_id IS NULL OR id > last_id) AND id <= next_id
      AND (severity IS NULL OR verdict IS NULL
        OR (detection_episode_id IS NOT NULL
          AND (severity IS DISTINCT FROM pg_temp.listed_severity(detection_episode_id, highest_observed_severity, highest_notified_severity, content)
            OR verdict IS DISTINCT FROM pg_temp.listed_verdict(content))));
    GET DIAGNOSTICS changed = ROW_COUNT;
    total := total + changed;
    COMMIT;
    last_id := next_id;
  END LOOP;
  RAISE NOTICE 'incident lists: % incidents updated', total;
END
$do$;
```

Run it with `psql`, without `-1` and outside a transaction:

```bash
psql "$POSTGRES_DSN" -f fill-incident-lists.sql
```

It saves after every 200 incidents. If it stops, run it again: it goes on with
the rest. In a test, 100,000 incidents took about 36 seconds.

**Check after.** Run the first query again. Both numbers are 0.

If you skip this, lists show older incidents without a severity and verdict. The
page of each incident still shows them.

### Check the AI key

Open **Admin → AI provider** after the upgrade. If the page asks for the API
key, enter it and click **Save**. If you skip this, AI stays off; alerts are
still sent.

### Turn on AI for runbook-ingest

The `runbook-ingest` command now stops with an error when AI is off. It reads
the config file, not the switch in the UI:

```yaml
agent:
  ai:
    enable: true
```

**Check.** Run the command. If you skip this, runbooks that you load with the
command are not updated.

### Learn trace error rates again (_Enterprise_)

This applies if Versus reads traces from Tempo and stores its data in
PostgreSQL. Error rates learned by earlier versions are too low, so a normal
rate can look like a problem.

**Check before.** Count the learned error rates:

```sql
SELECT count(*) FROM vs_traces WHERE signal = 'error_rate';
```

**Steps.** Stop Versus, delete them, and start it again:

```bash
kubectl -n <namespace> scale deployment/<versus> --replicas=0
kubectl -n <namespace> wait --for=delete pod -l app.kubernetes.io/name=versus-incident --timeout=2m
psql "$POSTGRES_DSN" -c "DELETE FROM vs_traces WHERE signal = 'error_rate'"
kubectl -n <namespace> scale deployment/<versus> --replicas=<your replica count>
```

With `ha.enabled: true`, use `statefulset/<versus>` in place of
`deployment/<versus>`.

Alerts sent to Versus while it is stopped get an error, so choose a quiet time.

**Check after.** Run the count while Versus is stopped: it is 0. After the
start it grows again as Versus learns. If you skip this, you can get findings
for services whose error rate is normal.

## New and changed settings

With Helm, write the same names in camel case: `alert.send_timeout` is
`alert.sendTimeout`.

| Key | Default | Meaning |
|---|---|---|
| `alert.send_timeout` | `10s` | Longest time one send to a channel or on-call provider may take, `1s` to `14s`. |
| `alert.max_request_bytes` | `1048576` | Largest alert request after unpacking gzip, up to `4194304`. A larger one answers `413`. |
| `alert.max_alerts_per_request` | `500` | Most alerts in one request when it is an array, up to `5000`. More answer `413`. |
| `alert.max_waiting_alerts` | `100000` | Stored alerts that may wait to be sent. Over it, senders get `503` and should try again. |
| `alert.max_waiting_alerts_per_source` | `10000` | The same for one sender. Senders behind one proxy count as one. |
| `alert.tokens` | empty | Token that senders must include. See [Ask senders for a token](#optional-ask-senders-for-a-token). |
| `alert.slack.other_channel_ids` | empty | Optional. When set, an alert URL can pick only these and the default. |
| `alert.telegram.other_chat_ids` | empty | Optional. When set, an alert URL can pick only these and the default. |
| `alert.viber.other_channel_ids` | empty | Optional. When set, an alert URL can pick only these and the default. |
| `alert.viber.other_user_ids` | empty | Optional. When set, an alert URL can pick only these and the default. |
| `alert.email.other_recipients` | empty | Optional. When set, an alert URL can pick only these and the default. |
| `storage.file.max_history_bytes` | `50331648` | Size of the incident history with file storage. |

## What you will notice

### Alerts and messages

- **A `201` answer means the alert is stored.** If Versus can't store the alert it
  answers `503`, and the sender should send it again.
- **Versus tries again when a channel asks for a pause**, for example because it
  got too many messages. If a channel fails or can't be reached, it doesn't get
  this alert, and the incident shows it.
- **Markup in an alert is shown as text.** Long messages are shortened and say
  so; open the incident to read all of it.
- **More recovery messages count as resolved.** This covers CloudWatch, Grafana,
  Sentry, Kibana and Datadog. A resolved alert doesn't page on-call.
- **Ongoing alerts can arrive once more** after a restart, or after you save the
  alert fatigue settings (_Enterprise_).
- **Alerts that go only to on-call page each time** (_Enterprise_). Alert fatigue
  holds back a repeat only when a channel, such as Slack, has the first alert.

### SLO alerts (_Enterprise_)

- **SLO alerts are sent only in Detect mode.** In Shadow mode they are listed,
  and in Training mode there are none. To get them, choose Detect in
  **Admin → Agent mode**.
- **Automatic availability targets are worked out again once.** Targets you
  adopted stay as they are.

### Admin settings

- **AI off covers everything.** Chat and runbook search stop too, and nothing is
  sent to the AI provider.
- **Changing the SMTP server or port asks for the password** (_Enterprise_).
  Changing the single sign-on provider asks for its client secret.

### For API integrators

- `GET /enterprise/api/incidents` returns 100 incidents, or up to 1,000 with
  `?limit=1000`. The list leaves out the alert content; get one incident by its
  ID to read it.
- These lists return at most 200 rows, whatever size you ask for. To read more,
  send the `next_offset` of the answer as `offset`, until it is `null`. A page of
  analyses can hold fewer rows than you asked for and still have a next one.
  - `GET /api/admin/incidents`
  - `GET /api/admin/incidents/search`
  - `GET /api/admin/analyses`
- `GET /api/admin/incidents/:id/analyses` returns the newest analyses, at most
  200. `more` is `true` when there can be others.
- A request for a list or a record can get `503` when many arrive at once. Wait
  for the seconds in the `Retry-After` header, then ask again.
- The incident API and its search no longer show `AckURL`. To acknowledge an
  incident, use the link in the channel message.
- Entries of the audit API have new fields:

| Field | Meaning |
|---|---|
| `count` | How many equal entries this one stands for. |
| `first_seen` | When the first of them happened. `timestamp` is the last. |
| `dropped` | How many entries were left out. |
| `unauthenticated`, `refused`, `failed`, `sign_in`, `activity` | What kind of entry it is. `seq` is unique only together with these. |

## Optional: ask senders for a token

**Why.** Without a token, anyone who can reach Versus can send alerts.

**When.** After all servers run v1.4.39.

**Steps.**

1. Create a token:

   ```bash
   openssl rand -hex 32
   ```

2. Add it to every sender as the header `Authorization: Bearer <token>`. Senders
   that use this header for something else can send `X-Alert-Token: <token>`.
3. Set the token in Versus and restart it:

   ```yaml
   alert:
     tokens: ${ALERT_TOKENS}
   ```

Amazon SNS needs no token. Versus checks the signature of its messages.

**Check.** An alert without the token answers `401`, and one with it `201`.

**Undo.** Remove the token from Versus and restart it.

## Optional: limit who an alert URL can reach

**Why.** An alert URL can pick any Slack channel, Telegram chat, Viber channel or
user, or email address, for example with `?slack_channel_id=C0123ONCALL`. With a
list, it can pick only your default and the ones you name.

**When.** After all servers run v1.4.39.

**Steps.**

1. Search your sender configurations for the recipients in use:

   ```bash
   grep -rnE 'slack_channel_id|telegram_chat_id|viber_channel_id|viber_user_id|email_to' <your sender configs>
   ```

2. List them in `config.yaml` and restart Versus. Each list limits only its own
   setting, so set only the ones you need:

   ```yaml
   alert:
     slack:
       other_channel_ids: ["C0123ONCALL"]
     telegram:
       other_chat_ids: ["-1001234567890"]
     viber:
       other_channel_ids: ["01234567890A="]
       other_user_ids: ["01234567890B="]
     email:
       other_recipients: ["oncall@example.com"]
   ```

   With Helm:

   ```yaml
   alert:
     slack:
       otherChannelIds: ["C0123ONCALL"]
     telegram:
       otherChatIds: ["-1001234567890"]
     viber:
       otherChannelIds: ["01234567890A="]
       otherUserIds: ["01234567890B="]
     email:
       otherRecipients: ["oncall@example.com"]
   ```

A few unusual email addresses, such as `a..b@example.jp`, are accepted only when
they are in `other_recipients`. Once that list has an entry, add every other
address your alert URLs use.

**Check.** Send a test alert that picks a listed channel: it arrives there. Send
one that picks another channel: it goes to your default channel, and the incident
says which setting to change. Without a default, that channel doesn't get it.

**Undo.** Empty the list and restart Versus.

## Optional: remove old alert fatigue rows (_Enterprise_)

Rows from earlier versions are only a record. On PostgreSQL, you can delete them
once every server runs v1.4.39 and you have marked your alerts again.

**Check before.** Count them:

```sql
SELECT (SELECT count(*) FROM vs_alert_fatigue WHERE problem = '') AS alerts,
       (SELECT count(*) FROM vs_alert_dependency_hold WHERE problem = '') AS dependencies;
```

**Steps.**

```sql
DELETE FROM vs_alert_fatigue WHERE problem = '';
DELETE FROM vs_alert_dependency_hold WHERE problem = '';
```

**Check after.** Run the count again. Both numbers are 0. If you skip this, the
old rows stay in the **Outdated** tab and use disk space.

## Rolling back

v1.4.38 starts on the upgraded database. It doesn't send alerts and on-call
pages that v1.4.39 still had waiting, so let them finish first.

1. On Enterprise, open **AI → Alert fatigue**, switch off **Enable alert fatigue**
   and leave it off. On this database, v1.4.38 can't recognize repeats and sends
   every alert.
2. Pause your senders and wait until no alert is waiting:

   ```sql
   SELECT count(*) FROM vs_incident_deliveries;
   ```

   Go on when it is 0. When it stays above 0, a channel is asking for a pause or
   incidents wait for on-call. An incident stays in the count until its on-call
   wait time is over, also when you acknowledge it.

   What still waits when you go on is lost: those alerts are not sent, and nobody
   is paged.
3. Put your old templates back if you changed them, deploy v1.4.38, then start
   your senders again.
4. Send a test alert and check that it arrives.

v1.4.38 ignores the recipient lists, the limits and the alert token. Audit log
entries that v1.4.39 removed come back only from your backup.

When you upgrade to v1.4.39 again, repeat
[Fill the severity of older incidents](#fill-the-severity-of-older-incidents).

To return to the state before the upgrade, stop Versus, restore the backup into
an empty database, and deploy v1.4.38. Everything saved since the backup is
lost.
