-- Run with psql -X -v org_id=... -f scripts/scoring-retries.sql
-- Read-only by default. Replay requires all four key fields and replay=on.
\set ON_ERROR_STOP on
\if :{?replay}
\else
  \set replay off
\endif

BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '30s';
\if :replay
  UPDATE conflict_scoring_pairs AS p
     SET status = 'retry', attempts = 0, last_error = NULL,
         next_attempt_at = now(), updated_at = now()
   WHERE p.org_id = :'org_id'::uuid
     AND p.decision_a_id = :'decision_a_id'::uuid
     AND p.decision_b_id = :'decision_b_id'::uuid
     AND p.scorer_version = :'scorer_version'
     AND p.status = 'exhausted'
     AND EXISTS (SELECT 1 FROM decisions d
                 WHERE d.id = p.decision_a_id AND d.org_id = p.org_id AND d.valid_to IS NULL)
     AND EXISTS (SELECT 1 FROM decisions d
                 WHERE d.id = p.decision_b_id AND d.org_id = p.org_id AND d.valid_to IS NULL)
  RETURNING decision_a_id, decision_b_id, scorer_version, status, next_attempt_at;
\else
  SELECT decision_a_id, decision_b_id, scorer_version, status, attempts,
         last_error, next_attempt_at, updated_at
    FROM conflict_scoring_pairs
   WHERE org_id = :'org_id'::uuid AND status <> 'complete'
   ORDER BY (status = 'exhausted') DESC, updated_at, decision_a_id, decision_b_id;
\endif
COMMIT;
