package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/d0linger/treckrr/internal/models"
)

// ---- Billing years (Abrechnungsjahre) -----------------------------------

// ListBillingYears returns all billing years (newest first) with their basis.
func (s *Store) ListBillingYears(ctx context.Context) ([]models.BillingYear, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT y.id, y.year, y.base_id, y.label, y.status, y.created_at,
		       b.id, b.year, b.name, b.locked, b.created_at, b.billing_increment_h, b.minimum_h
		  FROM billing_years y
		  JOIN price_bases b ON b.id = y.base_id
		 ORDER BY y.year DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.BillingYear
	for rows.Next() {
		y, err := scanBillingYear(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, y)
	}
	return out, rows.Err()
}

// GetBillingYear returns one billing year with its basis populated.
func (s *Store) GetBillingYear(ctx context.Context, id int64) (*models.BillingYear, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT y.id, y.year, y.base_id, y.label, y.status, y.created_at,
		       b.id, b.year, b.name, b.locked, b.created_at, b.billing_increment_h, b.minimum_h
		  FROM billing_years y
		  JOIN price_bases b ON b.id = y.base_id
		 WHERE y.id = $1`, id)
	y, err := scanBillingYear(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &y, nil
}

// LatestBillingYear returns the billing year with the highest year.
func (s *Store) LatestBillingYear(ctx context.Context) (*models.BillingYear, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT y.id, y.year, y.base_id, y.label, y.status, y.created_at,
		       b.id, b.year, b.name, b.locked, b.created_at, b.billing_increment_h, b.minimum_h
		  FROM billing_years y
		  JOIN price_bases b ON b.id = y.base_id
		 ORDER BY y.year DESC LIMIT 1`)
	y, err := scanBillingYear(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &y, nil
}

// CreateBillingYear inserts a new billing year bound to a basis.
func (s *Store) CreateBillingYear(ctx context.Context, year int, baseID int64, label string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockNewYears(ctx, tx); err != nil {
		return 0, err
	}
	var id int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO billing_years (year, base_id, label) VALUES ($1,$2,$3) RETURNING id`,
		year, baseID, label).Scan(&id); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// UpdateBillingYear changes the basis and label of a billing year.
func (s *Store) UpdateBillingYear(ctx context.Context, id, baseID int64, label string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE billing_years SET base_id=$1, label=$2 WHERE id=$3`, baseID, label, id)
	return err
}

// DeleteBillingYear removes a billing year without retained financial or delivery history.
func (s *Store) DeleteBillingYear(ctx context.Context, id int64) error {
	return s.deleteWithDeliveryGuard(
		ctx,
		id,
		`SELECT id FROM billing_years WHERE id=$1 FOR UPDATE`,
		`SELECT EXISTS(SELECT 1 FROM dunning_notices WHERE billing_year_id=$1)
		     OR EXISTS(SELECT 1 FROM mail_outbox WHERE billing_year_id=$1)`,
		`DELETE FROM billing_years WHERE id=$1`,
	)
}

// SetYearStatus sets the workflow status of a billing year.
func (s *Store) SetYearStatus(ctx context.Context, id int64, status string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE billing_years SET status=$1 WHERE id=$2`, status, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ResetYearPayments clears the retired per-neighbor payment compatibility flag.
// Payment rows remain intact and continue to determine the account balance.
func (s *Store) ResetYearPayments(ctx context.Context, yearID int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE billing_year_neighbors SET paid = FALSE, paid_at = NULL WHERE billing_year_id = $1`, yearID)
	return err
}

// YearPayments returns, per neighbor, whether any payment has been recorded for
// the year — used to warn before a recalc changes an already-paid neighbor's
// bill. It reads the payments table: the legacy billing_year_neighbors.paid flag
// has been dead since migration 0016 (never set true), so the old query made the
// warning silently never fire.
func (s *Store) YearPayments(ctx context.Context, yearID int64) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT neighbor_id FROM payments WHERE billing_year_id=$1 AND deleted_at IS NULL`, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var nid int64
		if err := rows.Scan(&nid); err != nil {
			return nil, err
		}
		out[nid] = true
	}
	return out, rows.Err()
}

// CountEntriesForYear returns the number of entries booked in a billing year.
func (s *Store) CountEntriesForYear(ctx context.Context, yearID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM entries WHERE billing_year_id=$1`, yearID).Scan(&n)
	return n, err
}

// PreviousBillingYear returns the billing year with the highest year strictly
// below the given year, or ErrNotFound when there is none.
func (s *Store) PreviousBillingYear(ctx context.Context, beforeYear int) (*models.BillingYear, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT y.id, y.year, y.base_id, y.label, y.status, y.created_at,
		       b.id, b.year, b.name, b.locked, b.created_at, b.billing_increment_h, b.minimum_h
		  FROM billing_years y
		  JOIN price_bases b ON b.id = y.base_id
		 WHERE y.year < $1
		 ORDER BY y.year DESC LIMIT 1`, beforeYear)
	y, err := scanBillingYear(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &y, nil
}

// ---- Year <-> neighbor membership --------------------------------------

// ListYearNeighbors returns the neighbors participating in a billing year.
func (s *Store) ListYearNeighbors(ctx context.Context, yearID int64) ([]models.Neighbor, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.id, n.name, n.note, n.address, n.tax_id, n.archived, n.created_at
		  FROM billing_year_neighbors byn
		  JOIN neighbors n ON n.id = byn.neighbor_id
		 WHERE byn.billing_year_id = $1
		 ORDER BY n.name, n.id`, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNeighborRows(rows)
}

// ListNeighborsNotInYear returns active neighbors not yet in a billing year.
// Archived neighbors are not offered for new assignments.
func (s *Store) ListNeighborsNotInYear(ctx context.Context, yearID int64) ([]models.Neighbor, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.id, n.name, n.note, n.address, n.tax_id, n.archived, n.created_at
		  FROM neighbors n
		 WHERE n.archived = FALSE
		   AND NOT EXISTS (
		     SELECT 1 FROM billing_year_neighbors byn
		      WHERE byn.neighbor_id = n.id AND byn.billing_year_id = $1)
		 ORDER BY n.name, n.id`, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNeighborRows(rows)
}

func scanNeighborRows(rows *sql.Rows) ([]models.Neighbor, error) {
	var out []models.Neighbor
	for rows.Next() {
		var n models.Neighbor
		if err := rows.Scan(&n.ID, &n.Name, &n.Note, &n.Address, &n.TaxID, &n.Archived, &n.Created); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AddNeighborToYear links a neighbor to a billing year (idempotent).
func (s *Store) AddNeighborToYear(ctx context.Context, yearID, neighborID int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO billing_year_neighbors (billing_year_id, neighbor_id)
		 VALUES ($1,$2) ON CONFLICT DO NOTHING`, yearID, neighborID)
	return err
}

// ErrMembershipInUse reports that a neighbor still has records in a billing
// year; the concrete *MembershipInUseError names which kind.
var ErrMembershipInUse = errors.New("neighbor still has records in this year")

// MembershipInUseError names the first dependent record kind that blocks
// removing a neighbor from a year: "entries", "ledger", "payments",
// "invoices", "payment_plans", "beleg_sends" or "dunning_notices".
type MembershipInUseError struct{ Kind string }

func (e *MembershipInUseError) Error() string {
	return "neighbor still has " + e.Kind + " in this year"
}

// Is lets errors.Is(err, ErrMembershipInUse) match every kind.
func (e *MembershipInUseError) Is(target error) bool { return target == ErrMembershipInUse }

// membershipDependents lists every table whose rows belong to one account
// (year, neighbor), in the order they are reported. Voided, soft-deleted and
// canceled rows count too: they are retained history and would be orphaned the
// same way — invisible in every membership-based view and impossible to
// reverse, because every account writer requires the membership row.
var membershipDependents = []string{
	"entries", "neighbor_ledger", "payments", "invoices",
	"payment_plans", "beleg_sends", "dunning_notices",
}

// RemoveNeighborFromYear unlinks a neighbor from a billing year, but only while
// no record of any kind belongs to that account. The check and the DELETE run
// in ONE transaction under the account lock that every booking, ledger,
// payment, installment and document writer takes, so a concurrent write either
// commits first (and is seen here) or waits and then finds the membership gone.
// ErrNotFound when the neighbor is not a member of the year.
func (s *Store) RemoveNeighborFromYear(ctx context.Context, yearID, neighborID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	// Membership is administrative, not a booking: allowed in completed years
	// and for anonymized neighbors, exactly as before — the guard below is what
	// keeps it from touching history.
	ok, err := lockAccountBoundary(ctx, tx, yearID, neighborID, false, true)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	for _, table := range membershipDependents {
		var exists bool
		// table comes from the constant list above, never from input.
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE billing_year_id=$1 AND neighbor_id=$2)`, //nolint:gosec // G202: fixed table list
			yearID, neighborID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			kind := table
			if table == "neighbor_ledger" {
				kind = "ledger"
			}
			return &MembershipInUseError{Kind: kind}
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM billing_year_neighbors WHERE billing_year_id=$1 AND neighbor_id=$2`,
		yearID, neighborID); err != nil {
		return err
	}
	// A Zwischenstand link names the neighbor's account in this year; with the
	// account gone it must stop answering. Feedback keeps its rows (share_id
	// is SET NULL).
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statement_shares WHERE billing_year_id=$1 AND neighbor_id=$2`,
		yearID, neighborID); err != nil {
		return err
	}
	return tx.Commit()
}

// NeighborInYear reports whether a neighbor participates in a billing year.
func (s *Store) NeighborInYear(ctx context.Context, yearID, neighborID int64) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM billing_year_neighbors
		   WHERE billing_year_id=$1 AND neighbor_id=$2)`, yearID, neighborID).Scan(&exists)
	return exists, err
}

// CountEntriesForNeighborYear returns entries a neighbor has in a year.
func (s *Store) CountEntriesForNeighborYear(ctx context.Context, yearID, neighborID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM entries WHERE billing_year_id=$1 AND neighbor_id=$2`,
		yearID, neighborID).Scan(&n)
	return n, err
}

func scanBillingYear(sc scanner) (models.BillingYear, error) {
	var (
		y models.BillingYear
		b models.PriceBase
	)
	if err := sc.Scan(&y.ID, &y.Year, &y.BaseID, &y.Label, &y.Status, &y.Created,
		&b.ID, &b.Year, &b.Name, &b.Locked, &b.Created, &b.BillingIncrementH, &b.MinimumH); err != nil {
		return y, err
	}
	y.Base = &b
	return y, nil
}
