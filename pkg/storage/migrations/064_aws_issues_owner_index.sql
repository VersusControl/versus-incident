-- One resource's issues: the issue list filtered by owner. Schema only.
CREATE INDEX IF NOT EXISTS aws_issues_owner
    ON aws_issues (org_id, owner);
