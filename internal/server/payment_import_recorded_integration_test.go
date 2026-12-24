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

	"github.com/d0linger/treckrr/internal/bankimport"
	"github.com/d0linger/treckrr/internal/models"
)

// recordedImport is an issued invoice and a way to import credits for it.
type recordedImport struct {
	*itEnv
	invoice models.Invoice
	gross   decimal.Decimal
}

func newRecordedImport(t *testing.T) *recordedImport {
	e := newItEnv(t)
	e.book(e.neighborID, "2026-05-10")
	e.postIssue(e.neighborID, url.Values{"year_id": {itoa64(e.yearID64)}})
	invoice, err := e.st.GetInvoice(e.ctx, e.yearID64, e.neighborID)
	if err != nil || invoice.Content == nil {
		t.Fatalf("invoice: %+v, %v", invoice, err)
	}
	return &recordedImport{itEnv: e, invoice: invoice, gross: invoice.Content.Gross}
}

// statement is a bank export with one credit per line of "date;amount;text". It
// returns the hash that names each credit in the preview form.
func (e *recordedImport) statement(lines ...string) ([]byte, []string) {
	e.t.Helper()
	raw := []byte("Datum;Betrag;Verwendungszweck\n" + strings.Join(lines, "\n") + "\n")
	txns, err := bankimport.Parse(raw)
	if err != nil || len(txns) != len(lines) {
		e.t.Fatalf("statement: %d credits, %v", len(txns), err)
	}
	e.t.Cleanup(func() {
		_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=ANY($1)`, bankimport.Hashes(txns))
	})
	hashes := make([]string, len(txns))
	for i, txn := range txns {
		hashes[i] = txn.Hash
	}
	return raw, hashes
}

func (e *recordedImport) preview(raw []byte) string {
	e.t.Helper()
	return html.UnescapeString(e.postMultipart("/payments/import/preview", "statement.csv", raw))
}

func (e *recordedImport) record(amount decimal.Decimal, on, method string) {
	e.t.Helper()
	page := e.post(fmt.Sprintf("/neighbors/%d/payments", e.neighborID), url.Values{
		"year_id": {itoa64(e.yearID64)}, "amount": {amount.StringFixed(2)}, "paid_on": {on}, "method": {method},
	})
	if !strings.Contains(page, "Zahlung erfasst.") {
		e.t.Fatal("the payment was not recorded")
	}
}

func (e *recordedImport) payments() []models.Payment {
	e.t.Helper()
	payments, err := e.st.ListPayments(e.ctx, e.yearID64, e.neighborID)
	if err != nil {
		e.t.Fatal(err)
	}
	return payments
}

// TestPaymentImportLeavesRecordedTransferIntegration: a transfer that was
// recorded by hand or with "als bezahlt" once came in again with the statement,
// so the account showed the money twice.
func TestPaymentImportLeavesRecordedTransferIntegration(t *testing.T) {
	const held = "evtl. bereits erfasst"
	for _, tc := range []struct {
		name   string
		credit func(gross decimal.Decimal) decimal.Decimal
		record func(e *recordedImport)
		link   bool // same amount, so both can be one payment
	}{
		{"by hand", func(g decimal.Decimal) decimal.Decimal { return g },
			func(e *recordedImport) { e.record(e.gross, "2026-06-03", "überweisung") }, true},
		{"late, no method", func(g decimal.Decimal) decimal.Decimal { return g },
			func(e *recordedImport) { e.record(e.gross, "2026-07-20", "") }, true},
		{"as paid", func(g decimal.Decimal) decimal.Decimal { return g.Ceil() },
			func(e *recordedImport) {
				e.post("/years/mark-paid", url.Values{"year_id": {itoa64(e.yearID64)}, "neighbor_id": {itoa64(e.neighborID)},
					"paid_on": {"2026-06-05"}, "origin": {"payments"}})
			}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			tc.record(e)
			before := e.payments()
			if len(before) != 1 {
				t.Fatalf("recorded payments = %+v", before)
			}
			raw, hashes := e.statement("02.06.2026;" + deDecimal(tc.credit(e.gross)) + ";" + e.invoice.PaymentReference + " " + e.uname)
			page := e.preview(raw)
			if !strings.Contains(page, held) || !strings.Contains(page, "0 von 1 Eingängen") {
				t.Error("the preview does not leave the credit to the operator")
			}
			form := importForm(t, page)
			result := html.UnescapeString(e.post("/payments/import", form))
			if got := e.payments(); len(got) != 1 {
				t.Fatalf("the credit was booked on top of the recorded payment: %d payments", len(got))
			}
			if !strings.Contains(result, held) {
				t.Error("the result does not name the credit that still waits")
			}

			link := fmt.Sprintf(`value="link-%d"`, before[0].ID)
			if strings.Contains(page, link) != tc.link {
				t.Fatalf("link to the recorded payment offered = %v, want %v", !tc.link, tc.link)
			}
			if !tc.link {
				form.Set("assign_"+hashes[0], fmt.Sprintf("extra-%d-%d-%d", e.neighborID, e.yearID64, e.invoice.ID))
				e.post("/payments/import", form)
				if got := e.payments(); len(got) != 2 {
					t.Fatalf("a credit confirmed as new money was not booked: %d payments", len(got))
				}
				return
			}
			form.Set("assign_"+hashes[0], fmt.Sprintf("link-%d", before[0].ID))
			result = html.UnescapeString(e.post("/payments/import", form))
			after := e.payments()
			if len(after) != 1 || after[0].ImportBatchID == nil || !after[0].Amount.Equal(before[0].Amount) || after[0].Note != before[0].Note {
				t.Fatalf("payments after linking = %+v, want the recorded one, now backed by the import", after)
			}
			if !strings.Contains(result, "1 mit einer erfassten Zahlung verknüpft") {
				t.Error("the result does not name the link")
			}
			if again := e.preview(raw); !strings.Contains(again, ">bereits importiert<") {
				t.Error("a linked credit is offered again")
			}
		})
	}
}

// TestPaymentImportBooksOtherMoneyIntegration: only a payment that can be the
// same transfer holds a credit back.
func TestPaymentImportBooksOtherMoneyIntegration(t *testing.T) {
	ten := decimal.NewFromInt(10)
	for _, tc := range []struct {
		name   string
		record func(e *recordedImport)
		days   []string
		want   int
	}{
		{"cash", func(e *recordedImport) { e.record(ten, "2026-06-02", "bar") }, []string{"02.06.2026"}, 2},
		{"last installment", func(e *recordedImport) { e.record(ten, "2026-05-02", "überweisung") }, []string{"02.06.2026"}, 2},
		{"part payment", func(e *recordedImport) { e.record(decimal.NewFromInt(5), "2026-04-15", "überweisung") }, []string{"02.06.2026"}, 2},
		{"two credits", func(e *recordedImport) { e.record(ten, "2026-06-03", "überweisung") }, []string{"02.06.2026", "20.06.2026"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			tc.record(e)
			var lines []string
			for _, day := range tc.days {
				lines = append(lines, day+";10,00;"+e.invoice.PaymentReference+" "+e.uname)
			}
			raw, _ := e.statement(lines...)
			e.post("/payments/import", importForm(t, e.preview(raw)))
			if got := e.payments(); len(got) != tc.want {
				t.Fatalf("%d payments, want %d: %+v", len(got), tc.want, got)
			}
		})
	}
}

// TestPaymentImportSeesLaterRecordIntegration: a payment recorded while the
// preview was open counts too. The operator has not seen the two side by side.
func TestPaymentImportSeesLaterRecordIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		choice     func(e *recordedImport) string
	}{
		{"reference", "", nil},
		{"manual", "ohne Angabe", func(e *recordedImport) string { return itoa64(e.invoice.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			text := tc.text
			if text == "" {
				text = e.invoice.PaymentReference
			}
			raw, hashes := e.statement("02.06.2026;" + deDecimal(e.gross) + ";" + text + " " + e.uname)
			form := importForm(t, e.preview(raw))
			if tc.choice != nil {
				form.Set("assign_"+hashes[0], tc.choice(e))
			}
			e.record(e.gross, time.Now().Format(time.DateOnly), "überweisung")
			// The credit is from today as well, so the window does not decide here.
			if _, err := e.pool.ExecContext(e.ctx, `UPDATE payments SET paid_on='2026-06-02' WHERE neighbor_id=$1`, e.neighborID); err != nil {
				t.Fatal(err)
			}
			result := html.UnescapeString(e.post("/payments/import", form))
			if got := e.payments(); len(got) != 1 {
				t.Fatalf("booked twice: %d payments", len(got))
			}
			if !strings.Contains(result, "übersprungen") {
				t.Error("the result does not say that the credit was left out")
			}
		})
	}
}
