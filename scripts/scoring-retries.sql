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
  \if :{?target_version}
  -- The operator has retired the source worker. Preserve its failure history.
  INSERT INTO conflict_scoring_pairs
         (org_id, decision_a_id, decision_b_id, source_is_a, scorer_version,
          status, attempts, next_attempt_at)
  SELECT p.org_id, p.decision_a_id, p.decision_b_id, p.source_is_a,
         :'target_version', 'retry', 0, now()
    FROM conflict_scoring_pairs p
    JOIN decisions a ON a.org_id = p.org_id AND a.id = p.decision_a_id
    JOIN decisions b ON b.org_id = p.org_id AND b.id = p.decision_b_id
   WHERE p.org_id = :'org_id'::uuid
     AND p.decision_a_id = :'decision_a_id'::uuid
     AND p.decision_b_id = :'decision_b_id'::uuid
     AND p.scorer_version = :'scorer_version'
     AND p.status IN ('exhausted', 'retry')
     AND p.attempts > 0
     AND :'target_version' ~ '^v1-[0-9a-f]{32}$'
     AND :'target_version' <> p.scorer_version
     AND a.valid_to IS NULL AND b.valid_to IS NULL
     AND NOT EXISTS (SELECT 1 FROM decision_erasures e
                     WHERE e.org_id = p.org_id AND e.decision_id IN (a.id, b.id))
  ON CONFLICT DO NOTHING
  RETURNING decision_a_id, decision_b_id, scorer_version, status, next_attempt_at;
  \else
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
  \endif
\else
  SELECT decision_a_id, decision_b_id, scorer_version, status, attempts,
         last_error, next_attempt_at, updated_at
    FROM conflict_scoring_pairs
   WHERE org_id = :'org_id'::uuid AND status <> 'complete'
   ORDER BY (status = 'exhausted') DESC, updated_at, decision_a_id, decision_b_id;
\endif
COMMIT;
