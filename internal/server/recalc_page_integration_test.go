//go:build integration

package server

import (
	"fmt"
	"html"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// TestRecalcPageNamesOtherBasisIntegration: a series can book last year's rig in a
// year that runs on a copy of the basis. "Neu berechnen" leaves such a booking
// alone and must not call it up to date. The notice about it stayed for good when
// no other booking was to be recalculated.
func TestRecalcPageNamesOtherBasisIntegration(t *testing.T) {
	e := newItEnv(t)
	copied, err := e.st.CloneBase(e.ctx, e.baseID64, e.year+1, "Kopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	yearID := e.copiedYear(copied)
	book := func(entry models.Entry, machines ...int64) {
		t.Helper()
		hours, rate := decimal.NewFromInt(2), decimal.NewFromInt(40)
		entry.NeighborID, entry.BillingYearID, entry.Date = e.neighborID, yearID, time.Date(e.year+1, 5, 4, 0, 0, 0, 0, time.UTC)
		entry.Unit, entry.Hours, entry.Quantity, entry.HourlyRate, entry.UnitPrice = "h", hours, hours, rate, rate
		entry.Cost = hours.Mul(rate)
		if _, err := e.st.CreateEntry(e.ctx, &entry, machines); err != nil {
			t.Fatal(err)
		}
	}
	page := func() string {
		return html.UnescapeString(e.get(fmt.Sprintf("/neighbors/%d/recalc?year=%d", e.neighborID, yearID)))
	}
	// An agreed rate and work without equipment do not come from a price basis.
	book(models.Entry{TaskLabel: "Vereinbart", MachineLabels: "Leihgerät"})
	book(models.Entry{TaskLabel: "Handarbeit"})
	if text := page(); !strings.Contains(text, "Alle eigenen Leistungen sind bereits auf dem Stand") || strings.Contains(text, "Buchung(en) behalten ihren Preis") {
		t.Error("bookings without catalog items are taken for items of another basis")
	}
	book(models.Entry{TaskLabel: "Traktor", TractorID: &e.tractorID, LoadLevelID: &e.loadID, TractorLabel: "T", LoadLabel: "L"})
	book(models.Entry{TaskLabel: "Maschine", MachineLabels: "M"}, e.machineID)
	if text := page(); strings.Contains(text, "bereits auf dem Stand") || !strings.Contains(text, "2 Buchung(en) mit Geräten außerhalb der Grundlage") {
		t.Error("the page does not name the two bookings of another basis")
	}

	// Whoever changes a price finds out that these two do not follow it, on the
	// dashboard, on the account and after the recalculation of the others.
	account := func() string { return html.UnescapeString(e.get(neighborBookingsURL(e.neighborID, yearID))) }
	dashboard := func() string { return html.UnescapeString(e.get(dashboardURL(yearID))) }
	raise := func(cost string) {
		t.Helper()
		e.post("/prices/loadlevels", url.Values{"base_id": {itoa64(copied)}, "name": {"it-mittel"}, "cost_per_ps": {cost}, "sort_order": {"1"},
			"id": {itoa64(e.rowID(`SELECT id FROM load_levels WHERE base_id=$1`, copied))}})
	}
	noticed := func(when string, want bool) {
		t.Helper()
		for name, text := range map[string]string{"account": account(), "dashboard": dashboard(), "page": page()} {
			if strings.Contains(text, "2 Buchung(en) behalten ihren Preis") != want {
				t.Errorf("%s: the two bookings that do not follow the new price: named on %s: %t, want %t", when, name, !want, want)
			}
		}
	}
	apply := func() string {
		t.Helper()
		return html.UnescapeString(e.post(fmt.Sprintf("/neighbors/%d/recalc", e.neighborID),
			url.Values{"year_id": {itoa64(yearID)}, "preview": {e.recalcConfirmation(e.neighborID, yearID)}}))
	}
	noticed("no price has changed", false)
	raise("0,40")
	noticed("after a price change", true)
	if !strings.Contains(page(), "Preise behalten</button>") {
		t.Error("the page does not offer to keep the prices")
	}
	if done := apply(); !strings.Contains(done, "2 Buchung(en) behalten ihren Preis") {
		t.Error("the message does not say that two bookings keep their price")
	}
	noticed("after the operator has kept the prices", false)
	tractorID := e.rowID(`SELECT id FROM tractors WHERE base_id=$1`, copied)
	loadID := e.rowID(`SELECT id FROM load_levels WHERE base_id=$1`, copied)
	book(models.Entry{TaskLabel: "Grundlage des Jahres", TractorID: &tractorID, LoadLevelID: &loadID, TractorLabel: "T", LoadLabel: "L"})
	raise("0,41")
	if text := account(); !strings.Contains(text, "1 Buchung(en) weichen von der aktuellen Grundlage ab") || !strings.Contains(text, "2 weitere behalten ihren Preis") {
		t.Error("account: the two bookings are not named next to the one to recalculate")
	}
	if text := dashboard(); !strings.Contains(text, "1 Buchung(en) neu berechnen") || !strings.Contains(text, "2 weitere behalten ihren Preis") {
		t.Error("dashboard: the two bookings are not named next to the one to recalculate")
	}
	text := page()
	for _, task := range []string{"Traktor", "Maschine"} {
		id := e.rowID(`SELECT id FROM entries WHERE billing_year_id=$1 AND task_label=$2`, yearID, task)
		if !strings.Contains(text, `href="/entries/`+itoa64(id)+`/edit"`) {
			t.Errorf("the page does not lead to the booking %q", task)
		}
	}
	if done := apply(); !strings.Contains(done, "1 Buchungen neu berechnet") || !strings.Contains(done, "2 Buchung(en) behalten ihren Preis") {
		t.Error("the message after the recalculation does not name the two bookings")
	}
	noticed("after the recalculation", false)
	audit := strings.Join(e.auditDetails("recalc", "neighbor", e.neighborID), "\n")
	for _, detail := range []string{"2 Buchung(en) behalten ihren Preis\n", "1 Buchungen · Δ", "2 weitere behalten ihren Preis"} {
		if !strings.Contains(audit, detail) {
			t.Errorf("the audit log lacks %q:\n%s", detail, audit)
		}
	}
}
