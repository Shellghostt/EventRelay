package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const CurrentSchema = "0006_m6_delivered_retention.sql"
const MaxTenantKeys = 1000

type Tenant struct {
	ID                  uuid.UUID `json:"id"`
	Name                string    `json:"name"`
	Enabled             bool      `json:"enabled"`
	IngestRate          int       `json:"ingest_rate"`
	IngestBurst         int       `json:"ingest_burst"`
	DeliveryConcurrency int       `json:"delivery_concurrency"`
	Revision            int32     `json:"revision"`
	CreatedAt           time.Time `json:"created_at"`
}

type APIKey struct {
	ID         uuid.UUID  `json:"id"`
	TenantID   uuid.UUID  `json:"tenant_id"`
	Prefix     string     `json:"prefix"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	Hash       []byte     `json:"-"`
	TenantName string     `json:"-"`
}

type NewAPIKey struct {
	Prefix string
	Hash   []byte
	Label  string
}

const tenantColumns = `id::text,LEFT(name,128),enabled,ingest_rate,ingest_burst,delivery_concurrency,revision,created_at`
const keyColumns = `id::text,tenant_id::text,LEFT(prefix,128),LEFT(label,128),created_at,last_used_at,revoked_at`

func scanTenant(r rowScanner) (Tenant, error) {
	var t Tenant
	err := r.Scan(&t.ID, &t.Name, &t.Enabled, &t.IngestRate, &t.IngestBurst, &t.DeliveryConcurrency, &t.Revision, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	return t, err
}
func scanKey(r rowScanner, extra ...any) (APIKey, error) {
	var k APIKey
	fields := []any{&k.ID, &k.TenantID, &k.Prefix, &k.Label, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt}
	err := r.Scan(append(fields, extra...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	return k, err
}

func (s *Store) RequireCurrentSchema(ctx context.Context) error {
	var version string
	if err := s.pool.QueryRow(ctx, `SELECT version FROM schema_migrations ORDER BY version DESC LIMIT 1`).Scan(&version); err != nil || version != CurrentSchema {
		return errors.New("runtime requires its exact prepared schema; stop old runtimes and apply migration 0006")
	}
	return nil
}

func (s *Store) TenantByID(ctx context.Context, id uuid.UUID) (Tenant, error) {
	return scanTenant(s.pool.QueryRow(ctx, `SELECT `+tenantColumns+` FROM tenants WHERE id=$1::uuid`, id.String()))
}

func (s *Store) CreateTenant(ctx context.Context, name string, rate, burst, concurrency int, key NewAPIKey) (Tenant, APIKey, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, APIKey{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	t, err := scanTenant(tx.QueryRow(ctx, `INSERT INTO tenants(name,ingest_rate,ingest_burst,delivery_concurrency) VALUES($1,$2,$3,$4) RETURNING `+tenantColumns, name, rate, burst, concurrency))
	if err != nil {
		return Tenant{}, APIKey{}, err
	}
	k, err := scanKey(tx.QueryRow(ctx, `INSERT INTO api_keys(tenant_id,prefix,hash,label) VALUES($1::uuid,$2,$3,$4) RETURNING `+keyColumns, t.ID.String(), key.Prefix, key.Hash, key.Label))
	if err != nil {
		return Tenant{}, APIKey{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Tenant{}, APIKey{}, err
	}
	return t, k, nil
}

type TenantPatch struct {
	Revision            int32
	Enabled             *bool
	IngestRate          *int
	IngestBurst         *int
	DeliveryConcurrency *int
}

func (s *Store) UpdateTenant(ctx context.Context, id uuid.UUID, p TenantPatch) (Tenant, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	t, err := scanTenant(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM tenants WHERE id=$1::uuid FOR NO KEY UPDATE`, id.String()))
	if err != nil {
		return Tenant{}, err
	}
	if t.Revision != p.Revision || t.Revision == 2147483647 || (id.String() == DefaultTenantID && p.Enabled != nil && !*p.Enabled) {
		return Tenant{}, ErrConflict
	}
	if p.Enabled != nil {
		t.Enabled = *p.Enabled
	}
	if p.IngestRate != nil {
		t.IngestRate = *p.IngestRate
	}
	if p.IngestBurst != nil {
		t.IngestBurst = *p.IngestBurst
	}
	if p.DeliveryConcurrency != nil {
		t.DeliveryConcurrency = *p.DeliveryConcurrency
	}
	t, err = scanTenant(tx.QueryRow(ctx, `UPDATE tenants SET enabled=$2,ingest_rate=$3,ingest_burst=$4,delivery_concurrency=$5,revision=revision+1 WHERE id=$1::uuid RETURNING `+tenantColumns, id.String(), t.Enabled, t.IngestRate, t.IngestBurst, t.DeliveryConcurrency))
	if err != nil {
		return Tenant{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Tenant{}, err
	}
	return t, nil
}

func (s *Store) ListTenants(ctx context.Context, limit int, before *Cursor) ([]Tenant, *Cursor, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + tenantColumns + ` FROM tenants WHERE ($1::timestamptz IS NULL OR (created_at,id)<($1,$2::uuid)) ORDER BY created_at DESC,id DESC LIMIT $3`
	var at any
	var id any
	if before != nil {
		at = before.ReceivedAt
		id = before.ID.String()
	}
	rows, err := s.pool.Query(ctx, q, at, id, limit+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]Tenant, 0, limit)
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = &Cursor{ReceivedAt: last.CreatedAt, ID: last.ID}
	}
	return items, next, nil
}

func (s *Store) CreateAPIKey(ctx context.Context, tenant uuid.UUID, in NewAPIKey) (APIKey, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return APIKey{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := scanTenant(tx.QueryRow(ctx, `SELECT `+tenantColumns+` FROM tenants WHERE id=$1::uuid FOR NO KEY UPDATE`, tenant.String())); err != nil {
		return APIKey{}, err
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE tenant_id=$1::uuid`, tenant.String()).Scan(&count); err != nil {
		return APIKey{}, err
	}
	if count >= MaxTenantKeys {
		return APIKey{}, ErrConflict
	}
	k, err := scanKey(tx.QueryRow(ctx, `INSERT INTO api_keys(tenant_id,prefix,hash,label) VALUES($1::uuid,$2,$3,$4) RETURNING `+keyColumns, tenant.String(), in.Prefix, in.Hash, in.Label))
	if err != nil {
		return APIKey{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return APIKey{}, err
	}
	return k, nil
}

func (s *Store) APIKeyByPrefix(ctx context.Context, prefix string) (APIKey, error) {
	var hash []byte
	var name string
	k, err := scanKey(s.pool.QueryRow(ctx, `SELECT k.id::text,k.tenant_id::text,k.prefix,LEFT(k.label,128),k.created_at,k.last_used_at,k.revoked_at,k.hash,LEFT(t.name,128) FROM api_keys k JOIN tenants t ON t.id=k.tenant_id WHERE k.prefix=$1 AND k.revoked_at IS NULL AND t.enabled AND octet_length(k.hash)<=128`, prefix), &hash, &name)
	k.Hash = hash
	k.TenantName = name
	return k, err
}

func (s *Store) ActiveAPIKey(ctx context.Context, tenant, id uuid.UUID, touch bool) error {
	var got string
	q := `SELECT k.id::text FROM api_keys k JOIN tenants t ON t.id=k.tenant_id WHERE k.tenant_id=$1::uuid AND k.id=$2::uuid AND k.revoked_at IS NULL AND t.enabled`
	if touch {
		q = `UPDATE api_keys k SET last_used_at=clock_timestamp() FROM tenants t WHERE t.id=k.tenant_id AND k.tenant_id=$1::uuid AND k.id=$2::uuid AND k.revoked_at IS NULL AND t.enabled RETURNING k.id::text`
	}
	err := s.pool.QueryRow(ctx, q, tenant.String(), id.String()).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Store) RevokeAPIKey(ctx context.Context, tenant, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `UPDATE api_keys SET revoked_at=COALESCE(revoked_at,clock_timestamp()) WHERE tenant_id=$1::uuid AND id=$2::uuid`, tenant.String(), id.String())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListAPIKeys(ctx context.Context, tenant uuid.UUID, limit int, before *Cursor) ([]APIKey, *Cursor, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	var at any
	var id any
	if before != nil {
		at = before.ReceivedAt
		id = before.ID.String()
	}
	rows, err := s.pool.Query(ctx, `SELECT `+keyColumns+` FROM api_keys WHERE tenant_id=$1::uuid AND ($2::timestamptz IS NULL OR (created_at,id)<($2,$3::uuid)) ORDER BY created_at DESC,id DESC LIMIT $4`, tenant.String(), at, id, limit+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]APIKey, 0, limit)
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, k)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = &Cursor{ReceivedAt: last.CreatedAt, ID: last.ID}
	}
	return items, next, nil
}
