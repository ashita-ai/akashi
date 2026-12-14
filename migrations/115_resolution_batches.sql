-- 115: Reviewed conflict resolutions. Keep IDs and versions, never decision text.
CREATE TABLE resolution_batches (
    id uuid PRIMARY KEY,
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    actor text NOT NULL,
    conflict_id uuid NOT NULL,
    mode text NOT NULL CHECK (mode IN ('single','cascade','replace','synthesis','dismiss')),
    synthesis_id uuid,
    retired_ids uuid[] NOT NULL DEFAULT '{}',
    active_ms int NOT NULL CHECK (active_ms BETWEEN 0 AND 86400000),
    reviewed_at timestamptz NOT NULL DEFAULT now(),
    undone_at timestamptz,
    UNIQUE (org_id, id)
);
CREATE INDEX resolution_batches_history ON resolution_batches(org_id, actor, reviewed_at DESC);
CREATE TABLE resolution_members (
    org_id uuid NOT NULL,
    batch_id uuid NOT NULL,
    conflict_id uuid NOT NULL,
    conflict_version text NOT NULL,
    label_version text NOT NULL,
    created_label boolean NOT NULL,
    PRIMARY KEY (org_id, batch_id, conflict_id),
    FOREIGN KEY (org_id, batch_id) REFERENCES resolution_batches(org_id, id) ON DELETE CASCADE
);
