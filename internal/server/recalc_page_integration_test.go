//go:build integration

package server

import (
	"fmt"
	"html"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// TestRecalcPageNamesOtherBasisIntegration: a series can book last year's rig in a
// year that runs on a copy of the basis. "Neu berechnen" leaves such a booking
// alone and must not call it up to date.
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
	if text := page(); !strings.Contains(text, "bereits auf dem Stand") || strings.Contains(text, "bleiben unverändert") {
		t.Error("bookings without catalog items are taken for items of another basis")
	}
	book(models.Entry{TaskLabel: "Traktor", TractorID: &e.tractorID, LoadLevelID: &e.loadID, TractorLabel: "T", LoadLabel: "L"})
	book(models.Entry{TaskLabel: "Maschine", MachineLabels: "M"}, e.machineID)
	if text := page(); strings.Contains(text, "bereits auf dem Stand") || !strings.Contains(text, "2 Buchung(en) bleiben unverändert") {
		t.Error("the page does not name the two bookings of another basis")
	}
}
