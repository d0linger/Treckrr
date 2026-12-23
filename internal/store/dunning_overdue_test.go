package store

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// TestOverdueRowsByCalendarDay pins the dunning cut-off to the date. A due
// date scans as UTC midnight while the clock reads local time; comparing the
// two instants would make the list depend on the time of day. On its due date an
// invoice is not overdue yet.
func TestOverdueRowsByCalendarDay(t *testing.T) {
	t.Parallel()
	cet := time.FixedZone("CET", 3600)
	d := decimal.RequireFromString
	due := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC) // as pgx scans DATE '2026-12-12'
	rows := []DunningRow{
		{InvoiceID: 1, DueOn: due, Open: d("10")},
		{InvoiceID: 2, DueOn: due.AddDate(0, 0, -3), Open: d("20")},
		{InvoiceID: 3, DueOn: due.AddDate(0, 0, 1), Open: d("30")}, // due tomorrow
		{InvoiceID: 4, DueOn: due.AddDate(0, 0, -9), Open: decimal.Zero},
	}
	for _, tc := range []struct {
		name string
		asOf time.Time
		want map[int64]int // invoice → days overdue
	}{
		{"local 00:30, still yesterday in UTC", time.Date(2026, 12, 12, 0, 30, 0, 0, cet), map[int64]int{2: 3}},
		{"local 23:59", time.Date(2026, 12, 12, 23, 59, 0, 0, cet), map[int64]int{2: 3}},
		{"local 23:59 the day before", time.Date(2026, 12, 11, 23, 59, 0, 0, cet), map[int64]int{2: 2}},
		{"UTC server just after midnight", due.Add(time.Minute), map[int64]int{2: 3}},
		{"local 00:30 the day after", time.Date(2026, 12, 13, 0, 30, 0, 0, cet), map[int64]int{1: 1, 2: 4}},
		{"three days later", time.Date(2026, 12, 15, 0, 30, 0, 0, cet), map[int64]int{1: 3, 2: 6, 3: 2}},
	} {
		got := map[int64]int{}
		for _, row := range overdueRows(rows, tc.asOf) {
			got[row.InvoiceID] = row.DaysOverdue
		}
		if len(got) != len(tc.want) {
			t.Errorf("%s: overdue = %v, want %v", tc.name, got, tc.want)
			continue
		}
		for id, days := range tc.want {
			if g, ok := got[id]; !ok || g != days {
				t.Errorf("%s: overdue = %v, want %v", tc.name, got, tc.want)
				break
			}
		}
	}
}
