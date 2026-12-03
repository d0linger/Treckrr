package web

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// statementBelegData is the zero Beleg projection the public page renders when
// a year has no bookings, payments or Verrechnung yet.
func statementBelegData(extra map[string]any) map[string]any {
	zero := decimal.Zero
	beleg := map[string]any{
		"Days": nil, "TotalCost": zero, "TotalHours": zero, "Bookings": 0,
		"Ledger": nil, "LedgerSum": zero, "IssuedVAT": zero, "Credits": nil,
		"InvoiceReconciliation": zero, "Payments": nil, "PaidSum": zero,
		"Remaining": zero, "Saldo": zero, "Credit": false, "ShowSaldo": false,
		"BaseName": "", "BaseYear": 0, "GrundTractors": nil, "GrundMachines": nil,
		"GrundCatalogReference": false,
	}
	for k, v := range extra {
		beleg[k] = v
	}
	return beleg
}

// TestStatementShareEmptyState renders the public running statement with no
// open work and no bookings: the page explains the empty state, keeps the
// confirmation form and the price sheet, offers no line choice and shows no
// app chrome.
func TestStatementShareEmptyState(t *testing.T) {
	t.Parallel()
	page := execPage(t, "statement_share", map[string]any{
		"User": nil, "Title": "Zwischenstand 2026", "StatementBase": "/s/konto/tok",
		"Statement": map[string]any{
			"Issuer": "Übungshof", "Recipient": "Hof <Gruber>", "Year": 2026,
			"AsOf": time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC), "Pending": nil,
			"Beleg": statementBelegData(nil),
		},
	})
	for _, want := range []string{`<h1 class="beleg__who">Hof &lt;Gruber&gt;</h1>`, "Zwischenstand 2026",
		"Übungshof · Stand 16.10.2026", "Keine Buchungen in diesem Jahr.", "Derzeit sind keine Leistungen offen",
		`href="/s/konto/tok/preisblatt.pdf"`, "Preisblatt mit allen Sätzen (PDF)", "data-beleg-print",
		`action="/s/konto/tok/feedback"`, "Stand bestätigen"} {
		if !strings.Contains(page, want) {
			t.Errorf("empty statement lacks %q", want)
		}
	}
	for _, forbidden := range []string{`name="line"`, "Abmelden", "Kostengrundlage", "Zahlungen", "Noch nicht abgerechnet"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("empty statement shows %q", forbidden)
		}
	}
}

// TestStatementShareBelegLines renders an invoiced, an open and a voided line
// with a payment: invoiced work is marked, open work states its net and gross
// amount (the Saldo carries it net until it is invoiced), the payment closes
// the account as "Offener Rest" and the Kostengrundlage stays open without a
// toggle.
func TestStatementShareBelegLines(t *testing.T) {
	t.Parallel()
	d := decimal.RequireFromString
	line := func(label, cost string, invoiced, voided bool) map[string]any {
		return map[string]any{
			"Label": label, "FieldLabel": "", "Unit": "h", "Quantity": decimal.Zero, "UnitPrice": decimal.Zero,
			"Hours": d("2"), "Cost": d(cost), "PriceTermPct": decimal.Zero, "PriceTermLabel": "",
			"Voided": voided, "Invoiced": invoiced,
		}
	}
	page := execPage(t, "statement_share", map[string]any{
		"User": nil, "Title": "Zwischenstand 2026", "StatementBase": "/s/konto/tok",
		"Statement": map[string]any{
			"Issuer": "Übungshof", "Recipient": "Hof Gruber", "Year": 2026,
			"AsOf":    time.Date(2026, 10, 16, 9, 0, 0, 0, time.UTC),
			"Pending": map[string]any{"Net": d("80"), "Gross": d("90.40"), "ShowVAT": true, "TaxNote": "Hinweis § 22 UStG", "Lines": []map[string]any{}},
			"Beleg": statementBelegData(map[string]any{
				"Days": []map[string]any{{"Date": "12.05.", "Lines": []map[string]any{
					line("Pflügen", "100", true, false), line("Eggen", "80", false, false), line("Mähen", "50", false, true),
				}}},
				"TotalCost": d("180"), "TotalHours": d("4"), "Bookings": 2,
				"Payments": []map[string]any{{"PaidOn": time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), "Text": "Zahlung", "Amount": d("100"), "Reversal": false}},
				"PaidSum":  d("100"), "Remaining": d("80"), "Saldo": d("180"),
				"BaseName": "ÖKL", "BaseYear": 2026,
				"GrundMachines": []map[string]any{{"Name": "Kreiselegge", "Width": "3", "CostAB": "4,20", "Rate": d("12.60")}},
			}),
		},
	})
	for _, want := range []string{"Pflügen<small>bereits abgerechnet</small>", "Eggen</span>", "Mähen · storniert</span>",
		"Offener Rest", "−100,00", "Noch nicht abgerechnet 80,00 € netto", "90,40 € brutto", "Hinweis § 22 UStG", `class="beleg beleg--grund"`,
		"Kostengrundlage · ÖKL (2026)", "Kreiselegge"} {
		if !strings.Contains(page, want) {
			t.Errorf("statement Beleg lacks %q", want)
		}
	}
	for _, forbidden := range []string{"Mähen · storniert<small>bereits abgerechnet", "Eggen<small>bereits abgerechnet",
		"data-beleg-grund", "Rechenweg", "beleg__calc"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("statement Beleg shows %q", forbidden)
		}
	}
}
