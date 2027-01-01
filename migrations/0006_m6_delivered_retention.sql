-- Maintenance-only indexes; no admission/delivery runtime-marker changes.
CREATE INDEX events_retention_delivered ON events(delivered_at, id)
    WHERE status='delivered' AND leased_by IS NULL AND lease_expires_at IS NULL;
CREATE INDEX receipts_event_expiry ON idempotency_receipts(event_id, expires_at);
CREATE INDEX attempts_unfinished_event ON delivery_attempts(event_id) WHERE finished_at IS NULL;
CREATE INDEX cycles_unfinished_event ON delivery_cycles(event_id) WHERE finished_at IS NULL;
