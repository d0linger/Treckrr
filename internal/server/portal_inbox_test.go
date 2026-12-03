package server

import (
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

// The proposal form must never start with an appointment the handler refuses:
// a request for "from today" starts at tomorrow 08:00.
func TestPortalProposeDefault(t *testing.T) {
	tomorrow := time.Date(2026, 12, 4, 13, 30, 0, 0, time.UTC)
	day := func(y int, m time.Month, d int) *time.Time {
		v := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		return &v
	}
	proposed := time.Date(2026, 12, 9, 14, 15, 0, 0, time.UTC)
	today := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	passed := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		req  store.PortalRequest
		want string
	}{
		{"no wish", store.PortalRequest{}, "2026-12-04T08:00"},
		{"wish is today", store.PortalRequest{DateFrom: day(2026, 12, 3)}, "2026-12-04T08:00"},
		{"wish is tomorrow", store.PortalRequest{DateFrom: day(2026, 12, 4)}, "2026-12-04T08:00"},
		{"wish is ahead", store.PortalRequest{DateFrom: day(2026, 12, 20)}, "2026-12-20T08:00"},
		{"already proposed", store.PortalRequest{DateFrom: day(2026, 12, 20), ProposedAt: &proposed}, "2026-12-09T14:15"},
		{"proposed for today", store.PortalRequest{ProposedAt: &today}, "2026-12-03T10:00"},
		{"proposal has passed", store.PortalRequest{ProposedAt: &passed}, "2026-12-04T08:00"},
		{"proposal has passed, wish is ahead", store.PortalRequest{DateFrom: day(2026, 12, 20), ProposedAt: &passed}, "2026-12-20T08:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := portalProposeDefault(tc.req, tomorrow); got != tc.want {
				t.Errorf("portalProposeDefault() = %q, want %q", got, tc.want)
			}
		})
	}
}
