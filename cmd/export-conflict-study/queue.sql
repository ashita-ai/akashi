-- Audit retained pair alerts by first detection, including later closures.
-- Never select on status, resolution, significance or scoring method.
WITH frame AS MATERIALIZED (
    SELECT sc.id, sc.decision_a_id AS a, sc.decision_b_id AS b,
           da.outcome <> '[erased]' AND db.outcome <> '[erased]'
           AND sc.outcome_a <> '[erased]' AND sc.outcome_b <> '[erased]'
           AND da.outcome ~ '[^[:space:]]' AND db.outcome ~ '[^[:space:]]' AS available
      FROM scored_conflicts sc
      JOIN decisions da ON da.org_id = sc.org_id AND da.id = sc.decision_a_id
      JOIN decisions db ON db.org_id = sc.org_id AND db.id = sc.decision_b_id
                       AND db.project = da.project
     WHERE sc.org_id = $1 AND da.project = ANY($2::text[])
       AND sc.detected_at >= $3::timestamptz AND sc.detected_at < $4::timestamptz
), sample AS (
    SELECT id, a, b
      FROM frame WHERE available
     ORDER BY sha256(convert_to($5::text || '/' || id::text, 'UTF8')), id
     LIMIT $6::int
)
SELECT jsonb_build_object(
    'source', 'queue', 'org', $1::uuid, 'projects', $2::text[],
    'start', $3::timestamptz, 'end', $4::timestamptz, 'seed', $5::text, 'target', $6::int,
    'recorded', (SELECT count(*) FROM frame),
    'reviewable', (SELECT count(*) FROM frame WHERE available),
    'rows', COALESCE((
        SELECT jsonb_agg(jsonb_build_object(
            'pair_id', s.id, 'project', da.project, 'decision_ids', jsonb_build_array(da.id,db.id),
            'text', jsonb_build_array(
                jsonb_build_object('type',da.decision_type,'outcome',da.outcome,'created',da.created_at),
                jsonb_build_object('type',db.decision_type,'outcome',db.outcome,'created',db.created_at)
            )
        ) ORDER BY s.id)
          FROM sample s
          JOIN decisions da ON da.org_id=$1 AND da.id=s.a
          JOIN decisions db ON db.org_id=$1 AND db.id=s.b AND db.project=da.project
    ),'[]')
)
