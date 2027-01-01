package store

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrOrderingBusy      = errors.New("ordering mode requires a drained endpoint")
	ErrOrderedReplay     = errors.New("ordered replay requires the latest sequenced admission")
	ErrSequenceExhausted = errors.New("endpoint sequence exhausted")
)

func orderingError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "P6002":
			return ErrSequenceExhausted
		case "P6003":
			return ErrOrderingBusy
		case "P6005":
			return ErrNotFound
		case "P6006":
			return ErrOrderedReplay
		}
	}
	return err
}
