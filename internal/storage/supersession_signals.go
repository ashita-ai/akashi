package storage

// ConfirmedSuccessors includes all predecessors of a reconciliation. Both
// engines backfill and maintain primary pointers in decision_supersedes.
// Historical successors still count when later superseded themselves.
const ConfirmedSuccessors = `
    FROM decision_supersedes ds
    JOIN decisions s ON s.org_id = ds.org_id AND s.id = ds.superseding_id
        AND ds.relationship IN ('supersedes', 'reconciles')`
