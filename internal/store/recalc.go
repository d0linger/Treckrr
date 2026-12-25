package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/calc"
	"github.com/d0linger/treckrr/internal/models"
)

// Recalc apply outcomes that the caller distinguishes from a generic failure.
var (
	// ErrYearCompleted: the year was closed before the write ran.
	ErrYearCompleted = errors.New("billing year is completed")
	// ErrRecalcConflict: a booking changed between preview and apply.
	ErrRecalcConflict = errors.New("booking changed since preview")
)

// RecalcRow is one booking's before/after when re-pricing it against the current
// values of its billing year's basis. Changed covers money or adjustment
// snapshot changes; unrelated label reordering alone does not count. NewHours
// is Hours billed by the basis' increment and minimum (equal to Hours without a
// rule or when the booking already satisfies it). PriceTerm* is the neighbor's
// standing price term effective on the booking date, already in NewRate.
// Unresolved is a rig that the basis does not have (any more): nobody can say
// what the booking would cost today, so it stays as it is. Behind means that
// nobody has compared or confirmed the price since the basis changed.
type RecalcRow struct {
	EntryID             int64
	Date                time.Time
	NeighborID          int64
	NeighborName        string
	TaskLabel           string
	Hours               decimal.Decimal
	NewHours            decimal.Decimal
	OldRate             decimal.Decimal
	OldCost             decimal.Decimal
	NewRate             decimal.Decimal
	NewCost             decimal.Decimal
	FuelAdjustmentLabel string
	FuelAdjustmentPerH  decimal.Decimal
	PriceTermLabel      string
	PriceTermPct        decimal.Decimal
	PriceTermPerH       decimal.Decimal
	TractorLabel        string
	LoadLabel           string
	MachineLabels       string
	Changed             bool
	Unresolved          bool
	Behind              bool
}

// Unconfirmed reports whether the operator has yet to confirm the price of a
// booking that the basis cannot price.
func (r RecalcRow) Unconfirmed() bool { return r.Unresolved && r.Behind }

// RecalcPreview recomputes each non-voided booking of a year (optionally a single
// neighbor) from the current values of the year's basis items — same tractor/
// load/machines as booked, current prices — without writing. Bookings whose
// items no longer resolve (missing, or of another basis) are returned unchanged.
// Those of an erased neighbor are left out: nothing may change them any more.
func (s *Store) RecalcPreview(ctx context.Context, yearID int64, neighborID *int64) ([]RecalcRow, error) {
	year, err := s.GetBillingYear(ctx, yearID)
	if err != nil {
		return nil, err
	}
	tractors, err := s.ListTractors(ctx, year.BaseID)
	if err != nil {
		return nil, err
	}
	loads, err := s.ListLoadLevels(ctx, year.BaseID)
	if err != nil {
		return nil, err
	}
	machines, err := s.ListMachines(ctx, year.BaseID)
	if err != nil {
		return nil, err
	}
	adjustments, err := s.ListFuelAdjustments(ctx, year.BaseID)
	if err != nil {
		return nil, err
	}
	terms := map[int64][]models.PriceTerm{}
	if neighborID != nil {
		terms[*neighborID], err = s.ListPriceTerms(ctx, *neighborID)
	} else {
		terms, err = s.PriceTermsByNeighbor(ctx)
	}
	if err != nil {
		return nil, err
	}
	tByID := make(map[int64]models.Tractor, len(tractors))
	for _, t := range tractors {
		tByID[t.ID] = t
	}
	lByID := make(map[int64]models.LoadLevel, len(loads))
	for _, l := range loads {
		lByID[l.ID] = l
	}
	mByID := make(map[int64]models.Machine, len(machines))
	for _, m := range machines {
		mByID[m.ID] = m
	}

	var entries []models.Entry
	if neighborID != nil {
		entries, err = s.ListEntries(ctx, *neighborID, yearID)
	} else {
		entries, err = s.ListEntriesByYear(ctx, yearID)
	}
	if err != nil {
		return nil, err
	}

	emMap, err := s.entryMachineIDs(ctx, yearID, neighborID)
	if err != nil {
		return nil, err
	}
	behind, err := s.PricedBeforeBasis(ctx, yearID, neighborID)
	if err != nil {
		return nil, err
	}
	ns, err := s.ListNeighbors(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[int64]string, len(ns))
	erased := make(map[int64]bool)
	for _, n := range ns {
		names[n.ID], erased[n.ID] = n.Name, n.Anonymized
	}

	out := make([]RecalcRow, 0, len(entries))
	for _, e := range entries {
		if e.Voided || e.InvoiceLocked || erased[e.NeighborID] {
			continue
		}
		row := RecalcRow{
			EntryID: e.ID, Date: e.Date, NeighborID: e.NeighborID, NeighborName: names[e.NeighborID],
			TaskLabel: e.TaskLabel, Hours: e.Hours, NewHours: e.Hours,
			OldRate: e.HourlyRate, OldCost: e.Cost, NewRate: e.HourlyRate, NewCost: e.Cost,
			TractorLabel: e.TractorLabel, LoadLabel: e.LoadLabel, MachineLabels: e.MachineLabels,
			Behind: behind[e.ID],
		}
		// Machines-only bookings (customer's own tractor) carry no tractor id and
		// must still be repriced: skipping them left them frozen at their original
		// rate while every other booking followed the basis.
		//
		// QUANTITY bookings also carry no tractor id, and they must NOT be touched:
		// their price is the unit price the user typed, not something derived from
		// the basis. Repricing one as if it were a rig yields rate 0 and cost 0 —
		// applying that would wipe every Pauschale/ha/Ballen booking to zero. The
		// old tractor guard excluded them by accident; this excludes them on purpose.
		//
		// Deleting a tractor or load level clears the booking's reference but keeps
		// its label. Such a booking had a rig that no longer resolves; pricing it as
		// machines-only would silently drop the tractor's share. The same goes for
		// the machines: a series keeps booking those of its template, also in a year
		// that runs on a copy of the basis.
		hourly := e.Unit == "" || e.Unit == "h"
		priceable := hourly && e.TractorID == nil && e.LoadLevelID == nil &&
			e.TractorLabel == "" && e.LoadLabel == "" && len(emMap[e.ID]) > 0
		var t *models.Tractor
		var l *models.LoadLevel
		if hourly && e.TractorID != nil && e.LoadLevelID != nil {
			tv, tok := tByID[*e.TractorID]
			lv, lok := lByID[*e.LoadLevelID]
			if tok && lok {
				t, l, priceable = &tv, &lv, true
			}
		}
		var ms []models.Machine
		mnames := make([]string, 0)
		for _, mid := range emMap[e.ID] {
			if m, ok := mByID[mid]; ok {
				ms = append(ms, m)
				mnames = append(mnames, m.Name)
			}
		}
		if len(ms) < len(emMap[e.ID]) || len(ms) == 0 && e.MachineLabels != "" {
			priceable = false
		}
		// Machine labels alone may be an agreed rate for equipment outside the basis.
		row.Unresolved = hourly && !priceable &&
			(e.TractorID != nil || e.TractorLabel != "" || e.LoadLabel != "" || len(emMap[e.ID]) > 0)
		if priceable {
			adjustment := EffectiveFuelAdjustment(adjustments, e.Date)
			adjustmentAmount := decimal.Zero
			adjustmentLabel := ""
			if adjustment != nil && adjustment.AmountPerH.IsPositive() {
				adjustmentAmount = adjustment.AmountPerH
				adjustmentLabel = adjustment.Label
			}
			rate, term := applyPriceTermRate(calc.NewAdjustedRateBreakdown(t, l, ms, adjustmentAmount).HourlyRate,
				models.EffectivePriceTerm(terms[e.NeighborID], e.Date))
			hours := e.Hours
			if year.Base != nil {
				hours = year.Base.BilledHours(hours)
			}
			cost := calc.Cost(hours, rate)
			row.NewHours, row.NewRate, row.NewCost = hours, rate, cost
			row.FuelAdjustmentLabel, row.FuelAdjustmentPerH = adjustmentLabel, adjustmentAmount
			row.PriceTermLabel, row.PriceTermPct, row.PriceTermPerH = term.label, term.pct, term.perH
			if t != nil && l != nil {
				row.TractorLabel, row.LoadLabel = t.Label(), l.Name
			} else {
				row.TractorLabel, row.LoadLabel = "", ""
			}
			row.MachineLabels = strings.Join(mnames, ", ")
			row.Changed = !rate.Equal(e.HourlyRate) || !cost.Equal(e.Cost) || !hours.Equal(e.Hours) ||
				adjustmentLabel != e.FuelAdjustmentLabel || !adjustmentAmount.Equal(e.FuelAdjustmentPerH) ||
				term.label != e.PriceTermLabel || !term.pct.Equal(e.PriceTermPct) || !term.perH.Equal(e.PriceTermPerH)
		}
		out = append(out, row)
	}
	return out, nil
}

// entryMachineIDs returns machine ids per entry (deterministic order), for a
// whole year or for a single neighbor within it.
//
// The neighbor filter matters: RecalcPreview is called per-neighbor on every
// neighbor-detail render, and without it this loaded the machine map for the
// ENTIRE year to price one neighbor's bookings.
func (s *Store) entryMachineIDs(ctx context.Context, yearID int64, neighborID *int64) (map[int64][]int64, error) {
	query := `
		SELECT em.entry_id, em.machine_id
		  FROM entry_machines em
		  JOIN entries e ON e.id = em.entry_id
		 WHERE e.billing_year_id = $1 AND em.machine_id IS NOT NULL`
	args := []any{yearID}
	if neighborID != nil {
		query += ` AND e.neighbor_id = $2`
		args = append(args, *neighborID)
	}
	query += ` ORDER BY em.entry_id, em.machine_id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var eid, mid int64
		if err := rows.Scan(&eid, &mid); err != nil {
			return nil, err
		}
		out[eid] = append(out[eid], mid)
	}
	return out, rows.Err()
}

// RecalcFingerprint names the outcome a preview showed: which bookings change or
// keep an unconfirmed price, and every value ApplyRecalc writes or guards on for
// them. The apply step compares it with the rows it is about to write, so a
// price, label or booking edit after the operator looked at the preview cannot
// slip an unseen change into the confirmed one. Rows are hashed by booking id, so
// the order the preview query happens to return them in does not matter.
func RecalcFingerprint(rows []RecalcRow) string {
	sorted := slices.Clone(rows)
	slices.SortFunc(sorted, func(a, b RecalcRow) int { return cmp.Compare(a.EntryID, b.EntryID) })
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, r := range sorted {
		if r.Changed || r.Unconfirmed() {
			_ = enc.Encode(append([]any{r.Changed}, recalcWriteArgs(r)...))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// recalcWriteArgs are the arguments of ApplyRecalc's booking UPDATE, in its
// placeholder order. RecalcFingerprint hashes the same list, so whatever the
// write takes is also what the operator confirmed.
func recalcWriteArgs(r RecalcRow) []any {
	return []any{
		r.NewRate, r.NewCost, r.TractorLabel, r.LoadLabel, r.MachineLabels, // $1-$5
		r.FuelAdjustmentLabel, r.FuelAdjustmentPerH, // $6-$7
		r.EntryID, r.OldRate, r.OldCost, r.NewHours, r.Hours, // $8-$12
		r.PriceTermLabel, r.PriceTermPct, r.PriceTermPerH, // $13-$15
	}
}

// RecalcResult is what ApplyRecalc did: Updated bookings cost NewTotal instead of
// OldTotal, and the price of Kept ones, which the basis cannot price, is confirmed.
type RecalcResult struct {
	Updated, Kept      int
	OldTotal, NewTotal decimal.Decimal
}

// ApplyRecalc writes the recomputed rate/cost/labels for the changed bookings of
// a year (optionally one neighbor) in a single transaction. confirmed is the
// RecalcFingerprint of the preview the operator confirmed; a different outcome
// now is ErrRecalcConflict. Empty skips that comparison (callers without a
// preview); the HTTP handler always passes one.
func (s *Store) ApplyRecalc(ctx context.Context, yearID int64, neighborID *int64, confirmed string) (RecalcResult, error) {
	// Basis revision as it stood when the preview was priced. If a price item is
	// edited between the preview and the writes below, the new rates would come
	// from a basis that no longer exists AND priced_at would be advanced past
	// items_updated_at — marking the bookings fresh against values never applied.
	revBefore, err := s.basisRevision(ctx, yearID)
	if err != nil {
		return RecalcResult{}, err
	}
	rows, err := s.RecalcPreview(ctx, yearID, neighborID)
	if err != nil {
		return RecalcResult{}, err
	}
	// The basis revision and per-booking guards below keep the writes equal to
	// these rows; this keeps these rows equal to what the operator confirmed.
	if confirmed != "" && RecalcFingerprint(rows) != confirmed {
		return RecalcResult{}, ErrRecalcConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RecalcResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, yearID); err != nil {
		return RecalcResult{}, err
	}

	// Re-check the year status inside the transaction (locking the row) so a
	// concurrent "complete year" cannot be raced past the handler's pre-check.
	//
	// FOR NO KEY UPDATE, not FOR UPDATE: settle/carry hold a byn row lock and
	// their payments/neighbor_ledger INSERTs then take FOR KEY SHARE on this
	// billing_years row through the FK. FOR UPDATE conflicts with KEY SHARE —
	// recalc holding the year and waiting on byn while settle holds byn and
	// waits on the year was a real deadlock cycle. NO KEY UPDATE conflicts with
	// neither KEY SHARE nor lets a concurrent status UPDATE (a plain UPDATE
	// takes NO KEY UPDATE itself) slip past, so the completed-year re-check
	// stays serialized without the cycle.
	var status string
	if e := tx.QueryRowContext(ctx,
		`SELECT status FROM billing_years WHERE id=$1 FOR NO KEY UPDATE`, yearID).Scan(&status); e != nil {
		return RecalcResult{}, e
	}
	if status == models.YearCompleted {
		return RecalcResult{}, ErrYearCompleted
	}
	// Serialize against Settle/CarryForward: both derive what they write from the
	// balance and take a row lock on billing_year_neighbors for their account.
	// Without taking the same locks here, a settle could read its "remaining"
	// while this transaction is mid-way through repricing the very bookings that
	// balance is made of (Pentest-Empfehlung 5). Ordered, so two concurrent
	// recalcs cannot deadlock each other. Settle/carry DO touch billing_years —
	// their FK inserts take KEY SHARE on the year row — which is why the year
	// lock above is NO KEY UPDATE (see there), not FOR UPDATE.
	targetSet := map[int64]struct{}{}
	for _, row := range rows {
		targetSet[row.NeighborID] = struct{}{}
	}
	// A neighbor-scoped recalc participates in the account boundary even when
	// its preview is empty. Otherwise it can race an invoice/settlement simply
	// because that account currently has no priceable booking rows.
	if neighborID != nil {
		targetSet[*neighborID] = struct{}{}
	}
	accounts := make([]accountKey, 0, len(targetSet))
	for id := range targetSet {
		accounts = append(accounts, accountKey{yearID: yearID, neighborID: id})
	}
	if e := lockMutableAccounts(ctx, tx, accounts...); e != nil {
		return RecalcResult{}, e
	}
	// Same optimistic treatment the per-booking guard below uses, one level up.
	revNow, e := lockBasisRevision(ctx, tx, yearID)
	if e != nil {
		return RecalcResult{}, e
	}
	if !revNow.Equal(revBefore) {
		return RecalcResult{}, ErrRecalcConflict
	}

	var result RecalcResult
	for _, r := range rows {
		// An invoice may have claimed this source since the preview. The
		// account lock now prevents another claim until the transaction ends.
		if e := lockUninvoicedEntry(ctx, tx, r.EntryID); e != nil {
			return RecalcResult{}, e
		}
		if !r.Changed {
			// Stamp it anyway. The money did not move, but the booking WAS
			// revalidated against the current basis, so it is not stale. Skipping
			// this left every unchanged row with an old priced_at, so the 0040 gate
			// stayed permanently positive after the first partial recalc and the
			// full preview ran on every render again — the optimisation dying
			// silently. Guarded like the write below; a miss just means the row was
			// edited concurrently, and the next run picks it up. It is only an error
			// for a price that the operator confirms with this.
			res, e := tx.ExecContext(ctx,
				`UPDATE entries SET priced_at = now()
				  WHERE id=$1 AND hourly_rate=$2 AND cost=$3 AND hours=$4`,
				r.EntryID, r.OldRate, r.OldCost, r.Hours)
			if e != nil {
				return RecalcResult{}, e
			}
			if r.Unconfirmed() {
				if n, e := res.RowsAffected(); e != nil {
					return RecalcResult{}, e
				} else if n == 0 {
					return RecalcResult{}, ErrRecalcConflict
				}
				result.Kept++
			}
			continue
		}
		// Optimistic guard: only overwrite the booking if it still holds the
		// values the preview was computed from. If it was edited concurrently
		// since then, abort rather than clobber the newer data.
		res, e := tx.ExecContext(ctx, `
			UPDATE entries SET hourly_rate=$1, cost=$2, tractor_label=$3, load_label=$4, machine_labels=$5,
			       fuel_adjustment_label=$6, fuel_adjustment_per_h=$7,
			       unit_price = CASE WHEN unit='h' THEN $1 ELSE unit_price END,
			       quantity = CASE WHEN unit='h' AND quantity=hours THEN $11 ELSE quantity END,
			       hours = $11,
			       price_term_label=$13, price_term_pct=$14, price_term_per_h=$15,
			       priced_at = now()
			 WHERE id=$8 AND hourly_rate=$9 AND cost=$10 AND hours=$12`,
			recalcWriteArgs(r)...)
		if e != nil {
			return RecalcResult{}, e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return RecalcResult{}, e
		}
		if n == 0 {
			return RecalcResult{}, ErrRecalcConflict
		}
		// The machine shares belong to the price just written; statistics read them.
		machineIDs, e := entryMachineIDsTx(ctx, tx, r.EntryID)
		if e != nil {
			return RecalcResult{}, e
		}
		if e := replaceEntryMachineSnapshotsTx(ctx, tx, r.EntryID, machineIDs); e != nil {
			return RecalcResult{}, e
		}
		result.Updated++
		result.OldTotal = result.OldTotal.Add(r.OldCost)
		result.NewTotal = result.NewTotal.Add(r.NewCost)
	}
	if err := tx.Commit(); err != nil {
		return RecalcResult{}, err
	}
	return result, nil
}

// basisRevision returns the year's price-basis revision stamp (0040).
func (s *Store) basisRevision(ctx context.Context, yearID int64) (time.Time, error) {
	var ts time.Time
	err := s.db.QueryRowContext(ctx, basisRevisionSQL, yearID).Scan(&ts)
	return ts, err
}

// lockBasisRevision is basisRevision for a transaction that goes on to use the
// basis: price edits wait until it ends, so it reads the values of this revision.
func lockBasisRevision(ctx context.Context, tx *sql.Tx, yearID int64) (time.Time, error) {
	var ts time.Time
	err := tx.QueryRowContext(ctx, basisRevisionSQL+` FOR SHARE OF b`, yearID).Scan(&ts)
	return ts, err
}

const basisRevisionSQL = `SELECT b.items_updated_at
	  FROM billing_years y JOIN price_bases b ON b.id = y.base_id
	 WHERE y.id = $1`

// notInvoiced keeps the gate's scope identical to RecalcPreview's: only sources
// already included in an active invoice are frozen, not later work on the account.
const notInvoiced = `
	   AND NOT EXISTS (SELECT 1 FROM invoice_entries ie
	                    WHERE ie.entry_id=e.id AND ie.active)`

// PricedBeforeBasis returns the non-voided bookings that were priced BEFORE the
// last change to their year's basis — an exact-negative gate for the repricing
// badge (0040).
//
// None means nothing can be stale, so the caller may skip RecalcPreview entirely.
// Some are an upper bound, not the answer: a basis edit to an unused tractor
// marks bookings that would reprice to the same amount. Callers must run the full
// preview to get the number they display — this only decides whether that work is
// worth doing.
func (s *Store) PricedBeforeBasis(ctx context.Context, yearID int64, neighborID *int64) (map[int64]bool, error) {
	query := `
		SELECT e.id
		  FROM entries e
		  JOIN billing_years y ON y.id = e.billing_year_id
		  JOIN price_bases  b ON b.id = y.base_id
		  JOIN neighbors    n ON n.id = e.neighbor_id AND NOT n.anonymized
		 WHERE e.billing_year_id = $1
		   AND NOT e.voided AND e.priced_at < b.items_updated_at` + notInvoiced
	args := []any{yearID}
	if neighborID != nil {
		query += ` AND e.neighbor_id = $2`
		args = append(args, *neighborID)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// stampComparedPrices notes for the bookings of an account that the basis gives
// them the price they have, so that no page has to compare them again until the
// basis changes. A booking with another price, or one that the basis cannot price,
// keeps its stamp.
func (s *Store) stampComparedPrices(ctx context.Context, yearID, neighborID int64) error {
	revision, err := s.basisRevision(ctx, yearID)
	if err != nil {
		return err
	}
	rows, err := s.RecalcPreview(ctx, yearID, &neighborID)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMutableAccounts(ctx, tx, accountKey{yearID: yearID, neighborID: neighborID}); err != nil {
		return err
	}
	for _, r := range rows {
		if r.Changed || r.Unresolved || !r.Behind {
			continue
		}
		// The revision from before the comparison: a price item that was edited
		// since then opens the gate again. A price of a booking that was edited
		// since then is not the one compared here, so that booking keeps its stamp.
		if _, err := tx.ExecContext(ctx,
			`UPDATE entries SET priced_at=$5 WHERE id=$1 AND hourly_rate=$2 AND cost=$3 AND hours=$4 AND priced_at<$5`,
			r.EntryID, r.OldRate, r.OldCost, r.Hours, revision); err != nil {
			return err
		}
	}
	return tx.Commit()
}
