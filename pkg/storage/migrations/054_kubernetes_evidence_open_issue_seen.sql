-- versus:nontransactional
CREATE INDEX CONCURRENTLY IF NOT EXISTS kubernetes_evidence_open_issue_seen ON kubernetes_evidence_issues(scope_key,last_seen,occurrence_id COLLATE "C") WHERE closed_at IS NULL AND NOT observation_only;
DROP INDEX CONCURRENTLY IF EXISTS kubernetes_evidence_open_issue;
