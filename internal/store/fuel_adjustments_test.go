package store

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

func TestEffectiveFuelAdjustment(t *testing.T) {
	adjustments := []models.FuelAdjustment{
		{ID: 3, EffectiveFrom: adjustmentDay(2026, 7, 1), Label: "Sommer"},
		{ID: 1, EffectiveFrom: adjustmentDay(2026, 1, 1), Label: "Winter"},
		{ID: 2, EffectiveFrom: adjustmentDay(2026, 4, 1), Label: "Frühling"},
	}
	tests := []struct {
		name string
		date time.Time
		want string
	}{
		{name: "before first", date: adjustmentDay(2025, 12, 31)},
		{name: "first boundary", date: adjustmentDay(2026, 1, 1), want: "Winter"},
		{name: "between versions", date: adjustmentDay(2026, 6, 30), want: "Frühling"},
		{name: "latest boundary", date: adjustmentDay(2026, 7, 1), want: "Sommer"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := EffectiveFuelAdjustment(adjustments, test.date)
			if test.want == "" {
				if got != nil {
					t.Fatalf("got %q, want no adjustment", got.Label)
				}
				return
			}
			if got == nil || got.Label != test.want {
				t.Fatalf("got %#v, want %q", got, test.want)
			}
		})
	}
}

// TestCarriedFuelAdjustments pins what a copied price basis keeps: the version
// in force on 1 January and every later one, never one that was replaced.
func TestCarriedFuelAdjustments(t *testing.T) {
	version := func(id int64, year int, month time.Month, day int, amount string) models.FuelAdjustment {
		return models.FuelAdjustment{ID: id, EffectiveFrom: adjustmentDay(year, month, day), Label: "Diesel",
			AmountPerH: decimal.RequireFromString(amount)}
	}
	for _, tc := range []struct {
		name     string
		versions []models.FuelAdjustment
		want     []string
	}{
		{"none", nil, nil},
		{"replaced before the year", []models.FuelAdjustment{version(1, 2026, 3, 1, "3"), version(2, 2026, 10, 1, "4.2")},
			[]string{"2027-01-01 4.2"}},
		{"from 1 January", []models.FuelAdjustment{version(1, 2026, 3, 1, "3"), version(2, 2027, 1, 1, "5")},
			[]string{"2027-01-01 5"}},
		{"starts within the year", []models.FuelAdjustment{version(1, 2027, 4, 1, "6")}, []string{"2027-04-01 6"}},
		{"newest first, as the store lists them",
			[]models.FuelAdjustment{version(3, 2027, 9, 1, "7"), version(2, 2027, 4, 1, "6"), version(1, 2026, 3, 1, "3")},
			[]string{"2027-01-01 3", "2027-04-01 6", "2027-09-01 7"}},
		{"ended", []models.FuelAdjustment{version(1, 2026, 3, 1, "3"), version(2, 2026, 7, 1, "0")},
			[]string{"2027-01-01 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, a := range CarriedFuelAdjustments(tc.versions, 2027) {
				got = append(got, a.EffectiveFrom.Format(time.DateOnly)+" "+a.AmountPerH.String())
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("carried %v, want %v", got, tc.want)
			}
		})
	}
}

func adjustmentDay(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}
