//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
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

func entryIDs(entries []models.Entry) []int64 {
	ids := make([]int64, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	return ids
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
	if err := st.SetEntryVoided(ctx, helpers[3], true, "sick"); err != nil {
		t.Fatal(err)
	}

	linked, err := st.SetEntryGroupVoided(ctx, mainID, true, "rain")
	if err != nil || !slices.Equal(entryIDs(linked), helpers[:2]) {
		t.Fatalf("void took %v, %v, want %v", entryIDs(linked), err, helpers[:2])
	}
	want := []string{"rain", "rain", "rain", "Aus Buchung entfernt", "sick"}
	if got := groupStates(t, pool, all...); !slices.Equal(got, want) {
		t.Fatalf("after void = %q, want %q", got, want)
	}

	// A repeated request keeps the first reason, or the group would fall apart.
	if err := st.SetEntryVoided(ctx, mainID, true, "storm"); err != nil {
		t.Fatal(err)
	}
	if again, err := st.SetEntryGroupVoided(ctx, mainID, true, "storm"); err != nil || len(again) != 0 {
		t.Fatalf("repeated void took %v, %v", entryIDs(again), err)
	}
	if got := groupStates(t, pool, all...); !slices.Equal(got, want) {
		t.Fatalf("after a repeated void = %q, want %q", got, want)
	}

	// Restoring from a helper reaches the machine and the other helper too.
	linked, err = st.SetEntryGroupVoided(ctx, helpers[1], false, "")
	if err != nil || !slices.Equal(entryIDs(linked), []int64{mainID, helpers[0]}) {
		t.Fatalf("restore took %v, %v", entryIDs(linked), err)
	}
	want = []string{"active", "active", "active", "Aus Buchung entfernt", "sick"}
	if got := groupStates(t, pool, all...); !slices.Equal(got, want) {
		t.Fatalf("after restore = %q, want %q", got, want)
	}

	// Removed helpers share one fixed reason; restoring one leaves the rest.
	if err := st.SetEntryVoided(ctx, helpers[0], true, "Aus Buchung entfernt"); err != nil {
		t.Fatal(err)
	}
	linked, err = st.SetEntryGroupVoided(ctx, helpers[2], false, "")
	if err != nil || len(linked) != 0 {
		t.Fatalf("restoring a removed helper took %v, %v", entryIDs(linked), err)
	}

	linked, err = st.DeleteEntryGroup(ctx, helpers[0])
	if err != nil || len(linked) != 4 {
		t.Fatalf("delete took %v, %v", entryIDs(linked), err)
	}
	if got := groupStates(t, pool, all...); slices.ContainsFunc(got, func(s string) bool { return s != "deleted" }) {
		t.Fatalf("after delete = %q", got)
	}
	if _, err := st.DeleteEntryGroup(ctx, mainID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleting a missing group = %v", err)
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
			_, err := st.SetEntryGroupVoided(ctx, helpers[0], true, "forbidden")
			return err
		},
		"delete": func(ctx context.Context) error {
			_, err := st.DeleteEntryGroup(ctx, helpers[0])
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
