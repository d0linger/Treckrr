package store

import (
	"context"
	"database/sql"
	"errors"
)

// lockPersonalDataNeighbor serializes live personal-data writes with erasure.
// Callers holding this lock must not subsequently acquire year/account locks:
// monetary writers use lockAccountBoundary's year-before-neighbor order instead.
func lockPersonalDataNeighbor(ctx context.Context, tx *sql.Tx, neighborID int64) error {
	var anonymized bool
	err := tx.QueryRowContext(ctx,
		`SELECT anonymized FROM neighbors WHERE id=$1 FOR NO KEY UPDATE`, neighborID).Scan(&anonymized)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if anonymized {
		return ErrNeighborAnonymized
	}
	return nil
}

// neighborNotificationsLock names the advisory lock that orders erasure and
// the writing of notifications whose text carries a neighbor's name.
const neighborNotificationsLock = "neighbor-notifications"

// lockNeighborNotifications holds that lock until the transaction ends. An
// erasure takes it before anything else, the notification refresh before it
// reads a name. It must be the first lock of a transaction: a holder of row
// locks that waited for it could block the side that holds it.
func lockNeighborNotifications(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 3))`, neighborNotificationsLock)
	return err
}
