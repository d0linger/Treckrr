package server

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/store"
)

// TestNewYearFigures pins the totals on the years list to the dashboard's
// rule: the balance sums every neighbor, while "open" counts only what
// neighbors still owe, so a credit never reduces it.
func TestNewYearFigures(t *testing.T) {
	t.Parallel()
	d := decimal.RequireFromString
	rows := []store.YearNeighborSummary{
		{Cost: d("327.55"), Remaining: d("227.55")},
		{Cost: d("360"), Remaining: d("360")},
		{Cost: d("-40"), Remaining: d("-40")}, // credit: the neighbor is owed money
		{Cost: d("100"), Remaining: d("0")},   // settled
	}
	got := newYearFigures(rows)
	if got.Neighbors != 4 {
		t.Errorf("Neighbors = %d, want 4", got.Neighbors)
	}
	if !got.Cost.Equal(d("747.55")) {
		t.Errorf("Cost = %s, want 747.55", got.Cost)
	}
	if !got.Open.Equal(d("587.55")) {
		t.Errorf("Open = %s, want 587.55", got.Open)
	}

	empty := newYearFigures(nil)
	if empty == nil || empty.Neighbors != 0 || !empty.Cost.IsZero() || !empty.Open.IsZero() {
		t.Errorf("empty year figures = %+v, want zero values", empty)
	}
}
