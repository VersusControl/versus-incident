-- Each cluster's Kubernetes inventory: one head per cluster and one row per
-- object or section. A publish writes only the rows that changed, marks
-- removed rows (data IS NULL) and moves the head's seq forward in one
-- transaction, so readers see one whole generation.
CREATE TABLE IF NOT EXISTS kubernetes_inventory_heads (
    org_id         TEXT        NOT NULL,
    cluster_id     TEXT        NOT NULL,
    -- Publish counter, one more on each publish.
    seq            BIGINT      NOT NULL,
    -- The generation's identifier.
    revision       TEXT        NOT NULL,
    -- Removed rows at or below this seq are gone; a reader older than it
    -- reads every row again.
    purged_seq     BIGINT      NOT NULL DEFAULT 0,
    -- Where the head stood at the last purge, and when: the next purge
    -- removes the rows removed at or before purge_mark_seq.
    purge_mark_seq BIGINT      NOT NULL DEFAULT 0,
    purge_mark_at  TIMESTAMPTZ NOT NULL,
    published_at   TIMESTAMPTZ NOT NULL,
    -- Small JSON: the fields that are not stored as rows.
    header         BYTEA       NOT NULL,
    PRIMARY KEY (org_id, cluster_id)
);

CREATE TABLE IF NOT EXISTS kubernetes_inventory_objects (
    org_id     TEXT     NOT NULL,
    cluster_id TEXT     NOT NULL,
    -- What the row holds: a cluster-wide record, a namespace record, an
    -- additional resource or a section.
    part       SMALLINT NOT NULL,
    scope      TEXT     NOT NULL,
    object_key TEXT     NOT NULL,
    -- The publish that last wrote this row.
    seq        BIGINT   NOT NULL,
    -- Canonical JSON; NULL marks a row removed at seq.
    data       BYTEA,
    PRIMARY KEY (org_id, cluster_id, part, scope, object_key)
) WITH (fillfactor = 80);

-- Serves the read of rows changed since a seq and the purge of removed rows.
CREATE INDEX IF NOT EXISTS kubernetes_inventory_objects_seq
    ON kubernetes_inventory_objects (org_id, cluster_id, seq);
