//go:build integration

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestPaymentZeroDateIntegration: the year-1 date a browser field can produce is
// refused with a message, and the account stays readable.
func TestPaymentZeroDateIntegration(t *testing.T) {
	e := newItEnv(t)
	e.book(e.neighborID, "2026-06-01")
	e.postIssue(e.neighborID, url.Values{"year_id": {itoa64(e.yearID64)}})
	year := itoa64(e.yearID64)
	for path, form := range map[string]url.Values{
		fmt.Sprintf("/neighbors/%d/payments", e.neighborID): {"amount": {"1"}},
		"/years/mark-paid": {"neighbor_id": {itoa64(e.neighborID)}, "origin": {"payments"}},
	} {
		form.Set("year_id", year)
		form.Set("paid_on", "0001-01-01")
		if status, body := e.status(http.MethodPost, path, form); status != http.StatusOK || !strings.Contains(body, msgPaymentDate) {
			t.Errorf("POST %s = %d without the date message", path, status)
		}
	}
	if pays, err := e.st.ListPayments(e.ctx, e.yearID64, e.neighborID); err != nil || len(pays) != 0 {
		t.Fatalf("stored payments = %d, %v", len(pays), err)
	}
}
