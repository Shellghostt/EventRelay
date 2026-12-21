-- M5 extends ownership and admission without rewriting M4 event/cycle history.
ALTER TABLE tenants ADD COLUMN enabled boolean NOT NULL DEFAULT true;
ALTER TABLE tenants ADD COLUMN ingest_rate integer NOT NULL DEFAULT 500 CHECK (ingest_rate BETWEEN 1 AND 100000);
ALTER TABLE tenants ADD COLUMN ingest_burst integer NOT NULL DEFAULT 1000 CHECK (ingest_burst BETWEEN 1 AND 100000);
ALTER TABLE tenants ADD COLUMN delivery_concurrency integer NOT NULL DEFAULT 50 CHECK (delivery_concurrency BETWEEN 1 AND 1000);
ALTER TABLE tenants ADD COLUMN revision integer NOT NULL DEFAULT 1 CHECK (revision > 0);
ALTER TABLE tenants ADD CONSTRAINT bootstrap_tenant_enabled CHECK (id <> '00000000-0000-0000-0000-000000000001'::uuid OR enabled);

ALTER TABLE endpoints ADD COLUMN ingest_secret_previous bytea;
ALTER TABLE endpoints ADD COLUMN delivery_secret_previous bytea;
ALTER TABLE endpoints ADD COLUMN secrets_previous_expires_at timestamptz;
ALTER TABLE endpoints ADD CONSTRAINT previous_secrets_complete CHECK (
    (ingest_secret_previous IS NULL AND delivery_secret_previous IS NULL AND secrets_previous_expires_at IS NULL)
    OR (ingest_secret_previous IS NOT NULL AND delivery_secret_previous IS NOT NULL AND secrets_previous_expires_at IS NOT NULL)
);
ALTER TABLE endpoints ADD CONSTRAINT endpoints_owner_unique UNIQUE (id, tenant_id);
ALTER TABLE events ADD CONSTRAINT events_endpoint_owner FOREIGN KEY (endpoint_id, tenant_id) REFERENCES endpoints(id, tenant_id) ON DELETE CASCADE;
ALTER TABLE events ADD CONSTRAINT events_receipt_identity UNIQUE (id, endpoint_id, tenant_id);

CREATE TABLE idempotency_receipts (
    tenant_id uuid NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    endpoint_id uuid NOT NULL,
    key_hash bytea NOT NULL CHECK (octet_length(key_hash) = 32),
    request_hash bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    event_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, endpoint_id, key_hash),
    FOREIGN KEY (endpoint_id, tenant_id) REFERENCES endpoints(id, tenant_id) ON DELETE CASCADE,
    FOREIGN KEY (event_id, endpoint_id, tenant_id) REFERENCES events(id, endpoint_id, tenant_id) ON DELETE CASCADE,
    CHECK (expires_at > created_at)
);
CREATE INDEX idempotency_receipts_expiry ON idempotency_receipts(expires_at);
CREATE INDEX events_tenant_inflight ON events(tenant_id, lease_expires_at) WHERE status='in_flight';
CREATE INDEX api_keys_tenant_page ON api_keys(tenant_id, created_at DESC, id DESC);
CREATE INDEX endpoints_previous_secret_expiry ON endpoints(secrets_previous_expires_at) WHERE secrets_previous_expires_at IS NOT NULL;

-- Compatibility markers are transaction-local, not database-user authorization.
DROP TRIGGER events_m4_runtime ON events;
CREATE FUNCTION require_m5_event_runtime() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        IF current_setting('eventrelay.api_schema_version',true) IS DISTINCT FROM '5' THEN
            RAISE EXCEPTION 'event admission requires M5 runtime' USING ERRCODE='55000';
        END IF;
    ELSIF ((NEW.status IS DISTINCT FROM OLD.status AND (NEW.status='in_flight' OR OLD.status='in_flight'))
            OR NEW.replay_count IS DISTINCT FROM OLD.replay_count)
        AND current_setting('eventrelay.worker_schema_version',true) IS DISTINCT FROM '5' THEN
        RAISE EXCEPTION 'delivery transition requires M5 runtime' USING ERRCODE='55000';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER events_m5_runtime BEFORE INSERT OR UPDATE ON events FOR EACH ROW EXECUTE FUNCTION require_m5_event_runtime();
