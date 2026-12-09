-- AWS issues waiting for confirmation. Schema only.
--
-- A rule whose findings come and go on their own (a target group during a
-- deploy, an ECS rollout) opens an issue only when two evaluations at least
-- a few minutes apart both find it. The first sighting is kept here until
-- the second one opens the issue, or a complete read no longer finds it.
-- A row here is never shown, counted or alerted. It survives a restart and
-- every replica reads the same rows.
--
-- issue_id is the ID the issue will have. first_read marks a sighting made
-- in the rule's first assessment of that place, so the issue opens as
-- "existed when first read".

CREATE TABLE IF NOT EXISTS aws_issue_pending (
    org_id     TEXT COLLATE "C" NOT NULL,
    issue_id   TEXT COLLATE "C" NOT NULL,
    account_id TEXT COLLATE "C" NOT NULL,
    rule       TEXT COLLATE "C" NOT NULL,
    region     TEXT COLLATE "C" NOT NULL DEFAULT '',
    first_at   TIMESTAMPTZ      NOT NULL,
    first_read BOOLEAN          NOT NULL DEFAULT FALSE,
    PRIMARY KEY (org_id, issue_id)
);

-- One account's marks, read by each evaluation.
CREATE INDEX IF NOT EXISTS aws_issue_pending_account
    ON aws_issue_pending (org_id, account_id);
