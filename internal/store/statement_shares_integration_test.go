//go:build integration

package store_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/store"
)

// TestStatementShareGuardsIntegration pins the store-side guards of statement
// links: only members of the year get a link, expired links resolve to
// nothing, feedback needs a live link of the same account and stops at the
// daily allowance, and anonymizing the neighbor removes links and feedback.
func TestStatementShareGuardsIntegration(t *testing.T) {
	f := newMultiAllocationFixture(t)
	ctx := t.Context()
	future := time.Now().Add(24 * time.Hour)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	expiredHash, liveHash := "expired-"+suffix, "live-"+suffix

	if _, err := f.store.CreateStatementShare(ctx, "outsider-"+suffix, f.neighborID, f.yearID+1_000_000, future, "test"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("link outside the year: err=%v, want ErrNotFound", err)
	}
	if _, err := f.store.CreateStatementShare(ctx, expiredHash, f.neighborID, f.yearID, time.Now().Add(-time.Minute), "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := f.store.ResolveStatementShare(ctx, expiredHash); err != nil || ok {
		t.Fatalf("expired link resolved: ok=%v err=%v", ok, err)
	}
	id, err := f.store.CreateStatementShare(ctx, liveHash, f.neighborID, f.yearID, future, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, nID, yID, ok, err := f.store.ResolveStatementShare(ctx, liveHash); err != nil || !ok || nID != f.neighborID || yID != f.yearID {
		t.Fatalf("live link: n=%d y=%d ok=%v err=%v", nID, yID, ok, err)
	}
	if err := f.store.CreateStatementFeedback(ctx, id, f.neighborID, f.yearID+1, "confirmed", "", decimal.NullDecimal{}, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("feedback for another account: err=%v, want ErrNotFound", err)
	}
	amount := decimal.NullDecimal{Decimal: decimal.RequireFromString("12.50"), Valid: true}
	for i := range 20 {
		if err := f.store.CreateStatementFeedback(ctx, id, f.neighborID, f.yearID, "disputed", "Zeile", amount, "Einwand"); err != nil {
			t.Fatalf("feedback %d: %v", i, err)
		}
	}
	if err := f.store.CreateStatementFeedback(ctx, id, f.neighborID, f.yearID, "confirmed", "", decimal.NullDecimal{}, ""); !errors.Is(err, store.ErrFeedbackLimit) {
		t.Fatalf("21st feedback: err=%v, want ErrFeedbackLimit", err)
	}
	feedback, err := f.store.ListStatementFeedback(ctx, f.neighborID, f.yearID)
	if err != nil || len(feedback) != 20 || !feedback[0].LineAmount.Decimal.Equal(amount.Decimal) {
		t.Fatalf("feedback=%d err=%v", len(feedback), err)
	}

	if err := f.store.AnonymizeNeighbor(ctx, f.neighborID); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := f.store.ResolveStatementShare(ctx, liveHash); err != nil || ok {
		t.Fatalf("link survived anonymization: ok=%v err=%v", ok, err)
	}
	if left, err := f.store.ListStatementFeedback(ctx, f.neighborID, f.yearID); err != nil || len(left) != 0 {
		t.Fatalf("feedback survived anonymization: %d err=%v", len(left), err)
	}
}

// TestStatementShareRacesYearRemovalIntegration pins both halves of keeping a
// Zwischenstand link from outliving its neighbor's place in the year: link
// creation waits for a removal in flight and then finds nothing to link to,
// and a link whose membership is gone resolves to nothing.
func TestStatementShareRacesYearRemovalIntegration(t *testing.T) {
	st, pool, yearID, _, _ := invoiceFixture(t, false)
	ctx := t.Context()
	future := time.Now().Add(time.Hour)

	leaving := addYearNeighbor(t, st, pool, yearID, "Share racer")
	removal, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removal.Rollback() }()
	var removalPID int
	if err := removal.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&removalPID); err != nil {
		t.Fatal(err)
	}
	if _, err := removal.ExecContext(ctx, `DELETE FROM billing_year_neighbors WHERE billing_year_id=$1 AND neighbor_id=$2`, yearID, leaving); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := st.CreateStatementShare(ctx, "race-create-statement", leaving, yearID, future, "it")
		done <- err
	}()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	waitForDatabaseBlock(t, wait, pool, removalPID)
	if err := removal.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("link created across a removal: err=%v, want ErrNotFound", err)
	}

	stale := addYearNeighbor(t, st, pool, yearID, "Share stale")
	if _, err := st.CreateStatementShare(ctx, "stale-membership-statement", stale, yearID, future, "it"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `DELETE FROM billing_year_neighbors WHERE billing_year_id=$1 AND neighbor_id=$2`, yearID, stale); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := st.ResolveStatementShare(ctx, "stale-membership-statement"); err != nil || ok {
		t.Fatalf("link without membership resolved: ok=%v err=%v", ok, err)
	}
}
