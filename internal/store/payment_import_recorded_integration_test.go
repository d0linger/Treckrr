//go:build integration

package store_test

import (
	"strings"
	"testing"

	"github.com/d0linger/treckrr/internal/store"
)

// TestRecordedPaymentsLeaveOutOldImportsIntegration: imports from before the
// journal left no link between a payment and its credit. Such a payment counted
// as recorded by hand and held back credits that have nothing to do with it.
func TestRecordedPaymentsLeaveOutOldImportsIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	if err := st.AddPayment(ctx, year, neighbor, dec("10"), day(2026, 9, 1), "", "überweisung"); err != nil {
		t.Fatal(err)
	}
	// ImportPayment as it was until 28 September 2026.
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO payment_imports (hash) VALUES ('old')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO payments (billing_year_id, neighbor_id, amount, paid_on, note)
		VALUES ($1,$2,20,'2026-09-02','Bank-Import')`, year, neighbor); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	recorded, err := st.ListRecordedPayments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 || !recorded[0].Amount.Equal(dec("10")) || recorded[0].Year != 2026 {
		t.Errorf("recorded payments = %+v, want the one of 10 in 2026", recorded)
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
