//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestRecalcConfirmsOnlyKeptPricesIntegration: a booking that is changed at the
// moment its price is confirmed was counted as one that keeps it.
func TestRecalcConfirmsOnlyKeptPricesIntegration(t *testing.T) {
	st, pool, yearID, neighborID := scratchBookingFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	previous, err := st.CreateEmptyBase(ctx, 2025, "Vorjahr")
	if err != nil {
		t.Fatal(err)
	}
	machineID, err := st.CreateMachine(ctx, previous, "Schwader", dec("2"), dec("5"), "Sonstige", 1, decimal.Zero)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateEntry(ctx, &models.Entry{NeighborID: neighborID, BillingYearID: yearID, Date: day(2026, 9, 1), TaskLabel: "Schwaden",
		MachineLabels: "Schwader", Hours: dec("3"), HourlyRate: dec("11"), Cost: dec("33")}, []int64{machineID}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `UPDATE entries SET priced_at='epoch'`); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var backendPID int
	if err := tx.QueryRowContext(ctx, `UPDATE entries SET hourly_rate=12, cost=36 RETURNING pg_backend_pid()`).Scan(&backendPID); err != nil {
		t.Fatal(err)
	}
	var result store.RecalcResult
	done := make(chan error, 1)
	go func() {
		var err error
		result, err = st.ApplyRecalc(ctx, yearID, &neighborID, "")
		done <- err
	}()
	waitForDatabaseBlock(t, ctx, pool, backendPID)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrRecalcConflict) {
		t.Errorf("confirming a price that changes = %+v, %v, want ErrRecalcConflict", result, err)
	}
	if result, err = st.ApplyRecalc(ctx, yearID, &neighborID, ""); err != nil || result.Kept != 1 {
		t.Errorf("confirming the new price = %+v, %v, want one kept", result, err)
	}
}

// TestRecalcKeepsMachinesOfAnotherBasisIntegration: a series goes on booking the
// machines of its template, also in a year that runs on a copy of the price basis.
// "Neu berechnen" did not find them there and took their share off the booking,
// down to 0 € for one without a tractor.
func TestRecalcKeepsMachinesOfAnotherBasisIntegration(t *testing.T) {
	st, _, yearID, neighborID := scratchBookingFixture(t)
	ctx := t.Context()
	year, err := st.GetBillingYear(ctx, yearID)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := st.CreateEmptyBase(ctx, 2025, "Vorjahr")
	if err != nil {
		t.Fatal(err)
	}
	machine := func(baseID int64, name string) int64 {
		t.Helper()
		id, err := st.CreateMachine(ctx, baseID, name, dec("2"), dec("5"), "Sonstige", 1, decimal.Zero)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	own, other := machine(year.BaseID, "Wender"), machine(previous, "Schwader")
	tractorID, err := st.CreateTractor(ctx, year.BaseID, "T1", "", dec("100"), 1)
	if err != nil {
		t.Fatal(err)
	}
	loadID, err := st.CreateLoadLevel(ctx, year.BaseID, "mittel", dec("0.30"), 1)
	if err != nil {
		t.Fatal(err)
	}
	book := func(task, labels, rate string, withTractor bool, machineIDs ...int64) {
		t.Helper()
		e := &models.Entry{NeighborID: neighborID, BillingYearID: yearID, Date: day(2026, 9, 1), TaskLabel: task,
			MachineLabels: labels, Hours: dec("3"), HourlyRate: dec(rate), Cost: dec(rate).Mul(dec("3"))}
		if withTractor {
			e.TractorID, e.LoadLevelID, e.TractorLabel, e.LoadLabel = &tractorID, &loadID, "T1", "mittel"
		}
		if _, err := st.CreateEntry(ctx, e, machineIDs); err != nil {
			t.Fatal(err)
		}
	}
	book("Maschine", "Schwader", "11", false, other)
	book("zwei Maschinen", "Schwader, Wender", "22", false, own, other)
	book("Traktor und Maschine", "Schwader", "41", true, other)
	book("Traktor und Maschine ohne Verweis", "Schwader", "41", true)
	book("Traktor allein", "", "20", true)

	rows, err := st.RecalcPreview(ctx, yearID, &neighborID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("preview has %d bookings, want 5", len(rows))
	}
	for _, r := range rows {
		want := r.OldRate
		if r.TaskLabel == "Traktor allein" { // all of it is in the basis of the year
			want = dec("30")
		}
		if !r.NewRate.Equal(want) || r.Changed != !want.Equal(r.OldRate) {
			t.Errorf("%s: %s €/h becomes %s (changed: %t), want %s", r.TaskLabel, r.OldRate, r.NewRate, r.Changed, want)
		}
	}
	if result, err := st.ApplyRecalc(ctx, yearID, &neighborID, ""); err != nil || result.Updated != 1 {
		t.Errorf("recalculated %d bookings (%v), want 1", result.Updated, err)
	}
}
