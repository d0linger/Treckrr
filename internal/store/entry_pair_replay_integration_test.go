//go:build integration

package store_test

import (
	"sync"
	"testing"

	"github.com/d0linger/treckrr/internal/store"
)

// TestSingleHelperReplay covers a booking whose adapter supplies no helper key:
// repeated and concurrent requests store the helper once, and a helper stored
// before helpers had keys is recognized instead of being booked again.
func TestSingleHelperReplay(t *testing.T) {
	for _, fingerprint := range []string{"", "request-fingerprint"} {
		st, pool, yearID, neighborID := scratchBookingFixture(t)
		ctx := t.Context()
		book := func(key string) (store.BookingResult, error) {
			main, people := integrationEntryGroup(yearID, neighborID, key)
			main.RequestFingerprint, people[0].RequestFingerprint = fingerprint, fingerprint
			return st.CreateBooking(ctx, store.BookingCommand{Entry: main, Helpers: people[:1],
				Audit: &store.EntryAudit{Detail: "main", CompanionDetail: "helper"}})
		}
		counts := func() (entries, audits int) {
			t.Helper()
			if err := pool.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM entries),
				(SELECT count(*) FROM audit_log WHERE action='create' AND entity='entry')`).Scan(&entries, &audits); err != nil {
				t.Fatal(err)
			}
			return entries, audits
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 6 {
			wg.Go(func() {
				<-start
				if _, err := book("concurrent"); err != nil {
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		if entries, audits := counts(); entries != 2 || audits != 2 {
			t.Fatalf("concurrent requests stored %d entries and %d audit rows, want 2 and 2", entries, audits)
		}

		if _, err := book("before-the-fix"); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.ExecContext(ctx, `UPDATE entries SET idempotency_key=NULL
			WHERE linked_entry_id=(SELECT id FROM entries WHERE idempotency_key='before-the-fix')`); err != nil {
			t.Fatal(err)
		}
		result, err := book("before-the-fix")
		if err != nil || result.MainID != 0 || result.HelperIDs[0] != 0 {
			t.Fatalf("replay = %+v, %v, want a no-op", result, err)
		}
		if entries, audits := counts(); entries != 4 || audits != 4 {
			t.Fatalf("after the replay %d entries and %d audit rows, want 4 and 4", entries, audits)
		}
	}
}
