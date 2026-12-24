package server

import (
	"slices"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/models"
)

// TestScanYear: once the next year is prepared, a scan in December still opens
// the year in which the work is being done.
func TestScanYear(t *testing.T) {
	years := []models.BillingYear{{ID: 3, Year: 2027}, {ID: 2, Year: 2026}, {ID: 1, Year: 2025}}
	december := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		years []models.BillingYear
		asked int64
		today time.Time
		want  int64
	}{
		{"this calendar year", years, 0, december, 2},
		{"asked for", years, 3, december, 3},
		{"asked for one that is not offered", years, 9, december, 2},
		{"newest without this year", years, 0, december.AddDate(3, 0, 0), 3},
		{"none", nil, 0, december, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got int64
			if year := scanYear(tc.years, tc.asked, tc.today); year != nil {
				got = year.ID
			}
			if got != tc.want {
				t.Errorf("year %d, want %d", got, tc.want)
			}
		})
	}
}

// TestScanYears: a year whose price basis lacks the item is not offered. When the
// current year is not among the offered ones, the scan has to say why.
func TestScanYears(t *testing.T) {
	years := []models.BillingYear{{ID: 4, Year: 2027, BaseID: 14}, {ID: 3, Year: 2026, BaseID: 13}, {ID: 2, Year: 2025, BaseID: 12},
		{ID: 1, Year: 2024, BaseID: 11, Status: models.YearCompleted}}
	for _, tc := range []struct {
		name  string
		bases []int64 // that have the item
		today int
		want  []int64
		why   string
	}{
		{"everywhere", []int64{11, 12, 13, 14}, 2026, []int64{4, 3, 2}, ""},
		{"not in the current year", []int64{12, 14}, 2026, []int64{4, 2}, scanYearLacksItem},
		{"not in the next year", []int64{12, 13}, 2026, []int64{3, 2}, ""},
		{"in a completed year only", []int64{11}, 2026, nil, scanYearLacksItem},
		{"current year completed", []int64{11, 12}, 2024, []int64{2}, scanYearCompleted},
		{"no billing year for the current one", []int64{13, 14}, 2028, []int64{4, 3}, scanYearMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := make(map[int64]int64)
			for _, id := range tc.bases {
				items[id] = 1
			}
			eligible, why := scanYears(years, items, time.Date(tc.today, 12, 20, 9, 0, 0, 0, time.UTC))
			var got []int64
			for _, year := range eligible {
				got = append(got, year.ID)
			}
			if !slices.Equal(got, tc.want) || why != tc.why {
				t.Errorf("years %v (%q), want %v (%q)", got, why, tc.want, tc.why)
			}
		})
	}
}
