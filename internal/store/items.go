package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// RigPartError refuses to delete a catalog item that rigs still use. The foreign
// keys would only drop it from the rig, which then books at a lower rate.
type RigPartError struct{ Rigs []string }

func (e *RigPartError) Error() string {
	return "still part of rig " + strings.Join(e.Rigs, ", ")
}

// refuseRigPart returns a RigPartError when rigsQuery names a rig for the item.
// lockQuery locks the item first: saving a rig takes a key-share lock on its
// parts, so a concurrent one is either seen here or fails.
func refuseRigPart(ctx context.Context, tx *sql.Tx, lockQuery, rigsQuery string, id, baseID int64) error {
	if _, err := tx.ExecContext(ctx, lockQuery, id, baseID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, rigsQuery, id, baseID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var rigs []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		rigs = append(rigs, name)
	}
	if err := rows.Err(); err != nil || len(rigs) == 0 {
		return err
	}
	return &RigPartError{Rigs: rigs}
}

// ---- Load levels ---------------------------------------------------------

// ListLoadLevels returns the load levels of a base, ordered.
func (s *Store) ListLoadLevels(ctx context.Context, baseID int64) ([]models.LoadLevel, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, base_id, name, cost_per_ps, sort_order
		   FROM load_levels WHERE base_id=$1 ORDER BY sort_order, name`, baseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.LoadLevel
	for rows.Next() {
		var l models.LoadLevel
		if err := rows.Scan(&l.ID, &l.BaseID, &l.Name, &l.CostPerPS, &l.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// GetLoadLevel returns one load level by id.
func (s *Store) GetLoadLevel(ctx context.Context, id int64) (*models.LoadLevel, error) {
	var l models.LoadLevel
	err := s.db.QueryRowContext(ctx,
		`SELECT id, base_id, name, cost_per_ps, sort_order FROM load_levels WHERE id=$1`, id).
		Scan(&l.ID, &l.BaseID, &l.Name, &l.CostPerPS, &l.SortOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &l, err
}

// CreateLoadLevel inserts a load level into an unlocked base.
func (s *Store) CreateLoadLevel(ctx context.Context, baseID int64, name string, cost decimal.Decimal, sort int) (int64, error) {
	var id int64
	err := s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`INSERT INTO load_levels (base_id,name,cost_per_ps,sort_order) VALUES ($1,$2,$3,$4) RETURNING id`,
			baseID, name, cost, sort).Scan(&id)
	})
	return id, err
}

// UpdateLoadLevel updates a load level of an unlocked base.
func (s *Store) UpdateLoadLevel(ctx context.Context, baseID, id int64, name string, cost decimal.Decimal, sort int) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return matchedRow(tx.ExecContext(ctx,
			`UPDATE load_levels SET name=$1, cost_per_ps=$2, sort_order=$3 WHERE id=$4 AND base_id=$5`,
			name, cost, sort, id, baseID))
	})
}

// DeleteLoadLevel removes a load level of an unlocked base.
func (s *Store) DeleteLoadLevel(ctx context.Context, baseID, id int64) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		if err := refuseRigPart(ctx, tx, `SELECT id FROM load_levels WHERE id=$1 AND base_id=$2 FOR UPDATE`,
			`SELECT name FROM gespanne WHERE load_level_id=$1 AND base_id=$2 ORDER BY name`, id, baseID); err != nil {
			return err
		}
		return matchedRow(tx.ExecContext(ctx, `DELETE FROM load_levels WHERE id=$1 AND base_id=$2`, id, baseID))
	})
}

// ---- Tractors ------------------------------------------------------------

const tractorCols = `id, base_id, ident, name, ps, active, sort_order`

// ListTractors returns all tractors of a base (active and inactive).
func (s *Store) ListTractors(ctx context.Context, baseID int64) ([]models.Tractor, error) {
	return s.queryTractors(ctx,
		`SELECT `+tractorCols+` FROM tractors WHERE base_id=$1 ORDER BY active DESC, sort_order, ident`,
		baseID)
}

// ListActiveTractors returns only the active tractors of a base (for bookings).
func (s *Store) ListActiveTractors(ctx context.Context, baseID int64) ([]models.Tractor, error) {
	return s.queryTractors(ctx,
		`SELECT `+tractorCols+` FROM tractors WHERE base_id=$1 AND active ORDER BY sort_order, ident`,
		baseID)
}

func (s *Store) queryTractors(ctx context.Context, query string, args ...any) ([]models.Tractor, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Tractor
	for rows.Next() {
		var t models.Tractor
		if err := rows.Scan(&t.ID, &t.BaseID, &t.Ident, &t.Name, &t.PS, &t.Active, &t.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetTractor returns a tractor by id.
func (s *Store) GetTractor(ctx context.Context, id int64) (*models.Tractor, error) {
	var t models.Tractor
	err := s.db.QueryRowContext(ctx,
		`SELECT `+tractorCols+` FROM tractors WHERE id=$1`, id).
		Scan(&t.ID, &t.BaseID, &t.Ident, &t.Name, &t.PS, &t.Active, &t.SortOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &t, err
}

// SetTractorActive activates or deactivates a tractor of an unlocked base.
func (s *Store) SetTractorActive(ctx context.Context, baseID, id int64, active bool) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return matchedRow(tx.ExecContext(ctx, `UPDATE tractors SET active=$1 WHERE id=$2 AND base_id=$3`, active, id, baseID))
	})
}

// CreateTractor inserts a tractor into an unlocked base.
func (s *Store) CreateTractor(ctx context.Context, baseID int64, ident, name string, ps decimal.Decimal, sortOrder int) (int64, error) {
	var id int64
	err := s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`INSERT INTO tractors (base_id,ident,name,ps,sort_order) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
			baseID, ident, name, ps, sortOrder).Scan(&id)
	})
	return id, err
}

// UpdateTractor updates a tractor of an unlocked base.
func (s *Store) UpdateTractor(ctx context.Context, baseID, id int64, ident, name string, ps decimal.Decimal, sortOrder int) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return matchedRow(tx.ExecContext(ctx,
			`UPDATE tractors SET ident=$1, name=$2, ps=$3, sort_order=$4 WHERE id=$5 AND base_id=$6`,
			ident, name, ps, sortOrder, id, baseID))
	})
}

// DeleteTractor removes a tractor of an unlocked base.
func (s *Store) DeleteTractor(ctx context.Context, baseID, id int64) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		if err := refuseRigPart(ctx, tx, `SELECT id FROM tractors WHERE id=$1 AND base_id=$2 FOR UPDATE`,
			`SELECT name FROM gespanne WHERE tractor_id=$1 AND base_id=$2 ORDER BY name`, id, baseID); err != nil {
			return err
		}
		return matchedRow(tx.ExecContext(ctx, `DELETE FROM tractors WHERE id=$1 AND base_id=$2`, id, baseID))
	})
}

// ---- Machines ------------------------------------------------------------

const machineCols = `id, base_id, name, working_width, cost_per_ab, active, category, sort_order, self_cost_per_h,
	acquisition_cost, residual_value, useful_years, annual_hours, fuel_cost_per_h,
	annual_maintenance, annual_insurance, annual_other_cost`

// ListMachines returns all machines of a base (active and inactive).
func (s *Store) ListMachines(ctx context.Context, baseID int64) ([]models.Machine, error) {
	return s.queryMachines(ctx,
		`SELECT `+machineCols+` FROM machines WHERE base_id=$1 ORDER BY active DESC, sort_order, name`, baseID)
}

// ListActiveMachines returns only the active machines of a base (for bookings).
func (s *Store) ListActiveMachines(ctx context.Context, baseID int64) ([]models.Machine, error) {
	return s.queryMachines(ctx,
		`SELECT `+machineCols+` FROM machines WHERE base_id=$1 AND active ORDER BY sort_order, name`, baseID)
}

func (s *Store) queryMachines(ctx context.Context, query string, args ...any) ([]models.Machine, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Machine
	for rows.Next() {
		var m models.Machine
		if err := rows.Scan(&m.ID, &m.BaseID, &m.Name, &m.WorkingWidth, &m.CostPerAB,
			&m.Active, &m.Category, &m.SortOrder, &m.SelfCostPerH,
			&m.AcquisitionCost, &m.ResidualValue, &m.UsefulYears, &m.AnnualHours, &m.FuelCostPerH,
			&m.AnnualMaintenance, &m.AnnualInsurance, &m.AnnualOtherCost); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpdateMachineCostModel stores calculation assumptions for a machine in the
// selected unlocked base and optionally applies the proposal in the same
// statement.
func (s *Store) UpdateMachineCostModel(ctx context.Context, baseID int64, machine models.Machine, apply bool) error {
	proposal, ok := machine.CalculatedSelfCost()
	if apply && !ok {
		return errors.New("machine self-cost assumptions incomplete")
	}
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return matchedRow(tx.ExecContext(ctx, `UPDATE machines SET acquisition_cost=$1, residual_value=$2,
			useful_years=$3, annual_hours=$4, fuel_cost_per_h=$5, annual_maintenance=$6,
			annual_insurance=$7, annual_other_cost=$8,
			self_cost_per_h=CASE WHEN $9 THEN $10 ELSE self_cost_per_h END WHERE id=$11 AND base_id=$12`,
			machine.AcquisitionCost, machine.ResidualValue, machine.UsefulYears, machine.AnnualHours,
			machine.FuelCostPerH, machine.AnnualMaintenance, machine.AnnualInsurance,
			machine.AnnualOtherCost, apply, proposal, machine.ID, baseID))
	})
}

// SetMachineActive activates or deactivates a machine of an unlocked base.
func (s *Store) SetMachineActive(ctx context.Context, baseID, id int64, active bool) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return matchedRow(tx.ExecContext(ctx, `UPDATE machines SET active=$1 WHERE id=$2 AND base_id=$3`, active, id, baseID))
	})
}

// MachineCategories returns the distinct non-empty categories used in a base.
func (s *Store) MachineCategories(ctx context.Context, baseID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT category FROM machines WHERE base_id=$1 AND category <> '' ORDER BY category`, baseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MachinesByIDs returns machines matching the id list, ordered by name.
func (s *Store) MachinesByIDs(ctx context.Context, ids []int64) ([]models.Machine, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "$" + strconv.Itoa(i+1)
		args[i] = id
	}
	query := `SELECT ` + machineCols + ` FROM machines
	           WHERE id IN (` + strings.Join(placeholders, ",") + `) ORDER BY sort_order, name`
	return s.queryMachines(ctx, query, args...)
}

// CreateMachine inserts a machine into an unlocked base.
func (s *Store) CreateMachine(ctx context.Context, baseID int64, name string, width, cost decimal.Decimal, category string, sortOrder int, selfCost decimal.Decimal) (int64, error) {
	var id int64
	err := s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`INSERT INTO machines (base_id,name,working_width,cost_per_ab,category,sort_order,self_cost_per_h)
			 VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			baseID, name, width, cost, category, sortOrder, selfCost).Scan(&id)
	})
	return id, err
}

// UpdateMachine updates a machine of an unlocked base.
func (s *Store) UpdateMachine(ctx context.Context, baseID, id int64, name string, width, cost decimal.Decimal, category string, sortOrder int, selfCost decimal.Decimal) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return matchedRow(tx.ExecContext(ctx,
			`UPDATE machines SET name=$1, working_width=$2, cost_per_ab=$3, category=$4, sort_order=$5,
			        self_cost_per_h=$7 WHERE id=$6 AND base_id=$8`,
			name, width, cost, category, sortOrder, id, selfCost, baseID))
	})
}

// DeleteMachine removes a machine of an unlocked base.
func (s *Store) DeleteMachine(ctx context.Context, baseID, id int64) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		if err := refuseRigPart(ctx, tx, `SELECT id FROM machines WHERE id=$1 AND base_id=$2 FOR UPDATE`,
			`SELECT g.name FROM gespanne g JOIN gespann_machines m ON m.gespann_id=g.id
			WHERE m.machine_id=$1 AND g.base_id=$2 ORDER BY g.name`, id, baseID); err != nil {
			return err
		}
		return matchedRow(tx.ExecContext(ctx, `DELETE FROM machines WHERE id=$1 AND base_id=$2`, id, baseID))
	})
}
