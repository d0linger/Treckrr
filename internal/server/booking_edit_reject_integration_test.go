//go:build integration

package server

import (
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// TestRefusedEditStaysOnTheBookingIntegration: a change the server refuses once
// led to the empty form for a new booking. Whoever typed the change again there
// had booked the work twice.
func TestRefusedEditStaysOnTheBookingIntegration(t *testing.T) {
	e := newItEnv(t)
	e.post("/entries", e.sharedBooking("2026-06-01", 0))
	entry := e.bookings()[0]
	e.post("/entries", flatRateForm(e, "3", "in", "44", "Gegenleistung"))
	if _, err := e.st.AddNeighborLedger(e.ctx, e.yearID64, e.neighborID, decimal.NewFromInt(12), "Freie Position",
		time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	postings, err := e.st.ListNeighborLedger(e.ctx, e.yearID64, e.neighborID)
	if err != nil || len(postings) != 2 {
		t.Fatalf("postings = %+v, %v", postings, err)
	}
	var claimID, plainID int64
	for _, p := range postings {
		if p.Booking != nil {
			claimID = p.ID
		} else {
			plainID = p.ID
		}
	}
	change := func(form, changed url.Values) url.Values {
		out := maps.Clone(form)
		out.Del("idempotency_key")
		maps.Copy(out, changed)
		return out
	}
	rig, claim := e.sharedBooking("2026-06-01", 0), flatRateForm(e, "3", "in", "44", "Gegenleistung")
	entryPage, claimPage := fmt.Sprintf("/entries/%d", entry.ID), fmt.Sprintf("/ledger/%d", claimID)
	for _, tc := range []struct {
		name, page string
		form       url.Values
		msg, shown string
	}{
		{"service without hours", entryPage, change(rig, url.Values{"hours": {"0"}}), "Stunden", "Mähen"},
		{"service with another kind", entryPage, change(rig, url.Values{"booking_kind": {"labor"}}), "Art und Richtung", "Mähen"},
		{"service without a date", entryPage, change(rig, url.Values{"entry_date": {""}}), "gültiges Datum", "Mähen"},
		{"older form without a date", entryPage, change(rig, url.Values{"entry_date": {""}, "booking_form_version": {""}}), "gültiges Datum", "Mähen"},
		{"older form with another direction", entryPage, change(rig, url.Values{"booking_direction": {"in"}, "booking_form_version": {""}}), "Verrechnungsrichtung", "Mähen"},
		{"counterclaim without an amount", claimPage, change(claim, url.Values{"amount": {""}}), "Betrag", "Gegenleistung"},
		{"counterclaim with another direction", claimPage, change(claim, url.Values{"booking_direction": {"out"}}), "Art und Richtung", "Gegenleistung"},
		{"older counterclaim form without an amount", claimPage, change(claim, url.Values{"amount": {""}, "booking_form_version": {""}}), "Betrag", "Gegenleistung"},
		{"plain posting without an amount", fmt.Sprintf("/ledger/%d", plainID),
			url.Values{"amount": {""}, "description": {"Geändert"}, "posting_date": {"2026-06-02"}, "direction": {"charge"}}, "Betrag", "Freie Position"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := *e
			sub.t = t
			before := invoiceGuardSnapshot(t, &sub)
			res := sub.bookingResponse(tc.page+"/update", tc.form, false, true)
			target := res.header.Get("Location")
			if want := tc.page + "/edit"; res.status != http.StatusSeeOther || target != want {
				t.Fatalf("answer = %d to %q, want a redirect to %q", res.status, target, want)
			}
			page := html.UnescapeString(sub.get(target))
			for _, want := range []string{tc.msg, tc.shown, tc.page + "/update"} {
				if !strings.Contains(page, want) {
					t.Errorf("the page after the refusal lacks %q", want)
				}
			}
			if after := invoiceGuardSnapshot(t, &sub); after != before {
				t.Error("the refused change altered stored rows")
			}
		})
	}

	// Someone else deletes them while their pages are open. The form still knows
	// the account, so the change does not end on "Seite nicht gefunden".
	plainPage := fmt.Sprintf("/ledger/%d", plainID)
	forms := map[string]url.Values{entryPage: change(rig, nil), claimPage: change(claim, nil), plainPage: {}}
	for page, form := range forms {
		for name, value := range hiddenFields(e.get(page+"/edit"), page+"/update") {
			form.Set(name, value)
		}
	}
	for page, form := range forms {
		e.post(page+"/delete", url.Values{})
		res := e.bookingResponse(page+"/update", form, false, true)
		target := res.header.Get("Location")
		if want := neighborBookingsURL(e.neighborID, e.yearID64); res.status != http.StatusSeeOther || target != want {
			t.Errorf("change of the deleted %s = %d to %q, want a redirect to %q", page, res.status, target, want)
			continue
		}
		if !strings.Contains(html.UnescapeString(e.get(target)), "inzwischen geändert oder gelöscht") {
			t.Errorf("the account does not say that %s was deleted", page)
		}
	}
	if status, _ := e.status(http.MethodPost, entryPage+"/update", url.Values{}); status != http.StatusNotFound {
		t.Errorf("a change without an account = %d, want %d", status, http.StatusNotFound)
	}
}

// hiddenFields are the hidden fields of the form that posts to the action.
func hiddenFields(page, action string) map[string]string {
	fields := map[string]string{}
	_, form, _ := strings.Cut(page, `action="`+action+`"`)
	form, _, _ = strings.Cut(form, "</form>")
	for _, m := range regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)"`).FindAllStringSubmatch(form, -1) {
		fields[m[1]] = html.UnescapeString(m[2])
	}
	return fields
}
