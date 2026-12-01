package web

import (
	"regexp"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// ledgerDashboardData is a dashboard with one open neighbor, as the handler
// binds it. PaySplit is optional: the handler omits it when nothing is booked.
func ledgerDashboardData(split map[string]any) map[string]any {
	data := map[string]any{
		"User":       models.User{ID: 1, Username: "editor", Role: models.RoleEditor},
		"Year":       models.BillingYear{ID: 7, Year: 2026, Base: &models.PriceBase{Year: 2026}},
		"GrandCost":  decimal.RequireFromString("327.55"),
		"GrandHours": decimal.NewFromInt(6),
		"PaidCost":   decimal.NewFromInt(100),
		"OpenCost":   decimal.RequireFromString("227.55"),
		"Summaries": []map[string]any{{
			"Neighbor": models.Neighbor{ID: 9, Name: "Demo-Hof Leitner"}, "Entries": 2,
			"Hours": decimal.NewFromInt(6), "Cost": decimal.RequireFromString("327.55"),
			"PaidAmount": decimal.NewFromInt(100), "Remaining": decimal.RequireFromString("227.55"),
			"Paid": false, "Credit": false, "QualityIssues": 0,
		}},
	}
	if split != nil {
		data["PaySplit"] = split
	}
	return data
}

// TestDashboardLedgerKeepsRowsAndTotals covers the ledger presentation of the
// neighbor list: column heads and a totals line frame the unchanged rows, and
// the paid/open bar appears only when the handler supplies its geometry.
func TestDashboardLedgerKeepsRowsAndTotals(t *testing.T) {
	t.Parallel()
	page := execPage(t, "dashboard", ledgerDashboardData(map[string]any{"PaidWidth": "30.53", "OpenX": "30.53", "OpenWidth": "69.47"}))
	for _, want := range []string{
		`class="ledger nb-ledger"`, `class="ledger__head nb-ledger__head" aria-hidden="true"`,
		`class="list neighbor-account-grid" data-favorite-list="neighbors"`,
		`class="ledger__foot nb-ledger__foot"`, "Alle Nachbarn 2026",
		`<rect class="paysplit__paid" x="0" y="0" width="30.53" height="4"/>`,
		`<rect class="paysplit__open" x="30.53" y="0" width="69.47" height="4"/>`,
		`aria-label="Bezahlt 100,00 €, offen 227,55 €"`,
		`data-filter="[data-nb-item]" data-seg`, "Leistungssaldo", "Zahlung verbuchen",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("ledger dashboard missing %q", want)
		}
	}
	// The favorites script re-appends rows inside the list; head and totals
	// must stay outside it or they would end up between the rows.
	list := regexp.MustCompile(`(?s)<div class="list neighbor-account-grid".*?<div class="ledger__foot`).FindString(page)
	if strings.Contains(list, "ledger__head") || strings.Count(list, "data-nb-item") != 1 {
		t.Error("ledger head or totals are nested inside the sortable neighbor list")
	}

	plain := execPage(t, "dashboard", ledgerDashboardData(nil))
	if strings.Contains(plain, "paysplit") {
		t.Error("paid/open bar rendered without geometry from the handler")
	}
	if !strings.Contains(plain, `class="ledger__foot nb-ledger__foot"`) {
		t.Error("totals line must not depend on the paid/open bar")
	}

	empty := ledgerDashboardData(nil)
	empty["Summaries"] = []map[string]any{}
	if page := execPage(t, "dashboard", empty); strings.Contains(page, "ledger__head") || strings.Contains(page, "ledger__foot") {
		t.Error("an empty year must show the empty state without ledger head or totals")
	}
}

// TestBookingFormKeepsControlsUnderNewPresentation guards the contract between
// the booking form and its scripts: the plates, tiles, stepper and save bar are
// additions, while every original control and hook stays in place.
func TestBookingFormKeepsControlsUnderNewPresentation(t *testing.T) {
	t.Parallel()
	page := accountPolishContent(t, "neighbor", accountPolishData(models.User{Role: models.RoleEditor}, "booking"))
	form := regexp.MustCompile(`(?s)<form [^>]*data-entry-form.*?</form>`).FindString(page)
	if form == "" {
		t.Fatal("booking form not rendered")
	}
	for _, want := range []string{
		// original controls and script hooks
		`name="booking_kind" data-booking-kind`, `name="booking_direction" value="out"`, `name="booking_direction" value="in"`,
		`name="mode" data-mode-select`, `name="gespann_id" data-gespann-select data-favorite-select="gespanne"`,
		`name="hours"`, `data-hours data-booking-required`, `data-rate-preview data-booking-catalog-rate`,
		`data-rate>`, `data-cost>`, `data-booking-preview`, `data-pricing-status`, `data-booking-next`,
		`data-booking-draft-offer`, `data-person-template`,
		// additions
		`data-seg="four"`, `data-gespann-tiles role="radiogroup"`, `for="booking-gespann"`, `id="booking-gespann"`,
		`data-hours-step="-0.25"`, `data-hours-step="0.25"`, `for="booking-hours"`, `id="booking-hours"`,
		`data-rate-lines`, `data-rate-title`, `data-save-total`,
	} {
		if !strings.Contains(form, want) {
			t.Errorf("booking form missing %q", want)
		}
	}
	for _, kind := range []string{"equipment", "labor", "quantity", "fixed"} {
		if !regexp.MustCompile(`<option value="` + kind + `"[^>]*data-seg-label="[^"]+">`).MatchString(form) {
			t.Errorf("booking kind %q lost its option or short plate label", kind)
		}
	}
	// booking-draft.js pauses the form's direct children while it offers a
	// draft; the offer must therefore stay outside the two layout columns.
	offer := strings.Index(form, "data-booking-draft-offer")
	fields := strings.Index(form, `class="booking__fields"`)
	aside := strings.Index(form, `class="booking__aside"`)
	if offer < 0 || fields < 0 || aside < 0 || offer >= fields || fields >= aside {
		t.Errorf("draft offer, fields and aside are out of order: %d %d %d", offer, fields, aside)
	}
	// Enter submits with the first submit button: that must remain the plain
	// save, not "save and continue".
	first := regexp.MustCompile(`<button[^>]*type="submit"[^>]*>`).FindString(form)
	if first == "" || strings.Contains(first, "continue_next") {
		t.Errorf("first submit button is not the primary save: %q", first)
	}
}
