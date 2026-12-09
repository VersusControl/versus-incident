-- Change feed counts by caller: the probing rule reads one caller's
-- denied counts over a day, so the counts are indexed by caller and
-- minute within an account. Schema only.
CREATE INDEX IF NOT EXISTS aws_change_counts_caller
    ON aws_change_counts (org_id, account, actor, actor_key, minute);
