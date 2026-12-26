-- What the incident lists show of an alert's severity, kept beside the row so
-- a list never reads the alert's content. NULL means the row was last saved
-- before these columns existed.
ALTER TABLE vs_incidents ADD COLUMN IF NOT EXISTS severity TEXT;
ALTER TABLE vs_incidents ADD COLUMN IF NOT EXISTS verdict  TEXT;
