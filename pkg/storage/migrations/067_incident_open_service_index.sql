-- versus:nontransactional
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_incidents_open_org_service ON vs_incidents (org_id, service) WHERE resolved = false;
