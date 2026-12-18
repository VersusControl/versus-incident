-- poll_every_ms is the interval the collector polls the account Region's
-- change feed at, as its latest poll recorded it (a quiet Region's polls
-- come less often than the normal cadence); 0 when not recorded. The change
-- list reads it to know how old the pair's coverage gets on its own
-- cadence. Schema only.
ALTER TABLE aws_change_pairs ADD COLUMN IF NOT EXISTS poll_every_ms BIGINT NOT NULL DEFAULT 0;
