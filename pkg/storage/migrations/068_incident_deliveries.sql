-- What is still to be done for a stored incident: the channels it was not sent
-- to yet and the on-call page that waits for an acknowledgement. A row is
-- removed when nothing is left. Incidents of versions without this table have
-- no row, so nobody takes them over.
CREATE TABLE IF NOT EXISTS vs_incident_deliveries (
    id          TEXT        PRIMARY KEY,
    -- An incident has a second row when it is sent again before the first is done.
    incident_id TEXT        NOT NULL,
    org_id      TEXT        NOT NULL,
    -- Where the alert came from. Sources take turns.
    share       TEXT        NOT NULL DEFAULT '',
    -- sending and paging belong to owner. In waiting nobody has the row until
    -- the page is due.
    step        TEXT        NOT NULL CHECK (step IN ('sending', 'waiting', 'paging')),
    -- The process that works on it, until expires_at; empty when nobody does.
    owner       TEXT        NOT NULL,
    -- The process that stored it, until another one had it. Only then may it
    -- remove the incident of an alert it refused.
    stored_by   TEXT        NOT NULL DEFAULT '',
    -- From then on any process may take it. Its owner moves this every few
    -- seconds, so no index has it.
    expires_at  TIMESTAMPTZ NOT NULL,
    -- expires_at as it was when the row changed hands. It is never after
    -- expires_at, and the indexes find rows that may be taken by it.
    free_at     TIMESTAMPTZ NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- When on-call is to be paged; NULL when no page is left.
    page_at     TIMESTAMPTZ,
    -- Whether a channel that can be reached still has to get the alert. Only
    -- these count for the limit of waiting alerts.
    queued      BOOLEAN     NOT NULL DEFAULT FALSE,
    -- How often a process was gone while it was sending the alert. A send that
    -- may be such a one is counted before it starts and taken off after it.
    crashes     INTEGER     NOT NULL DEFAULT 0,
    -- Counts the changes of state. A write that arrives after a later one is
    -- refused.
    version     BIGINT      NOT NULL DEFAULT 0,
    state       JSONB       NOT NULL
) WITH (
    -- Room on each page for the next version of its rows.
    fillfactor = 50,
    -- The table is empty most of the time. A plan made for one that is nearly
    -- empty reads all of it, and stays in use while a flood fills it. So it is
    -- looked at only once it has many pages, and keeps them.
    vacuum_truncate = false,
    autovacuum_vacuum_threshold = 5000,
    autovacuum_analyze_threshold = 5000
);
-- The next due pages, sends and handed over rows of a source are each at the
-- start of a range here, however many rows wait.
CREATE INDEX IF NOT EXISTS idx_incident_deliveries_pages ON vs_incident_deliveries (share, page_at) WHERE page_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_incident_deliveries_sends ON vs_incident_deliveries (share, free_at) WHERE step = 'sending';
CREATE INDEX IF NOT EXISTS idx_incident_deliveries_handed_over ON vs_incident_deliveries (free_at) WHERE owner = '' AND step <> 'waiting';
CREATE INDEX IF NOT EXISTS idx_incident_deliveries_queued ON vs_incident_deliveries (share, owner) WHERE queued;
-- An incident waits for one page at most.
CREATE UNIQUE INDEX IF NOT EXISTS idx_incident_deliveries_one_page ON vs_incident_deliveries (incident_id) WHERE page_at IS NOT NULL;

-- What an incident says of channels that got the alert in a simpler form.
ALTER TABLE vs_incidents ADD COLUMN IF NOT EXISTS notify_notes JSONB;

-- When a process last looked for deliveries, in one row. What fell due before
-- late_before was not taken for too long because no process ran.
CREATE TABLE IF NOT EXISTS vs_incident_delivery_watch (
    only_row    BOOLEAN     PRIMARY KEY DEFAULT TRUE CHECK (only_row),
    seen_at     TIMESTAMPTZ NOT NULL,
    late_before TIMESTAMPTZ
);
