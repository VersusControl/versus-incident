# Migration to v1.4.37

v1.4.37 puts less load on the database:

- Kubernetes history is saved with less work, and long-open Kubernetes issues
  whose resource has recovered are closed.
- Incident counts are cached on the server, so pages that show them read the
  database less often.
- The Kubernetes inventory moves into its own tables, and each publish writes
  only the objects that changed.
- Kubernetes break logs move into their own tables, and each save writes only
  the rows that changed.

On PostgreSQL, the first start of v1.4.37 adds the `btree_gist` extension,
builds new indexes, removes unused ones, adds one column and creates five
tables. This runs before Versus answers
`/healthz`, and on a large database it can take several minutes.

What you must do on PostgreSQL:

1. Add a [startup probe](#add-a-startup-probe), so Kubernetes doesn't restart
   the Pod during the first start.
2. Make sure the Versus role can
   [add the `btree_gist` extension](#allow-the-btree_gist-extension).
3. If a cluster has tens of thousands of open Kubernetes issues,
   [stop and start](#upgrade-very-large-clusters-with-a-stop-and-start) instead
   of a rolling update.

Installations using file storage need nothing before the upgrade. The changes
in [What you will notice](#what-you-will-notice) apply to them too, and so do
the optional
[removal of the old inventory copies](#optional-remove-the-old-kubernetes-inventory-copies)
and
[removal of the old capture-state documents](#optional-remove-the-old-kubernetes-capture-state-documents).

## Before you upgrade

### Add a startup probe

Versus answers `/healthz` only after the first start has finished. Without a
startup probe, the liveness probe restarts the Pod while the indexes are still
being built. A long first start then ends in a crash loop
(see [If the first start keeps restarting](#if-the-first-start-keeps-restarting)).

Add this to the Versus container:

```yaml
startupProbe:
  httpGet:
    path: /healthz
    port: 3000
  periodSeconds: 10
  failureThreshold: 90   # allows up to 15 minutes
```

Kubernetes doesn't run the liveness probe until the startup probe succeeds.

The Helm chart has no startup probe setting. With the chart, raise the
liveness probe delay for the upgrade instead, for example
`--set livenessProbe.initialDelaySeconds=600`.

### Allow the `btree_gist` extension

This applies to PostgreSQL storage. The new history indexes need
`btree_gist`. The extension ships with PostgreSQL. On PostgreSQL 13 and later
it is a trusted extension, so the role in `POSTGRES_DSN` adds it on first
start without being a superuser, as long as it has `CREATE` on the database.
The `GRANT ALL PRIVILEGES ON DATABASE` from
[Provision the database and role](/configuration/postgres-storage.md#provision-the-database-and-role)
includes it.

If the role can't add the extension, the first start stops with an error that
names `047_kubernetes_btree_gist.sql`.

**Check.** Connect to the Versus database as the Versus role and run these
read-only queries:

```sql
-- Already installed? One row means there is nothing to do.
SELECT extversion FROM pg_extension WHERE extname = 'btree_gist';

-- Available and trusted on this server?
SELECT v.version, v.trusted
FROM pg_available_extension_versions v
JOIN pg_available_extensions a ON a.name = v.name AND a.default_version = v.version
WHERE v.name = 'btree_gist';

-- Can this role create objects in the database?
SELECT has_database_privilege(current_user, current_database(), 'CREATE');
```

You are ready when the first query returns a row, or the second returns
`trusted = t` and the third returns `t`.

**Fix.** Do one of these:

- Give the Versus role `CREATE` on the database (as the database owner or a
  superuser; use your own database and role names):

  ```sql
  GRANT CREATE ON DATABASE versus_incident TO versus;
  ```

- Or add the extension yourself, connected to the Versus database as an admin
  role:

  ```sql
  CREATE EXTENSION IF NOT EXISTS btree_gist;
  ```

  Versus then finds it installed and goes on. Leave it in the default schema
  (`public`), where the Versus role finds it.

If the second check query returns no row, the server does not offer the
extension. Managed PostgreSQL services that keep an allow-list of extensions
must have `btree_gist` on it. For example, Azure Database for PostgreSQL
flexible server lists them in its `azure.extensions` server parameter. Add it
there, then run the checks again.

### Upgrade very large clusters with a stop and start

This applies to PostgreSQL storage. For a cluster with tens of thousands of
open Kubernetes issues, a stop-and-start upgrade is recommended over a rolling
update. During a rolling update, v1.4.36 keeps saving history until v1.4.37
takes over, and while it does, v1.4.36 itself can exhaust PostgreSQL's memory
when it writes that many open issues. PostgreSQL then restarts, and the
v1.4.37 Pod's first start fails until it is restarted.

To stop and start, use your own namespace and Deployment name:

```bash
kubectl -n <namespace> scale deployment/<versus> --replicas=0
# deploy v1.4.37, with the startup probe added
kubectl -n <namespace> scale deployment/<versus> --replicas=<your replica count>
```

#### During a rolling update

- **Upgrading** (v1.4.37 Pods replace older ones): only one version saves
  Kubernetes history at a time. A v1.4.37 Pod waits while an older Pod still
  owns a cluster's capture, then takes over within seconds of that Pod
  stopping. The Timeline may show one coverage-gap marker per cluster at the
  handover. In our test, two Pods never owned a capture at once. Handover took
  0.5 to 1.0 seconds after a graceful stop, and about 80 seconds after the
  owning Pod was killed.
- **Rolling back** (an older Pod runs next to a v1.4.37 Pod that owns the
  cluster): the older version can't see the new capture ownership, so both
  versions save history while both run. No history is lost or duplicated, but
  the Timeline shows a burst of coverage-gap markers for that span (about one
  per second across four clusters in our test). They stop once only one
  version runs. To avoid them, scale the v1.4.37 Deployment to zero before you
  start the older version.

## What happens on first start

This section applies to PostgreSQL storage. Versus applies the changes below
once, on the first start of v1.4.37, before it answers `/healthz`. With
several replicas, one applies them and the others wait.

### New indexes

Versus builds these indexes with `CREATE INDEX CONCURRENTLY`:

| Index | Table |
|---|---|
| `kubernetes_evidence_open_issue_seen` | `kubernetes_evidence_issues` |
| `kubernetes_occurrence_open_span_root` | `kubernetes_evidence_occurrence_read_versions` |
| `kubernetes_occurrence_open_span_namespace` | `kubernetes_evidence_occurrence_read_versions` |
| `kubernetes_occurrence_open_span_scope` | `kubernetes_evidence_occurrence_read_versions` |
| `kubernetes_occurrence_visible_span_scope` | `kubernetes_evidence_occurrence_read_versions` |
| `idx_incidents_org_created_status` | `vs_incidents` |

`kubernetes_evidence_open_issue_seen` lets a history save read only the open
issues it can change. A large backlog of old open issues no longer stops
history from saving.

`idx_incidents_org_created_status` serves the incident counts. It covers the
columns the counts read, so a count reads the index instead of the table.

A concurrent build does not block saves or reads of its table. But it reads
the whole table, and it waits for transactions that were already running when
it started. A long-running query, or a session left idle in a transaction,
holds it up.

While a build runs, PostgreSQL marks the index as not valid
(`indisvalid = false`). If Versus finds an index that is not valid when it
starts, it treats it as left over from a failed build: it drops the index with
`DROP INDEX CONCURRENTLY` and builds it again. That drop waits for any build
of the same index that is still running.

### Removed indexes

Versus then removes indexes that no query uses. Each name exists only on some
installations, depending on when they were set up. A name that is not there
is skipped.

| Index | Table |
|---|---|
| `evidence_partition_current_namespace`, `kubernetes_evidence_current_namespace` | history events |
| `evidence_partition_issue_filter`, `kubernetes_history_issue_filter` | history events |
| `evidence_partition_event_versions`, `kubernetes_evidence_event_versions` | history events |
| `evidence_partition_observation_snapshot`, `kubernetes_occurrence_snapshot` | occurrence observations |

These tables are split by month, and an index on such a table can't be
removed concurrently. So each removal locks the table and every month inside
it. Versus waits at most 1 second for that lock. While it waits, history saves
and reads of that table wait too. If a long read holds the table, Versus
pauses 1 second and tries again, up to 60 times. If every try fails, the start
stops with one of these errors:

```text
unread kubernetes evidence events indexes stayed locked by other sessions; start again when long reads have finished
unread occurrence observations indexes stayed locked by other sessions; start again when long reads have finished
```

Nothing is removed in that case. Start Versus again once the long reads have
finished.

### New column

Versus adds a `payload_digest` column to `kubernetes_evidence_issues`:

```sql
ALTER TABLE kubernetes_evidence_issues ADD COLUMN IF NOT EXISTS payload_digest TEXT;
```

This changes only the table definition and finishes at once, but it needs a
brief exclusive lock on the table. It waits for running reads and saves on the
table, and new ones queue behind it. A long-running query, or a session left
idle in a transaction, holds it up. The query in
[Follow the progress](#follow-the-progress) lists those transactions, oldest
first.

You don't need to fill the column. Each open issue gets its digest the next
time Versus rewrites it, within the 5-minute heartbeat.

### New inventory tables

Versus creates two tables for the Kubernetes inventory, which until now was
stored as blobs in `vs_blobs`:

| Table | Holds |
|---|---|
| `kubernetes_inventory_heads` | One row per cluster: the current inventory generation and when it was published. |
| `kubernetes_inventory_objects` | One row per inventory object or section of a cluster. |

The tables are created empty, so this step is instant. The first inventory
sync after the upgrade fills them within seconds. See
[The Kubernetes inventory moves to its own tables](#the-kubernetes-inventory-moves-to-its-own-tables).

### New break-log tables

Versus creates three tables for the Kubernetes break logs, which until now
were stored in one document per cluster in `vs_blobs`:

| Table | Holds |
|---|---|
| `kubernetes_break_log_heads` | One row per cluster: the commit counter and the fields not stored as rows. |
| `kubernetes_break_log_snapshots` | One row per saved log snapshot, log lines included. |
| `kubernetes_break_log_records` | One row per small record: coverage gap, completed job, break manifest or observed Pod. |

The tables are created empty, so this step is instant. See
[Break-log history starts at the upgrade](#break-log-history-starts-at-the-upgrade).

### How long it takes

Larger tables take longer, and a table read from disk takes much longer than
one in memory. We timed the first start on a 2 vCPU / 2 GiB PostgreSQL
instance with a cold disk limited to 8 MiB/s of reads and 1,000 IOPS, and a
cluster with 53,000 open issues:

| Change | Stop and start from v1.4.36 | Rolling update from a pre-release build that already has an earlier open-issue index |
|---|---|---|
| `048_kubernetes_occurrence_scoped_spans.sql` | 15.0 s | already applied |
| `052_incident_status_count_index.sql` | under 0.2 s | 7.9 s |
| `054_kubernetes_evidence_open_issue_seen.sql` | 19.8 s | 1.3 s |
| Every other change | under 0.2 s each | under 0.2 s each |
| First start to `/healthz` | 37 s | about 10 s |

`idx_incidents_org_created_status` (`052_incident_status_count_index.sql`)
grows with the incident table: on a 718 MB production table read from disk,
it took about 2 to 3 minutes.

### Follow the progress

Versus logs nothing while a change runs. Each change logs one line when it is
done:

```text
storage: migration 048_kubernetes_occurrence_scoped_spans.sql applied in …s
```

While Versus builds an index, this read-only query shows how far it is:

```sql
SELECT p.pid, t.relname AS table_name, i.relname AS index_name, p.phase,
       p.blocks_done, p.blocks_total, p.tuples_done, p.tuples_total
FROM pg_stat_progress_create_index p
JOIN pg_class t ON t.oid = p.relid
LEFT JOIN pg_class i ON i.oid = p.index_relid;
```

No rows means no build is running. A `phase` that starts with `waiting for`
means the build waits for older transactions. This query lists them, oldest
first:

```sql
SELECT pid, state, wait_event_type, now() - xact_start AS open_for, left(query, 80) AS query
FROM pg_stat_activity
WHERE datname = current_database() AND xact_start IS NOT NULL
ORDER BY xact_start;
```

## If the first start keeps restarting

When a Pod is restarted during an index build, PostgreSQL keeps running that
build. The next Pod finds the index not valid and drops it, and the drop waits
for the old build. If that Pod is also restarted before the drop and rebuild
finish, the same happens again. The Pod ends up in `CrashLoopBackOff`.

### Symptoms

- The Versus Pod restarts over and over, about a minute after each start.
- The log stops after `storage: connecting to postgres at …` and
  `storage: connected to postgres at …`. No `migration … applied` line
  follows.
- `pg_stat_activity` shows `CREATE INDEX CONCURRENTLY` or
  `DROP INDEX CONCURRENTLY` statements that keep running:

  ```sql
  SELECT pid, state, now() - query_start AS running_for, left(query, 80) AS query
  FROM pg_stat_activity
  WHERE query ILIKE '%INDEX CONCURRENTLY%' AND pid <> pg_backend_pid();
  ```

- One of the [new indexes](#new-indexes) shows `indisvalid = f` in `pg_index`.

### Simple fix: give the start more time

Add the [startup probe](#add-a-startup-probe), or raise the liveness probe's
`initialDelaySeconds` to 600, and redeploy. The next Pod then has time to wait
for the old build, drop the index, build it again and start.

### Full recovery

Use these steps to build the indexes by hand, so the next start has nothing
left to build. Use your own namespace and Deployment name, and run the SQL
connected to the Versus database.

1. Stop all Versus Pods:

   ```bash
   kubectl -n <namespace> scale deployment/<versus> --replicas=0
   ```

2. Cancel the builds and drops left over from the restarted Pods:

   ```sql
   SELECT pg_cancel_backend(pid) FROM pg_stat_activity
   WHERE query ILIKE '%INDEX CONCURRENTLY%' AND pid <> pg_backend_pid();
   ```

3. List the indexes that are not valid:

   ```sql
   SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid WHERE NOT i.indisvalid;
   ```

4. For each index from step 3, drop it, then build it again. Run each
   statement on its own, with autocommit on. `CONCURRENTLY` can't run inside a
   transaction, and some clients, such as Navicat, may open one.

   ```sql
   DROP INDEX CONCURRENTLY IF EXISTS <index_name>;
   ```

   Then run the matching statement:

   ```sql
   -- idx_incidents_org_created_status
   CREATE INDEX CONCURRENTLY idx_incidents_org_created_status ON vs_incidents (org_id, created_at) INCLUDE (resolved, acked_at, origin);

   -- kubernetes_evidence_open_issue_seen
   CREATE INDEX CONCURRENTLY kubernetes_evidence_open_issue_seen ON kubernetes_evidence_issues(scope_key,last_seen,occurrence_id COLLATE "C") WHERE closed_at IS NULL AND NOT observation_only;

   -- kubernetes_occurrence_open_span_root
   CREATE INDEX CONCURRENTLY kubernetes_occurrence_open_span_root ON kubernetes_evidence_occurrence_read_versions USING gist(scope_key,root_uid,tstzrange(first_seen,GREATEST(first_seen,COALESCE(closed_at,'infinity'::timestamptz)),'[]')) WHERE superseded_revision IS NULL;

   -- kubernetes_occurrence_open_span_namespace
   CREATE INDEX CONCURRENTLY kubernetes_occurrence_open_span_namespace ON kubernetes_evidence_occurrence_read_versions USING gist(scope_key,namespace,tstzrange(first_seen,GREATEST(first_seen,COALESCE(closed_at,'infinity'::timestamptz)),'[]')) WHERE superseded_revision IS NULL;

   -- kubernetes_occurrence_open_span_scope
   CREATE INDEX CONCURRENTLY kubernetes_occurrence_open_span_scope ON kubernetes_evidence_occurrence_read_versions USING gist(scope_key,tstzrange(first_seen,GREATEST(first_seen,COALESCE(closed_at,'infinity'::timestamptz)),'[]')) WHERE superseded_revision IS NULL;

   -- kubernetes_occurrence_visible_span_scope
   CREATE INDEX CONCURRENTLY kubernetes_occurrence_visible_span_scope ON kubernetes_evidence_occurrence_read_versions USING gist(scope_key,tstzrange(LEAST(observed_at,superseded_at),superseded_at,'[)')) WHERE superseded_revision IS NOT NULL;
   ```

   The span indexes need `btree_gist`. If their build fails because the
   extension is missing, see
   [Allow the `btree_gist` extension](#allow-the-btree_gist-extension).

   You can follow each build with the progress query in
   [Follow the progress](#follow-the-progress).

5. Check that no index is left that is not valid. This must return no rows:

   ```sql
   SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid WHERE NOT i.indisvalid;
   ```

   Then check the open-issue index. This must return one row,
   `kubernetes_evidence_open_issue_seen` with `indisvalid = t`:

   ```sql
   SELECT c.relname, i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
   WHERE c.relname = 'kubernetes_evidence_open_issue_seen';
   ```

6. Add the [startup probe](#add-a-startup-probe), then scale back up:

   ```bash
   kubectl -n <namespace> scale deployment/<versus> --replicas=<your replica count>
   ```

   Versus finds the valid indexes, skips their builds and starts.

## What you will notice

### Long-open issues close

Before v1.4.37, a Kubernetes issue could stay open long after its resource
recovered. v1.4.37 closes these issues after the upgrade:

- An issue counts as long-open only when an earlier saved capture had already
  missed it by more than 3 capture intervals. The capture interval is
  1 minute.
- Its close time is one capture interval after it was last seen, not the time
  of the upgrade.
- Each save closes at most 2,000 of them per cluster. A larger backlog closes
  over the next saves. Issues whose resource recovered recently keep closing
  at once.
- These closures are not counted as recoveries in break counts and do not
  appear in the change timeline. The issue itself shows as closed.
- On PostgreSQL, if the close time falls in a month that history retention
  has already removed, the issue is closed on the issue record itself and no
  history record is written for the closure.

Expect the count of open Kubernetes issues to fall over the first minutes
after the upgrade. A cluster with a large backlog closes it oldest first, at
up to 2,000 per capture. For example, 53,000 stale open issues close in about
27 minutes at one capture a minute. History saves resume at once, and the
Changes and Timeline pages show new data from the first save. You don't need
to do anything.

After that, a pause between saves, for example after a restart or a save
backoff, does not cause catch-up closures. An issue whose resource recovered
during the pause closes in the normal way, at the time the next save covers.

### Connections reserved for Kubernetes history

On PostgreSQL, Versus keeps a fifth of `POSTGRES_MAX_OPEN_CONNS`, and at least
two, for Kubernetes history: saves and their maintenance, and the inventory
publication, capture lease and capture-state writes around them. With the
default of 20, that is 4. Everything else uses the rest, so a busy incident
table can't hold up history saves.

The total number of connections to the database doesn't change. A total under
4 is not split. History reads keep their own connections, set by
`POSTGRES_HISTORY_READ_CONCURRENCY`, as before.

### Incident counts are cached

The header badge, the Now page and the Incidents tabs show incident counts.
The server keeps each count for up to 30 seconds and gives it to every page
that asks. Many open tabs share one count, so the database counts at most
once every 30 seconds per server. With several replicas, each one counts on
its own.

| What | What you see |
|---|---|
| Your ack or resolve | Shows on the next refresh. |
| New incidents from webhooks | Appear within 30 seconds. |
| The server can't count within 5 seconds, and has no earlier count | The badge, tiles and tabs show "—" instead of a number. |
| A refresh fails after an earlier count | The last number stays. Hover it to see "Counted at HH:MM". |
| A count older than 2 minutes | Hover it to see "Counted at HH:MM". |
| A tab count of 1,000 or more | Reads in short form, for example "1.2k". Hover it for the full number. |

The incident list and search also stop waiting on slow pages. A page that
can't load within 5 seconds asks you to retry.

#### For API integrators

These changes apply to `GET /api/admin/incidents/counts` and to the `counts`
object in the list and search responses:

| Field | Meaning |
|---|---|
| `counted_at` | When the served count was taken, in RFC 3339 (UTC). |
| `stale` | `true` when the count is older than 2 minutes. Left out otherwise. |
| `count_unknown` | `true` when there is no count yet. The number fields are then `null`, never `0`. |

The list and search response's `total` can be `null` when the count is
unknown. A list or search page that runs out of time answers
`503 Service Unavailable` with `Retry-After: 5`. Try again after that delay.

### Incomplete evidence holds only its own issues open

When Versus has incomplete evidence for one resource, it keeps only that
resource's issues open. Issues of other resources in the cluster close as
usual. A capture that is incomplete as a whole still closes nothing.

### Smaller saves after a failed save

When a history save times out or the database fails it, Versus does not retry
that save. It logs a warning that starts with:

```text
kubernetes: cluster "<cluster>" history is not saving (storage unavailable)
```

It waits before the next capture, 1 second at first and up to 5 minutes after
repeated failures, and records the missed stretch as a gap. Each failed save
in a row halves how many issue changes the next save may apply, down to 100.
Changes over that limit wait for later saves. After a save succeeds, the limit
returns to normal.

### The Kubernetes inventory moves to its own tables

Versus now keeps each cluster's inventory in the
[new inventory tables](#new-inventory-tables) instead of in `vs_blobs`. Each
publish writes only the objects that changed, not the whole inventory. On our
test fleet, the database log written for the inventory fell from about 552 MB
an hour to under 100 MB an hour. This is a test-fleet measure; your numbers
depend on the size of your clusters and how often they change.

After the upgrade, the new version doesn't read the old inventory copies. Until
the first sync has filled the new tables, within seconds, Kubernetes pages
show the inventory as syncing, never as empty.

The old copies stay in `vs_blobs`, or in the data directory with file storage,
until you remove them. See
[Optional: remove the old Kubernetes inventory copies](#optional-remove-the-old-kubernetes-inventory-copies).

### One coverage gap per resource kind at the upgrade

Because the new version starts without the old inventory copies, Kubernetes
history records one coverage gap per resource kind at the upgrade. Each gap
lasts up to that kind's collection interval, at most 5 minutes. History
continues normally after it. You don't need to do anything.

### An interrupted history save records a gap

If Versus crashes, or another replica takes over, while it saves Kubernetes
history, the missed stretch is now recorded as a coverage gap of about one
capture interval. Changes in that stretch are never lost silently: the
history shows where it has no data.

### Break-log history starts at the upgrade

v1.4.37 keeps break logs in the [new break-log tables](#new-break-log-tables)
and doesn't read the old per-cluster documents. There is no migration of
break-log history: break logs from before the upgrade are not shown after it,
and new break logs start at the upgrade. Break logs are kept for 24 hours, so
after a day nothing is missing. You don't need to do anything. The old data is
removed by
[Optional: remove the old Kubernetes capture-state documents](#optional-remove-the-old-kubernetes-capture-state-documents).

The same applies to file storage: the break-log history from before the
upgrade, up to 24 hours of it, is not shown.

Until a cluster's first capture after the upgrade is saved, the break-log
view never reports its history as complete.

### Timeline totals count only listed rows

The timeline total and the change, crash and break counts include only the
rows the timeline list can show. After the upgrade, a cluster's timeline total
can be a few lower than in v1.4.36 for the same window. Nothing was lost: the
v1.4.36 count also included rows the list never showed. When Versus can't
check every counted row, the timeline marks the count as unknown and shows no
number, instead of a guess.

## Optional: remove unused Kubernetes history indexes

This step is for installations that use
[PostgreSQL storage](/configuration/postgres-storage.md) with the Kubernetes
connector, new installations included: a fresh database also creates these
indexes. Installations using file storage need nothing. You run it once, by
hand, in any SQL client.

### Why

The Kubernetes history table carries 10 indexes that no query uses. Every save
still updates them, and on a busy installation they take several GB. On one
production installation, a single month of history had 9.2 GB of indexes, of
which 4.7 GB were these.

Removing them cuts write load and disk reads. Versus works the same with or
without them, so the step is optional but recommended. New months never get
these indexes again.

### When

Pick a quiet period. The removal locks the history table, and every month
inside it, until it finishes. It waits at most 2 seconds for that lock. While
it waits, history saves and history page reads wait too, for up to 2 seconds.
If it can't get the lock in time, it removes nothing; run it again later.

Once it has the lock, the removal is quick. On a test month of 120,000 records
it held the lock for 30 to 60 milliseconds. A larger table takes longer,
because the files of each index are deleted, but no data is read or copied. We
have not measured it on a production-sized table.

### Steps

Connect any SQL client (`psql`, Navicat, …) to the Versus database.

Before you start, check that the history table is already split by month:

```sql
SELECT relkind FROM pg_class WHERE oid = 'kubernetes_evidence_events'::regclass;
```

It must return `p`. If it returns `r`, Versus is still converting its history in
the background after the upgrade. The steps would then remove the wrong indexes,
and the ones to remove would come back when the conversion finishes. Wait until
the query returns `p`; the conversion finishes on its own. Then run the steps.

1. **See what will be removed.** The index names depend on when your
   installation was set up, so this query lists only the ones your database
   has. It changes nothing:

   ```sql
   SELECT c.relname AS index_name
   FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
   WHERE i.indrelid = 'kubernetes_evidence_events'::regclass
     AND c.relname IN ('evidence_partition_event_time','evidence_partition_event_rule','evidence_partition_event_priority','evidence_partition_event_uid','evidence_partition_event_pod','evidence_partition_current_type','evidence_partition_current_namespace','evidence_partition_current_root','evidence_partition_current_break','kubernetes_partition_termination_markers','kubernetes_history_termination_markers','kubernetes_evidence_current_type','kubernetes_evidence_current_namespace','kubernetes_evidence_current_root','kubernetes_evidence_current_break')
   ORDER BY 1;
   ```

   No rows means there is nothing to do. The upgrade itself already removes
   `evidence_partition_current_namespace` and
   `kubernetes_evidence_current_namespace`, so after it they no longer appear
   here.

2. **Remove them.** Run this block once, with autocommit on. It removes the
   indexes from step 1 and nothing else:

   ```sql
   DO $$
   DECLARE
     index_name text;
     removed int := 0;
   BEGIN
     IF (SELECT relkind FROM pg_class WHERE oid = 'kubernetes_evidence_events'::regclass) <> 'p' THEN
       RAISE EXCEPTION 'kubernetes_evidence_events is not split by month yet; wait for the conversion to finish and run this again';
     END IF;
     PERFORM set_config('lock_timeout', '2s', true);
     FOR index_name IN
       SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
       WHERE i.indrelid = 'kubernetes_evidence_events'::regclass
         AND c.relname IN ('evidence_partition_event_time','evidence_partition_event_rule','evidence_partition_event_priority','evidence_partition_event_uid','evidence_partition_event_pod','evidence_partition_current_type','evidence_partition_current_namespace','evidence_partition_current_root','evidence_partition_current_break','kubernetes_partition_termination_markers','kubernetes_history_termination_markers','kubernetes_evidence_current_type','kubernetes_evidence_current_namespace','kubernetes_evidence_current_root','kubernetes_evidence_current_break')
       ORDER BY 1
     LOOP
       EXECUTE format('DROP INDEX IF EXISTS %I', index_name);
       RAISE NOTICE 'removed %', index_name;
       removed := removed + 1;
     END LOOP;
     RAISE NOTICE 'removed % indexes', removed;
   END $$;
   ```

   The block runs as one transaction. The first removal waits at most 2 seconds
   for the table lock. The other removals already hold that lock, so they don't
   wait.

   If the wait times out, the block fails with the error
   `canceling statement due to lock timeout` and removes nothing. If the table
   is not split by month yet, the block stops with an error and removes
   nothing. In both cases, run it again later.

   The block reports each index it removes, then the total, as notices. `psql`
   prints them in its output; Navicat shows them in the Message tab.
   `removed 0 indexes` means there was nothing to do. Running the block again is
   safe.

3. **Check the result.** Run the query from step 1 again. It should return no
   rows.

### Optional: compare index size

Run this before step 2 and after step 3 to see how much space was freed:

```sql
SELECT pg_size_pretty(sum(pg_indexes_size(inhrelid)))
FROM pg_inherits
WHERE inhparent = 'kubernetes_evidence_events'::regclass;
```

The history table is split into one partition per month, and the indexes are
stored in those partitions, so this query adds up their sizes. On a table that
is not split by month the query returns nothing; use this one instead:

```sql
SELECT pg_size_pretty(pg_indexes_size('kubernetes_evidence_events'::regclass));
```

On a table split by month, this second query reads `0 bytes`, because the table
itself stores no index data.

### Undo

Not expected to be needed: an index can be restored by recreating it from the
schema of the release you run.

## Optional: remove the old Kubernetes inventory copies

After the upgrade, the old inventory copies are no longer read. Removing them
frees disk space. Skipping this step costs only that space.

Run it once, by hand, after **every** replica runs v1.4.37, and only when you
won't [roll back](#rolling-back) to v1.4.36: v1.4.36 reads these copies.

### PostgreSQL storage

Connect any SQL client to the Versus database and run these statements one at
a time:

```sql
-- Check before (read-only). "recent" must be 0: an older replica still writes these keys.
SELECT count(*) AS keys, pg_size_pretty(coalesce(sum(octet_length(data)),0)) AS stored,
       count(*) FILTER (WHERE updated_at > now() - interval '10 minutes') AS recent
FROM vs_blobs WHERE name ~ '^(org/[^/]+/)?kubernetes/inventory/';
-- The new layout is live: one row per connected cluster, published in the last 5 minutes.
SELECT org_id, cluster_id, published_at FROM kubernetes_inventory_heads WHERE published_at > now() - interval '5 minutes';
-- Remove the old copies.
DELETE FROM vs_blobs WHERE name ~ '^(org/[^/]+/)?kubernetes/inventory/' AND updated_at < now() - interval '10 minutes';
-- Check after (read-only): run the first query again; keys = 0.
```

If `recent` is not 0, a replica on an older version is still running. Finish
the upgrade of every replica, then start again from the first query. If the
second query doesn't return one row for each connected cluster, wait a few
minutes and run it again before you delete.

The pattern matches only the old inventory copies. These keys don't match and
stay in place, because v1.4.37 still uses them:

- `kubernetes/inventory-lease/`
- `kubernetes/namespace-candidates/`
- `kubernetes/first-publication/`

`DELETE` frees the space for PostgreSQL to reuse, but doesn't shrink the
table file. To return the space to the disk, optionally run this in a
maintenance window:

```sql
VACUUM FULL vs_blobs;
```

`VACUUM FULL` locks `vs_blobs` until it finishes: every read and write of the
table waits meanwhile. A plain `VACUUM vs_blobs` doesn't lock it, but only makes the
space reusable.

### File storage

With Versus stopped, delete the `kubernetes/inventory/` directory in the
Versus data directory (`<data dir>/kubernetes/inventory/`). Versus rebuilds it
on start.

## Optional: remove the old Kubernetes capture-state documents

Before v1.4.37, each cluster kept its break logs and capture lease in one
capture-state document, which on a large cluster holds hundreds of KB. v1.4.37
no longer reads the break logs in it. For one release it still keeps a small
lease record there, so replicas on v1.4.36 see which replica owns a cluster's
capture during a rolling update.

This step is optional and runs once. It rewrites each document still in use
to that small lease record and deletes the others.

If you skip it, the old documents stay in `vs_blobs`, and the lease record
keeps rewriting each whole document every 5 minutes. On our test fleet that
was about 3.5 MB of database log an hour. Nothing else changes.

### PostgreSQL storage

Run it after **every** replica runs v1.4.37. Connect any SQL client to the
Versus database and run the three parts in order.

1. **Check before.** This is read-only:

   ```sql
   WITH docs AS (
     SELECT name, octet_length(data) AS bytes,
            substring(substring(convert_from(data, 'UTF8') from '"lease":\{[^}]*\}') from 9)::jsonb AS lease
     FROM vs_blobs
     WHERE name ~ '^(org/[^/]+/)?kubernetes/capture-state/'
   )
   SELECT count(*) AS documents,
          pg_size_pretty(coalesce(sum(bytes), 0)) AS stored,
          count(*) FILTER (WHERE (lease ->> 'expires')::timestamptz > now()
                             AND lease ->> 'mirrored' = 'true') AS kept_as_mirrors,
          count(*) FILTER (WHERE (lease ->> 'expires')::timestamptz > now()
                             AND coalesce(lease ->> 'mirrored', '') <> 'true') AS old_version_owners
   FROM docs;
   ```

   `old_version_owners` must be 0. Otherwise a replica on an older version
   still owns a cluster: finish the rollout first. The `kept_as_mirrors`
   documents are rewritten to their lease record; all others are deleted.

2. **Clean up**, in one transaction:

   ```sql
   BEGIN;
   UPDATE vs_blobs
   SET data = convert_to('{' || substring(convert_from(data, 'UTF8') from '"lease":\{[^}]*\}') || '}', 'UTF8'),
       updated_at = now()
   WHERE name ~ '^(org/[^/]+/)?kubernetes/capture-state/'
     AND (substring(substring(convert_from(data, 'UTF8') from '"lease":\{[^}]*\}') from 9)::jsonb ->> 'mirrored') = 'true'
     AND (substring(substring(convert_from(data, 'UTF8') from '"lease":\{[^}]*\}') from 9)::jsonb ->> 'expires')::timestamptz > now()
     AND convert_from(data, 'UTF8') !~ '^\{"lease":\{[^}]*\}\}$';
   DELETE FROM vs_blobs
   WHERE name ~ '^(org/[^/]+/)?kubernetes/capture-state/'
     AND convert_from(data, 'UTF8') !~ '^\{"lease":\{[^}]*\}\}$'
     AND coalesce((substring(substring(convert_from(data, 'UTF8') from '"lease":\{[^}]*\}') from 9)::jsonb ->> 'expires')::timestamptz <= now(), true);
   COMMIT;
   ```

3. **Check after.** This is read-only:

   ```sql
   SELECT count(*) AS documents,
          coalesce(max(octet_length(data)), 0) AS largest_bytes,
          count(*) FILTER (WHERE convert_from(data, 'UTF8') !~ '^\{("lease":\{[^}]*\})?\}$') AS not_lease_only
   FROM vs_blobs
   WHERE name ~ '^(org/[^/]+/)?kubernetes/capture-state/';
   ```

   Expect `not_lease_only = 0` and `largest_bytes` under 300.

The step only touches capture-state documents, and it is safe while every
replica runs v1.4.37: the lease records in use are kept, and v1.4.37 writes
them again as small records. Running it a second time changes nothing.

If a replica on an older version still owns a cluster, its live document is
left alone, and the check after shows it: `not_lease_only` is above 0 and
`largest_bytes` is large. Finish the rollout, then run the three parts again.

`DELETE` doesn't shrink the table file. To return the space to the disk,
optionally run `VACUUM FULL vs_blobs;` in a maintenance window. It locks
`vs_blobs` until it finishes: every read and write of the table waits
meanwhile.

### File storage

With Versus stopped, delete these directories in the Versus data directory:

- `<data dir>/kubernetes/capture-state/`
- `<data dir>/org/*/kubernetes/capture-state/`

Versus writes the lease records again on start.

## Rolling back

v1.4.36 runs on the upgraded database. To roll back, deploy v1.4.36. The new
indexes, the `payload_digest` column and the `btree_gist` extension don't
affect it. v1.4.36 does not use
`idx_incidents_org_created_status`; you can leave it in place. Its history
pages read the closures described in
[Long-open issues close](#long-open-issues-close) without error, and leave
them out of the timeline.

v1.4.36 ignores the new inventory tables and reads its old inventory copies,
which stay in place until you run
[Optional: remove the old Kubernetes inventory copies](#optional-remove-the-old-kubernetes-inventory-copies).
Don't run that step until you are sure you won't roll back.

Break logs written by v1.4.37 are not shown by v1.4.36: it reads its old
capture-state documents, so it shows the break logs from before the upgrade,
or none once you have run
[Optional: remove the old Kubernetes capture-state documents](#optional-remove-the-old-kubernetes-capture-state-documents).

During a rolling update, replicas on v1.4.36 and v1.4.37 both serve history,
as long as every replica uses the same connector configuration, with the same
cluster endpoints. The history access check includes the endpoint.
