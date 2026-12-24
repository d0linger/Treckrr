package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/d0linger/treckrr/internal/config"
	"github.com/d0linger/treckrr/internal/store"
)

// TestBookingEditErrorTarget: a refused change returns to the booking. One that
// was deleted meanwhile has no page any more, so that answer opens the account.
func TestBookingEditErrorTarget(t *testing.T) {
	s := &Server{cfg: &config.Config{SessionSecret: "test-session-secret-at-least-16-bytes"}}
	for _, tc := range []struct {
		name, want, msg string
		err             error
	}{
		{"invoiced meanwhile", entryEditURL(12), "festgeschriebenen Rechnung", store.ErrInvoiceLocked},
		{"deleted meanwhile", neighborBookingsURL(7, 3), "inzwischen geändert oder gelöscht", store.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			s.bookingEditError(rr, httptest.NewRequest(http.MethodPost, "/entries/12/update", nil), entryEditURL(12), 7, 3, tc.err)
			if got := rr.Header().Get("Location"); rr.Code != http.StatusSeeOther || got != tc.want {
				t.Errorf("answer = %d to %q, want a redirect to %q", rr.Code, got, tc.want)
			}
			if msg := flashText(t, s, rr); !strings.Contains(msg, tc.msg) {
				t.Errorf("message = %q, want %q in it", msg, tc.msg)
			}
		})
	}
}
