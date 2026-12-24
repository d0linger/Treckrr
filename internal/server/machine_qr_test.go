package server

import (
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
