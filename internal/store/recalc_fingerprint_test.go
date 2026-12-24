package store

import (
	"slices"
	"testing"

	"github.com/shopspring/decimal"
)

// TestRecalcFingerprint pins what the recalc confirmation compares: the
// preview and the apply step run the preview query separately, so the order
// of its rows must not matter, while any change to a value the apply step
// writes must. Rows that neither change nor keep an unconfirmed price are not
// part of the confirmed outcome.
func TestRecalcFingerprint(t *testing.T) {
	d := decimal.RequireFromString
	rows := []RecalcRow{
		{EntryID: 3, OldCost: d("92"), NewCost: d("100"), NewRate: d("50"), NewHours: d("2"), Changed: true},
		{EntryID: 1, OldCost: d("46"), NewCost: d("50"), NewRate: d("50"), NewHours: d("1"), Changed: true},
		{EntryID: 2, OldCost: d("10"), NewCost: d("10"), NewRate: d("10"), NewHours: d("1")},
	}
	base := RecalcFingerprint(rows)
	reversed := slices.Clone(rows)
	slices.Reverse(reversed)
	if got := RecalcFingerprint(reversed); got != base {
		t.Error("fingerprint depends on the row order of the preview query")
	}
	if RecalcFingerprint(rows[:2]) != base {
		t.Error("an unchanged row altered the fingerprint")
	}
	kept := slices.Clone(rows)
	kept[2].Unresolved, kept[2].Unconfirmed = true, true
	if RecalcFingerprint(kept) == base {
		t.Error("another booking that keeps its price is not part of the confirmed outcome")
	}
	confirmed := slices.Clone(rows)
	confirmed[0].Changed, confirmed[0].Unresolved, confirmed[0].Unconfirmed = false, true, true
	if RecalcFingerprint(confirmed) == base {
		t.Error("a booking that keeps its price instead of changing kept the same fingerprint")
	}
	moved := slices.Clone(rows)
	moved[0].NewCost = d("101")
	if RecalcFingerprint(moved) == base {
		t.Error("a different new cost kept the same fingerprint")
	}
	relabeled := slices.Clone(rows)
	relabeled[1].FuelAdjustmentLabel = "Diesel neu"
	if RecalcFingerprint(relabeled) == base {
		t.Error("a different fuel adjustment label kept the same fingerprint")
	}
	termed := slices.Clone(rows)
	termed[1].PriceTermPct = d("5")
	if RecalcFingerprint(termed) == base {
		t.Error("a different price term kept the same fingerprint")
	}
	if RecalcFingerprint(rows) != base || rows[0].EntryID != 3 {
		t.Error("fingerprinting reordered the caller's rows")
	}
}
