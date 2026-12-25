//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

// knownPayments has the marks of the payments that the preview of an import would
// be based on now.
func knownPayments(t *testing.T, st *store.Store) map[string]bool {
	t.Helper()
	recorded, err := st.ListRecordedPayments(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	known := make(map[string]bool)
	for _, p := range recorded {
		known[p.Mark()] = true
	}
	return known
}

// startImport is the import at work until the test ends.
func startImport(t *testing.T, st *store.Store) *store.PaymentImport {
	t.Helper()
	run, err := st.StartPaymentImport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(run.End)
	return run
}

// TestRecordedPaymentsLeaveOutOldImportsIntegration: imports from before the
// journal left no link between a payment and its credit. Such a payment counted
// as recorded by hand and held back credits that have nothing to do with it.
func TestRecordedPaymentsLeaveOutOldImportsIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	if err := st.AddPayment(ctx, year, neighbor, dec("10"), day(2026, 9, 1), "", "überweisung"); err != nil {
		t.Fatal(err)
	}
	importBeforeJournal(t, pool, year, neighbor)
	recorded, err := st.ListRecordedPayments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 || !recorded[0].Amount.Equal(dec("10")) || recorded[0].Year != 2026 {
		t.Errorf("recorded payments = %+v, want the one of 10 in 2026", recorded)
	}
}

// importBeforeJournal books 20 € of 2 September 2026 under the hash "old", the
// way ImportPayment did until 28 September 2026.
func importBeforeJournal(t *testing.T, pool *sql.DB, year, neighbor int64) {
	t.Helper()
	tx, err := pool.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO payment_imports (hash) VALUES ('old')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO payments (billing_year_id, neighbor_id, amount, paid_on, note)
		VALUES ($1,$2,20,'2026-09-02','Bank-Import')`, year, neighbor); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestListImportedCreditsIntegration: every credit that an import put on an
// account, with its own day and not that of the payment it was linked to.
func TestListImportedCreditsIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	importBeforeJournal(t, pool, year, neighbor)
	if err := st.AddPayment(ctx, year, neighbor, dec("10"), day(2026, 9, 1), "", "überweisung"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddPayment(ctx, year, neighbor, dec("5"), day(2026, 9, 1), "", "überweisung"); err != nil {
		t.Fatal(err)
	}
	recorded, err := st.ListRecordedPayments(ctx)
	if err != nil || len(recorded) != 2 {
		t.Fatalf("recorded payments = %+v, %v", recorded, err)
	}
	row := func(no int, hash, amount string, on time.Time) store.PaymentImportRowInput {
		return store.PaymentImportRowInput{RowNo: no, TransactionHash: hash, TransactionDate: on, Amount: dec(amount),
			Status: store.PaymentImportPending, YearID: year, NeighborID: neighbor}
	}
	_, ids, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("b", 64),
		[]store.PaymentImportRowInput{row(1, "linked", "10", day(2026, 8, 28)), row(2, "booked", "30", day(2026, 9, 3)), row(3, "later", "40", day(2026, 9, 5))})
	if err != nil {
		t.Fatal(err)
	}
	run := startImport(t, st)
	if ok, err := run.LinkImportedPayment(ctx, ids[0], "linked", recorded[0]); err != nil || !ok {
		t.Fatalf("link: %v, %v", ok, err)
	}
	for i, hash := range []string{"booked", "later"} {
		if ok, err := run.ImportPayment(ctx, ids[i+1], hash, year, neighbor, 0, dec([]string{"30", "40"}[i]), day(2026, 9, 3+2*i), "", knownPayments(t, st)); err != nil || !ok {
			t.Fatalf("import %s: %v, %v", hash, ok, err)
		}
	}
	credits, err := st.ListImportedCredits(ctx, day(2026, 8, 28), day(2026, 9, 4))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range credits {
		if c.NeighborID != neighbor {
			t.Errorf("credit %s belongs to neighbor %d, want %d", c.Hash, c.NeighborID, neighbor)
		}
		got = append(got, c.Hash+" "+c.Date.Format(time.DateOnly)+" "+c.Amount.String())
	}
	if want := []string{"linked 2026-08-28 10", "old 2026-09-02 20", "booked 2026-09-03 30"}; !slices.Equal(got, want) {
		t.Errorf("imported credits = %q, want %q", got, want)
	}
}

// TestExportLeavesOutDeletedImportIntegration: an import from before the journal
// that was on the wrong account could only be deleted. The data export still
// gave its bank text to that neighbor. A typed note is for the operator to check.
func TestExportLeavesOutDeletedImportIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	importBeforeJournal(t, pool, year, neighbor)
	if err := st.AddPayment(ctx, year, neighbor, dec("5"), day(2026, 9, 3), "typed", "bar"); err != nil {
		t.Fatal(err)
	}
	notes := func() (out []string) {
		payments, err := st.ListRetainedPayments(ctx, year, neighbor)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range payments {
			out = append(out, p.SharedNote())
		}
		return out
	}
	if got := notes(); !slices.Equal(got, []string{"Bank-Import", "typed"}) {
		t.Errorf("notes before = %q", got)
	}
	payments, err := st.ListPayments(ctx, year, neighbor)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range payments {
		if ok, err := st.DeletePayment(ctx, p.ID); err != nil || !ok {
			t.Fatalf("delete payment: %v, %v", ok, err)
		}
	}
	if got := notes(); !slices.Equal(got, []string{"", "typed"}) {
		t.Errorf("notes of the deleted payments = %q", got)
	}
}

// TestErasureClearsEarlierImportRowsIntegration: a credit left open in one import
// and booked in a later one kept the payer's name, IBAN and text in the first.
func TestErasureClearsEarlierImportRowsIntegration(t *testing.T) {
	st, _, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	row := func(hash, status string, neighborID int64) store.PaymentImportRowInput {
		in := store.PaymentImportRowInput{RowNo: 1, TransactionHash: hash, Amount: dec("10"), Status: status,
			Reference: "synthetic reference", PayerName: "synthetic payer", PayerIBAN: "synthetic IBAN", NeighborID: neighborID}
		if neighborID != 0 {
			in.YearID = year
		}
		return in
	}
	batch := func(rows ...store.PaymentImportRowInput) int64 {
		t.Helper()
		for i := range rows {
			rows[i].RowNo = i + 1
		}
		id, _, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("a", 64), rows)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := batch(row("same", store.PaymentImportUnmatched, 0), row("other", store.PaymentImportUnmatched, 0))
	batch(row("same", store.PaymentImportPending, neighbor))
	if err := st.AnonymizeNeighbor(ctx, neighbor); err != nil {
		t.Fatal(err)
	}
	_, rows, err := st.GetPaymentImportBatch(ctx, first)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows: %+v, %v", rows, err)
	}
	if rows[0].Reference+rows[0].PayerName+rows[0].PayerIBAN != "" {
		t.Errorf("the erased neighbor's credit still says %+v", rows[0])
	}
	if rows[1].PayerName == "" {
		t.Error("the erasure cleared a credit that is not known to be the neighbor's")
	}
}

// TestPaymentImportNeedsItsLinksIntegration: the operator links the first credit of
// a statement to the payment of another neighbor. The second one is assigned as if
// that link was made, so it is left open when it was not, whatever the reason.
func TestPaymentImportNeedsItsLinksIntegration(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after func(ctx context.Context, st *store.Store, payment, neighbor, row int64) error
		refused       error // of the link
	}{
		{name: "made"},
		{name: "payment deleted", before: func(ctx context.Context, st *store.Store, payment, _, _ int64) error {
			_, err := st.DeletePayment(ctx, payment)
			return err
		}, refused: store.ErrRecordedPaymentChanged},
		{name: "payment was cash", before: func(ctx context.Context, st *store.Store, payment, _, _ int64) error {
			_, err := st.UpdatePayment(ctx, payment, dec("10"), day(2026, 9, 1), "", "bar")
			return err
		}, refused: store.ErrRecordedPaymentChanged},
		{name: "payment of another day", before: func(ctx context.Context, st *store.Store, payment, _, _ int64) error {
			_, err := st.UpdatePayment(ctx, payment, dec("10"), day(2026, 9, 20), "", "überweisung")
			return err
		}, refused: store.ErrRecordedPaymentChanged},
		{name: "neighbor erased", before: func(ctx context.Context, st *store.Store, _, neighbor, _ int64) error {
			return st.AnonymizeNeighbor(ctx, neighbor)
		}, refused: store.ErrNeighborAnonymized},
		{name: "undone", after: func(ctx context.Context, st *store.Store, _, _, row int64) error {
			_, err := st.UnlinkImportedPayment(ctx, row)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, pool, year, neighbor := scratchBookingFixture(t)
			ctx := t.Context()
			other := addAccount(t, st, pool, year, "Other neighbor", "")
			if err := st.AddPayment(ctx, year, other, dec("10"), day(2026, 9, 1), "", "überweisung"); err != nil {
				t.Fatal(err)
			}
			known := knownPayments(t, st)
			recorded, err := st.ListRecordedPayments(ctx)
			if err != nil || len(recorded) != 1 {
				t.Fatalf("recorded payments = %+v, %v", recorded, err)
			}
			_, ids, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("c", 64), []store.PaymentImportRowInput{
				{RowNo: 1, TransactionHash: "linked", Amount: dec("10"), Status: store.PaymentImportPending},
				{RowNo: 2, TransactionHash: "new", Amount: dec("12"), Status: store.PaymentImportPending, YearID: year, NeighborID: neighbor},
			})
			if err != nil {
				t.Fatal(err)
			}
			run := startImport(t, st)
			if tc.before != nil {
				if err := tc.before(ctx, st, recorded[0].ID, other, ids[0]); err != nil {
					t.Fatal(err)
				}
			}
			if ok, err := run.LinkImportedPayment(ctx, ids[0], "linked", recorded[0]); ok != (tc.refused == nil) || !errors.Is(err, tc.refused) {
				t.Fatalf("link: %v, %v, want %v", ok, err, tc.refused)
			}
			if tc.after != nil {
				if err := tc.after(ctx, st, recorded[0].ID, other, ids[0]); err != nil {
					t.Fatal(err)
				}
			}
			var want error
			if tc.refused != nil || tc.after != nil {
				want = store.ErrPaymentRecordedSince
			}
			if ok, err := run.ImportPayment(ctx, ids[1], "new", year, neighbor, 0, dec("12"), day(2026, 9, 2), "", known); ok != (want == nil) || !errors.Is(err, want) {
				t.Errorf("the credit next to the link: %v, %v, want %v", ok, err, want)
			}
		})
	}
}

// TestPaymentImportWaitsForEveryYearIntegration: at the very moment that the import
// books a credit, a payment of its amount is recorded for another neighbor in
// another year, or changed so that it may be the credit. The import waits for it
// and then leaves the credit open.
func TestPaymentImportWaitsForEveryYearIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var base int64
	if err := pool.QueryRowContext(ctx, `SELECT base_id FROM billing_years WHERE id=$1`, year).Scan(&base); err != nil {
		t.Fatal(err)
	}
	lastYear, err := st.CreateBillingYear(ctx, 2025, base, "Last year")
	if err != nil {
		t.Fatal(err)
	}
	ten, on := dec("10"), day(2025, 12, 30)
	record := func(method string) func(account int64) (int64, error) {
		return func(account int64) (int64, error) {
			result, err := st.RecordPayment(ctx, store.PaymentInput{YearID: lastYear, NeighborID: account, Amount: ten, PaidOn: on, Method: method})
			return result.PaymentID, err
		}
	}
	for _, tc := range []struct {
		name      string
		before    func(account int64) (int64, error)
		meanwhile func(account, id int64) error // with the ID from before
	}{
		{"recorded", nil, func(account, _ int64) error {
			_, err := record("überweisung")(account)
			return err
		}},
		{"marked as paid", func(account int64) (int64, error) {
			return st.AddNeighborLedger(ctx, lastYear, account, ten, "Open", on)
		}, func(account, _ int64) error {
			_, err := st.SettleRemaining(ctx, lastYear, account, on, "")
			return err
		}},
		{"no longer cash", record("bar"), func(_, id int64) error {
			_, err := st.UpdatePayment(ctx, id, ten, on, "", "überweisung")
			return err
		}},
		{"restored", func(account int64) (int64, error) {
			id, err := record("überweisung")(account)
			if err != nil {
				return 0, err
			}
			_, err = st.DeletePayment(ctx, id)
			return id, err
		}, func(_, id int64) error {
			_, err := st.RestorePayment(ctx, id)
			return err
		}},
		{"unlinked", func(account int64) (int64, error) {
			id, err := record("überweisung")(account)
			if err != nil {
				return 0, err
			}
			_, ids, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("d", 64),
				[]store.PaymentImportRowInput{{RowNo: 1, TransactionHash: "linked", Amount: ten, Status: store.PaymentImportPending}})
			if err != nil {
				return 0, err
			}
			run, err := st.StartPaymentImport(ctx)
			if err != nil {
				return 0, err
			}
			defer run.End()
			_, err = run.LinkImportedPayment(ctx, ids[0], "linked",
				store.RecordedPayment{ID: id, YearID: lastYear, NeighborID: account, Amount: ten, PaidOn: on})
			return ids[0], err
		}, func(_, row int64) error {
			_, err := st.UnlinkImportedPayment(ctx, row)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := addAccount(t, st, pool, lastYear, tc.name, "")
			var id int64
			if tc.before != nil {
				if id, err = tc.before(account); err != nil {
					t.Fatal(err)
				}
			}
			known := knownPayments(t, st)
			_, ids, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("e", 64), []store.PaymentImportRowInput{
				{RowNo: 1, TransactionHash: tc.name, Amount: ten, Status: store.PaymentImportPending, YearID: year, NeighborID: neighbor}})
			if err != nil {
				t.Fatal(err)
			}
			run, journal := startImport(t, st), lockJournal(t, ctx, pool)
			recorded, booked := make(chan error, 1), make(chan error, 1)
			go func() { recorded <- tc.meanwhile(account, id) }()
			waitForBlocked(t, ctx, pool, 1)
			go func() {
				_, err := run.ImportPayment(ctx, ids[0], tc.name, year, neighbor, 0, ten, day(2026, 1, 2), "", known)
				booked <- err
			}()
			waitForBlocked(t, ctx, pool, 2)
			if err := journal.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-recorded; err != nil {
				t.Fatal(err)
			}
			if err := <-booked; !errors.Is(err, store.ErrPaymentRecordedSince) {
				t.Errorf("the credit next to the payment: %v, want %v", err, store.ErrPaymentRecordedSince)
			}
		})
	}
}

// lockJournal lets nobody commit a payment until the transaction ends, because
// each writes to the journal last.
func lockJournal(t *testing.T, ctx context.Context, pool *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(ctx, `LOCK TABLE audit_log IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	return tx
}

// waitForBlocked returns when so many queries wait for a lock.
func waitForBlocked(t *testing.T, ctx context.Context, pool *sql.DB, queries int) {
	t.Helper()
	for blocked := -1; blocked != queries; time.Sleep(10 * time.Millisecond) {
		if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid)) > 0`).Scan(&blocked); err != nil {
			t.Fatalf("wait for %d blocked queries: %v", queries, err)
		}
	}
}

// TestPaymentImportKeepsNewYearOutIntegration: the import has the locks of the
// years that it found. While it books, nobody can create another one and record a
// payment there that it does not see.
func TestPaymentImportKeepsNewYearOutIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var base int64
	if err := pool.QueryRowContext(ctx, `SELECT base_id FROM billing_years WHERE id=$1`, year).Scan(&base); err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateNeighbor(ctx, "Somebody else", "")
	if err != nil {
		t.Fatal(err)
	}
	_, ids, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("e", 64), []store.PaymentImportRowInput{
		{RowNo: 1, TransactionHash: "credit", Amount: dec("10"), Status: store.PaymentImportPending, YearID: year, NeighborID: neighbor}})
	if err != nil {
		t.Fatal(err)
	}
	run, journal := startImport(t, st), lockJournal(t, ctx, pool)
	booked, recorded := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := run.ImportPayment(ctx, ids[0], "credit", year, neighbor, 0, dec("10"), day(2026, 12, 30), "", nil)
		booked <- err
	}()
	waitForBlocked(t, ctx, pool, 1)
	go func() {
		created, err := st.CreateBillingYear(ctx, 2027, base, "Next year")
		if err == nil {
			err = st.AddNeighborToYear(ctx, created, other)
		}
		if err == nil {
			err = st.AddPayment(ctx, created, other, dec("10"), day(2026, 12, 31), "", "überweisung")
		}
		recorded <- err
	}()
	waitForBlocked(t, ctx, pool, 2)
	var years int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM billing_years WHERE year=2027`).Scan(&years); err != nil {
		t.Fatal(err)
	}
	if years != 0 {
		t.Error("a year was created while the import was booking a credit")
	}
	if err := journal.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-booked, <-recorded); err != nil {
		t.Error(err)
	}
}
