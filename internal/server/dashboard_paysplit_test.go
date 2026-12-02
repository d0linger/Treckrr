package server

import (
	"testing"

	"github.com/shopspring/decimal"
)

// TestNewPaySplit pins the geometry of the dashboard's paid/open bar: both
// segments always fill the 0-100 scale, an empty segment is not drawn, and
// there is no bar when there is nothing to compare.
func TestNewPaySplit(t *testing.T) {
	t.Parallel()
	d := decimal.RequireFromString
	for _, tc := range []struct {
		name       string
		paid, open string
		want       *paySplit
	}{
		{name: "nothing booked", paid: "0", open: "0"},
		{name: "negative paid total", paid: "-5", open: "20"},
		{name: "negative open total", paid: "5", open: "-20"},
		{name: "partly paid", paid: "185.68", open: "874.23", want: &paySplit{PaidWidth: "17.52", OpenX: "17.52", OpenWidth: "82.48"}},
		{name: "fully paid", paid: "100", open: "0", want: &paySplit{PaidWidth: "100", OpenX: "100"}},
		{name: "nothing paid", paid: "0", open: "50", want: &paySplit{OpenX: "0", OpenWidth: "100"}},
		{name: "repeating share", paid: "1", open: "2", want: &paySplit{PaidWidth: "33.33", OpenX: "33.33", OpenWidth: "66.67"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := newPaySplit(d(tc.paid), d(tc.open))
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("newPaySplit(%s, %s) = %+v, want %+v", tc.paid, tc.open, got, tc.want)
			}
			if got != nil && *got != *tc.want {
				t.Errorf("newPaySplit(%s, %s) = %+v, want %+v", tc.paid, tc.open, *got, *tc.want)
			}
		})
	}
}
