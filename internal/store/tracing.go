package store

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/shellghostt/eventrelay/internal/observability"
)

// Trace metadata is private and optional. Legacy/untraced rows have no context
// row; inspection and the original event/receipt representation stay unchanged.
func recordCorrelation(ctx context.Context, tx pgx.Tx, event *Event) error {
	parent := observability.Correlation(ctx)
	if parent == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO event_trace_context(event_id,trace_parent) VALUES($1::uuid,$2)`, event.ID.String(), parent)
	if err == nil {
		event.TraceParent = parent
	}
	return err
}
