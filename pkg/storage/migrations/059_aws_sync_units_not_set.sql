-- How many settings a unit's last committed read found not set (no bucket
-- policy, no tag set, no public access block). Schema only.
--
-- NULL means the count is not known (a unit not committed since the column
-- was added); 0 is a read that found every setting it asked about set.
ALTER TABLE aws_sync_units ADD COLUMN IF NOT EXISTS not_set INTEGER;
