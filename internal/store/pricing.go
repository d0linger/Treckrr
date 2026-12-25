package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// ---- Price bases ---------------------------------------------------------

// ErrBaseLocked refuses a catalog change in a locked pricing basis.
var ErrBaseLocked = errors.New("price basis is locked")

// ErrBaseChanged refuses to copy a price basis that is not as the operator saw it.
var ErrBaseChanged = errors.New("price basis changed since preview")

// inUnlockedBase runs one catalog write of baseID in a transaction that holds
// the basis row FOR SHARE: a concurrent SetBaseLocked waits for the write, and
// a lock committed first refuses it with ErrBaseLocked. The write must bind
// every row it touches to baseID, so an ID from another basis — which carries
// its own lock — matches nothing and reports ErrNotFound.
func (s *Store) inUnlockedBase(ctx context.Context, baseID int64, write func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	err = tx.QueryRowContext(ctx, `SELECT locked FROM price_bases WHERE id=$1 FOR SHARE`, baseID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if locked {
		return ErrBaseLocked
	}
	if err := write(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// matchedRow maps an UPDATE or DELETE that matched no row to ErrNotFound.
func matchedRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListBases returns all pricing bases, newest year first.
func (s *Store) ListBases(ctx context.Context) ([]models.PriceBase, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, year, name, locked, created_at, billing_increment_h, minimum_h FROM price_bases ORDER BY year DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.PriceBase
	for rows.Next() {
		var b models.PriceBase
		if err := rows.Scan(&b.ID, &b.Year, &b.Name, &b.Locked, &b.Created, &b.BillingIncrementH, &b.MinimumH); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetBase returns a single pricing basis by id.
func (s *Store) GetBase(ctx context.Context, id int64) (*models.PriceBase, error) {
	var b models.PriceBase
	err := s.db.QueryRowContext(ctx,
		`SELECT id, year, name, locked, created_at, billing_increment_h, minimum_h FROM price_bases WHERE id=$1`, id).
		Scan(&b.ID, &b.Year, &b.Name, &b.Locked, &b.Created, &b.BillingIncrementH, &b.MinimumH)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &b, err
}

// BaseRevision names the state of a price basis: when its billing rule or one of
// its tractors, load levels, machines or surcharges last changed, or a price
// agreement of any neighbor, and what its rigs consist of. A changed rig leaves no
// time behind, because that would ask for a recalculation although no price
// changed.
func (s *Store) BaseRevision(ctx context.Context, id int64) (string, error) {
	var revision string
	err := s.db.QueryRowContext(ctx, baseRevisionSQL, id).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return revision, err
}

const baseRevisionSQL = `
	SELECT json_build_array(b.items_updated_at, (
	       SELECT json_agg(json_build_array(g.id, g.name, g.sort_order, g.tractor_id, g.load_level_id,
	              ARRAY(SELECT machine_id FROM gespann_machines WHERE gespann_id = g.id ORDER BY machine_id)) ORDER BY g.id)
	         FROM gespanne g WHERE g.base_id = b.id))
	  FROM price_bases b WHERE b.id=$1`

// LatestBase returns the base with the highest year, or ErrNotFound.
func (s *Store) LatestBase(ctx context.Context) (*models.PriceBase, error) {
	var b models.PriceBase
	err := s.db.QueryRowContext(ctx,
		`SELECT id, year, name, locked, created_at, billing_increment_h, minimum_h FROM price_bases ORDER BY year DESC LIMIT 1`).
		Scan(&b.ID, &b.Year, &b.Name, &b.Locked, &b.Created, &b.BillingIncrementH, &b.MinimumH)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &b, err
}

// SetBaseLocked freezes or unfreezes a base.
func (s *Store) SetBaseLocked(ctx context.Context, id int64, locked bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE price_bases SET locked=$1 WHERE id=$2`, locked, id)
	return err
}

// CreateEmptyBase inserts a bare pricing basis for a year.
func (s *Store) CreateEmptyBase(ctx context.Context, year int, name string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO price_bases (year, name) VALUES ($1,$2) RETURNING id`, year, name).Scan(&id)
	return id, err
}

// UpdateBaseBillingRule sets the billing increment and minimum of an unlocked
// basis; a locked basis is left unchanged (ErrNotFound).
func (s *Store) UpdateBaseBillingRule(ctx context.Context, id int64, increment, minimum decimal.Decimal) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE price_bases SET billing_increment_h=$1, minimum_h=$2 WHERE id=$3 AND NOT locked`, increment, minimum, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateBase renames a basis and updates its "valid from" year. A locked basis
// keeps its year, which decides where its prices apply (ErrBaseLocked).
func (s *Store) UpdateBase(ctx context.Context, id int64, year int, name string) error {
	err := matchedRow(s.db.ExecContext(ctx,
		`UPDATE price_bases SET year=$1, name=$2 WHERE id=$3 AND (NOT locked OR year=$1)`, year, name, id))
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	if _, err := s.GetBase(ctx, id); err != nil {
		return err
	}
	return ErrBaseLocked
}

// BaseInUse reports whether any billing year references the basis.
func (s *Store) BaseInUse(ctx context.Context, id int64) (bool, error) {
	var inUse bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM billing_years WHERE base_id=$1)`, id).Scan(&inUse)
	return inUse, err
}

// DeleteBase removes a basis and all its items/gespanne. Callers must ensure it
// is not referenced by a billing year first (see BaseInUse).
func (s *Store) DeleteBase(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM price_bases WHERE id=$1`, id)
	return err
}

// CloneBase creates a new base for newYear copying all load levels, tractors,
// machines and gespanne from the source base, read from a single snapshot. The
// source is left unchanged.
func (s *Store) CloneBase(ctx context.Context, srcBaseID int64, newYear int, name string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var newID int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO price_bases (year, name, billing_increment_h, minimum_h)
		 SELECT $1, $2, billing_increment_h, minimum_h FROM price_bases WHERE id = $3 RETURNING id`, newYear, name, srcBaseID).
		Scan(&newID); err != nil {
		return 0, fmt.Errorf("create base: %w", err)
	}

	// Copy load levels, remembering old->new id mapping.
	loadMap, err := copyRows(ctx, tx,
		`SELECT id, name, cost_per_ps, sort_order FROM load_levels WHERE base_id=$1`,
		srcBaseID,
		func(scan func(...any) error) (int64, func(int64) (int64, error), error) {
			var oldID int64
			var name string
			var cost decimal.Decimal
			var sort int
			if err := scan(&oldID, &name, &cost, &sort); err != nil {
				return 0, nil, err
			}
			insert := func(nb int64) (int64, error) {
				var nid int64
				err := tx.QueryRowContext(ctx,
					`INSERT INTO load_levels (base_id,name,cost_per_ps,sort_order)
					 VALUES ($1,$2,$3,$4) RETURNING id`, nb, name, cost, sort).Scan(&nid)
				return nid, err
			}
			return oldID, insert, nil
		}, newID)
	if err != nil {
		return 0, fmt.Errorf("copy load levels: %w", err)
	}

	tractorMap, err := copyRows(ctx, tx,
		`SELECT id FROM tractors WHERE base_id=$1`, srcBaseID,
		func(scan func(...any) error) (int64, func(int64) (int64, error), error) {
			var oldID int64
			if err := scan(&oldID); err != nil {
				return 0, nil, err
			}
			insert := func(nb int64) (int64, error) {
				var nid int64
				err := tx.QueryRowContext(ctx,
					`INSERT INTO tractors (base_id, ident, name, ps, active, sort_order, lineage_id)
					 SELECT $1, ident, name, ps, active, sort_order, `+lineageOf+`
					   FROM tractors src WHERE id=$2 RETURNING id`, nb, oldID).Scan(&nid)
				return nid, err
			}
			return oldID, insert, nil
		}, newID)
	if err != nil {
		return 0, fmt.Errorf("copy tractors: %w", err)
	}

	machineMap, err := copyRows(ctx, tx,
		`SELECT id FROM machines WHERE base_id=$1`, srcBaseID,
		func(scan func(...any) error) (int64, func(int64) (int64, error), error) {
			var oldID int64
			if err := scan(&oldID); err != nil {
				return 0, nil, err
			}
			insert := func(nb int64) (int64, error) {
				var nid int64
				err := tx.QueryRowContext(ctx,
					`INSERT INTO machines (base_id, name, working_width, cost_per_ab, active, category, sort_order,
					        self_cost_per_h, acquisition_cost, residual_value, useful_years, annual_hours,
					        fuel_cost_per_h, annual_maintenance, annual_insurance, annual_other_cost, lineage_id)
					 SELECT $1, name, working_width, cost_per_ab, active, category, sort_order,
					        self_cost_per_h, acquisition_cost, residual_value, useful_years, annual_hours,
					        fuel_cost_per_h, annual_maintenance, annual_insurance, annual_other_cost, `+lineageOf+`
					   FROM machines src WHERE id=$2 RETURNING id`, nb, oldID).Scan(&nid)
				return nid, err
			}
			return oldID, insert, nil
		}, newID)
	if err != nil {
		return 0, fmt.Errorf("copy machines: %w", err)
	}

	// Copy gespanne, remapping tractor/load references, then their machines.
	grows, err := tx.QueryContext(ctx,
		`SELECT id, name, tractor_id, load_level_id, sort_order, `+lineageOf+` FROM gespanne src WHERE base_id=$1`, srcBaseID)
	if err != nil {
		return 0, err
	}
	type gcopy struct {
		oldID       int64
		name        string
		tractorID   sql.NullInt64
		loadLevelID sql.NullInt64
		sortOrder   int
		lineageID   int64
	}
	var gs []gcopy
	for grows.Next() {
		var g gcopy
		if err := grows.Scan(&g.oldID, &g.name, &g.tractorID, &g.loadLevelID, &g.sortOrder, &g.lineageID); err != nil {
			_ = grows.Close()
			return 0, err
		}
		gs = append(gs, g)
	}
	// A driver error mid-iteration makes Next() return false, so the loop exits
	// normally and the copy would commit a SILENTLY TRUNCATED set of gespanne.
	// rows.Err() is the only way to tell "done" from "broke".
	if err := grows.Err(); err != nil {
		_ = grows.Close()
		return 0, fmt.Errorf("copy gespanne: %w", err)
	}
	_ = grows.Close()

	for _, g := range gs {
		var newTractor, newLoad sql.NullInt64
		if g.tractorID.Valid {
			if v, ok := tractorMap[g.tractorID.Int64]; ok {
				newTractor = sql.NullInt64{Int64: v, Valid: true}
			}
		}
		if g.loadLevelID.Valid {
			if v, ok := loadMap[g.loadLevelID.Int64]; ok {
				newLoad = sql.NullInt64{Int64: v, Valid: true}
			}
		}
		var newGID int64
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO gespanne (base_id,name,tractor_id,load_level_id,sort_order,lineage_id)
			 VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`, newID, g.name, newTractor, newLoad, g.sortOrder, g.lineageID).
			Scan(&newGID); err != nil {
			return 0, fmt.Errorf("copy gespann: %w", err)
		}
		mrows, err := tx.QueryContext(ctx,
			`SELECT machine_id FROM gespann_machines WHERE gespann_id=$1`, g.oldID)
		if err != nil {
			return 0, err
		}
		var oldMachineIDs []int64
		for mrows.Next() {
			var mid int64
			if err := mrows.Scan(&mid); err != nil {
				_ = mrows.Close()
				return 0, err
			}
			oldMachineIDs = append(oldMachineIDs, mid)
		}
		// Same reason as above: without this, a broken read silently drops machine
		// assignments from the copied rig.
		if err := mrows.Err(); err != nil {
			_ = mrows.Close()
			return 0, fmt.Errorf("copy gespann machines: %w", err)
		}
		_ = mrows.Close()
		for _, oldM := range oldMachineIDs {
			if newM, ok := machineMap[oldM]; ok {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO gespann_machines (gespann_id,machine_id) VALUES ($1,$2)`,
					newGID, newM); err != nil {
					return 0, err
				}
			}
		}
	}

	if _, err := copyFuelAdjustments(ctx, tx, srcBaseID, newID, newYear); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return newID, nil
}

// copyRows runs a select against the source base and, for each row, inserts a
// copy into newBaseID via the provided closure, returning an old->new id map.
func copyRows(
	ctx context.Context,
	tx *sql.Tx,
	query string,
	srcBaseID int64,
	handle func(scan func(...any) error) (oldID int64, insert func(newBase int64) (int64, error), err error),
	newBaseID int64,
) (map[int64]int64, error) {
	rows, err := tx.QueryContext(ctx, query, srcBaseID)
	if err != nil {
		return nil, err
	}
	type pending struct {
		oldID  int64
		insert func(int64) (int64, error)
	}
	var items []pending
	for rows.Next() {
		oldID, insert, err := handle(rows.Scan)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		items = append(items, pending{oldID: oldID, insert: insert})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	mapping := make(map[int64]int64, len(items))
	for _, it := range items {
		newID, err := it.insert(newBaseID)
		if err != nil {
			return nil, err
		}
		mapping[it.oldID] = newID
	}
	return mapping, nil
}
