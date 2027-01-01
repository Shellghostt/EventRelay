-- Previously reserved flags did not implement delivery ordering. Refuse to
-- invent historical order; inspect/resolve them during the stopped cutover.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM endpoints WHERE ordered) THEN
        RAISE EXCEPTION 'resolve legacy ordered flags before M6 ordering migration';
    END IF;
END $$;
ALTER TABLE endpoints ADD COLUMN last_sequence bigint NOT NULL DEFAULT 0 CHECK (last_sequence >= 0);
ALTER TABLE events ADD COLUMN endpoint_sequence bigint CHECK (endpoint_sequence > 0);
CREATE UNIQUE INDEX events_endpoint_sequence ON events(endpoint_id,endpoint_sequence) WHERE endpoint_sequence IS NOT NULL;
CREATE INDEX events_endpoint_active_order ON events(tenant_id,endpoint_id,endpoint_sequence)
    WHERE status IN ('pending','in_flight') OR leased_by IS NOT NULL OR lease_expires_at IS NOT NULL;

CREATE FUNCTION guard_endpoint_ordering() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        IF NOT NEW.ordered THEN RETURN NEW; END IF;
    ELSE
        IF NEW.ordered IS NOT DISTINCT FROM OLD.ordered THEN RETURN NEW; END IF;
    END IF;
    IF current_setting('eventrelay.ordering_schema_version',true) IS DISTINCT FROM '9' THEN
        RAISE EXCEPTION 'ordering configuration requires M6 ordering runtime' USING ERRCODE='55000';
    END IF;
    IF TG_OP='UPDATE' THEN
        IF EXISTS (SELECT 1 FROM events WHERE tenant_id=OLD.tenant_id AND endpoint_id=OLD.id
            AND (status IN ('pending','in_flight') OR leased_by IS NOT NULL OR lease_expires_at IS NOT NULL)) THEN
            RAISE EXCEPTION 'ordering mode requires a drained endpoint' USING ERRCODE='P6003';
        END IF;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER endpoints_ordering_mode BEFORE INSERT OR UPDATE OF ordered ON endpoints
    FOR EACH ROW EXECUTE FUNCTION guard_endpoint_ordering();

CREATE FUNCTION guard_ordering_counter() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.last_sequence < OLD.last_sequence THEN
        RAISE EXCEPTION 'endpoint sequence cannot rewind' USING ERRCODE='P6004';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER endpoints_ordering_counter BEFORE UPDATE OF last_sequence ON endpoints
    FOR EACH ROW EXECUTE FUNCTION guard_ordering_counter();

CREATE FUNCTION allocate_endpoint_sequence() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE is_ordered boolean;
BEGIN
    -- Match admission's lock mode before incrementing. Never concurrently
    -- upgrade shared admission locks on an ordered endpoint.
    WITH ordered_endpoint AS MATERIALIZED (
        SELECT ordered FROM endpoints WHERE tenant_id=NEW.tenant_id AND id=NEW.endpoint_id AND ordered FOR UPDATE
    ), unordered_endpoint AS MATERIALIZED (
        SELECT ordered FROM endpoints WHERE tenant_id=NEW.tenant_id AND id=NEW.endpoint_id AND NOT ordered FOR SHARE
    ) SELECT ordered INTO is_ordered FROM ordered_endpoint UNION ALL SELECT ordered FROM unordered_endpoint;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'endpoint mode changed during admission' USING ERRCODE='P6003';
    END IF;
    IF NOT is_ordered THEN
        NEW.endpoint_sequence := NULL;
        RETURN NEW;
    END IF;
    IF current_setting('eventrelay.ordering_schema_version',true) IS DISTINCT FROM '9' THEN
        RAISE EXCEPTION 'ordered admission requires M6 ordering runtime' USING ERRCODE='55000';
    END IF;
    UPDATE endpoints SET last_sequence=last_sequence+1
        WHERE tenant_id=NEW.tenant_id AND id=NEW.endpoint_id AND last_sequence<9223372036854775807
        RETURNING last_sequence INTO NEW.endpoint_sequence;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'endpoint sequence exhausted' USING ERRCODE='P6002';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER events_ordered_sequence BEFORE INSERT ON events
    FOR EACH ROW EXECUTE FUNCTION allocate_endpoint_sequence();

CREATE FUNCTION guard_ordered_event() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE is_ordered boolean; tail bigint;
BEGIN
    IF NEW.endpoint_sequence IS DISTINCT FROM OLD.endpoint_sequence
        OR NEW.endpoint_id IS DISTINCT FROM OLD.endpoint_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id THEN
        RAISE EXCEPTION 'event ordering identity is immutable' USING ERRCODE='P6004';
    END IF;
    IF OLD.endpoint_sequence IS NULL AND NEW.replay_count=OLD.replay_count
        AND NEW.status IS DISTINCT FROM 'in_flight' THEN RETURN NEW; END IF;
    SELECT ordered,last_sequence INTO is_ordered,tail FROM endpoints
        WHERE tenant_id=NEW.tenant_id AND id=NEW.endpoint_id FOR SHARE;
    IF NOT is_ordered THEN RETURN NEW; END IF;
    IF current_setting('eventrelay.ordering_schema_version',true) IS DISTINCT FROM '9' THEN
        RAISE EXCEPTION 'ordered transition requires M6 ordering runtime' USING ERRCODE='55000';
    END IF;
    IF NEW.replay_count IS DISTINCT FROM OLD.replay_count THEN
        IF OLD.endpoint_sequence IS NULL OR OLD.endpoint_sequence<>tail
            OR OLD.status NOT IN ('delivered','dead_lettered') OR NEW.status<>'pending'
            OR OLD.leased_by IS NOT NULL OR OLD.lease_expires_at IS NOT NULL
            OR NEW.replay_count<>OLD.replay_count+1
            OR EXISTS (SELECT 1 FROM events WHERE tenant_id=NEW.tenant_id AND endpoint_id=NEW.endpoint_id AND id<>NEW.id
                AND (status IN ('pending','in_flight') OR leased_by IS NOT NULL OR lease_expires_at IS NOT NULL)) THEN
            RAISE EXCEPTION 'ordered replay would rewind progression' USING ERRCODE='P6006';
        END IF;
    END IF;
    IF NEW.status='canceled' AND OLD.status IS DISTINCT FROM 'canceled' THEN
        RAISE EXCEPTION 'ordered cycles must complete or dead-letter normally' USING ERRCODE='P6003';
    END IF;
    IF NEW.status='in_flight' AND OLD.status IS DISTINCT FROM 'in_flight' THEN
        IF NEW.endpoint_sequence IS NULL OR EXISTS (
            SELECT 1 FROM events WHERE tenant_id=NEW.tenant_id AND endpoint_id=NEW.endpoint_id
            AND status IN ('pending','in_flight') AND endpoint_sequence<NEW.endpoint_sequence
        ) THEN
            RAISE EXCEPTION 'ordered head is not claimable' USING ERRCODE='P6005';
        END IF;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER events_ordered_guard BEFORE UPDATE OF status,replay_count,endpoint_sequence,tenant_id,endpoint_id ON events
    FOR EACH ROW EXECUTE FUNCTION guard_ordered_event();
