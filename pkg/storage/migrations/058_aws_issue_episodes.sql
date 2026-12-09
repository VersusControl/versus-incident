-- First-read episodes of the AWS issues. Schema only.
--
-- An episode is one first read of an account whose findings go out in one
-- summary instead of paging: the account's initial collection, or a later
-- first read (a permission granted, a Region or a rule added). Each new
-- baseline records the episode it was taken in. An opening pages unless
-- its baseline's episode is still waiting for its summary, so the decision
-- never depends on comparing times.
--
-- Rows are keyed by account and start time and read across the
-- deployment's read scope, so an episode begun under the default
-- organization is the same episode after a licence. summary_sent_at is set
-- once the episode's summary has gone out (or it closed with nothing to
-- send); a licensed deployment records it under its own organization. A
-- baseline with no episode was taken before episodes existed and counts as
-- sent.

CREATE TABLE IF NOT EXISTS aws_issue_episodes (
    org_id          TEXT COLLATE "C" NOT NULL,
    account_id      TEXT COLLATE "C" NOT NULL,
    started_at      TIMESTAMPTZ      NOT NULL,
    kind            TEXT COLLATE "C" NOT NULL,
    summary_sent_at TIMESTAMPTZ,
    PRIMARY KEY (org_id, account_id, started_at)
);

ALTER TABLE aws_issue_baselines ADD COLUMN IF NOT EXISTS episode_started_at TIMESTAMPTZ;
