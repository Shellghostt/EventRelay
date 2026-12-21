package auth

import (
	"context"
	"github.com/google/uuid"
)

type Principal struct {
	TenantID   uuid.UUID
	KeyID      uuid.UUID
	TenantName string
	Prefix     string
	Bootstrap  bool
}

type principalKey struct{}

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok && p.TenantID != uuid.Nil
}

// TenantID fails closed for missing identity; it never substitutes the bootstrap tenant.
func TenantID(ctx context.Context) uuid.UUID {
	p, ok := FromContext(ctx)
	if !ok {
		return uuid.Nil
	}
	return p.TenantID
}
