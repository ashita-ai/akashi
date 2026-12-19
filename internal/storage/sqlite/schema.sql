-- SQLite schema for Akashi local-lite mode.
-- Mirrors the Postgres schema with SQLite-compatible types:
--   UUID   → TEXT
--   JSONB  → TEXT (JSON)
--   TEXT[] → TEXT (JSON array)
--   vector → BLOB
--   TIMESTAMPTZ → TEXT (RFC 3339)

CREATE TABLE IF NOT EXISTS organizations (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    slug       TEXT NOT NULL UNIQUE,
    plan       TEXT NOT NULL DEFAULT 'oss',
    created_at TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS agents (
    id           TEXT PRIMARY KEY,
    agent_id     TEXT NOT NULL,
    org_id       TEXT NOT NULL REFERENCES organizations(id),
    name         TEXT NOT NULL DEFAULT '',
    role         TEXT NOT NULL DEFAULT 'agent',
    api_key_hash TEXT,
    tags         TEXT NOT NULL DEFAULT '[]',    -- JSON array
    metadata     TEXT NOT NULL DEFAULT '{}',    -- JSON object
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at   TEXT NOT NULL DEFAULT (datetime('now')),
    last_seen    TEXT,
    UNIQUE(org_id, agent_id)
);

CREATE TABLE IF NOT EXISTS agent_runs (
    id            TEXT PRIMARY KEY,
    agent_id      TEXT NOT NULL,
    org_id        TEXT NOT NULL,
    trace_id      TEXT,
    parent_run_id TEXT REFERENCES agent_runs(id),
    status        TEXT NOT NULL DEFAULT 'running',
    started_at    TEXT NOT NULL,
    completed_at  TEXT,
    metadata      TEXT NOT NULL DEFAULT '{}',
    created_at    TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE IF NOT EXISTS decisions (
    id                 TEXT PRIMARY KEY,
    run_id             TEXT NOT NULL REFERENCES agent_runs(id),
    agent_id           TEXT NOT NULL,
    org_id             TEXT NOT NULL,
    decision_type      TEXT NOT NULL,
    outcome            TEXT NOT NULL,
    confidence         REAL NOT NULL,
    reasoning          TEXT,
    embedding          BLOB,
    outcome_embedding  BLOB,
    metadata           TEXT NOT NULL DEFAULT '{}',
    completeness_score REAL NOT NULL DEFAULT 0,
    outcome_score REAL,
    precedent_ref      TEXT,
    precedent_reason   TEXT,
    supersedes_id      TEXT,
    content_hash       TEXT,
    valid_from         TEXT NOT NULL DEFAULT (datetime('now')),
    valid_to           TEXT,
    transaction_time   TEXT NOT NULL DEFAULT (datetime('now')),
    created_at         TEXT NOT NULL DEFAULT (datetime('now')),
    session_id         TEXT,
    agent_context      TEXT,
    api_key_id         TEXT,
    tool               TEXT,
    model              TEXT,
    project            TEXT,
    empty_claims_version TEXT,
    claim_embeddings_failed_at TEXT,
    claim_embedding_attempts   INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_decisions_org_valid
    ON decisions(org_id, valid_to);
CREATE INDEX IF NOT EXISTS idx_decisions_agent
    ON decisions(org_id, agent_id, valid_from DESC);
CREATE INDEX IF NOT EXISTS idx_decisions_type
    ON decisions(org_id, decision_type);
-- Return same-scope live candidates in recency order without sorting the project.
CREATE INDEX IF NOT EXISTS idx_decisions_lite_time
    ON decisions(org_id, decision_type, project,
        replace(substr(valid_from,1,19),' ','T') || rtrim(rtrim(substr(valid_from,20),'Z0'),'.') DESC, id)
    WHERE valid_to IS NULL;
DROP INDEX IF EXISTS idx_decisions_lite_candidates;
CREATE INDEX IF NOT EXISTS idx_decisions_supersedes
    ON decisions(supersedes_id) WHERE supersedes_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_decisions_citations
    ON decisions(org_id, precedent_ref) WHERE precedent_ref IS NOT NULL;
DROP INDEX IF EXISTS idx_decisions_precedent_ref;
-- Match storage.SQLiteTime and the deterministic order used by project handoffs.
-- The leading pair also covers historical project lookups.
CREATE INDEX IF NOT EXISTS idx_decisions_project_time
    ON decisions(org_id, project,
        replace(substr(valid_from,1,19),' ','T') || rtrim(rtrim(substr(valid_from,20),'Z0'),'.') DESC, id)
    WHERE project IS NOT NULL;
DROP INDEX IF EXISTS idx_decisions_project;
-- Task names live in client attribution or the legacy top-level field.
CREATE INDEX IF NOT EXISTS idx_decisions_client_task
    ON decisions(org_id, json_extract(agent_context,'$.client.task'))
    WHERE valid_to IS NULL AND CASE WHEN json_valid(agent_context) THEN json_type(agent_context,'$.client.task')='text' END;
CREATE INDEX IF NOT EXISTS idx_decisions_flat_task
    ON decisions(org_id, json_extract(agent_context,'$.task'))
    WHERE valid_to IS NULL AND CASE WHEN json_valid(agent_context) THEN json_type(agent_context,'$.task')='text' END;

-- SQLite needs an exact unique parent key for the composite foreign key.
-- Two independent references would allow a binding to name another org's decision.
CREATE UNIQUE INDEX IF NOT EXISTS idx_decisions_org_id ON decisions(org_id, id);

CREATE TABLE IF NOT EXISTS decision_bindings (
    id            TEXT PRIMARY KEY NOT NULL,
    decision_id   TEXT NOT NULL,
    org_id        TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    parameter     TEXT NOT NULL CHECK (length(trim(parameter)) > 0),
    parameter_key TEXT NOT NULL CHECK (length(trim(parameter_key)) > 0),
    value         TEXT NOT NULL CHECK (length(trim(value)) > 0),
    value_key     TEXT NOT NULL CHECK (length(trim(value_key)) > 0),
    provenance    TEXT NOT NULL DEFAULT 'declared' CHECK (provenance IN ('declared', 'extracted')),
    created_at    TEXT NOT NULL DEFAULT (datetime('now')),
    UNIQUE(decision_id, parameter_key),
    FOREIGN KEY(org_id, decision_id) REFERENCES decisions(org_id, id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_decision_bindings_lookup
    ON decision_bindings(org_id, parameter_key, value_key);

CREATE TABLE IF NOT EXISTS decision_supersedes (
    superseding_id        TEXT NOT NULL REFERENCES decisions(id) ON DELETE CASCADE,
    superseded_id         TEXT NOT NULL REFERENCES decisions(id) ON DELETE CASCADE,
    org_id                TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    relationship          TEXT NOT NULL DEFAULT 'supersedes',
    is_primary            INTEGER NOT NULL DEFAULT 0,
    recorded_at           TEXT NOT NULL DEFAULT (datetime('now')),
    suggested_by          TEXT,
    suggested_confidence  REAL,
    suggested_reason      TEXT,
    PRIMARY KEY (superseding_id, superseded_id),
    CHECK (superseding_id <> superseded_id),
    CHECK (relationship IN ('supersedes', 'reconciles', 'suggested')),
    CHECK (
        (relationship = 'suggested' AND suggested_by IS NOT NULL)
        OR
        (relationship <> 'suggested' AND suggested_by IS NULL AND suggested_confidence IS NULL AND suggested_reason IS NULL)
    ),
    CHECK (relationship <> 'suggested' OR is_primary = 0)
);
CREATE INDEX IF NOT EXISTS idx_decision_supersedes_superseded
    ON decision_supersedes(org_id, superseded_id);
CREATE INDEX IF NOT EXISTS idx_decision_supersedes_superseding
    ON decision_supersedes(org_id, superseding_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_decision_supersedes_primary
    ON decision_supersedes(superseding_id)
    WHERE is_primary = 1;
CREATE INDEX IF NOT EXISTS idx_decision_supersedes_suggested
    ON decision_supersedes(org_id, superseding_id, recorded_at DESC)
    WHERE relationship = 'suggested';
CREATE INDEX IF NOT EXISTS idx_decision_supersedes_suggested_recorded_at
    ON decision_supersedes(recorded_at)
    WHERE relationship = 'suggested';
-- The retire-suggestion DELETE inside these triggers mirrors PG migration 106:
-- when an agent confirms a supersedes_id link, drop any latent suggestion
-- from the same agent that proposed the same predecessor. Without this the
-- 'suggested' row would survive alongside the new confirmed one and keep
-- showing up in akashi_check responses indefinitely.
CREATE TRIGGER IF NOT EXISTS trg_decisions_sync_supersedes_insert
AFTER INSERT ON decisions
WHEN NEW.supersedes_id IS NOT NULL
BEGIN
    UPDATE decision_supersedes
    SET is_primary = 0
    WHERE superseding_id = NEW.id
      AND org_id = NEW.org_id
      AND superseded_id <> NEW.supersedes_id
      AND is_primary = 1;

    INSERT INTO decision_supersedes (superseding_id, superseded_id, org_id, relationship, is_primary)
    VALUES (NEW.id, NEW.supersedes_id, NEW.org_id, 'supersedes', 1)
    ON CONFLICT (superseding_id, superseded_id) DO UPDATE
    SET is_primary = 1;

    DELETE FROM decision_supersedes
    WHERE relationship = 'suggested'
      AND org_id = NEW.org_id
      AND superseded_id = NEW.supersedes_id
      AND superseding_id IN (
          SELECT id FROM decisions
          WHERE org_id = NEW.org_id
            AND agent_id = NEW.agent_id
      );
END;

CREATE TRIGGER IF NOT EXISTS trg_decisions_sync_supersedes_update
AFTER UPDATE OF supersedes_id ON decisions
WHEN NEW.supersedes_id IS NOT NULL
BEGIN
    UPDATE decision_supersedes
    SET is_primary = 0
    WHERE superseding_id = NEW.id
      AND org_id = NEW.org_id
      AND superseded_id <> NEW.supersedes_id
      AND is_primary = 1;

    INSERT INTO decision_supersedes (superseding_id, superseded_id, org_id, relationship, is_primary)
    VALUES (NEW.id, NEW.supersedes_id, NEW.org_id, 'supersedes', 1)
    ON CONFLICT (superseding_id, superseded_id) DO UPDATE
    SET is_primary = 1;

    DELETE FROM decision_supersedes
    WHERE relationship = 'suggested'
      AND org_id = NEW.org_id
      AND superseded_id = NEW.supersedes_id
      AND superseding_id IN (
          SELECT id FROM decisions
          WHERE org_id = NEW.org_id
            AND agent_id = NEW.agent_id
      );
END;

CREATE TRIGGER IF NOT EXISTS trg_decisions_sync_supersedes_clear
AFTER UPDATE OF supersedes_id ON decisions
WHEN NEW.supersedes_id IS NULL
BEGIN
    UPDATE decision_supersedes
    SET is_primary = 0
    WHERE superseding_id = NEW.id
      AND org_id = NEW.org_id
      AND is_primary = 1;
END;

-- FTS5 virtual table for full-text search over decisions.
CREATE VIRTUAL TABLE IF NOT EXISTS decisions_fts USING fts5(
    outcome,
    reasoning,
    decision_type,
    content='decisions',
    content_rowid='rowid'
);

-- Triggers to keep FTS index in sync with the decisions table.
CREATE TRIGGER IF NOT EXISTS decisions_fts_insert AFTER INSERT ON decisions BEGIN
    INSERT INTO decisions_fts(rowid, outcome, reasoning, decision_type)
    VALUES (new.rowid, new.outcome, COALESCE(new.reasoning, ''), new.decision_type);
END;

CREATE TRIGGER IF NOT EXISTS decisions_fts_delete BEFORE DELETE ON decisions BEGIN
    INSERT INTO decisions_fts(decisions_fts, rowid, outcome, reasoning, decision_type)
    VALUES ('delete', old.rowid, old.outcome, COALESCE(old.reasoning, ''), old.decision_type);
END;

CREATE TRIGGER IF NOT EXISTS decisions_fts_update AFTER UPDATE ON decisions BEGIN
    INSERT INTO decisions_fts(decisions_fts, rowid, outcome, reasoning, decision_type)
    VALUES ('delete', old.rowid, old.outcome, COALESCE(old.reasoning, ''), old.decision_type);
    INSERT INTO decisions_fts(rowid, outcome, reasoning, decision_type)
    VALUES (new.rowid, new.outcome, COALESCE(new.reasoning, ''), new.decision_type);
END;

CREATE TABLE IF NOT EXISTS alternatives (
    id               TEXT PRIMARY KEY,
    decision_id      TEXT NOT NULL REFERENCES decisions(id),
    label            TEXT NOT NULL,
    rejection_reason TEXT,
    metadata         TEXT NOT NULL DEFAULT '{}',
    created_at       TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_alternatives_decision ON alternatives(decision_id);

CREATE TABLE IF NOT EXISTS evidence (
    id              TEXT PRIMARY KEY,
    decision_id     TEXT NOT NULL REFERENCES decisions(id),
    org_id          TEXT NOT NULL,
    source_type     TEXT NOT NULL,
    source_uri      TEXT,
    content         TEXT NOT NULL,
    relevance_score REAL,
    embedding       BLOB,
    metadata        TEXT NOT NULL DEFAULT '{}',
    created_at      TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_evidence_decision ON evidence(decision_id);
CREATE INDEX IF NOT EXISTS idx_evidence_document
    ON evidence(org_id, source_uri, decision_id) WHERE source_type = 'document';

CREATE TABLE IF NOT EXISTS scored_conflicts (
    id                     TEXT PRIMARY KEY,
    conflict_kind          TEXT NOT NULL DEFAULT 'cross_agent',
    decision_a_id          TEXT NOT NULL,
    decision_b_id          TEXT NOT NULL,
    org_id                 TEXT NOT NULL,
    agent_a                TEXT NOT NULL,
    agent_b                TEXT NOT NULL,
    decision_type_a        TEXT NOT NULL DEFAULT '',
    decision_type_b        TEXT NOT NULL DEFAULT '',
    outcome_a              TEXT NOT NULL DEFAULT '',
    outcome_b              TEXT NOT NULL DEFAULT '',
    topic_similarity       REAL,
    outcome_divergence     REAL,
    significance           REAL,
    scoring_method         TEXT NOT NULL DEFAULT '',
    explanation            TEXT,
    detected_at            TEXT NOT NULL DEFAULT (datetime('now')),
    category               TEXT,
    severity               TEXT,
    status                 TEXT NOT NULL DEFAULT 'open',
    resolved_by            TEXT,
    resolved_at            TEXT,
    resolution_note        TEXT,
    relationship           TEXT,
    confidence_weight      REAL,
    temporal_decay         REAL,
    resolution_decision_id TEXT,
    winning_decision_id    TEXT,
    group_id               TEXT,
    project_a              TEXT,
    project_b              TEXT,
    UNIQUE(decision_a_id, decision_b_id)
);
CREATE INDEX IF NOT EXISTS idx_conflicts_org ON scored_conflicts(org_id, status);
-- Group pages join by tenant and group. Decision checks probe each
-- side separately, including decisions that only ever appear on side B.
CREATE INDEX IF NOT EXISTS idx_conflicts_group ON scored_conflicts(group_id, org_id);
CREATE INDEX IF NOT EXISTS idx_conflicts_a ON scored_conflicts(decision_a_id, org_id, status);
CREATE INDEX IF NOT EXISTS idx_conflicts_b ON scored_conflicts(decision_b_id, org_id, status);

CREATE TABLE IF NOT EXISTS conflict_groups (
    id                TEXT PRIMARY KEY,
    org_id            TEXT NOT NULL,
    agent_a           TEXT NOT NULL,
    agent_b           TEXT NOT NULL,
    conflict_kind     TEXT NOT NULL DEFAULT 'cross_agent',
    decision_type     TEXT NOT NULL DEFAULT '',
    group_topic       TEXT,
    first_detected_at TEXT NOT NULL DEFAULT (datetime('now')),
    last_detected_at  TEXT NOT NULL DEFAULT (datetime('now')),
    scope_key         TEXT NOT NULL DEFAULT '',
    UNIQUE(org_id, agent_a, agent_b, conflict_kind, decision_type, scope_key)
);

CREATE TABLE IF NOT EXISTS decision_assessments (
    id                TEXT PRIMARY KEY,
    decision_id       TEXT NOT NULL,
    org_id            TEXT NOT NULL,
    assessor_agent_id TEXT NOT NULL,
    outcome           TEXT NOT NULL,
    notes             TEXT,
    source            TEXT NOT NULL DEFAULT 'manual',
    created_at        TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_assessments_decision ON decision_assessments(decision_id, org_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_assessments_auto_unique
    ON decision_assessments(decision_id, org_id, source)
    WHERE source != 'manual';

CREATE TABLE IF NOT EXISTS decision_claims (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    decision_id TEXT NOT NULL,
    org_id      TEXT NOT NULL,
    claim_idx   INTEGER NOT NULL,
    claim_text  TEXT NOT NULL,
    category    TEXT,
    embedding   BLOB
);
CREATE INDEX IF NOT EXISTS idx_claims_decision ON decision_claims(decision_id, org_id);

CREATE TABLE IF NOT EXISTS idempotency_keys (
    org_id          TEXT NOT NULL,
    agent_id        TEXT NOT NULL,
    endpoint        TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    request_hash    TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'in_progress',
    status_code     INTEGER,
    response_data   TEXT,
    created_at      TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at      TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (org_id, agent_id, endpoint, idempotency_key)
);

CREATE TABLE IF NOT EXISTS access_grants (
    id            TEXT PRIMARY KEY,
    org_id        TEXT NOT NULL,
    grantor_id    TEXT NOT NULL,
    grantee_id    TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    resource_id   TEXT,
    permission    TEXT NOT NULL,
    granted_at    TEXT NOT NULL DEFAULT (datetime('now')),
    expires_at    TEXT
);

CREATE TABLE IF NOT EXISTS api_keys (
    id           TEXT PRIMARY KEY,
    prefix       TEXT NOT NULL,
    key_hash     TEXT NOT NULL,
    agent_id     TEXT NOT NULL,
    org_id       TEXT NOT NULL,
    label        TEXT NOT NULL DEFAULT '',
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    last_used_at TEXT,
    expires_at   TEXT,
    revoked_at   TEXT
);

CREATE TABLE IF NOT EXISTS conflict_labels (
    scored_conflict_id TEXT PRIMARY KEY REFERENCES scored_conflicts(id),
    org_id             TEXT NOT NULL,
    label              TEXT NOT NULL,
    labeled_by         TEXT NOT NULL,
    labeled_at         TEXT NOT NULL DEFAULT (datetime('now')),
    notes              TEXT
);

CREATE TABLE IF NOT EXISTS conflict_resolutions (
    id                  TEXT PRIMARY KEY,
    conflict_id         TEXT NOT NULL REFERENCES scored_conflicts(id),
    org_id              TEXT NOT NULL,
    resolved_by         TEXT NOT NULL,
    resolved_at         TEXT NOT NULL,
    resolution_note     TEXT,
    winning_decision_id TEXT,
    archived_at         TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_conflict_resolutions_conflict ON conflict_resolutions(conflict_id);
CREATE INDEX IF NOT EXISTS idx_conflict_resolutions_org ON conflict_resolutions(org_id);

CREATE TABLE IF NOT EXISTS mutation_audit_log (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id     TEXT,
    org_id         TEXT NOT NULL,
    actor_agent_id TEXT,
    actor_role     TEXT,
    http_method    TEXT,
    endpoint       TEXT,
    operation      TEXT,
    resource_type  TEXT,
    resource_id    TEXT,
    before_data    TEXT,
    after_data     TEXT,
    metadata       TEXT,
    created_at     TEXT NOT NULL DEFAULT (datetime('now'))
);
