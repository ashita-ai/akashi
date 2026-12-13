-- 112: Add provenance column to decision_bindings and allow scoring_method = 'binding_extracted_v1'.
--
-- Supports issue #772: LLM-extracted parameter bindings alongside agent-declared
-- bindings. Tracking provenance lets declared bindings take precedence over
-- extracted ones and lets conflict scoring distinguish exact declared joins
-- ('binding_v1') from conflicts involving extracted bindings
-- ('binding_extracted_v1') so judge/extractor precision stays separable.

ALTER TABLE decision_bindings
    ADD COLUMN IF NOT EXISTS provenance TEXT NOT NULL DEFAULT 'declared'
    CHECK (provenance IN ('declared', 'extracted'));

ALTER TABLE scored_conflicts DROP CONSTRAINT IF EXISTS scored_conflicts_scoring_method_check;
ALTER TABLE scored_conflicts ADD CONSTRAINT scored_conflicts_scoring_method_check
    CHECK (scoring_method = ANY (ARRAY['embedding', 'text', 'claim', 'llm', 'llm_v2', 'external', 'binding_v1', 'binding_extracted_v1']));
