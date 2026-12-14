-- One operator-authorized organization and explicit projects. No status,
-- resolution, reasoning, agent identity, raw vector or model explanation.
WITH RECURSIVE gold AS MATERIALIZED (
    SELECT sc.decision_a_id a, sc.decision_b_id b, g.label, g.method
      FROM conflict_gold_labels g
      JOIN scored_conflicts sc ON sc.org_id = g.org_id AND sc.id = g.scored_conflict_id
     WHERE $3 AND g.org_id = $1 AND g.label <> 'insufficient'
), eligible AS MATERIALIZED (
    SELECT id, project, decision_type, outcome, created_at, embedding
      FROM decisions
     WHERE org_id = $1 AND project = ANY($2::text[]) AND outcome <> '[erased]'
       AND CASE WHEN $3 THEN id IN (SELECT a FROM gold UNION SELECT b FROM gold)
                ELSE valid_to IS NULL END
), pairs AS (
    SELECT a, b, label, method FROM gold
    JOIN eligible da ON da.id = a JOIN eligible db ON db.id = b AND db.project = da.project
), chosen AS MATERIALIZED (
    SELECT * FROM eligible WHERE NOT $3 OR id IN (SELECT a FROM pairs UNION SELECT b FROM pairs)
), lineage AS (
    -- Keep even retired intermediate revisions in the component. Output
    -- opaque IDs only. Neither texts nor project names from outside scope.
    SELECT superseding_id, superseded_id FROM decision_supersedes
     WHERE org_id = $1 AND relationship <> 'suggested'
), edges AS (
    SELECT superseding_id a, superseded_id b FROM lineage
    UNION SELECT superseded_id, superseding_id FROM lineage
), connected(root,member) AS (
    SELECT id,id FROM chosen WHERE NOT $3
    UNION SELECT root,b FROM connected JOIN edges ON member=a
)
SELECT jsonb_build_object(
    'org', $1::uuid, 'source', CASE WHEN $3 THEN 'gold' ELSE 'postgres' END,
    'thresholds', jsonb_build_object('k', $4::int, 'floor', $5::float8),
    'decisions', COALESCE((
        SELECT jsonb_agg(jsonb_build_object(
            'id', d.id, 'project', d.project, 'type', d.decision_type,
            'outcome', d.outcome, 'created', d.created_at,
            'bindings', COALESCE((
                SELECT jsonb_agg(jsonb_build_array(b.parameter_key, {{binding_value_key}}, b.provenance)
                                 ORDER BY b.parameter_key)
                  FROM decision_bindings b
                 WHERE b.org_id = $1 AND b.decision_id = d.id AND NOT $3
            ),'[]'),
            'neighbors', COALESCE((
                SELECT jsonb_agg(id) FROM (
                    SELECT c.id FROM chosen c
                     WHERE NOT $3 AND c.project = d.project
                       AND (c.created_at,c.id) < (d.created_at,d.id)
                       AND vector_norm(d.embedding) > 0 AND vector_norm(c.embedding) > 0
                       AND (c.embedding <=> d.embedding) <= 1 - $5
                     ORDER BY c.embedding <=> d.embedding,c.id LIMIT $4
                ) nearest
            ),'[]')
        ) ORDER BY d.id) FROM chosen d
    ),'[]'),
    'gold', COALESCE((SELECT jsonb_agg(jsonb_build_array(a,b,label,method) ORDER BY a,b) FROM pairs),'[]'),
    'rules', COALESCE((
        SELECT jsonb_agg(jsonb_build_array(da.id,db.id,s.rule) ORDER BY s.sampled_at,s.id)
          FROM suppressed_pair_samples s
          JOIN chosen da ON da.id=s.decision_a_id
          JOIN chosen db ON db.id=s.decision_b_id AND db.project=da.project
         WHERE NOT $3 AND s.org_id=$1
    ),'[]'),
    'lineage', COALESCE((
        SELECT jsonb_agg(jsonb_build_array(root,member) ORDER BY root,member)
          FROM connected JOIN chosen ON member=id WHERE root<member
    ),'[]')
)
