//go:build integration

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/d0linger/treckrr/internal/models"
)

// sharedBooking is the shared editor's form for a rig booking with n people.
func (e *itEnv) sharedBooking(date string, people int) url.Values {
	v := url.Values{"booking_form_version": {"3"}, "booking_kind": {"equipment"}, "booking_direction": {"out"},
		"year_id": {itoa64(e.yearID64)}, "neighbor_id": {itoa64(e.neighborID)}, "entry_date": {date}, "mode": {"gespann"},
		"gespann_id": {itoa64(e.gespannID)}, "hours": {"2"}, "task_label": {"Mähen"}, "idempotency_key": {e.uname + date}}
	for i := range people {
		v.Add("person_row_id", "")
		v.Add("person_id", "")
		v.Add("person_name", fmt.Sprintf("Helfer %d", i+1))
		v.Add("person_hours", "2")
		v.Add("person_rate", "20")
		v.Add("person_state", "active")
	}
	return v
}

// auditDetails returns the details recorded for one entity since the test began.
func (e *itEnv) auditDetails(action, entity string, id int64) []string {
	e.t.Helper()
	rows, err := e.pool.QueryContext(e.ctx, `SELECT detail FROM audit_log
		WHERE action=$1 AND entity=$2 AND entity_id=$3 AND username=$4 ORDER BY id`, action, entity, itoa64(id), e.uname)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *itEnv) bookings() []models.Entry {
	e.t.Helper()
	entries, err := e.st.ListEntries(e.ctx, e.neighborID, e.yearID64)
	if err != nil {
		e.t.Fatal(err)
	}
	slices.SortFunc(entries, func(a, b models.Entry) int { return int(a.ID - b.ID) })
	return entries
}

// TestSharedFormAuditIntegration proves that the shared editor leaves a § 132
// BAO trail for every row it creates or changes, whatever the group size.
func TestSharedFormAuditIntegration(t *testing.T) {
	e := newItEnv(t)
	e.post("/entries", e.sharedBooking("2026-06-01", 0))
	e.post("/entries", e.sharedBooking("2026-06-02", 1))
	entries := e.bookings()
	if len(entries) != 3 {
		t.Fatalf("bookings = %d, want 3", len(entries))
	}
	for i, want := range []string{"2.00 h × 46.00 = 92.00 €", "2.00 h × 46.00 = 92.00 €", "Mannstunden (verknüpft), 2 h × 20.00 = 40.00 €"} {
		if got := e.auditDetails("create", "entry", entries[i].ID); len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("booking %d created with audit %q, want one row with %q", i, got, want)
		}
	}
	e.post("/entries", e.sharedBooking("2026-06-02", 1))
	if n := len(e.bookings()); n != 3 {
		t.Fatalf("a repeated form stored %d bookings, want 3", n)
	}

	helper := entries[2]
	e.post(fmt.Sprintf("/entries/%d/update", helper.ID), url.Values{
		"booking_form_version": {"3"}, "booking_kind": {"labor"}, "booking_direction": {"out"},
		"entry_date": {"2026-06-02"}, "hours": {"9"}, "task_label": {"Mannstunden Helfer 1"},
		"person_row_id": {itoa64(helper.ID)}, "person_id": {""}, "person_name": {"Helfer 1"},
		"person_hours": {"9"}, "person_rate": {"33"}, "person_state": {"active"},
	})
	if got := e.auditDetails("update", "entry", helper.ID); len(got) != 1 || !strings.Contains(got[0], "40.00 €") || !strings.Contains(got[0], "297.00 €") {
		t.Errorf("helper edit audit = %q, want one row with old and new cost", got)
	}

	claim := e.sharedBooking("2026-06-03", 0)
	claim.Set("booking_direction", "in")
	claim.Set("booking_kind", "quantity")
	claim.Set("unit", "ha")
	claim.Set("quantity", "2")
	claim.Set("unit_price", "10")
	e.post("/entries", claim)
	ledger, err := e.st.ListNeighborLedger(e.ctx, e.yearID64, e.neighborID)
	if err != nil || len(ledger) != 1 {
		t.Fatalf("ledger = %d rows, %v", len(ledger), err)
	}
	id := ledger[0].ID
	e.post(fmt.Sprintf("/ledger/%d/void", id), url.Values{"voided": {"true"}})
	claim.Set("quantity", "7")
	claim.Del("idempotency_key")
	e.post(fmt.Sprintf("/ledger/%d/update", id), claim)
	want := "structured; before{amount=-20.00; posting_date=2026-06-03; voided=true} after{amount=-70.00; posting_date=2026-06-03; voided=true}"
	if got := e.auditDetails("ledger_update", "ledger", id); !slices.Equal(got, []string{want}) {
		t.Errorf("ledger edit audit = %q, want %q", got, want)
	}
}

// TestSharedFormConcurrentSubmitIntegration sends one form several times at
// once, as a double tap or an offline retry does.
func TestSharedFormConcurrentSubmitIntegration(t *testing.T) {
	e := newItEnv(t)
	form := e.sharedBooking("2026-06-01", 1)
	form.Set("csrf_token", e.csrf("/"))
	done := make(chan string, 4)
	for range cap(done) {
		go func() {
			req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, e.srv.URL+"/entries", strings.NewReader(form.Encode()))
			if err != nil {
				done <- err.Error()
				return
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-Offline-Replay", "1")
			resp, err := e.client.Do(req)
			if err != nil {
				done <- err.Error()
				return
			}
			_ = resp.Body.Close()
			done <- resp.Status
		}()
	}
	for range cap(done) {
		if status := <-done; !strings.HasPrefix(status, "2") {
			t.Errorf("submit answered %s", status)
		}
	}
	if n := len(e.bookings()); n != 2 {
		t.Fatalf("one form stored %d bookings, want the machine and one helper", n)
	}
}

// TestLinkedBookingsCascadeIntegration checks that the confirm dialog names
// every booking that the action then changes, and that each one is audited.
func TestLinkedBookingsCascadeIntegration(t *testing.T) {
	e := newItEnv(t)
	e.post("/entries", e.sharedBooking("2026-06-01", 2))
	entries := e.bookings()
	if len(entries) != 3 {
		t.Fatalf("bookings = %d, want 3", len(entries))
	}
	page := neighborBookingsURL(e.neighborID, e.yearID64)
	const people = "Verknüpfte Buchungen (Mannstunden Helfer 1 · 2 h, Mannstunden Helfer 2 · 2 h) ebenfalls "
	body := e.get(page)
	for _, want := range []string{people + "stornieren", people + "löschen",
		"Verknüpfte Buchungen (Mähen · 2 h, Mannstunden Helfer 2 · 2 h) ebenfalls stornieren",
		"＋ Mannstunden Helfer 1 · 2 h", "＋ Mannstunden Helfer 2 · 2 h"} {
		if !strings.Contains(body, want) {
			t.Errorf("booking page does not offer %q", want)
		}
	}
	active := func() (n int) {
		for _, b := range e.bookings() {
			if !b.Voided {
				n++
			}
		}
		return n
	}
	path := fmt.Sprintf("/entries/%d", entries[0].ID)
	body = e.post(path+"/void", url.Values{"voided": {"true"}, "cascade": {"1"}, "reason": {"Regen"}})
	if active() != 0 || !strings.Contains(body, "Buchung und 2 verknüpfte Buchungen storniert.") {
		t.Fatalf("%d bookings still active after voiding the group", active())
	}
	if body = e.get(page); !strings.Contains(body, "ebenfalls wiederherstellen") {
		t.Error("restoring the group is not offered")
	}
	e.post(path+"/void", url.Values{"voided": {"false"}, "cascade": {"1"}})
	if active() != 3 {
		t.Fatalf("%d of 3 bookings active after restoring the group", active())
	}
	e.post(path+"/delete", url.Values{"cascade": {"1"}})
	if n := len(e.bookings()); n != 0 {
		t.Fatalf("%d bookings left after deleting the group", n)
	}
	for _, entry := range entries {
		for _, action := range []string{"void", "unvoid", "delete"} {
			if got := e.auditDetails(action, "entry", entry.ID); len(got) != 1 {
				t.Errorf("%s of booking %d audited %d times", action, entry.ID, len(got))
			}
		}
	}
}
