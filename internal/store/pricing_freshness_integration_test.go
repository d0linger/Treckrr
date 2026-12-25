package store_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/db"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestPricingFreshnessGateIntegration pins the 0040 staleness gate, which lets
// the dashboard and neighbor-detail pages skip the full repricing simulation.
//
// The gate is only safe because it is exact-NEGATIVE: zero means nothing can be
// stale, so the caller skips the expensive path. A wrongly-zero answer would
// silently hide bookings that need recalculating — which is why the bump is a DB
// trigger rather than application code, and why the dangerous direction ("the
// trigger did not fire") is what this test drives.
func TestPricingFreshnessGateIntegration(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB integration test")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(pool, "test-encryption-secret")

	f := fixtures{Years: []int{2090}, NeighborNames: []string{"Frische-Nachbar"}}
	purgeFixtures(t, ctx, pool, f)
	defer purgeFixtures(t, ctx, pool, f)

	baseID, err := st.CreateEmptyBase(ctx, 2090, "Frische-Basis")
	if err != nil {
		t.Fatalf("base: %v", err)
	}
	loadID, err := st.CreateLoadLevel(ctx, baseID, "mittel", decimal.RequireFromString("0.36"), 1)
	if err != nil {
		t.Fatalf("load level: %v", err)
	}
	tractorID, err := st.CreateTractor(ctx, baseID, "T1", "", decimal.RequireFromString("100"), 1)
	if err != nil {
		t.Fatalf("tractor: %v", err)
	}
	yearID, err := st.CreateBillingYear(ctx, 2090, baseID, "Frische-Jahr")
	if err != nil {
		t.Fatalf("year: %v", err)
	}
	nid, err := st.CreateNeighbor(ctx, "Frische-Nachbar", "")
	if err != nil {
		t.Fatalf("neighbor: %v", err)
	}
	if err := st.AddNeighborToYear(ctx, yearID, nid); err != nil {
		t.Fatalf("add to year: %v", err)
	}

	// Priced at the CURRENT basis: 100 PS × 0.36 = 36.00/h, 2 h -> 72.00.
	if _, err := st.CreateEntry(ctx, &models.Entry{
		NeighborID: nid, BillingYearID: yearID, Date: time.Now(), TaskLabel: "Mähen",
		TractorID: &tractorID, LoadLevelID: &loadID,
		TractorLabel: "T1 (100 PS)", LoadLabel: "mittel",
		Hours:      decimal.RequireFromString("2"),
		HourlyRate: decimal.RequireFromString("36"),
		Cost:       decimal.RequireFromString("72"),
	}, nil); err != nil {
		t.Fatalf("entry: %v", err)
	}

	// A SECOND booking the coming basis edit does not touch: priced per unit, so it
	// does not depend on the load level being changed. Without it this test had a
	// single always-changing row and could not see that ApplyRecalc skipped
	// unchanged rows entirely, leaving their priced_at stale forever.
	if _, err := st.CreateEntry(ctx, &models.Entry{
		NeighborID: nid, BillingYearID: yearID, Date: time.Now(), TaskLabel: "Pauschale",
		Unit:       "pauschal",
		Quantity:   decimal.RequireFromString("1"),
		UnitPrice:  decimal.RequireFromString("50"),
		Hours:      decimal.RequireFromString("0"),
		HourlyRate: decimal.RequireFromString("0"),
		Cost:       decimal.RequireFromString("50"),
	}, nil); err != nil {
		t.Fatalf("second entry: %v", err)
	}

	gate := func(who string) int {
		t.Helper()
		behind, err := st.PricedBeforeBasis(ctx, yearID, nil)
		if err != nil {
			t.Fatalf("gate (%s): %v", who, err)
		}
		return len(behind)
	}

	if got := gate("fresh"); got != 0 {
		t.Fatalf("gate = %d straight after booking, want 0 — the expensive preview "+
			"would run on every dashboard render for nothing", got)
	}

	// Edit the basis. The trigger must bump price_bases.items_updated_at; if a
	// write path could bypass it, the gate would report 0 and hide the repricing.
	if err := st.UpdateLoadLevel(ctx, baseID, loadID, "mittel", decimal.RequireFromString("0.40"), 1); err != nil {
		t.Fatalf("update load: %v", err)
	}
	// BOTH bookings were priced before the edit, so both count — the gate is an
	// upper bound, not the answer.
	if got := gate("after basis edit"); got != 2 {
		t.Fatalf("gate = %d after editing the basis, want 1 — a wrongly-zero gate "+
			"silently hides bookings that need recalculating", got)
	}
	if behind, err := st.PricedBeforeBasis(ctx, yearID, &nid); err != nil || len(behind) != 2 {
		t.Fatalf("per-neighbor gate = %v (err %v), want 2", behind, err)
	}

	// The exact simulation must agree, so the gate is not firing on noise.
	rows, err := st.RecalcPreview(ctx, yearID, nil)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	changed := 0
	for _, r := range rows {
		if r.Changed {
			changed++
		}
	}
	if changed != 1 {
		t.Fatalf("RecalcPreview reports %d changed, want 1", changed)
	}

	// Applying the recalc restamps priced_at, closing the gate again — otherwise
	// the badge would stay lit forever and the preview run on every render.
	if _, err := st.ApplyRecalc(ctx, yearID, nil, ""); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := gate("after recalc"); got != 0 {
		t.Fatalf("gate = %d after applying the recalc, want 0 — priced_at was not "+
			"restamped for the rows whose price did NOT change", got)
	}
}

// TestSeriesPriceIsComparedIntegration: a series books at the price of its
// template. After a price change it went on with the old one, and as the booking
// was new, no page said so. A price that still holds must not leave the gate
// open, or every page compares all bookings from then on.
func TestSeriesPriceIsComparedIntegration(t *testing.T) {
	for _, tc := range []struct {
		name          string
		load          string // cost per PS when the series runs; its template was priced at 0.30
		previous      bool   // the template names last year's tractor
		behind        int
		changed, kept bool
	}{
		{"same price", "0.30", false, 0, false, false},
		{"price changed", "0.40", false, 1, true, false},
		{"another basis", "0.30", true, 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st, pool, yearID, neighborID := scratchBookingFixtureYear(t, time.Now().Year())
			year, err := st.GetBillingYear(ctx, yearID)
			if err != nil {
				t.Fatal(err)
			}
			equipment := func(baseID int64) (tractor, load int64) {
				t.Helper()
				if tractor, err = st.CreateTractor(ctx, baseID, "T1", "", dec("100"), 1); err != nil {
					t.Fatal(err)
				}
				if load, err = st.CreateLoadLevel(ctx, baseID, "mittel", dec("0.30"), 1); err != nil {
					t.Fatal(err)
				}
				return tractor, load
			}
			tractor, load := equipment(year.BaseID)
			current := load
			if tc.previous {
				previous, err := st.CreateEmptyBase(ctx, year.Year-1, "Vorjahr")
				if err != nil {
					t.Fatal(err)
				}
				tractor, load = equipment(previous)
			}
			if _, err := pool.ExecContext(ctx, `INSERT INTO recurring_entries (neighbor_id,template,interval_kind,next_run)
				VALUES ($1, jsonb_build_object('unit','h','hours','2','hourly_rate','30','cost','60','task_label','Serie',
					'tractor_id',$2::bigint,'load_level_id',$3::bigint,'tractor_label','T1','load_label','mittel'), 'weekly', $4)`,
				neighborID, tractor, load, time.Now().Format(time.DateOnly)); err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateLoadLevel(ctx, year.BaseID, current, "mittel", dec(tc.load), 1); err != nil {
				t.Fatal(err)
			}
			if n, err := st.RunDueRecurring(ctx); err != nil || n != 1 {
				t.Fatalf("booked %d, %v", n, err)
			}
			if behind, err := st.PricedBeforeBasis(ctx, yearID, nil); err != nil || len(behind) != tc.behind {
				t.Errorf("%d bookings may be behind the basis (%v), want %d", len(behind), err, tc.behind)
			}
			rows, err := st.RecalcPreview(ctx, yearID, nil)
			if err != nil || len(rows) != 1 {
				t.Fatalf("preview: %+v, %v", rows, err)
			}
			if rows[0].Changed != tc.changed || rows[0].Unconfirmed() != tc.kept {
				t.Errorf("preview: %+v", rows[0])
			}
		})
	}
}

// TestSeriesLeavesEditedPriceToCompareIntegration: after its run a series notes for
// all bookings of the account that their price still holds. One that was changed
// just then, still at the old price, counted as compared and no page named it.
func TestSeriesLeavesEditedPriceToCompareIntegration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edited bool
		behind int
	}{
		{"unchanged", false, 0},
		{"changed after the comparison", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			st, pool, yearID, neighborID := scratchBookingFixtureYear(t, time.Now().Year())
			year, err := st.GetBillingYear(ctx, yearID)
			if err != nil {
				t.Fatal(err)
			}
			machine, err := st.CreateMachine(ctx, year.BaseID, "Wender", dec("2"), dec("5"), "Sonstige", 1, dec("0"))
			if err != nil {
				t.Fatal(err)
			}
			entry, err := st.CreateEntry(ctx, &models.Entry{NeighborID: neighborID, BillingYearID: yearID, Date: time.Now(), TaskLabel: "Wenden",
				MachineLabels: "Wender", Hours: dec("2"), HourlyRate: dec("10"), Cost: dec("20")}, []int64{machine})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateLoadLevel(ctx, year.BaseID, "mittel", dec("0.30"), 1); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.ExecContext(ctx, `INSERT INTO recurring_entries (neighbor_id,template,interval_kind,next_run)
				VALUES ($1, jsonb_build_object('unit','Pauschale','quantity','1','unit_price','5','cost','5','task_label','Serie'), 'weekly', $2)`,
				neighborID, time.Now().Format(time.DateOnly)); err != nil {
				t.Fatal(err)
			}
			tx, err := pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			var pid int
			if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM entries WHERE id=$1 FOR UPDATE`, entry).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			run := make(chan error, 1)
			go func() {
				n, err := st.RunDueRecurring(ctx)
				if err == nil && n != 1 {
					err = fmt.Errorf("booked %d", n)
				}
				run <- err
			}()
			waitForDatabaseBlock(t, ctx, pool, pid)
			if tc.edited {
				if _, err := tx.ExecContext(ctx, `UPDATE entries SET hourly_rate=8, cost=16 WHERE id=$1`, entry); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-run; err != nil {
				t.Fatal(err)
			}
			if behind, err := st.PricedBeforeBasis(ctx, yearID, nil); err != nil || len(behind) != tc.behind {
				t.Errorf("%d bookings may be behind the basis (%v), want %d", len(behind), err, tc.behind)
			}
		})
	}
}
