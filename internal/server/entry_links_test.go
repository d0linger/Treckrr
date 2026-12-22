package server

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// TestEntryGroupLinks covers what the booking cards and confirm dialogs name.
func TestEntryGroupLinks(t *testing.T) {
	main := int64(1)
	two := decimal.NewFromInt(2)
	entries := []models.Entry{
		{ID: 1, TaskLabel: "Mähen", Unit: "h", Hours: decimal.RequireFromString("2.5")},
		{ID: 2, LinkedEntryID: &main, TaskLabel: "Anna", Unit: models.UnitMannstunde, Quantity: two},
		{ID: 3, LinkedEntryID: &main, TaskLabel: "Ben", Unit: models.UnitMannstunde, Quantity: two, Voided: true, VoidReason: "krank"},
		{ID: 4, TaskLabel: "Pressen", Unit: "Ballen", Quantity: two},
	}
	links := entryGroupLinks(entries)
	if _, ok := links[4]; ok || len(links) != 3 {
		t.Fatalf("links = %+v, want only the three members of the group", links)
	}
	if got := links[1]; len(got.Helpers) != 2 || got.Main != "" ||
		got.Void != "Verknüpfte Buchung (Anna · 2 h)" ||
		got.Delete != "Verknüpfte Buchungen (Anna · 2 h, Ben · 2 h (storniert))" {
		t.Errorf("machine booking links = %+v", got)
	}
	if got := links[2]; got.Main != "Mähen · 2,5 h" || got.Helpers != nil || got.Void != "Verknüpfte Buchung (Mähen · 2,5 h)" {
		t.Errorf("helper links = %+v", got)
	}
	if got := links[3]; got.Void != "" {
		t.Errorf("restoring a helper voided alone offers %q", got.Void)
	}
	entries[1].InvoiceLocked = true
	if got := entryGroupLinks(entries)[1]; got.Void != "" || got.Delete != "" {
		t.Errorf("a group with an invoiced member offers %+v", got)
	}
}

// TestHasCreatedRows: a zero helper ID is a row an earlier attempt stored.
func TestHasCreatedRows(t *testing.T) {
	for _, tc := range []struct {
		result bookingCreateResult
		want   bool
	}{
		{bookingCreateResult{HelperIDs: []int64{0}}, false},
		{bookingCreateResult{HelperIDs: []int64{0, 5}}, true},
		{bookingCreateResult{MainID: 1}, true},
	} {
		if got := tc.result.hasCreatedRows(); got != tc.want {
			t.Errorf("%+v created rows = %v, want %v", tc.result, got, tc.want)
		}
	}
}
