-- Claims on AWS read units, shared by the replicas of one deployment on one
-- database. A replica reads a unit only while it holds the unit's claim,
-- and the claim lapses at lease_until, so a replica that stops mid-read
-- leaves the unit to the next one. read_at is when the unit's last whole
-- read started, and is what decides when the unit is next due; state is
-- what that read measured (its calls, its health spell), so every replica
-- plans the account's day from the same figures. A read that does not
-- commit is not the unit's read. Every failure of the unit is kept here,
-- not in a replica: fail_streak counts the failed whole attempts in a row,
-- by any replica, failed_by is the replica whose attempt failed last and
-- failed_at when, and retry_at is when the backoff for the streak ends.
-- Only a committed whole read clears them. changed_at is when a change was
-- noticed that the failed read did not commit, so every replica reads the
-- unit until a whole read that started after it commits. A renewal names
-- the units of the read it keeps by primary key. Every time is on the
-- database clock. Schema only.
CREATE TABLE IF NOT EXISTS aws_unit_claims (
    org_id      TEXT COLLATE "C" NOT NULL,
    account     TEXT COLLATE "C" NOT NULL,
    region      TEXT COLLATE "C" NOT NULL,
    service     TEXT COLLATE "C" NOT NULL,
    holder      TEXT             NOT NULL DEFAULT '',
    claimed_at  TIMESTAMPTZ,
    lease_until TIMESTAMPTZ,
    read_at     TIMESTAMPTZ,
    state       JSONB,
    released_at TIMESTAMPTZ,
    retry_at    TIMESTAMPTZ,
    failed_by   TEXT             NOT NULL DEFAULT '',
    fail_streak INTEGER          NOT NULL DEFAULT 0,
    failed_at   TIMESTAMPTZ,
    changed_at  TIMESTAMPTZ,
    PRIMARY KEY (org_id, account, region, service)
);

-- Each replica's health on an account, which decides who may claim. A
-- replica writes seen_at on every scheduler tick, from a heartbeat that
-- runs beside its reads however long they take; a holder whose seen_at is
-- recent is running. pass_at is when its latest pass of the account
-- started, so its failed attempts count once per pass. ok_at is its last
-- committed whole read of the account's units and failed_at its last
-- failed attempt, or the start of its last recovery probe. fail_run counts
-- its passes in a row whose attempts failed with none committing: from two
-- it is sick, and claims nothing while a running replica that is not sick
-- exists but one probe now and then. Rows not seen for an hour are
-- deleted, and so are an account's rows when it or one of its Regions is
-- purged. Schema only.
CREATE TABLE IF NOT EXISTS aws_claim_holders (
    org_id    TEXT COLLATE "C" NOT NULL,
    account   TEXT COLLATE "C" NOT NULL,
    holder    TEXT COLLATE "C" NOT NULL,
    seen_at   TIMESTAMPTZ      NOT NULL,
    pass_at   TIMESTAMPTZ      NOT NULL,
    ok_at     TIMESTAMPTZ,
    failed_at TIMESTAMPTZ,
    fail_run  INTEGER          NOT NULL DEFAULT 0,
    PRIMARY KEY (org_id, account, holder)
);

CREATE INDEX IF NOT EXISTS aws_claim_holders_seen ON aws_claim_holders (org_id, seen_at);

-- How each account Region's change polls read a Region whose write rate is
-- more than its share of the daily call target can read, as the latest
-- poll left it, shared by every replica and kept across restarts:
-- read_every_ms is the widened poll interval (0 on the normal cadence),
-- read_run the polls in a row that filled their page budget (above 0) or
-- used at most half of it (below 0). Schema only.
ALTER TABLE aws_change_pairs ADD COLUMN IF NOT EXISTS read_every_ms BIGINT NOT NULL DEFAULT 0;
ALTER TABLE aws_change_pairs ADD COLUMN IF NOT EXISTS read_run INTEGER NOT NULL DEFAULT 0;
