//go:build integration

package server

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"golang.org/x/net/html"

	"github.com/d0linger/treckrr/internal/bankimport"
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
	// The preview stays, with its parked file and the editable text.
	body := e.post("/entries/import", form)
	if !strings.Contains(body, "Keine Zeile ausgewählt") || !strings.Contains(body, `name="csv"`) ||
		strings.Contains(body, `name="line" value="2" checked`) || extractValue(t, body, "import_token") != form.Get("import_token") {
		t.Error("an empty selection lost its message or the preview")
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
	for _, want := range []string{"1 Eintrag/Einträge ohne eindeutigen Eurobetrag", "02.01.2026", "1.234,56", "RE-1"} {
		if !strings.Contains(page, want) {
			t.Errorf("preview misses %q", want)
		}
	}
	if strings.Contains(page, "camt-Gutschrift(en)") {
		t.Error("preview reports unbooked camt credits for a CSV file")
	}
}

// TestPricePrefillsRoundTripIntegration saves price forms exactly as the page
// prefilled them: the stored values must not change.
func TestPricePrefillsRoundTripIntegration(t *testing.T) {
	e := newItEnv(t)
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE machines SET working_width=2.125, cost_per_ab=1234.5678, self_cost_per_h=1500,
		acquisition_cost=45000, residual_value=12345.67, useful_years=10, annual_hours=1200, fuel_cost_per_h=12.3456,
		annual_maintenance=1000, annual_insurance=2000.5, annual_other_cost=3000 WHERE base_id=$1`, e.baseID64); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE load_levels SET cost_per_ps=0.3333 WHERE base_id=$1`, e.baseID64); err != nil {
		t.Fatal(err)
	}
	stored := func() (out string) {
		t.Helper()
		if err := e.pool.QueryRowContext(e.ctx, `SELECT
			(SELECT string_agg(to_jsonb(m)::text, ';' ORDER BY m.id) FROM machines m WHERE base_id=$1) ||
			(SELECT string_agg(to_jsonb(l)::text, ';' ORDER BY l.id) FROM load_levels l WHERE base_id=$1) ||
			(SELECT string_agg(to_jsonb(t)::text, ';' ORDER BY t.id) FROM tractors t WHERE base_id=$1)`, e.baseID64).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := stored()
	attr := func(n *html.Node, key string) string {
		for _, a := range n.Attr {
			if a.Key == key {
				return a.Val
			}
		}
		return ""
	}
	saved := 0
	var pages []*html.Node
	for _, section := range []string{"loads", "tractors", "machines"} {
		doc, err := html.Parse(strings.NewReader(e.get(pricesURL(e.baseID64) + "&mode=edit&section=" + section)))
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, slices.Collect(doc.Descendants())...)
	}
	for _, n := range pages {
		action := attr(n, "action")
		if n.Data != "form" || (action != "/prices/machines" && action != "/prices/loadlevels" && action != "/prices/tractors" && !strings.HasSuffix(action, "/cost-model")) {
			continue
		}
		form := url.Values{}
		for field := range n.Descendants() {
			if name := attr(field, "name"); field.Data == "input" && name != "" {
				form.Set(name, attr(field, "value"))
			}
		}
		if form.Get("id") == "" && !strings.HasSuffix(action, "/cost-model") {
			continue // the form for a new record
		}
		e.post(action, form)
		saved++
		if after := stored(); after != before {
			t.Fatalf("saving %s unchanged altered it:\n%s\n%s", action, before, after)
		}
	}
	if saved < 4 {
		t.Fatalf("found only %d price forms", saved)
	}
}

// TestGroupedNumbersAreRefusedIntegration: "1.500" means 1500 to the person
// typing it and 1.5 to the parser, so no money field may accept it.
func TestGroupedNumbersAreRefusedIntegration(t *testing.T) {
	e := newItEnv(t)
	e.book(e.neighborID, "2026-03-05")
	e.postIssue(e.neighborID, url.Values{"year_id": {itoa64(e.yearID64)}})
	invoices, err := e.st.ListActiveInvoices(e.ctx, e.yearID64, e.neighborID)
	if err != nil || len(invoices) != 1 {
		t.Fatalf("fixture invoice: %v / %d", err, len(invoices))
	}
	company := url.Values{"name": {"Betrieb"}, "tax_mode": {"pauschal"}, "vat_rate": {"13"}, "travel_per_km": {"0,5"}}
	e.post("/admin/company", company)
	with := func(base url.Values, name, value string) url.Values {
		form := url.Values{name: {value}}
		for k, v := range base {
			if k != name {
				form[k] = v
			}
		}
		return form
	}
	account := url.Values{"year_id": {itoa64(e.yearID64)}, "paid_on": {"2026-03-06"}, "due_on": {"2026-03-06"}, "note": {"x"},
		"invoice_id": {itoa64(invoices[0].ID)}, "description": {"x"}, "posting_date": {"2026-03-06"}}
	flat := e.sharedBooking("2026-03-07", 0)
	flat.Set("booking_kind", "fixed")
	neighbor := fmt.Sprintf("/neighbors/%d", e.neighborID)
	const grouping = "Bitte ohne Tausenderpunkt"
	for _, tc := range []struct {
		path string
		form url.Values
		want string
	}{
		{neighbor + "/payments", with(account, "amount", "1.500"), grouping},
		{neighbor + "/ledger", with(account, "amount", "1.500"), grouping},
		{neighbor + "/installments", with(account, "amount", "1.500"), grouping},
		{neighbor + "/invoice/gutschrift", with(account, "amount", "1.500"), grouping},
		{"/entries", with(flat, "amount", "1.500"), grouping},
		{"/entries", with(e.sharedBooking("2026-03-07", 1), "person_rate", "1.250"), grouping},
		{"/prices/fuel-adjustments", url.Values{"base_id": {itoa64(e.baseID64)}, "label": {"x"}, "effective_from": {"2026-03-07"}, "amount_per_h": {"1.500"}}, grouping},
		{"/admin/company", with(company, "small_business_limit", "55.000"), grouping},
		{"/admin/company", with(company, "travel_per_km", "0,50 €"), "Anfahrt je km muss eine nichtnegative Zahl sein."},
		{"/admin/company", with(company, "vat_rate", "13x"), "USt-Satz muss eine nichtnegative Zahl sein."},
		{neighbor + "/payments", with(with(account, "amount", "5"), "skonto", "2x"), "Skonto muss zwischen 0 und 10 % liegen."},
	} {
		if body := e.post(tc.path, tc.form); !strings.Contains(body, tc.want) {
			t.Errorf("%s with %v lacks the message %q", tc.path, tc.form, tc.want)
		}
	}
	saved, err := e.st.GetCompany(e.ctx)
	if err != nil || saved.TravelPerKm.StringFixed(2) != "0.50" || saved.VATRate.StringFixed(2) != "13.00" || !saved.SmallBusinessLimit.IsZero() {
		t.Errorf("a refused form changed the company settings: %+v, %v", saved, err)
	}
	if n := len(e.bookings()); n != 1 {
		t.Errorf("refused forms stored bookings: %d, want only the fixture", n)
	}
	// Four decimals are valid here, and the form prefills them with a point.
	flat.Set("booking_kind", "quantity")
	flat.Set("unit", "ha")
	flat.Set("quantity", "1000")
	flat.Set("unit_price", "1.255")
	e.post("/entries", flat)
	if got := e.bookings(); len(got) != 2 || got[1].Cost.StringFixed(2) != "1255.00" {
		t.Errorf("a price with three decimals was not booked: %+v", got)
	}
	if payments, err := e.st.ListPayments(e.ctx, e.yearID64, e.neighborID); err != nil || len(payments) != 0 {
		t.Errorf("refused forms stored %d payments, %v", len(payments), err)
	}
}

// TestPaymentImportKeepsInstallmentsApartIntegration imports two monthly
// statements whose credits differ only in the date column the old hash missed.
func TestPaymentImportKeepsInstallmentsApartIntegration(t *testing.T) {
	e := newItEnv(t)
	statement := func(day string) []byte {
		return []byte("Buchungstext;Datum;Betrag (EUR);Verwendungszweck\nGutschrift;" + day + ";10,00;RATE " + e.uname + "\n")
	}
	january, err := bankimport.ParseCSV(statement("02.01.2026"))
	if err != nil {
		t.Fatal(err)
	}
	preview := func(day string) string {
		return e.postMultipart("/payments/import/preview", "statement.csv", statement(day))
	}
	seen := func(hash, on string) {
		t.Helper()
		t.Cleanup(func() { _, _ = e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=$1`, hash) })
		if _, err := e.pool.ExecContext(e.ctx, `INSERT INTO payment_imports (hash, imported_at) VALUES ($1, $2)`, hash, on); err != nil {
			t.Fatal(err)
		}
	}
	const imported = "bereits importiert"
	seen(january[0].Hash, "2026-01-05")
	if !strings.Contains(preview("02.01.2026"), imported) {
		t.Error("the same statement is offered again")
	}
	if strings.Contains(preview("02.02.2026"), imported) {
		t.Error("the February installment is taken for January's")
	}
	if _, err := e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=$1`, january[0].Hash); err != nil {
		t.Fatal(err)
	}
	seen(january[0].LegacyHash, "2026-01-05")
	if !strings.Contains(preview("02.01.2026"), imported) {
		t.Error("a credit stored under the old hash is offered again")
	}
	if strings.Contains(preview("02.02.2026"), imported) {
		t.Error("an old import hides the February installment")
	}
}
