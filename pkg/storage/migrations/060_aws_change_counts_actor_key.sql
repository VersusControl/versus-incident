-- Change feed counts per email-named caller. A masked ARN stands for every
-- email-named user, so a failure count also keys on the caller's keyed
-- hash; it is '' for every other principal. Schema only: existing rows
-- keep ''.
ALTER TABLE aws_change_counts ADD COLUMN IF NOT EXISTS actor_key TEXT COLLATE "C" NOT NULL DEFAULT '';
ALTER TABLE aws_change_counts DROP CONSTRAINT IF EXISTS aws_change_counts_pkey;
ALTER TABLE aws_change_counts ADD CONSTRAINT aws_change_counts_pkey
    PRIMARY KEY (org_id, account, region, kind, event_name, actor, actor_key, session_class, error_code, minute);
