-- Each cluster's Kubernetes break logs: a head per cluster, one row per saved
-- log snapshot and one row per small record (coverage gap, completed job,
-- break manifest, observed pod). A commit writes only the rows that changed
-- and moves the head's seq forward in one transaction.
CREATE TABLE IF NOT EXISTS kubernetes_break_log_heads (
    org_id     TEXT        NOT NULL,
    cluster_id TEXT        NOT NULL,
    -- Commit counter, one more on each commit; a writer's base.
    seq        BIGINT      NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    -- Small JSON: the fields that are not stored as rows.
    header     BYTEA       NOT NULL,
    PRIMARY KEY (org_id, cluster_id)
);

CREATE TABLE IF NOT EXISTS kubernetes_break_log_snapshots (
    org_id      TEXT        NOT NULL,
    cluster_id  TEXT        NOT NULL,
    snapshot_id TEXT        NOT NULL,
    namespace   TEXT        NOT NULL,
    root_uid    TEXT        NOT NULL,
    captured_at TIMESTAMPTZ NOT NULL,
    -- Canonical JSON of one snapshot, log lines included.
    data        BYTEA       NOT NULL,
    PRIMARY KEY (org_id, cluster_id, snapshot_id)
);

-- Serves retention and reads of a cluster's snapshots by time.
CREATE INDEX IF NOT EXISTS kubernetes_break_log_snapshots_captured
    ON kubernetes_break_log_snapshots (org_id, cluster_id, captured_at);

CREATE TABLE IF NOT EXISTS kubernetes_break_log_records (
    org_id     TEXT        NOT NULL,
    cluster_id TEXT        NOT NULL,
    -- What the row holds: 1 coverage gap, 2 pod-history gap, 3 completed
    -- job, 4 break manifest, 5 observed pod.
    kind       SMALLINT    NOT NULL,
    record_key TEXT        NOT NULL,
    -- When the owner drops the row; NULL while it does not expire on its own.
    expires_at TIMESTAMPTZ,
    data       BYTEA       NOT NULL,
    PRIMARY KEY (org_id, cluster_id, kind, record_key)
) WITH (fillfactor = 80);
