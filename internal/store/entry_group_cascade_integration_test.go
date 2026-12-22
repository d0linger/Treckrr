//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// groupStates maps each entry to its void reason, or "active".
func groupStates(t *testing.T, pool *sql.DB, ids ...int64) []string {
	t.Helper()
	out := make([]string, len(ids))
	for i, id := range ids {
		var voided bool
		var reason string
		err := pool.QueryRowContext(t.Context(), `SELECT voided, void_reason FROM entries WHERE id=$1`, id).Scan(&voided, &reason)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			out[i] = "deleted"
		case err != nil:
			t.Fatal(err)
		case voided:
			out[i] = reason
		default:
			out[i] = "active"
		}
	}
	return out
}

// TestEntryGroupCascade covers a booking with several people: all of them follow
// a void, and a restore brings back only those voided together. A helper removed
// by an edit must stay out, or the neighbor is charged for work nobody did.
func TestEntryGroupCascade(t *testing.T) {
	st, pool, yearID, neighborID := scratchBookingFixture(t)
	ctx := t.Context()
	main, people := integrationEntryGroup(yearID, neighborID, "cascade")
	third, fourth := *people[0], *people[0]
	third.PersonName, fourth.PersonName = "Third helper", "Fourth helper"
	mainID, helpers, err := st.CreateEntryGroup(ctx, main, nil, append(people, &third, &fourth))
	if err != nil {
		t.Fatal(err)
	}
	all := append([]int64{mainID}, helpers...)

	// The edit drops the third helper; the fourth is canceled on its own.
	edit := *main
	edit.ID = mainID
	var kept []*models.Entry
	for _, i := range []int{0, 1, 3} {
		stored, err := st.GetEntry(ctx, helpers[i])
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, stored)
	}
	if err := st.UpdateEntryGroup(ctx, &edit, nil, kept); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEntryVoided(ctx, helpers[3], true, "rain"); err != nil {
		t.Fatal(err)
	}

	// Members the operator did not confirm refuse the change.
	for _, confirmed := range [][]int64{nil, helpers[:1], helpers[:3], helpers[1:3]} {
		if _, err := st.SetEntryGroupVoided(ctx, mainID, true, "rain", confirmed); !errors.Is(err, store.ErrEntryGroupChanged) {
			t.Fatalf("void with %v confirmed = %v, want ErrEntryGroupChanged", confirmed, err)
		}
	}
	linked, err := st.SetEntryGroupVoided(ctx, mainID, true, "rain", []int64{helpers[1], helpers[0]})
	if err != nil || !slices.Equal(entryIDs(linked), helpers[:2]) {
		t.Fatalf("void took %v, %v, want %v", entryIDs(linked), err, helpers[:2])
	}
	want := []string{"rain", "rain", "rain", "Aus Buchung entfernt", "rain"}
	if got := groupStates(t, pool, all...); !slices.Equal(got, want) {
		t.Fatalf("after void = %q, want %q", got, want)
	}

	// A repeated request says so and keeps the first reason.
	if err := st.SetEntryVoided(ctx, mainID, true, "storm"); !errors.Is(err, store.ErrVoidUnchanged) {
		t.Fatalf("repeated void = %v, want ErrVoidUnchanged", err)
	}
	if _, err := st.SetEntryGroupVoided(ctx, mainID, true, "storm", nil); !errors.Is(err, store.ErrVoidUnchanged) {
		t.Fatalf("repeated group void = %v, want ErrVoidUnchanged", err)
	}
	if got := groupStates(t, pool, all...); !slices.Equal(got, want) {
		t.Fatalf("after a repeated void = %q, want %q", got, want)
	}

	// Restoring from a helper reaches the machine and the other helper too, but
	// not the one voided on its own for the same reason.
	linked, err = st.SetEntryGroupVoided(ctx, helpers[1], false, "", []int64{mainID, helpers[0]})
	if err != nil || !slices.Equal(entryIDs(linked), []int64{mainID, helpers[0]}) {
		t.Fatalf("restore took %v, %v", entryIDs(linked), err)
	}
	want = []string{"active", "active", "active", "Aus Buchung entfernt", "rain"}
	if got := groupStates(t, pool, all...); !slices.Equal(got, want) {
		t.Fatalf("after restore = %q, want %q", got, want)
	}

	// One edit removes both remaining helpers; restoring one leaves the other.
	if err := st.UpdateEntryGroup(ctx, &edit, nil, nil); err != nil {
		t.Fatal(err)
	}
	linked, err = st.SetEntryGroupVoided(ctx, helpers[0], false, "", nil)
	if err != nil || len(linked) != 0 {
		t.Fatalf("restoring a removed helper took %v, %v", entryIDs(linked), err)
	}

	others := []int64{mainID, helpers[1], helpers[2], helpers[3]}
	if _, err := st.DeleteEntryGroup(ctx, helpers[0], others[:3]); !errors.Is(err, store.ErrEntryGroupChanged) {
		t.Fatalf("delete with one member unconfirmed = %v, want ErrEntryGroupChanged", err)
	}
	linked, err = st.DeleteEntryGroup(ctx, helpers[0], others)
	if err != nil || len(linked) != 4 {
		t.Fatalf("delete took %v, %v", entryIDs(linked), err)
	}
	if got := groupStates(t, pool, all...); slices.ContainsFunc(got, func(s string) bool { return s != "deleted" }) {
		t.Fatalf("after delete = %q", got)
	}
	if _, err := st.DeleteEntryGroup(ctx, mainID, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleting a missing group = %v", err)
	}
}

// TestBulkVoidKeepsGroupsTogether: linked bookings voided from the booking list
// without a reason come back together, an unrelated one stays on its own.
func TestBulkVoidKeepsGroupsTogether(t *testing.T) {
	st, pool, yearID, neighborID := scratchBookingFixture(t)
	ctx := t.Context()
	var ids []int64
	for _, name := range []string{"bulk", "other"} {
		main, people := integrationEntryGroup(yearID, neighborID, name)
		mainID, helpers, err := st.CreateEntryGroup(ctx, main, nil, people)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(append(ids, mainID), helpers...)
	}
	// The first helper is out already; the second booking stays.
	if err := st.SetEntryVoided(ctx, ids[1], true, ""); err != nil {
		t.Fatal(err)
	}
	var refs []store.BookingRef
	for _, id := range ids[:4] {
		refs = append(refs, store.BookingRef{Source: "entry", ID: id})
	}
	if n, err := st.VoidBookings(ctx, refs, true, ""); err != nil || n != 3 {
		t.Fatalf("voided %d, %v, want 3", n, err)
	}
	want := []string{"", "", "", "", "active", "active"}
	if got := groupStates(t, pool, ids...); !slices.Equal(got, want) {
		t.Fatalf("after bulk void = %q, want %q", got, want)
	}
	linked, err := st.SetEntryGroupVoided(ctx, ids[0], false, "", ids[2:3])
	if err != nil || !slices.Equal(entryIDs(linked), ids[2:3]) {
		t.Fatalf("restore took %v, %v, want %v", entryIDs(linked), err, ids[2:3])
	}

	// Bookings voided before their time was stored are restored one by one.
	if _, err := pool.ExecContext(ctx, `UPDATE entries SET voided=true, voided_at=NULL WHERE id=ANY($1)`, ids[:3]); err != nil {
		t.Fatal(err)
	}
	if linked, err = st.SetEntryGroupVoided(ctx, ids[0], false, "", nil); err != nil || len(linked) != 0 {
		t.Fatalf("restoring an old void took %v, %v", entryIDs(linked), err)
	}
}

// TestEntryGroupCascadeRefusesInvoicedMember proves the change is all or
// nothing when only part of a group is already invoiced.
func TestEntryGroupCascadeRefusesInvoicedMember(t *testing.T) {
	st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
	ctx := t.Context()
	main, people := integrationEntryGroup(yearID, neighborID, "mixed")
	mainID, helpers, err := st.CreateEntryGroup(ctx, main, nil, people)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetEntryVoided(ctx, helpers[0], true, "later"); err != nil {
		t.Fatal(err)
	}
	issueFixtureInvoice(t, st, yearID, neighborID)
	if err := st.SetEntryVoided(ctx, helpers[0], false, ""); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func(context.Context) error{
		"void": func(ctx context.Context) error {
			_, err := st.SetEntryGroupVoided(ctx, helpers[0], true, "forbidden", nil)
			return err
		},
		"delete": func(ctx context.Context) error {
			_, err := st.DeleteEntryGroup(ctx, helpers[0], nil)
			return err
		},
	} {
		if err := run(ctx); !errors.Is(err, store.ErrInvoiceLocked) {
			t.Errorf("%s = %v, want ErrInvoiceLocked", name, err)
		}
		if got := groupStates(t, pool, mainID, helpers[0], helpers[1]); !slices.Equal(got, []string{"active", "active", "active"}) {
			t.Fatalf("%s changed part of the group: %q", name, got)
		}
	}
}

// TestEntryActionsAreAuditedAtomically: an action that cannot be recorded in the
// audit log must not happen, for one booking or a whole group.
func TestEntryActionsAreAuditedAtomically(t *testing.T) {
	st, pool, yearID, neighborID := scratchBookingFixture(t)
	main, people := integrationEntryGroup(yearID, neighborID, "audited")
	mainID, helpers, err := st.CreateEntryGroup(t.Context(), main, nil, people)
	if err != nil {
		t.Fatal(err)
	}
	unknown := int64(-1)
	ctx := store.WithAuditActor(t.Context(), store.AuditActor{UserID: &unknown, Username: "missing"})
	before := groupStates(t, pool, append([]int64{mainID}, helpers...)...)
	for name, run := range map[string]func() error{
		"void":         func() error { return st.SetEntryVoided(ctx, helpers[0], true, "rain") },
		"void group":   func() error { _, err := st.SetEntryGroupVoided(ctx, mainID, true, "rain", helpers); return err },
		"delete":       func() error { return st.DeleteEntry(ctx, helpers[0]) },
		"delete group": func() error { _, err := st.DeleteEntryGroup(ctx, mainID, helpers); return err },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "audit_log") {
			t.Errorf("%s without a valid audit entry = %v, want its refusal", name, err)
		}
		if got := groupStates(t, pool, append([]int64{mainID}, helpers...)...); !slices.Equal(got, before) {
			t.Fatalf("%s left the bookings as %q", name, got)
		}
	}
}
