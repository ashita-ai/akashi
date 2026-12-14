-- The counter row serializes publication within each org until COMMIT. A
-- sequence or detected_at can advance past a transaction that is still open.
CREATE TABLE conflict_notification_heads (
    org_id uuid PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    position bigint NOT NULL
);

CREATE TABLE conflict_notifications (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    position bigint NOT NULL,
    event_id uuid NOT NULL UNIQUE,
    conflict_id uuid NOT NULL REFERENCES scored_conflicts(id) ON DELETE CASCADE,
    payload jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    hook_attempts integer NOT NULL DEFAULT 0,
    hook_retry_at timestamptz NOT NULL DEFAULT now(),
    hook_delivered_at timestamptz,
    PRIMARY KEY (org_id, position)
);
CREATE INDEX conflict_notifications_pending ON conflict_notifications (org_id, hook_retry_at)
    WHERE hook_delivered_at IS NULL;
CREATE INDEX conflict_notifications_conflict ON conflict_notifications (conflict_id);
CREATE INDEX conflict_notifications_expiry ON conflict_notifications (org_id, created_at);

CREATE FUNCTION publish_conflict_notification() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    event_uuid uuid := gen_random_uuid();
    event_position bigint;
    body jsonb;
BEGIN
    IF NEW.status <> 'open' OR (TG_OP = 'UPDATE' AND OLD.status = 'open') THEN
        RETURN NEW;
    END IF;

    INSERT INTO conflict_notification_heads AS h (org_id, position)
        VALUES (NEW.org_id, 1)
        ON CONFLICT (org_id) DO UPDATE SET position = h.position + 1
        RETURNING position INTO event_position;

    body := jsonb_strip_nulls(jsonb_build_object(
        'event_id', event_uuid, 'org_id', NEW.org_id, 'conflict_id', NEW.id,
        'event', CASE WHEN TG_OP = 'UPDATE' OR NEW.reopens_resolution_id IS NOT NULL
                      THEN 'conflict_reopened' ELSE 'conflict_detected' END,
        'source', CASE WHEN NEW.scoring_method IN ('binding_v1', 'binding_extracted_v1')
                       THEN 'binding' ELSE 'scorer' END,
        'reopens_resolution_id', NEW.reopens_resolution_id,
        'agent_a', NEW.agent_a, 'agent_b', NEW.agent_b,
        'decision_a_id', NEW.decision_a_id, 'decision_b_id', NEW.decision_b_id,
        'decision_type', NEW.decision_type_a, 'conflict_kind', NEW.conflict_kind
    ));
    INSERT INTO conflict_notifications (org_id, position, event_id, conflict_id, payload)
        VALUES (NEW.org_id, event_position, event_uuid, NEW.id, body);
    -- NOTIFY wakes listeners at commit. The journal is authoritative even if
    -- LISTEN is disconnected or a legacy row exceeds the 8kB payload limit.
    IF octet_length(body::text) < 8000 THEN
        PERFORM pg_notify('akashi_conflicts', body::text);
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER publish_conflict_notification
    AFTER INSERT OR UPDATE OF status ON scored_conflicts
    FOR EACH ROW EXECUTE FUNCTION publish_conflict_notification();
