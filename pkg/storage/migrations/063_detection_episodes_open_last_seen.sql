-- versus:nontransactional
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_detection_episodes_open_last_seen ON vs_detection_episodes (org_id, last_seen DESC) WHERE closed_at IS NULL;
