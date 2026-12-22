package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/db"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestCreateEntryPairIntegration proves the person-with-Gespann booking: one
// call books the machine entry AND its Mannstunden companion in one
// transaction, links the companion to the machine entry, and a full replay of
// the same pair (same idempotency keys) is a no-op on both halves — never a
// third or fourth row.
func TestCreateEntryPairIntegration(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB integration test")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(pool, "test-encryption-secret")

	yr := 2102
	personName := fmt.Sprintf("Pair Helfer %d", os.Getpid())
	f := fixtures{Years: []int{yr}, NeighborNames: []string{"Pair Nachbar 2102"}}
	purgePerson := func() { _, _ = pool.ExecContext(ctx, `DELETE FROM persons WHERE name=$1`, personName) }
	purgeFixtures(t, ctx, pool, f)
	purgePerson()
	t.Cleanup(func() { purgeFixtures(t, ctx, pool, f); purgePerson() })

	baseID, err := st.CreateEmptyBase(ctx, yr, "Pair-Basis")
	if err != nil {
		t.Fatalf("base: %v", err)
	}
	yearID, err := st.CreateBillingYear(ctx, yr, baseID, "Pair-Jahr")
	if err != nil {
		t.Fatalf("year: %v", err)
	}
	nid, err := st.CreateNeighbor(ctx, "Pair Nachbar 2102", "")
	if err != nil {
		t.Fatalf("neighbor: %v", err)
	}
	if err := st.AddNeighborToYear(ctx, yearID, nid); err != nil {
		t.Fatalf("add neighbor: %v", err)
	}
	pid, err := st.CreatePerson(ctx, personName, dec("28.50"), "")
	if err != nil {
		t.Fatalf("person: %v", err)
	}

	mkPair := func() (*models.Entry, *models.Entry) {
		main := &models.Entry{
			NeighborID: nid, BillingYearID: yearID, Date: day(yr, 6, 1), TaskLabel: "Mähen",
			Unit: "h", Hours: dec("3"), HourlyRate: dec("40"), Cost: dec("120.00"),
			IdempotencyKey: fmt.Sprintf("pairtest-%d", os.Getpid()),
		}
		comp := &models.Entry{
			NeighborID: nid, BillingYearID: yearID, Date: day(yr, 6, 1), TaskLabel: "Mannstunden " + personName,
			Unit: "Mannstunde", Quantity: dec("3"), UnitPrice: dec("28.50"), Cost: dec("85.50"),
			PersonID:       &pid,
			IdempotencyKey: fmt.Sprintf("pairtest-%d-p", os.Getpid()),
		}
		return main, comp
	}

	main, comp := mkPair()
	mainID, compID, err := st.CreateEntryPair(ctx, main, nil, comp)
	if err != nil {
		t.Fatalf("pair: %v", err)
	}
	if mainID == 0 || compID == 0 {
		t.Fatalf("pair: expected two fresh ids, got main=%d companion=%d", mainID, compID)
	}
	var linked int64
	if err := pool.QueryRowContext(ctx,
		`SELECT linked_entry_id FROM entries WHERE id=$1`, compID).Scan(&linked); err != nil {
		t.Fatalf("read link: %v", err)
	}
	if linked != mainID {
		t.Fatalf("companion links to %d, want %d", linked, mainID)
	}

	// Replay: both keys exist — no new rows, no error, ids report "already there".
	main2, comp2 := mkPair()
	m2, c2, err := st.CreateEntryPair(ctx, main2, nil, comp2)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if m2 != 0 || c2 != 0 {
		t.Fatalf("replay created rows: main=%d companion=%d", m2, c2)
	}
	var n int
	if err := pool.QueryRowContext(ctx,
		`SELECT count(*) FROM entries WHERE billing_year_id=$1 AND neighbor_id=$2`, yearID, nid).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("after replay: %d entries, want exactly 2", n)
	}

	// Partner lookup works from BOTH sides.
	if pid, err := st.LinkedPartnerID(ctx, mainID); err != nil || pid != compID {
		t.Fatalf("partner of machine = %d (%v), want %d", pid, err, compID)
	}
	if pid, err := st.LinkedPartnerID(ctx, compID); err != nil || pid != mainID {
		t.Fatalf("partner of companion = %d (%v), want %d", pid, err, mainID)
	}

	// A machine-only deletion nulls the surviving helper's FK. Replaying must
	// reconnect that SAME helper, without repricing it from today's master data.
	if err := st.DeleteEntry(ctx, mainID); err != nil {
		t.Fatalf("delete machine half: %v", err)
	}
	if partner, err := st.LinkedPartnerID(ctx, compID); err != nil || partner != 0 {
		t.Fatalf("surviving helper partner = %d (%v), want 0", partner, err)
	}
	main3, comp3 := mkPair()
	comp3.UnitPrice, comp3.Cost = dec("99"), dec("297")
	m3, c3, err := st.CreateEntryPair(ctx, main3, nil, comp3)
	if err != nil || m3 == 0 || c3 != 0 {
		t.Fatalf("restore machine: main=%d companion=%d err=%v", m3, c3, err)
	}
	mainID = m3
	if partner, err := st.LinkedPartnerID(ctx, mainID); err != nil || partner != compID {
		t.Fatalf("restored machine partner = %d (%v), want %d", partner, err, compID)
	}
	if partner, err := st.LinkedPartnerID(ctx, compID); err != nil || partner != mainID {
		t.Fatalf("surviving helper partner = %d (%v), want %d", partner, err, mainID)
	}
	var quantity, price, savedCost string
	var personID int64
	if err := pool.QueryRowContext(ctx,
		`SELECT quantity::text, unit_price::text, cost::text, person_id FROM entries WHERE id=$1`,
		compID).Scan(&quantity, &price, &savedCost, &personID); err != nil {
		t.Fatalf("read surviving helper: %v", err)
	}
	if !dec(quantity).Equal(dec("3")) || !dec(price).Equal(dec("28.50")) ||
		!dec(savedCost).Equal(dec("85.50")) || personID != pid {
		t.Fatalf("relink changed helper: quantity=%s price=%s cost=%s person=%d", quantity, price, savedCost, personID)
	}
	main4, comp4 := mkPair()
	if m, c, err := st.CreateEntryPair(ctx, main4, nil, comp4); err != nil || m != 0 || c != 0 {
		t.Fatalf("replay restored pair: main=%d companion=%d err=%v", m, c, err)
	}

	// The converse still works: recreate only the helper, linked to the existing
	// machine. The subsequent sync/delete checks exercise the recovered pair.
	if err := st.DeleteEntry(ctx, compID); err != nil {
		t.Fatalf("delete helper half: %v", err)
	}
	main5, comp5 := mkPair()
	m5, c5, err := st.CreateEntryPair(ctx, main5, nil, comp5)
	if err != nil || m5 != 0 || c5 == 0 {
		t.Fatalf("restore helper: main=%d companion=%d err=%v", m5, c5, err)
	}
	compID = c5
	if partner, err := st.LinkedPartnerID(ctx, compID); err != nil || partner != mainID {
		t.Fatalf("restored helper partner = %d (%v), want %d", partner, err, mainID)
	}

	// Hour sync: 3 h -> 5 h on the companion re-prices at ITS rate (5 x 28.50).
	cost, err := st.SyncPairHours(ctx, compID, dec("5"))
	if err != nil {
		t.Fatalf("sync companion: %v", err)
	}
	if cost.StringFixed(2) != "142.50" {
		t.Fatalf("companion cost after sync = %s, want 142.50", cost.StringFixed(2))
	}
	// And on the machine side at the frozen hourly rate (5 x 40).
	cost, err = st.SyncPairHours(ctx, mainID, dec("5"))
	if err != nil {
		t.Fatalf("sync machine: %v", err)
	}
	if cost.StringFixed(2) != "200.00" {
		t.Fatalf("machine cost after sync = %s, want 200.00", cost.StringFixed(2))
	}
	var mh string
	if err := pool.QueryRowContext(ctx, `SELECT hours::text FROM entries WHERE id=$1`, mainID).Scan(&mh); err != nil {
		t.Fatalf("read hours: %v", err)
	}
	if dec(mh).Cmp(dec("5")) != 0 {
		t.Fatalf("machine hours after sync = %s, want 5", mh)
	}

	// Pair delete removes both atomically.
	if _, err := st.DeleteEntryGroup(ctx, mainID, []int64{compID}); err != nil {
		t.Fatalf("pair delete: %v", err)
	}
	if err := pool.QueryRowContext(ctx,
		`SELECT count(*) FROM entries WHERE billing_year_id=$1 AND neighbor_id=$2`, yearID, nid).Scan(&n); err != nil {
		t.Fatalf("count after delete: %v", err)
	}
	if n != 0 {
		t.Fatalf("after pair delete: %d entries, want 0", n)
	}
}

// TestSkontoFrozenIntoSnapshotIntegration: the Skonto clause is part of the
// invoice's payment terms, so it freezes WITH the § 11 snapshot at issuance —
// deadline anchored on the issue date — instead of being recomputed live from
// the company row (which the PDF never saw and the Beleg dropped after expiry).
func TestSkontoFrozenIntoSnapshotIntegration(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB integration test")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(pool, "test-encryption-secret")
	lockCompanyRow(t, ctx, pool)

	f := fixtures{Years: []int{2105}, NeighborNames: []string{"Skonto Nachbar 2105"}}
	purgeFixtures(t, ctx, pool, f)
	t.Cleanup(func() { purgeFixtures(t, ctx, pool, f) })

	baseID, err := st.CreateEmptyBase(ctx, 2105, "Skonto-Basis")
	if err != nil {
		t.Fatalf("base: %v", err)
	}
	yearID, err := st.CreateBillingYear(ctx, 2105, baseID, "Skonto-Jahr")
	if err != nil {
		t.Fatalf("year: %v", err)
	}
	nid, err := st.CreateNeighbor(ctx, "Skonto Nachbar 2105", "")
	if err != nil {
		t.Fatalf("neighbor: %v", err)
	}
	if _, err := pool.ExecContext(ctx, `UPDATE neighbors SET address='Dorfstraße 1, 4780' WHERE id=$1`, nid); err != nil {
		t.Fatalf("neighbor address: %v", err)
	}
	if err := st.AddNeighborToYear(ctx, yearID, nid); err != nil {
		t.Fatalf("add neighbor: %v", err)
	}
	if err := st.UpdateCompany(ctx, models.Company{
		Name: "Hof Skonto", Address: "Feldweg 3", TaxID: "ATU123",
		TaxNote: "Kleinunternehmer", TaxMode: "kleinunternehmer", VATRate: dec("0"),
		SkontoPct: dec("2"), SkontoDays: 14,
	}); err != nil {
		t.Fatalf("company: %v", err)
	}
	if _, err := st.CreateEntry(ctx, &models.Entry{
		NeighborID: nid, BillingYearID: yearID, Date: day(2105, 5, 9), TaskLabel: "Mähen",
		Unit: "h", Hours: dec("2"), HourlyRate: dec("40"), Cost: dec("80.00"),
	}, nil); err != nil {
		t.Fatalf("entry: %v", err)
	}
	iv, err := st.IssueInvoice(ctx, yearID, nid, 2105, time.Time{})
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if iv.Content == nil {
		t.Fatal("no snapshot")
	}
	if iv.Content.SkontoPct.Cmp(dec("2")) != 0 {
		t.Fatalf("frozen SkontoPct = %s, want 2", iv.Content.SkontoPct)
	}
	wantUntil := iv.IssuedOn.AddDate(0, 0, 14).Format("2006-01-02")
	if got := iv.Content.SkontoUntil.Format("2006-01-02"); got != wantUntil {
		t.Fatalf("frozen SkontoUntil = %s, want %s (issue date + 14)", got, wantUntil)
	}
	// Changing the company terms afterwards must not move the frozen clause.
	if err := st.UpdateCompany(ctx, models.Company{
		Name: "Hof Skonto", Address: "Feldweg 3", TaxID: "ATU123",
		TaxNote: "Kleinunternehmer", TaxMode: "kleinunternehmer", VATRate: dec("0"),
		SkontoPct: dec("5"), SkontoDays: 30,
	}); err != nil {
		t.Fatalf("company update: %v", err)
	}
	iv2, err := st.GetInvoice(ctx, yearID, nid)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if iv2.Content.SkontoPct.Cmp(dec("2")) != 0 || iv2.Content.SkontoUntil.Format("2006-01-02") != wantUntil {
		t.Fatalf("snapshot moved after company change: %s / %s", iv2.Content.SkontoPct, iv2.Content.SkontoUntil)
	}
}

// TestCreditCapAllCreditsIntegration proves Variante A of the credit cap: the
// neighbor+year's issued credit notes — attached AND free together — can never
// exceed the invoice gross, from any direction. Without it, a free Gutschrift
// plus a full attached one drove InvoiceRemaining negative, and the credit
// payout would have paid out cash that never came in.
func TestCreditCapAllCreditsIntegration(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB integration test")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(pool, "test-encryption-secret")
	lockCompanyRow(t, ctx, pool)

	f := fixtures{Years: []int{2103, 2104}, NeighborNames: []string{"Kappe Nachbar 2103", "Kappe Nachbar 2104"}}
	purgeFixtures(t, ctx, pool, f)
	t.Cleanup(func() { purgeFixtures(t, ctx, pool, f) })

	// Shared setup: company + one 218.00 booking → invoice gross 218.00 (no VAT).
	setup := func(t *testing.T, yr int, name string) (yearID, nid int64) {
		t.Helper()
		baseID, err := st.CreateEmptyBase(ctx, yr, "Kappen-Basis")
		if err != nil {
			t.Fatalf("base: %v", err)
		}
		yearID, err = st.CreateBillingYear(ctx, yr, baseID, "Kappen-Jahr")
		if err != nil {
			t.Fatalf("year: %v", err)
		}
		nid, err = st.CreateNeighbor(ctx, name, "")
		if err != nil {
			t.Fatalf("neighbor: %v", err)
		}
		if _, err := pool.ExecContext(ctx, `UPDATE neighbors SET address='Dorfstraße 1, 4780' WHERE id=$1`, nid); err != nil {
			t.Fatalf("neighbor address: %v", err)
		}
		if err := st.AddNeighborToYear(ctx, yearID, nid); err != nil {
			t.Fatalf("add neighbor: %v", err)
		}
		if err := st.UpdateCompany(ctx, models.Company{
			Name: "Hof Kappe", Address: "Feldweg 3", TaxID: "ATU123",
			TaxNote: "Kleinunternehmer", TaxMode: "kleinunternehmer", VATRate: dec("0"),
		}); err != nil {
			t.Fatalf("company: %v", err)
		}
		if _, err := st.CreateEntry(ctx, &models.Entry{
			NeighborID: nid, BillingYearID: yearID, Date: day(yr, 5, 9), TaskLabel: "Mähen",
			Unit: "h", Hours: dec("5.45"), HourlyRate: dec("40"), Cost: dec("218.00"),
		}, nil); err != nil {
			t.Fatalf("entry: %v", err)
		}
		return yearID, nid
	}

	t.Run("attached cap counts free credits", func(t *testing.T) {
		yearID, nid := setup(t, 2103, "Kappe Nachbar 2103")
		// Free credit BEFORE the invoice: allowed, there is nothing to cap against.
		if _, err := st.FreeGutschrift(ctx, yearID, nid, 2103, dec("50"), "Vorab"); err != nil {
			t.Fatalf("free gutschrift: %v", err)
		}
		if _, err := st.IssueInvoice(ctx, yearID, nid, 2103, time.Time{}); err != nil {
			t.Fatalf("issue: %v", err)
		}
		// Attached credit over the full gross must now fail: 50 are already credited.
		if _, err := st.GutschriftInvoice(ctx, yearID, nid, dec("218.00"), "voll"); !errors.Is(err, store.ErrGutschriftTooLarge) {
			t.Fatalf("attached over cap: got %v, want ErrGutschriftTooLarge", err)
		}
		// The exact remainder is fine.
		if _, err := st.GutschriftInvoice(ctx, yearID, nid, dec("168.00"), "rest"); err != nil {
			t.Fatalf("attached at cap: %v", err)
		}
		// And nothing more — free path is capped too now that an invoice exists.
		if _, err := st.FreeGutschrift(ctx, yearID, nid, 2103, dec("0.01"), "zuviel"); !errors.Is(err, store.ErrGutschriftTooLarge) {
			t.Fatalf("free over cap: got %v, want ErrGutschriftTooLarge", err)
		}
		// The balance can no longer be negative.
		rest, err := st.InvoiceRemaining(ctx, yearID, nid)
		if err != nil {
			t.Fatalf("remaining: %v", err)
		}
		if rest.IsNegative() {
			t.Fatalf("remaining went negative: %s", rest)
		}
	})

	t.Run("issue refused below already-credited total", func(t *testing.T) {
		yearID, nid := setup(t, 2104, "Kappe Nachbar 2104")
		// A free credit above the would-be invoice (218.00) is refused up front
		// now (LED-03) …
		if _, err := st.FreeGutschrift(ctx, yearID, nid, 2104, dec("500"), "Kulanz"); !errors.Is(err, store.ErrGutschriftExceedsBookings) {
			t.Fatalf("oversized pre-invoice credit: got %v, want ErrGutschriftExceedsBookings", err)
		}
		// … but bookings can still shrink below an allowed credit afterwards;
		// IssueInvoice keeps refusing to be born below what was credited.
		if _, err := st.FreeGutschrift(ctx, yearID, nid, 2104, dec("200"), "Kulanz"); err != nil {
			t.Fatalf("free gutschrift: %v", err)
		}
		if _, err := pool.ExecContext(ctx,
			`UPDATE entries SET cost=100, hours=2.5 WHERE billing_year_id=$1 AND neighbor_id=$2`, yearID, nid); err != nil {
			t.Fatalf("shrink booking: %v", err)
		}
		if _, err := st.IssueInvoice(ctx, yearID, nid, 2104, time.Time{}); !errors.Is(err, store.ErrGutschriftTooLarge) {
			t.Fatalf("issue below credits: got %v, want ErrGutschriftTooLarge", err)
		}
	})
}
