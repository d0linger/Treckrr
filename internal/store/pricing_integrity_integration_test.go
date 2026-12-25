//go:build integration

package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestCloneBaseCopiesEveryMachineColumn compares whole rows, so a column added
// later cannot be forgotten in the copy. Both rows name the original as lineage.
func TestCloneBaseCopiesEveryMachineColumn(t *testing.T) {
	st, pool, yearID, _ := scratchBookingFixture(t)
	ctx := t.Context()
	year, err := st.GetBillingYear(ctx, yearID)
	if err != nil {
		t.Fatal(err)
	}
	machineID, err := st.CreateMachine(ctx, year.BaseID, "Mower", dec("3.5"), dec("12.3456"), "Hay", 4, dec("7.25"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `UPDATE machines SET active=false, acquisition_cost=50000, residual_value=10000,
		useful_years=10, annual_hours=500, fuel_cost_per_h=8.5, annual_maintenance=1000, annual_insurance=600,
		annual_other_cost=700 WHERE id=$1`, machineID); err != nil {
		t.Fatal(err)
	}
	cloneID, err := st.CloneBase(ctx, year.BaseID, 2027, "Clone")
	if err != nil {
		t.Fatal(err)
	}
	row := func(baseID int64) (out string) {
		t.Helper()
		if err := pool.QueryRowContext(ctx, `SELECT (to_jsonb(m) - 'id' - 'base_id' || jsonb_build_object('lineage_id', COALESCE(lineage_id, id)))::text
			FROM machines m WHERE base_id=$1`, baseID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if source, clone := row(year.BaseID), row(cloneID); source != clone {
		t.Fatalf("cloned machine differs:\nsource %s\nclone  %s", source, clone)
	}
}

// TestRecalcMachineShares covers what a recalculation writes besides the price:
// the frozen machine shares behind the statistics follow the new price, and a
// booking whose tractor and load level were deleted is left alone instead of
// being priced as if no tractor had been used.
func TestRecalcMachineShares(t *testing.T) {
	st, pool, yearID, neighborID := scratchBookingFixture(t)
	ctx := t.Context()
	year, err := st.GetBillingYear(ctx, yearID)
	if err != nil {
		t.Fatal(err)
	}
	base := year.BaseID
	machineID, err := st.CreateMachine(ctx, base, "Mower", dec("2"), dec("5"), "", 1, dec("3"))
	if err != nil {
		t.Fatal(err)
	}
	tractorID, err := st.CreateTractor(ctx, base, "T1", "", dec("100"), 1)
	if err != nil {
		t.Fatal(err)
	}
	loadID, err := st.CreateLoadLevel(ctx, base, "medium", dec("0.36"), 1)
	if err != nil {
		t.Fatal(err)
	}
	book := func(e models.Entry) int64 {
		t.Helper()
		e.NeighborID, e.BillingYearID, e.TaskLabel = neighborID, yearID, "Mowing"
		e.Date = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		e.MachineLabels, e.Hours = "Mower", dec("2")
		e.Cost = e.HourlyRate.Mul(e.Hours)
		id, err := st.CreateEntry(ctx, &e, []int64{machineID})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	machineOnly := book(models.Entry{HourlyRate: dec("10")})
	orphaned := book(models.Entry{HourlyRate: dec("46"), TractorID: &tractorID, LoadLevelID: &loadID,
		TractorLabel: "T1 (100 PS)", LoadLabel: "medium"})
	if err := st.DeleteTractor(ctx, base, tractorID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteLoadLevel(ctx, base, loadID); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateMachine(ctx, base, machineID, "Mower", dec("2"), dec("10"), "", 1, dec("4")); err != nil {
		t.Fatal(err)
	}

	result, err := st.ApplyRecalc(ctx, yearID, nil, "")
	if err != nil || result.Updated != 1 {
		t.Fatalf("recalculated %d bookings, %v, want only the machines-only one", result.Updated, err)
	}
	for _, tc := range []struct {
		id                        int64
		cost, tractor, rate, self string
	}{
		{machineOnly, "40.00", "", "20.0000", "4.0000"},
		{orphaned, "92.00", "T1 (100 PS)", "10.0000", "3.0000"},
	} {
		var cost, tractor, rate, self string
		if err := pool.QueryRowContext(ctx, `SELECT round(e.cost,2)::text, e.tractor_label, s.hourly_rate::text, s.self_cost_per_h::text
			FROM entries e JOIN entry_machine_snapshots s ON s.entry_id=e.id WHERE e.id=$1`, tc.id).
			Scan(&cost, &tractor, &rate, &self); err != nil {
			t.Fatal(err)
		}
		if cost != tc.cost || tractor != tc.tractor || rate != tc.rate || self != tc.self {
			t.Errorf("booking %d = cost %s, tractor %q, machine rate %s, own cost %s, want %+v", tc.id, cost, tractor, rate, self, tc)
		}
	}
}

// TestPaymentsRequireDate covers every writer: PostgreSQL accepts year 1, but
// the account then stops loading.
func TestPaymentsRequireDate(t *testing.T) {
	st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
	ctx := t.Context()
	issueFixtureInvoice(t, st, yearID, neighborID)
	paid, err := st.RecordPayment(ctx, store.PaymentInput{YearID: yearID, NeighborID: neighborID,
		Amount: dec("1"), PaidOn: time.Now(), Method: "bar"})
	if err != nil {
		t.Fatal(err)
	}
	var zero time.Time
	for name, run := range map[string]func() error{
		"record": func() error {
			_, err := st.RecordPayment(ctx, store.PaymentInput{YearID: yearID, NeighborID: neighborID, Amount: dec("1"), Method: "bar"})
			return err
		},
		"update": func() error {
			_, err := st.UpdatePayment(ctx, paid.PaymentID, dec("1"), zero, "", "bar")
			return err
		},
		"settle": func() error {
			_, err := st.SettleRemaining(ctx, yearID, neighborID, zero, "")
			return err
		},
		"import": func() error {
			_, err := startImport(t, st).ImportPayment(ctx, 1, "hash", yearID, neighborID, 0, dec("1"), zero, "", nil, nil)
			return err
		},
	} {
		if err := run(); !errors.Is(err, store.ErrPaymentDate) {
			t.Errorf("%s = %v, want ErrPaymentDate", name, err)
		}
	}
	var n int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM payments WHERE paid_on < '1900-01-01'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d payments without a real date, %v", n, err)
	}
}
