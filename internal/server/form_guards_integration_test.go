//go:build integration

package server

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

// TestCatalogRefusesUnreadablePricesIntegration: a typing mistake in a price
// field must not be stored as 0 (or as a negative price).
func TestCatalogRefusesUnreadablePricesIntegration(t *testing.T) {
	e := newItEnv(t)
	base := itoa64(e.baseID64)
	personID, err := e.st.CreatePerson(e.ctx, "Preis "+e.uname, decimal.NewFromInt(18), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.ExecContext(e.ctx, `DELETE FROM persons WHERE id=$1`, personID) })
	forms := []struct {
		path   string
		form   url.Values
		fields map[string]string
	}{
		{"/prices/loadlevels", url.Values{"base_id": {base}, "id": {itoa64(e.loadID)}, "name": {"it-mittel"}, "cost_per_ps": {"0,36"}},
			map[string]string{"cost_per_ps": "Kosten je PS"}},
		{"/prices/tractors", url.Values{"base_id": {base}, "id": {itoa64(e.tractorID)}, "ident": {"IT-T1"}, "name": {"IT-Traktor"}, "ps": {"100"}},
			map[string]string{"ps": "PS"}},
		{"/prices/machines", url.Values{"base_id": {base}, "id": {itoa64(e.machineID)}, "name": {"IT-Maschine"},
			"working_width": {"2"}, "cost_per_ab": {"5"}, "self_cost_per_h": {"0"}},
			map[string]string{"working_width": "Arbeitsbreite", "cost_per_ab": "Kosten", "self_cost_per_h": "Selbstkosten"}},
		{fmt.Sprintf("/personen/%d/update", personID), url.Values{"name": {"Preis " + e.uname}, "hourly_rate": {"18"}},
			map[string]string{"hourly_rate": "Stundensatz"}},
	}
	stored := func() (out string) {
		t.Helper()
		if err := e.pool.QueryRowContext(e.ctx, `SELECT concat_ws(' ',
			(SELECT cost_per_ps FROM load_levels WHERE id=$1), (SELECT ps FROM tractors WHERE id=$2),
			(SELECT working_width||' '||cost_per_ab||' '||self_cost_per_h FROM machines WHERE id=$3),
			(SELECT hourly_rate FROM persons WHERE id=$4))`, e.loadID, e.tractorID, e.machineID, personID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := stored()
	for _, f := range forms {
		for field, label := range f.fields {
			for _, bad := range []string{"0,36x", "-1"} {
				form := url.Values{}
				for k, v := range f.form {
					form[k] = v
				}
				form.Set(field, bad)
				if body := e.post(f.path, form); !strings.Contains(body, label+" muss eine nichtnegative Zahl sein.") {
					t.Errorf("%s with %s=%q shows no message", f.path, field, bad)
				}
				if after := stored(); after != before {
					t.Fatalf("%s with %s=%q changed the catalog: %s -> %s", f.path, field, bad, before, after)
				}
			}
		}
	}
	// Self cost and hourly rate stay optional.
	optional := forms[2].form
	optional.Set("self_cost_per_h", "")
	optional.Set("cost_per_ab", "6,5")
	e.post(forms[2].path, optional)
	if after := stored(); !strings.Contains(after, " 6.5000 0.00 ") {
		t.Fatalf("machine without self cost was not saved: %s", after)
	}
}

// TestImportWithoutTickedLineIntegration: unticking every box means "nothing",
// not "everything". A request without the marker keeps the old behavior.
func TestImportWithoutTickedLineIntegration(t *testing.T) {
	e := newItEnv(t)
	year := itoa64(e.yearID64)
	csv := "Nachbar;Datum;Tätigkeit;Traktor;Belastung;Maschinen;Einheit;Menge;Satz/Einheit (€);Kosten (€);Notiz\n" +
		"IT-Nachbar " + e.uname + ";2026-10-01;Mähen;;;;h;2;20,00;40,00;\n"
	page := e.post("/entries/import/preview", url.Values{"year_id": {year}, "csv": {csv}})
	form := url.Values{"year_id": {year}, "import_token": {extractValue(t, page, "import_token")},
		"selection_mode": {extractValue(t, page, "selection_mode")}}
	if body := e.post("/entries/import", form); !strings.Contains(body, "Keine Zeile ausgewählt") {
		t.Error("no message for an empty selection")
	}
	if n := len(e.bookings()); n != 0 {
		t.Fatalf("an empty selection imported %d rows", n)
	}
	form.Del("selection_mode")
	e.post("/entries/import", form)
	if n := len(e.bookings()); n != 1 {
		t.Fatalf("a request without the marker imported %d rows, want 1", n)
	}
}

// TestStatsPeriodOmitsYearFiguresIntegration: counterclaims and payments belong
// to the whole year and must not be added to one period's bookings.
func TestStatsPeriodOmitsYearFiguresIntegration(t *testing.T) {
	e := newItEnv(t)
	e.book(e.neighborID, "2026-03-05") // 46,00
	e.book(e.neighborID, "2026-07-05") // 46,00
	claim := e.sharedBooking("2026-07-06", 0)
	claim.Set("booking_direction", "in")
	claim.Set("booking_kind", "quantity")
	claim.Set("unit", "ha")
	claim.Set("quantity", "2")
	claim.Set("unit_price", "10")
	e.post("/entries", claim)
	e.setYearStatus("completed")
	yearOnly := []string{`kpi__label">Verrechnung<`, `kpi__label">Netto-Ergebnis<`, `kpi__label">Bezahlt<`, `kpi__label">Offen<`, "Verrechnung je Nachbar", "72,00"}
	path := fmt.Sprintf("/stats?year=%d", e.yearID64)
	page := e.get(path)
	for _, want := range yearOnly {
		if !strings.Contains(page, want) {
			t.Errorf("year page misses %q", want)
		}
	}
	page = e.get(path + "&from=2026-03-01&to=2026-03-31")
	for _, forbidden := range append(yearOnly, "26,00") {
		if strings.Contains(page, forbidden) {
			t.Errorf("March page shows the year figure %q", forbidden)
		}
	}
	if !strings.Contains(page, "46,00") || !strings.Contains(page, "Netto-Ergebnis, Zahlungsstand") {
		t.Error("March page lacks its own total or the note about omitted figures")
	}
}

// TestPaymentImportPreviewCountsUnreadableIntegration: a row that is left out
// for its amount is reported on the preview page.
func TestPaymentImportPreviewCountsUnreadableIntegration(t *testing.T) {
	e := newItEnv(t)
	const header = "Buchungstext;Datum;Betrag (EUR);Referenz;Verwendungszweck\n"
	page := e.postMultipart("/payments/import/preview", "statement.csv",
		[]byte(header+"Gutschrift;02.01.2026;1\u00a0234,56 €;;RE-1\nGutschrift;02.01.2026;zehn;;RE-2\n"))
	for _, want := range []string{"1 Zeile(n) mit unlesbarem Betrag", "02.01.2026", "1.234,56", "RE-1"} {
		if !strings.Contains(page, want) {
			t.Errorf("preview misses %q", want)
		}
	}
	if strings.Contains(page, "camt-Gutschrift(en)") {
		t.Error("preview reports unbooked camt credits for a CSV file")
	}
}
