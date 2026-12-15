-- 116: Remove copies of erased decisions from conflict evidence.
-- The pair's unique index already covers lookups from side A.
CREATE INDEX scored_conflicts_by_b ON scored_conflicts (org_id, decision_b_id);

-- The generated topic cache has no provenance. A pair can move to another
-- group during rescoring, so checking only current membership misses copies.
-- Derive topics from the visible representative on read instead. Keep the
-- nullable column for compatibility with older queries.
UPDATE conflict_groups cg SET group_topic = NULL
FROM organizations o WHERE o.id = cg.org_id AND cg.group_topic IS NOT NULL;

-- Install before the backfill, in the same transaction. The row locks taken
-- by scoring and erasure serialize writes to the same underlying decisions.
CREATE FUNCTION scrub_conflict_evidence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE scored_conflicts sc
    SET outcome_a = CASE WHEN sc.decision_a_id = NEW.decision_id THEN '[erased]' ELSE sc.outcome_a END,
        outcome_b = CASE WHEN sc.decision_b_id = NEW.decision_id THEN '[erased]' ELSE sc.outcome_b END,
        claim_text_a = CASE WHEN sc.decision_a_id <> NEW.decision_id THEN sc.claim_text_a END,
        claim_text_b = CASE WHEN sc.decision_b_id <> NEW.decision_id THEN sc.claim_text_b END,
        disputed_question = NULL, explanation = NULL
    WHERE sc.org_id = NEW.org_id
      AND (sc.decision_a_id = NEW.decision_id OR sc.decision_b_id = NEW.decision_id);

    UPDATE decision_supersedes s SET suggested_reason = NULL
    WHERE s.org_id = NEW.org_id AND s.relationship = 'suggested'
      AND (s.superseding_id = NEW.decision_id OR s.superseded_id = NEW.decision_id);
    RETURN NEW;
END;
$$;
CREATE TRIGGER erase_conflict_evidence
    AFTER INSERT ON decision_erasures
    FOR EACH ROW EXECUTE FUNCTION scrub_conflict_evidence();

-- Separate passes handle pairs with tombstones on both sides.
UPDATE scored_conflicts sc
SET outcome_a = '[erased]', claim_text_a = NULL, disputed_question = NULL, explanation = NULL
FROM decision_erasures e WHERE e.org_id = sc.org_id AND e.decision_id = sc.decision_a_id;

UPDATE scored_conflicts sc
SET outcome_b = '[erased]', claim_text_b = NULL, disputed_question = NULL, explanation = NULL
FROM decision_erasures e WHERE e.org_id = sc.org_id AND e.decision_id = sc.decision_b_id;

UPDATE decision_supersedes s SET suggested_reason = NULL
FROM decision_erasures e
WHERE e.org_id = s.org_id AND s.relationship = 'suggested'
  AND e.decision_id IN (s.superseding_id, s.superseded_id);
