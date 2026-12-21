package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (s *Store) RotateSecrets(ctx context.Context, tenant, id uuid.UUID, revision int32, grace time.Duration, ingestSecret, deliverySecret []byte) (Endpoint, error) {
	if len(ingestSecret) != 32 || len(deliverySecret) != 32 || grace < 300*time.Second || grace > 24*time.Hour {
		return Endpoint{}, ErrConflict
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Endpoint{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var current int32
	var active bool
	err = tx.QueryRow(ctx, `SELECT revision,COALESCE(secrets_previous_expires_at>clock_timestamp(),false) FROM endpoints WHERE tenant_id=$1::uuid AND id=$2::uuid FOR UPDATE`, tenant.String(), id.String()).Scan(&current, &active)
	if errors.Is(err, pgx.ErrNoRows) {
		return Endpoint{}, ErrNotFound
	}
	if err != nil {
		return Endpoint{}, err
	}
	if current != revision || current == 2147483647 || active {
		return Endpoint{}, ErrConflict
	}
	var out Endpoint
	err = tx.QueryRow(ctx, `UPDATE endpoints SET ingest_secret_previous=ingest_secret,delivery_secret_previous=delivery_secret,ingest_secret=$3,delivery_secret=$4,secrets_previous_expires_at=clock_timestamp()+$5::interval,revision=revision+1,updated_at=clock_timestamp() WHERE tenant_id=$1::uuid AND id=$2::uuid RETURNING `+endpointColumns+`,secrets_previous_expires_at`, tenant.String(), id.String(), ingestSecret, deliverySecret, fmt.Sprintf("%f seconds", grace.Seconds())).Scan(&out.ID, &out.TenantID, &out.URL, &out.Description, &out.Enabled, &out.MaxAttempts, &out.Ordered, &out.CreatedAt, &out.UpdatedAt, &out.Revision, &out.PreviousExpiresAt)
	if err != nil {
		return Endpoint{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Endpoint{}, err
	}
	out.IngestSecret = ingestSecret
	out.DeliverySecret = deliverySecret
	return out, nil
}
