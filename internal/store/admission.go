package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrIdempotencyConflict = errors.New("idempotency key refers to a different request")

func (s *Store) beginAdmission(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: `BEGIN; SELECT set_config('eventrelay.api_schema_version','5',true),set_config('eventrelay.ordering_schema_version','9',true)`})
}

// AcceptEvent serializes a receipt before quota admission and publishes nothing.
func (s *Store) AcceptEvent(ctx context.Context, tenant, endpoint uuid.UUID, eventType string, payload []byte, key string, admit func(context.Context) error) (Event, bool, error) {
	tx, err := s.beginAdmission(ctx)
	if err != nil {
		return Event{}, false, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var budget int16
	err = tx.QueryRow(ctx, `WITH ordered_endpoint AS MATERIALIZED (
		SELECT p.max_attempts FROM endpoints p JOIN tenants t ON t.id=p.tenant_id
		WHERE p.tenant_id=$1::uuid AND p.id=$2::uuid AND p.enabled AND t.enabled AND p.ordered FOR UPDATE OF p
	), unordered_endpoint AS MATERIALIZED (
		SELECT p.max_attempts FROM endpoints p JOIN tenants t ON t.id=p.tenant_id
		WHERE p.tenant_id=$1::uuid AND p.id=$2::uuid AND p.enabled AND t.enabled AND NOT p.ordered FOR SHARE OF p
	) SELECT max_attempts FROM ordered_endpoint UNION ALL SELECT max_attempts FROM unordered_endpoint`, tenant.String(), endpoint.String()).Scan(&budget)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, false, ErrNotFound
	}
	if err != nil {
		return Event{}, false, err
	}
	var keyHash, requestHash [32]byte
	if key != "" {
		keyHash = sha256.Sum256([]byte("eventrelay-m5-key\x00" + key))
		digest := sha256.New()
		_, _ = digest.Write([]byte("eventrelay-m5-request\x00"))
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(eventType)))
		_, _ = digest.Write(size[:])
		_, _ = digest.Write([]byte(eventType))
		_, _ = digest.Write(payload)
		copy(requestHash[:], digest.Sum(nil))
		lockHash := sha256.New()
		_, _ = lockHash.Write(tenant[:])
		_, _ = lockHash.Write(endpoint[:])
		_, _ = lockHash.Write(keyHash[:])
		lock := lockHash.Sum(nil)
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(binary.BigEndian.Uint64(lock[:8]))); err != nil {
			return Event{}, false, err
		}
		var existing uuid.UUID
		var expected []byte
		err = tx.QueryRow(ctx, `SELECT event_id::text,request_hash FROM idempotency_receipts WHERE tenant_id=$1::uuid AND endpoint_id=$2::uuid AND key_hash=$3 AND expires_at>clock_timestamp()`, tenant.String(), endpoint.String(), keyHash[:]).Scan(&existing, &expected)
		if err == nil {
			if !hmac.Equal(expected, requestHash[:]) {
				return Event{}, false, ErrIdempotencyConflict
			}
			return Event{ID: existing, TenantID: tenant, EndpointID: endpoint, Status: StatusPending}, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Event{}, false, err
		}
		if _, err = tx.Exec(ctx, `DELETE FROM idempotency_receipts WHERE tenant_id=$1::uuid AND endpoint_id=$2::uuid AND key_hash=$3`, tenant.String(), endpoint.String(), keyHash[:]); err != nil {
			return Event{}, false, err
		}
	}
	if admit != nil {
		if err := admit(ctx); err != nil {
			return Event{}, false, err
		}
	}
	e, err := scanEvent(tx.QueryRow(ctx, `INSERT INTO events(tenant_id,endpoint_id,event_type,payload,status,next_attempt_at,cycle_max_attempts) VALUES($1::uuid,$2::uuid,$3,$4::jsonb,'pending',now(),$5) RETURNING `+eventColumns, tenant.String(), endpoint.String(), eventType, string(payload), budget))
	if err != nil {
		return Event{}, false, capacityError(err)
	}
	if err = recordCorrelation(ctx, tx, &e); err != nil {
		return Event{}, false, err
	}
	if key != "" {
		_, err = tx.Exec(ctx, `WITH at AS (SELECT clock_timestamp() AS now) INSERT INTO idempotency_receipts(tenant_id,endpoint_id,key_hash,request_hash,event_id,created_at,expires_at) SELECT $1::uuid,$2::uuid,$3,$4,$5::uuid,at.now,at.now+interval '24 hours' FROM at`, tenant.String(), endpoint.String(), keyHash[:], requestHash[:], e.ID.String())
		if err != nil {
			return Event{}, false, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return Event{}, false, err
	}
	return e, true, nil
}

func (s *Store) CleanupExpiredAdmission(ctx context.Context, limit int) error {
	if limit < 1 || limit > 1000 {
		limit = 1000
	}
	_, err := s.pool.Exec(ctx, `WITH expired AS (SELECT tenant_id,endpoint_id,key_hash FROM idempotency_receipts WHERE expires_at<=clock_timestamp() ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED) DELETE FROM idempotency_receipts r USING expired x WHERE r.tenant_id=x.tenant_id AND r.endpoint_id=x.endpoint_id AND r.key_hash=x.key_hash`, limit)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `WITH expired AS (SELECT id FROM endpoints WHERE secrets_previous_expires_at<=clock_timestamp() ORDER BY secrets_previous_expires_at LIMIT $1 FOR UPDATE SKIP LOCKED) UPDATE endpoints p SET ingest_secret_previous=NULL,delivery_secret_previous=NULL,secrets_previous_expires_at=NULL FROM expired x WHERE p.id=x.id`, limit)
	return err
}
