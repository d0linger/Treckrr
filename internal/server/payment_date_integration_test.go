//go:build integration

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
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

// TestMistypedDatesIntegration: a date that cannot be read is refused instead of
// being recorded as today. Empty means today only for something new.
func TestMistypedDatesIntegration(t *testing.T) {
	e := newItEnv(t)
	e.book(e.neighborID, "2026-06-01")
	neighbor := fmt.Sprintf("/neighbors/%d", e.neighborID)
	account := func(field, date string) url.Values {
		return url.Values{"year_id": {itoa64(e.yearID64)}, "amount": {"5"}, field: {date}}
	}
	person, err := e.st.CreatePerson(e.ctx, "Datumshelfer "+e.uname, decimal.NewFromInt(20), "")
	if err != nil {
		t.Fatal(err)
	}
	labor := account("entry_date", "31.02.2026")
	labor.Set("person_id", itoa64(person))
	labor.Set("hours", "1")
	e.post(neighbor+"/payments", account("paid_on", "2026-06-03"))
	payments := func() string {
		t.Helper()
		list, err := e.st.ListPayments(e.ctx, e.yearID64, e.neighborID)
		if err != nil {
			t.Fatal(err)
		}
		days := make([]string, 0, len(list))
		for _, p := range list {
			days = append(days, p.PaidOn.Format(time.DateOnly))
		}
		return strings.Join(days, " ")
	}
	list, err := e.st.ListPayments(e.ctx, e.yearID64, e.neighborID)
	if err != nil || len(list) != 1 {
		t.Fatalf("payments = %v, %v", list, err)
	}
	edit := fmt.Sprintf("/payments/%d/update", list[0].ID)
	for _, tc := range []struct {
		path string
		form url.Values
		want string
	}{
		{neighbor + "/payments", account("paid_on", "31.02.2026"), msgPaymentDate},
		{edit, account("paid_on", "2026-02-31"), msgPaymentDate},
		{edit, account("paid_on", ""), msgPaymentDate},
		{neighbor + "/installments", account("due_on", "bald"), msgDueDate},
		{neighbor + "/installments", account("due_on", ""), msgDueDate},
		{neighbor + "/anzahlung", account("due_on", "bald"), msgDueDate},
		{neighbor + "/mannstunden", labor, msgBookingDate},
		{neighbor + "/anfahrt", account("entry_date", "bald"), msgBookingDate},
	} {
		if status, body := e.status(http.MethodPost, tc.path, tc.form); status != http.StatusOK || !strings.Contains(body, tc.want) {
			t.Errorf("POST %s %v = %d without %q", tc.path, tc.form, status, tc.want)
		}
	}
	if got := payments(); got != "2026-06-03" {
		t.Errorf("payment days = %q, want the first one unchanged", got)
	}
	started := time.Now().Format(time.DateOnly)
	e.post(neighbor+"/payments", account("paid_on", ""))
	got, today := payments(), time.Now().Format(time.DateOnly)
	if !strings.Contains(got, "2026-06-03") || (!strings.Contains(got, started) && !strings.Contains(got, today)) {
		t.Errorf("payment days = %q, want also today (%s)", got, today)
	}
}
