package store

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

var ErrCapacityExceeded = errors.New("store: durable pending capacity exceeded")

// Only the explicit database saturation code is a healthy 429. Connectivity,
// missing-ledger, deadline and constraint failures retain their error semantics.
func capacityError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "P6001" {
		return ErrCapacityExceeded
	}
	return orderingError(err)
}
