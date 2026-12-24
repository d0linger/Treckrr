//go:build integration

package store_test

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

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
