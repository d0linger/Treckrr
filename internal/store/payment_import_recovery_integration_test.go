//go:build integration

package store_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

func TestPaymentImportErasureOrderingIntegration(t *testing.T) {
	for _, erasureFirst := range []bool{false, true} {
		name := "import before erasure"
		if erasureFirst {
			name = "erasure before import"
		}
		t.Run(name, func(t *testing.T) {
			f := newMultiAllocationFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			other, err := f.store.CreateNeighbor(ctx, "Other synthetic account", "")
			if err != nil {
				t.Fatal(err)
			}
			before, err := f.store.GetInvoiceDocument(ctx, f.first.ID)
			if err != nil {
				t.Fatal(err)
			}
			rows := []store.PaymentImportRowInput{
				{RowNo: 1, TransactionHash: "erased", Amount: dec("1"), PayerName: "Redact", PayerIBAN: "synthetic-iban",
					Reference: "Redact reference", YearID: f.yearID, NeighborID: f.neighborID, Status: store.PaymentImportPending},
				{RowNo: 2, TransactionHash: "retained", Amount: dec("2"), PayerName: "Retain", NeighborID: other, Status: store.PaymentImportPending},
			}
			var batchID int64
			write := func() error {
				var writeErr error
				batchID, _, writeErr = f.store.CreatePaymentImportBatch(ctx, 0, strings.Repeat("a", 64), rows)
				return writeErr
			}
			erase := func() error { return f.store.AnonymizeNeighbor(ctx, f.neighborID) }
			first, second := write, erase
			gate := "LOCK TABLE payment_import_batches IN SHARE MODE"
			if erasureFirst {
				first, second = erase, write
				gate = "LOCK TABLE neighbor_equipment IN SHARE MODE"
			}
			tx, err := f.pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			var pid int
			if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, gate); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 2)
			go func() { done <- first() }()
			waitForDatabaseBlock(t, ctx, f.pool, pid)
			var firstPID int
			if err := f.pool.QueryRowContext(ctx, "SELECT pid FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)) LIMIT 1", pid).Scan(&firstPID); err != nil {
				t.Fatal(err)
			}
			go func() { done <- second() }()
			waitForDatabaseBlock(t, ctx, f.pool, firstPID)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			_, stored, err := f.store.GetPaymentImportBatch(ctx, batchID)
			if err != nil || len(stored) != 2 || stored[0].PayerName != "" || stored[0].PayerIBAN != "" ||
				stored[0].Reference != "" || !stored[0].Amount.Equal(dec("1")) || stored[1].PayerName != "Retain" {
				t.Fatalf("wrong retained import data: %+v err=%v", stored, err)
			}
			after, err := f.store.GetInvoiceDocument(ctx, f.first.ID)
			if err != nil || !reflect.DeepEqual(before.Content, after.Content) {
				t.Fatalf("frozen invoice changed: %v", err)
			}
		})
	}
}

func TestPaymentImportRecoveryIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	rows := []store.PaymentImportRowInput{
		{RowNo: 1, TransactionHash: "first", Amount: dec("10"), YearID: year, NeighborID: neighbor, Status: store.PaymentImportPending,
			PayerName: "synthetic", Reference: "synthetic reference", PayerIBAN: "synthetic IBAN"},
		{RowNo: 2, TransactionHash: "second", Amount: dec("20"), YearID: year, NeighborID: neighbor, Status: store.PaymentImportPending},
	}
	batch, ids, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("a", 64), rows)
	if err != nil {
		t.Fatal(err)
	}
	run := startImport(t, st)
	book := func(ctx context.Context, id int64, row store.PaymentImportRowInput) (bool, error) {
		return run.ImportPayment(ctx, id, row.TransactionHash, year, neighbor, 0, row.Amount, day(2026, 9, 1), "", nil, nil)
	}
	request, cancel := context.WithCancel(ctx)
	if fresh, err := book(request, ids[0], rows[0]); err != nil || !fresh {
		t.Fatalf("first row: fresh=%t err=%v", fresh, err)
	}
	cancel()
	if _, err := book(request, ids[1], rows[1]); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled row: %v", err)
	}
	if err := st.RecoverStalePaymentImports(ctx); err != nil {
		t.Fatal(err)
	}
	if active, _, err := st.GetPaymentImportBatch(ctx, batch); err != nil || active.Status != "processing" {
		t.Fatalf("active import closed: %+v, %v", active, err)
	}
	if _, err := pool.ExecContext(ctx, "UPDATE payment_import_batches SET last_progress_at=now()-interval '2 hours' WHERE id=$1", batch); err != nil {
		t.Fatal(err)
	}
	restarted := store.New(pool, "test-encryption-secret")
	if err := restarted.RecoverStalePaymentImports(ctx); err != nil {
		t.Fatal(err)
	}
	run.End()
	// The server takes a moment to notice that the canceled connection is gone.
	run, err = st.StartPaymentImport(ctx)
	for deadline := time.Now().Add(2 * time.Second); errors.Is(err, store.ErrImportRunning) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		run, err = st.StartPaymentImport(ctx)
	}
	if err != nil {
		t.Fatalf("import after a canceled request: %v", err)
	}
	defer run.End()
	if _, err := book(ctx, ids[1], rows[1]); !errors.Is(err, store.ErrImportBatchClosed) {
		t.Fatalf("resumed writer: %v", err)
	}
	if err := st.MarkPaymentImportRowSkipped(ctx, ids[1], "resumed writer"); !errors.Is(err, store.ErrImportBatchClosed) {
		t.Fatalf("resumed skip: %v", err)
	}
	if err := st.FinishPaymentImportBatch(ctx, batch, false); !errors.Is(err, store.ErrImportBatchClosed) {
		t.Fatalf("resumed finish: %v", err)
	}
	if err := st.MarkPaymentImportRowSkipped(ctx, -1, "missing row"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	result, stored, err := restarted.GetPaymentImportBatch(ctx, batch)
	if err != nil || result.Status != "failed" || result.FinishedAt == nil || result.BookedRows != 1 || result.SkippedRows != 1 ||
		len(stored) != 2 || stored[1].Status != store.PaymentImportSkipped || stored[1].Reason == "" {
		t.Fatalf("incorrect recovered batch: %+v %+v err=%v", result, stored, err)
	}
	retry, ids, err := restarted.CreatePaymentImportBatch(ctx, 0, strings.Repeat("a", 64), rows)
	if err != nil {
		t.Fatal(err)
	}
	// Report reads redact historical duplicates, so inspect the persisted row
	// before and after booking discovers the already claimed hash.
	checkRawRetry := func(status, reference, name, iban string) {
		t.Helper()
		var matches bool
		err := pool.QueryRowContext(ctx, `SELECT status=$2 AND reference=$3 AND payer_name=$4 AND payer_iban=$5
			FROM payment_import_rows WHERE id=$1`, ids[0], status, reference, name, iban).Scan(&matches)
		if err != nil || !matches {
			t.Fatalf("raw retry row %d: unexpected state for %s: %v", ids[0], status, err)
		}
	}
	checkRawRetry(store.PaymentImportPending, rows[0].Reference, rows[0].PayerName, rows[0].PayerIBAN)
	for i, row := range rows {
		if fresh, err := book(ctx, ids[i], row); err != nil || fresh != (i == 1) {
			t.Fatalf("retry row %d: fresh=%t err=%v", i, fresh, err)
		}
	}
	if err := restarted.FinishPaymentImportBatch(ctx, retry, false); err != nil {
		t.Fatal(err)
	}
	checkRawRetry(store.PaymentImportDuplicate, "", "", "")
	if sum, err := restarted.NeighborPaymentSum(ctx, year, neighbor); err != nil || !sum.Equal(dec("30")) {
		t.Fatalf("retry cash=%s err=%v", sum, err)
	}
}
