package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/d0linger/treckrr/internal/models"
)

// ListFuelAdjustments returns all versions for a price basis, newest first.
func (s *Store) ListFuelAdjustments(ctx context.Context, baseID int64) ([]models.FuelAdjustment, error) {
	return listFuelAdjustments(ctx, s.db, baseID)
}

func listFuelAdjustments(ctx context.Context, query statementQueryer, baseID int64) ([]models.FuelAdjustment, error) {
	rows, err := query.QueryContext(ctx, `
		SELECT id, base_id, effective_from, label, amount_per_h, created_at, updated_at
		  FROM fuel_adjustments
		 WHERE base_id=$1
		 ORDER BY effective_from DESC, id DESC`, baseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.FuelAdjustment
	for rows.Next() {
		var adjustment models.FuelAdjustment
		if err := rows.Scan(&adjustment.ID, &adjustment.BaseID, &adjustment.EffectiveFrom,
			&adjustment.Label, &adjustment.AmountPerH, &adjustment.Created, &adjustment.Updated); err != nil {
			return nil, err
		}
		out = append(out, adjustment)
	}
	return out, rows.Err()
}

// FuelAdjustmentAt returns the latest version effective on the booking date.
func (s *Store) FuelAdjustmentAt(ctx context.Context, baseID int64, date time.Time) (*models.FuelAdjustment, error) {
	var adjustment models.FuelAdjustment
	err := s.db.QueryRowContext(ctx, `
		SELECT id, base_id, effective_from, label, amount_per_h, created_at, updated_at
		  FROM fuel_adjustments
		 WHERE base_id=$1 AND effective_from <= $2
		 ORDER BY effective_from DESC, id DESC
		 LIMIT 1`, baseID, date).Scan(
		&adjustment.ID, &adjustment.BaseID, &adjustment.EffectiveFrom, &adjustment.Label,
		&adjustment.AmountPerH, &adjustment.Created, &adjustment.Updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &adjustment, err
}

// SaveFuelAdjustment creates or updates one version within an unlocked price
// basis.
func (s *Store) SaveFuelAdjustment(ctx context.Context, adjustment *models.FuelAdjustment) error {
	return s.inUnlockedBase(ctx, adjustment.BaseID, func(tx *sql.Tx) error {
		if adjustment.ID == 0 {
			return tx.QueryRowContext(ctx, `
				INSERT INTO fuel_adjustments (base_id, effective_from, label, amount_per_h)
				VALUES ($1,$2,$3,$4)
				RETURNING id`, adjustment.BaseID, adjustment.EffectiveFrom, adjustment.Label,
				adjustment.AmountPerH).Scan(&adjustment.ID)
		}
		return matchedRow(tx.ExecContext(ctx, `
			UPDATE fuel_adjustments
			   SET effective_from=$1, label=$2, amount_per_h=$3, updated_at=now()
			 WHERE id=$4 AND base_id=$5`, adjustment.EffectiveFrom, adjustment.Label,
			adjustment.AmountPerH, adjustment.ID, adjustment.BaseID))
	})
}

// DeleteFuelAdjustment removes one version belonging to the selected unlocked
// basis.
func (s *Store) DeleteFuelAdjustment(ctx context.Context, baseID, id int64) error {
	return s.inUnlockedBase(ctx, baseID, func(tx *sql.Tx) error {
		return matchedRow(tx.ExecContext(ctx,
			`DELETE FROM fuel_adjustments WHERE id=$1 AND base_id=$2`, id, baseID))
	})
}

// EffectiveFuelAdjustment selects the latest applicable version from any
// ordering. It is shared by bulk repricing so it can load all versions once.
func EffectiveFuelAdjustment(adjustments []models.FuelAdjustment, date time.Time) *models.FuelAdjustment {
	var selected *models.FuelAdjustment
	for i := range adjustments {
		candidate := &adjustments[i]
		if candidate.EffectiveFrom.After(date) {
			continue
		}
		if selected == nil || candidate.EffectiveFrom.After(selected.EffectiveFrom) ||
			(candidate.EffectiveFrom.Equal(selected.EffectiveFrom) && candidate.ID > selected.ID) {
			selected = candidate
		}
	}
	return selected
}

// CarriedFuelAdjustments returns the versions that a copy of a basis for the
// given year keeps, oldest first: the one in force on 1 January, dated to that
// day, and every later one unchanged. Versions replaced before then no longer
// count there. Leaving one of these out would change prices without a word.
func CarriedFuelAdjustments(adjustments []models.FuelAdjustment, year int) []models.FuelAdjustment {
	start := time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
	var carried []models.FuelAdjustment
	if current := EffectiveFuelAdjustment(adjustments, start); current != nil {
		rebased := *current
		rebased.EffectiveFrom = start
		carried = append(carried, rebased)
	}
	for _, adjustment := range adjustments {
		if adjustment.EffectiveFrom.After(start) {
			carried = append(carried, adjustment)
		}
	}
	slices.SortFunc(carried, func(a, b models.FuelAdjustment) int { return a.EffectiveFrom.Compare(b.EffectiveFrom) })
	return carried
}

// copyFuelAdjustments gives the copy of a basis the versions that
// CarriedFuelAdjustments keeps and returns them.
func copyFuelAdjustments(ctx context.Context, tx *sql.Tx, sourceID, copyID int64, year int) ([]models.FuelAdjustment, error) {
	adjustments, err := listFuelAdjustments(ctx, tx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("copy fuel adjustments: %w", err)
	}
	carried := CarriedFuelAdjustments(adjustments, year)
	for _, adjustment := range carried {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO fuel_adjustments (base_id, effective_from, label, amount_per_h)
			VALUES ($1,$2,$3,$4)`, copyID, adjustment.EffectiveFrom, adjustment.Label, adjustment.AmountPerH); err != nil {
			return nil, fmt.Errorf("copy fuel adjustment: %w", err)
		}
	}
	return carried, nil
}
