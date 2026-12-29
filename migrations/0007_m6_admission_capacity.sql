-- Stop/drain old runtimes before applying. Existing active usage must fit the
-- default bounds; a failed migration rolls back everything, including indexes.
ALTER TABLE events ADD COLUMN admission_bytes bigint NOT NULL DEFAULT 0 CHECK (admission_bytes >= 0);
UPDATE events SET admission_bytes=octet_length(payload::text)::bigint+octet_length(event_type)::bigint;

CREATE TABLE admission_capacity (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    pending_count bigint NOT NULL CHECK (pending_count >= 0),
    pending_bytes bigint NOT NULL CHECK (pending_bytes >= 0),
    max_count bigint NOT NULL DEFAULT 100000 CHECK (max_count BETWEEN 1 AND 1000000000),
    max_bytes bigint NOT NULL DEFAULT 1073741824 CHECK (max_bytes BETWEEN 1 AND 1099511627776),
    CHECK (pending_count <= max_count AND pending_bytes <= max_bytes)
);
INSERT INTO admission_capacity(singleton,pending_count,pending_bytes)
    SELECT true,count(*),COALESCE(sum(admission_bytes),0) FROM events WHERE status IN ('pending','in_flight');

CREATE FUNCTION prepare_admission_bytes() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        NEW.admission_bytes := octet_length(NEW.payload::text)::bigint+octet_length(NEW.event_type)::bigint;
    ELSIF NEW.payload IS DISTINCT FROM OLD.payload OR NEW.event_type IS DISTINCT FROM OLD.event_type THEN
        NEW.admission_bytes := octet_length(NEW.payload::text)::bigint+octet_length(NEW.event_type)::bigint;
    ELSE
        -- A caller cannot forge a smaller reservation by changing this column.
        NEW.admission_bytes := OLD.admission_bytes;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER events_capacity_bytes BEFORE INSERT OR UPDATE OF payload,event_type,admission_bytes ON events
    FOR EACH ROW EXECUTE FUNCTION prepare_admission_bytes();

CREATE FUNCTION account_admission_capacity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    old_count bigint := 0;
    new_count bigint := 0;
    old_bytes bigint := 0;
    new_bytes bigint := 0;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        IF OLD.status IN ('pending','in_flight') THEN
            old_count := 1;
            old_bytes := OLD.admission_bytes;
        END IF;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        IF NEW.status IN ('pending','in_flight') THEN
            new_count := 1;
            new_bytes := NEW.admission_bytes;
        END IF;
    END IF;
    IF old_count=new_count AND old_bytes=new_bytes THEN
        RETURN NULL;
    END IF;
    -- UPDATE rechecks these predicates after any ledger-row lock wait, so every
    -- replica observes the previous committer's charge before reserving its own.
    UPDATE admission_capacity SET
        pending_count=pending_count+new_count-old_count,
        pending_bytes=pending_bytes+new_bytes-old_bytes
        WHERE singleton
        AND pending_count+new_count-old_count <= max_count
        AND pending_bytes+new_bytes-old_bytes <= max_bytes;
    IF NOT FOUND THEN
        IF NOT EXISTS (SELECT 1 FROM admission_capacity WHERE singleton) THEN
            RAISE EXCEPTION 'admission capacity ledger is missing' USING ERRCODE='55000';
        END IF;
        RAISE EXCEPTION 'durable pending capacity exceeded' USING ERRCODE='P6001';
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER events_capacity_account AFTER INSERT OR DELETE OR UPDATE OF status,payload,event_type,admission_bytes ON events
    FOR EACH ROW EXECUTE FUNCTION account_admission_capacity();
