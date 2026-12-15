-- 113: Durable, versioned work ledger for paid conflict pair validation.
-- Keep the input direction for replay while deduplicating both orientations.
-- A lease is a crash-recovery deadline. No connection is held during inference.
-- Purging either decision removes its ledger entries. No prompt, model response
-- or raw provider error is copied here.
CREATE TABLE conflict_scoring_pairs (
    org_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    decision_a_id UUID NOT NULL REFERENCES decisions(id) ON DELETE CASCADE,
    decision_b_id UUID NOT NULL REFERENCES decisions(id) ON DELETE CASCADE,
    source_is_a BOOLEAN NOT NULL,
    scorer_version TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('running', 'retry', 'complete', 'exhausted')),
    attempts INTEGER NOT NULL CHECK (attempts >= 0),
    lease_id UUID,
    next_attempt_at TIMESTAMPTZ,
    last_error TEXT,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, decision_a_id, decision_b_id, scorer_version),
    CHECK (decision_a_id < decision_b_id),
    CHECK ((status = 'running') = (lease_id IS NOT NULL)),
    CHECK ((status IN ('running', 'retry')) = (next_attempt_at IS NOT NULL))
);

CREATE INDEX conflict_scoring_pairs_due
    ON conflict_scoring_pairs (scorer_version, next_attempt_at)
    WHERE status IN ('running', 'retry');
CREATE INDEX conflict_scoring_pairs_exhausted
    ON conflict_scoring_pairs (org_id, updated_at)
    WHERE status = 'exhausted';
CREATE INDEX conflict_scoring_pairs_a ON conflict_scoring_pairs (decision_a_id);
CREATE INDEX conflict_scoring_pairs_b ON conflict_scoring_pairs (decision_b_id);
