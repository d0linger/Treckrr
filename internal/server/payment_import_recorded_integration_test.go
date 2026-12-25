//go:build integration

package server

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/bankimport"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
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

// camt is a camt.053 export with one credit, and the hash of that credit.
func (e *recordedImport) camt(day, amount, text, iban string) (raw []byte, hash string) {
	e.t.Helper()
	raw = []byte(`<?xml version="1.0" encoding="UTF-8"?>
<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.053.001.02"><BkToCstmrStmt><Stmt><Ntry>
<Amt Ccy="EUR">` + amount + `</Amt><CdtDbtInd>CRDT</CdtDbtInd><Sts>BOOK</Sts><BookgDt><Dt>` + day + `</Dt></BookgDt>
<AcctSvcrRef>` + e.uname + day + `</AcctSvcrRef><NtryDtls><TxDtls><RltdPties><Dbtr><Nm>Payer</Nm></Dbtr><DbtrAcct><Id><IBAN>` + iban + `</IBAN></Id></DbtrAcct></RltdPties>
<RmtInf><Ustrd>` + text + ` ` + e.uname + `</Ustrd></RmtInf></TxDtls></NtryDtls>
</Ntry></Stmt></BkToCstmrStmt></Document>`)
	txns, err := bankimport.Parse(raw)
	if err != nil || len(txns) != 1 {
		e.t.Fatalf("camt file: %d credits, %v", len(txns), err)
	}
	e.t.Cleanup(func() {
		_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=ANY($1)`, bankimport.Hashes(txns))
	})
	return raw, txns[0].Hash
}

func (e *recordedImport) preview(raw []byte) string {
	e.t.Helper()
	return html.UnescapeString(e.postMultipart("/payments/import/preview", "statement.csv", raw))
}

func (e *recordedImport) record(amount decimal.Decimal, on, method string) {
	e.t.Helper()
	page := e.post(fmt.Sprintf("/neighbors/%d/payments", e.neighborID), url.Values{
		"year_id": {itoa64(e.yearID64)}, "amount": {amount.StringFixed(2)}, "paid_on": {on}, "method": {method},
		"note": {"nur für uns"},
	})
	if !strings.Contains(page, "Zahlung erfasst.") {
		e.t.Fatal("the payment was not recorded")
	}
}

func (e *recordedImport) markPaid(on string) {
	e.t.Helper()
	e.post("/years/mark-paid", url.Values{"year_id": {itoa64(e.yearID64)}, "neighbor_id": {itoa64(e.neighborID)},
		"paid_on": {on}, "origin": {"payments"}})
	if got := e.payments(); len(got) != 1 || !got[0].Amount.Equal(e.gross) {
		e.t.Fatalf("payments after \"als bezahlt\" = %+v", got)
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

// linkTo is the choice to link a credit to the payment as it is now.
func linkTo(p models.Payment) string {
	return linkChoice + store.RecordedPayment{ID: p.ID, Amount: p.Amount, PaidOn: p.PaidOn}.Mark()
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
			func(e *recordedImport) { e.markPaid("2026-06-05") }, false},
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

			if strings.Contains(page, `value="`+linkTo(before[0])+`"`) != tc.link {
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
			form.Set("assign_"+hashes[0], linkTo(before[0]))
			result = html.UnescapeString(e.post("/payments/import", form))
			after := e.payments()
			if len(after) != 1 || after[0].ImportBatchID == nil || !after[0].Amount.Equal(before[0].Amount) || after[0].Note != before[0].Note {
				t.Fatalf("payments after linking = %+v, want the recorded one, now backed by the import", after)
			}
			if publicPaymentNote(before[0]) != "" || publicPaymentNote(after[0]) != "" {
				t.Error("the neighbor can read the typed note of the linked payment")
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

// TestPaymentImportHoldsEveryPartIntegration: "als bezahlt" records one payment,
// even if the neighbor transferred the money in parts. Only one of them was held
// back once, and the other one was booked on top.
func TestPaymentImportHoldsEveryPartIntegration(t *testing.T) {
	e := newRecordedImport(t)
	e.markPaid("2026-06-12")
	part := e.gross.Div(decimal.NewFromInt(3)).Round(2)
	text := ";" + e.invoice.PaymentReference + " " + e.uname
	raw, _ := e.statement("01.06.2026;"+deDecimal(e.gross.Sub(part))+text, "10.06.2026;"+deDecimal(part)+text)
	page := e.preview(raw)
	if !strings.Contains(page, "0 von 2 Eingängen") {
		t.Error("the preview does not leave both credits to the operator")
	}
	result := html.UnescapeString(e.post("/payments/import", importForm(t, page)))
	if got := e.payments(); len(got) != 1 {
		t.Fatalf("a part was booked on top of the recorded payment: %+v", got)
	}
	if !strings.Contains(result, "2 nicht verbucht, weil evtl. bereits erfasst") {
		t.Error("the result does not name both credits")
	}
}

// TestPaymentImportHoldsEveryCandidateIntegration: two transfers of one amount
// and one of them recorded by hand. Only the closer one waited once. Confirmed
// as new money, it was booked next to the payment and its real transfer.
func TestPaymentImportHoldsEveryCandidateIntegration(t *testing.T) {
	e := newRecordedImport(t)
	ten := decimal.NewFromInt(10)
	e.record(ten, "2026-06-10", "überweisung") // the transfer of 1 June
	recorded := e.payments()[0]
	text := ";" + e.invoice.PaymentReference + " " + e.uname
	raw, hashes := e.statement("01.06.2026;10,00"+text, "15.06.2026;10,00"+text)
	page := e.preview(raw)
	if !strings.Contains(page, "0 von 2 Eingängen") {
		t.Error("the preview does not leave both credits to the operator")
	}
	form := importForm(t, page)
	form.Set("assign_"+hashes[0], linkTo(recorded))
	form.Set("assign_"+hashes[1], fmt.Sprintf("extra-%d-%d-%d", e.neighborID, e.yearID64, e.invoice.ID))
	result := html.UnescapeString(e.post("/payments/import", form))
	if got := e.payments(); len(got) != 2 {
		t.Fatalf("%d payments for two transfers: %+v", len(got), got)
	}
	if !strings.Contains(result, "1 Zahlung(en) importiert und zugeordnet. 1 mit einer erfassten Zahlung verknüpft.") {
		t.Error("the result does not name both outcomes")
	}
}

// TestPaymentImportHoldsNextCandidateIntegration: the credit of the recorded
// amount turns out to be new money, so the payment stands for another one.
func TestPaymentImportHoldsNextCandidateIntegration(t *testing.T) {
	e := newRecordedImport(t)
	e.record(decimal.NewFromInt(10), "2026-06-03", "überweisung") // really the 10,50 of 1 June
	text := ";" + e.invoice.PaymentReference + " " + e.uname
	raw, hashes := e.statement("01.06.2026;10,50"+text, "02.06.2026;10,00"+text)
	page := e.preview(raw)
	if !strings.Contains(page, "1 von 2 Eingängen") {
		t.Error("the preview does not leave exactly the credit of the same amount to the operator")
	}
	form := importForm(t, page)
	form.Set("assign_"+hashes[1], fmt.Sprintf("extra-%d-%d-%d", e.neighborID, e.yearID64, e.invoice.ID))
	result := html.UnescapeString(e.post("/payments/import", form))
	if got := e.payments(); len(got) != 2 {
		t.Fatalf("%d payments for two transfers: %+v", len(got), got)
	}
	if !strings.Contains(result, "1 Zahlung(en) importiert und zugeordnet. 1 nicht verbucht, weil evtl. bereits erfasst.") {
		t.Error("the result does not say that the other credit waits now")
	}
	if again := e.preview(raw); !strings.Contains(again, "evtl. bereits erfasst") || !strings.Contains(again, "0 von 2 Eingängen") {
		t.Error("the other credit is not offered with the recorded payment")
	}
}

// TestPaymentImportAppliesAnswersFirstIntegration: which credit a recorded payment
// may still be depends on what the operator answers for the others. The commit
// booked a credit that the answers left as the only candidate, and a credit that
// was left open lost its reason once nothing held it any more.
func TestPaymentImportAppliesAnswersFirstIntegration(t *testing.T) {
	const reason = "Zahlung evtl. bereits erfasst"
	for _, tc := range []struct {
		name       string
		recorded   []string // days, 10 € each unless the amount follows
		credits    []string
		answered   int
		choice     func(e *recordedImport) string // for the answered credit
		automatic  string
		result     string
		payments   int
		unassigned int
	}{
		{"link", []string{"2026-05-10", "2026-06-05"}, []string{"01.06.2026;10,00", "03.06.2026;10,50"},
			0, func(e *recordedImport) string { return linkTo(e.payments()[0]) }, "1 von 2 Eingängen",
			"1 mit einer erfassten Zahlung verknüpft. 1 nicht verbucht, weil evtl. bereits erfasst.", 2, 1},
		{"link below another credit", []string{"2026-06-03"}, []string{"01.06.2026;7,00", "02.06.2026;10,00"},
			1, func(e *recordedImport) string { return linkTo(e.payments()[0]) }, "1 von 2 Eingängen", "1 Zahlung(en) importiert und zugeordnet. 1 mit einer erfassten Zahlung verknüpft.", 2, 0},
		{"left open", []string{"2026-06-03;15", "2026-06-10"}, []string{"01.06.2026;10,00", "20.06.2026;10,00", "18.06.2026;4,00"},
			0, func(e *recordedImport) string {
				return fmt.Sprintf("extra-%d-%d-%d", e.neighborID, e.yearID64, e.invoice.ID)
			}, "0 von 3 Eingängen", "1 Zahlung(en) importiert und zugeordnet. 2 nicht verbucht, weil evtl. bereits erfasst.", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			for _, line := range tc.recorded {
				on, amount, found := strings.Cut(line, ";")
				if !found {
					amount = "10"
				}
				e.record(decimal.RequireFromString(amount), on, "überweisung")
			}
			lines := make([]string, len(tc.credits))
			for i, credit := range tc.credits {
				lines[i] = credit + ";" + e.invoice.PaymentReference + " " + e.uname
			}
			raw, hashes := e.statement(lines...)
			page := e.preview(raw)
			if !strings.Contains(page, tc.automatic) {
				t.Errorf("the preview does not say %q", tc.automatic)
			}
			form := importForm(t, page)
			form.Set("assign_"+hashes[tc.answered], tc.choice(e))
			if result := html.UnescapeString(e.post("/payments/import", form)); !strings.Contains(result, tc.result) {
				t.Errorf("the result does not say %q", tc.result)
			}
			if got := e.payments(); len(got) != tc.payments {
				t.Errorf("%d payments, want %d: %+v", len(got), tc.payments, got)
			}
			if n := e.rowID(`SELECT count(*) FROM payment_import_rows WHERE transaction_hash=ANY($1) AND status='unmatched' AND reason=$2`, hashes, reason); n != int64(tc.unassigned) {
				t.Errorf("the journal gives that reason for %d credits, want %d", n, tc.unassigned)
			}
		})
	}
}

// TestPaymentImportKnowsOtherFormatsIntegration: the id of a credit depends on the
// file format. The camt file of a period already imported from CSV booked all of
// its credits again without a hint.
func TestPaymentImportKnowsOtherFormatsIntegration(t *testing.T) {
	e := newRecordedImport(t)
	csv, _ := e.statement("02.06.2026;10,00;" + e.invoice.PaymentReference + " " + e.uname)
	e.post("/payments/import", importForm(t, e.preview(csv)))
	if got := e.payments(); len(got) != 1 {
		t.Fatalf("payments after the CSV file = %+v", got)
	}
	// A transfer that is listed next to the imported one is another one.
	both, _ := e.statement("02.06.2026;10,00;"+e.invoice.PaymentReference+" "+e.uname, "03.06.2026;10,00;"+e.invoice.PaymentReference+" "+e.uname)
	if page := e.preview(both); !strings.Contains(page, "1 von 2 Eingängen") || !strings.Contains(page, ">bereits importiert<") {
		t.Error("a second transfer is taken for the imported one")
	}

	file, hash := e.camt("2026-06-04", "10.00", e.invoice.PaymentReference, "") // the value day, over a holiday
	page := e.preview(file)
	if !strings.Contains(page, ">evtl. bereits importiert<") || !strings.Contains(page, "0 von 1 Eingängen") {
		t.Error("the preview does not leave the credit to the operator")
	}
	form := importForm(t, page)
	e.post("/payments/import", form)
	if got := e.payments(); len(got) != 1 {
		t.Fatalf("the credit was booked from both files: %+v", got)
	}
	// It is another transfer after all.
	form.Set(assignField+hash, itoa64(e.invoice.ID))
	e.post("/payments/import", form)
	if got := e.payments(); len(got) != 2 {
		t.Fatalf("a credit confirmed by the operator was not booked: %+v", got)
	}
	// Another amount or another week is another transfer.
	for _, other := range [][2]string{{"2026-06-05", "10.50"}, {"2026-06-20", "10.00"}} {
		file, _ := e.camt(other[0], other[1], e.invoice.PaymentReference, "")
		if page := e.preview(file); !strings.Contains(page, "1 von 1 Eingängen") {
			t.Errorf("the credit of %s over %s is not assigned", other[0], other[1])
		}
	}
}

// payer is a second neighbor "Payer …" with an invoice and a stored bank account.
func (e *recordedImport) payer() (id int64, iban string) {
	e.t.Helper()
	id = e.secondNeighbor("Payer")
	iban = fmt.Sprintf("AT%018d", id)
	if err := e.st.UpdateNeighbor(e.ctx, id, "Payer "+e.uname, "", "Feldweg 9, 4710 Testdorf", "", "", iban, nil); err != nil {
		e.t.Fatal(err)
	}
	e.book(id, "2026-05-11")
	e.postIssue(id, url.Values{"year_id": {itoa64(e.yearID64)}})
	return id, iban
}

// paymentsWith returns the payments of the invoice's neighbor and of another one.
func (e *recordedImport) paymentsWith(other int64) []models.Payment {
	e.t.Helper()
	payments, err := e.st.ListPayments(e.ctx, e.yearID64, other)
	if err != nil {
		e.t.Fatal(err)
	}
	return append(e.payments(), payments...)
}

// TestPaymentImportPaidForOthersIntegration: a neighbor paid for another one. The
// operator recorded the payment, and the import booked the transfer again on the
// other of the two accounts.
func TestPaymentImportPaidForOthersIntegration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		onPayer  bool // the operator recorded it for the payer
		text     func(e *recordedImport) string
		assigned string // the account that the credit would be booked on
	}{
		{"assigned by the account", false, func(*recordedImport) string { return "Danke" }, "Payer "},
		{"recorded for the payer", true, func(e *recordedImport) string { return e.invoice.PaymentReference }, "IT-Nachbar "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			payer, iban := e.payer()
			account, name := e.neighborID, "IT-Nachbar "
			if tc.onPayer {
				account, name = payer, "Payer "
			}
			if err := e.st.AddPayment(e.ctx, e.yearID64, account, decimal.NewFromInt(50), time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC), "", "überweisung"); err != nil {
				t.Fatal(err)
			}
			camt, hash := e.camt("2026-06-02", "50.00", tc.text(e), iban)
			page := e.preview(camt)
			for _, want := range []string{
				"evtl. bereits erfasst</span> <span class=\"muted small\">Zahlung von " + name + e.uname + " vom 03.06.2026",
				"zusätzlich verbuchen: " + tc.assigned + e.uname,
			} {
				if !strings.Contains(page, want) {
					t.Errorf("the preview lacks %q", want)
				}
			}
			form := importForm(t, page)
			e.post("/payments/import", form)
			recorded := e.paymentsWith(payer)
			if len(recorded) != 1 {
				t.Fatalf("one transfer, %d payments: %+v", len(recorded), recorded)
			}
			form.Set(assignField+hash, linkTo(recorded[0]))
			e.post("/payments/import", form)
			if got := e.paymentsWith(payer); len(got) != 1 || got[0].ImportBatchID == nil {
				t.Errorf("payments after linking: %+v", got)
			}
		})
	}
}

// TestPaymentImportNamesEveryCandidateIntegration: recorded payments of the same
// amount for another neighbor hid the payer's own one. The operator knew that the
// credit is none of them and booked it on top of the right one.
func TestPaymentImportNamesEveryCandidateIntegration(t *testing.T) {
	e := newRecordedImport(t)
	payer, iban := e.payer()
	record := func(neighborID int64, amount string, day int) {
		t.Helper()
		on := time.Date(2026, 6, day, 0, 0, 0, 0, time.UTC)
		if err := e.st.AddPayment(e.ctx, e.yearID64, neighborID, decimal.RequireFromString(amount), on, "", "überweisung"); err != nil {
			t.Fatal(err)
		}
	}
	record(payer, "51.98", 5) // the credit, as it was open
	for range 6 {
		record(e.neighborID, "52", 3)
	}
	camt, _ := e.camt("2026-06-02", "52.00", "Danke", iban)
	page := e.preview(camt)
	for _, want := range []string{
		"Zahlung von Payer " + e.uname + " vom 05.06.2026 über 51,98",
		"Zahlung von IT-Nachbar " + e.uname + " vom 03.06.2026 über 52,00",
		">und 2 weitere<",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the preview lacks %q", want)
		}
	}
	if got := strings.Count(page, `<option value="link-`); got != 5 {
		t.Errorf("%d payments offered as links, want 5", got)
	}
}

// TestPaymentImportHintsAtOpenCreditIntegration: a transfer without an invoice
// number is left open as soon as the payer has invoices of two years. The preview
// did not say that a payment is recorded for them, and the operator who chose the
// invoice booked the money again.
func TestPaymentImportHintsAtOpenCreditIntegration(t *testing.T) {
	e := newRecordedImport(t)
	payer, iban := e.payer()
	copied, err := e.st.CloneBase(e.ctx, e.baseID64, e.year+1, "Kopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	nextYear := e.copiedYear(copied)
	t.Cleanup(func() {
		for _, query := range []string{`DELETE FROM payments WHERE billing_year_id=$1`,
			`DELETE FROM invoice_entries WHERE invoice_id IN (SELECT id FROM invoices WHERE billing_year_id=$1)`,
			`DELETE FROM invoices WHERE billing_year_id=$1`} {
			_, _ = e.pool.ExecContext(e.ctx, query, nextYear)
		}
	})
	if err := e.st.AddNeighborToYear(e.ctx, nextYear, payer); err != nil {
		t.Fatal(err)
	}
	rig := e.rowID(`SELECT id FROM gespanne WHERE base_id=$1`, copied)
	e.post("/entries", url.Values{"year_id": {itoa64(nextYear)}, "neighbor_id": {itoa64(payer)}, "gespann_id": {itoa64(rig)},
		"entry_date": {"2026-05-12"}, "hours": {"1"}, "unit": {"h"}})
	e.postIssue(payer, url.Values{"year_id": {itoa64(nextYear)}})
	invoice, err := e.st.GetInvoice(e.ctx, nextYear, payer)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddPayment(e.ctx, nextYear, payer, decimal.RequireFromString("51.98"), time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC), "", "überweisung"); err != nil {
		t.Fatal(err)
	}
	camt, hash := e.camt("2026-06-02", "52.00", "Danke", iban)
	page := e.preview(camt)
	for _, want := range []string{
		`>evtl. bereits erfasst</span> <span class="muted small">Zahlung von Payer ` + e.uname + " vom 05.06.2026 über 51,98",
		`<option value="` + itoa64(invoice.ID) + `">`,
		"oder einer Rechnung zuweisen",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the preview lacks %q", want)
		}
	}
	// It decides nothing: left alone, the credit stays open, and an invoice that
	// the operator chooses counts.
	form := importForm(t, page)
	count := func() int64 { return e.rowID(`SELECT count(*) FROM payments WHERE neighbor_id=$1`, payer) }
	if result := html.UnescapeString(e.post("/payments/import", form)); count() != 1 || strings.Contains(result, "nicht verbucht, weil") {
		t.Errorf("%d payments after an import without an answer", count())
	}
	form.Set(assignField+hash, itoa64(invoice.ID))
	if e.post("/payments/import", form); count() != 2 {
		t.Errorf("%d payments, want the recorded one and the one that the operator booked", count())
	}
}

// TestPaymentImportKnowsOtherAccountIntegration: one format names the payer or the
// invoice, the other does not. The same credit went to two neighbors.
func TestPaymentImportKnowsOtherAccountIntegration(t *testing.T) {
	for _, tc := range []struct {
		name string
		// first is the credit in the CSV file, text and account.
		first  func(e *recordedImport, iban string) string
		byHand bool // the operator assigned it to the invoice
		second func(e *recordedImport) string
		names  string // the account that the preview of the second file names
		booked int    // payments after both files
	}{
		{"assigned to another neighbor by hand", func(*recordedImport, string) string { return "Hof;" }, true, func(*recordedImport) string { return "Hof" }, "IT-Nachbar ", 1},
		{"assigned by the account of the payer", func(_ *recordedImport, iban string) string { return "Hof;" + iban }, false, func(e *recordedImport) string { return e.invoice.PaymentReference }, "Payer ", 1},
		{"another payer", func(*recordedImport, string) string { return "Hof;DE02120300000000202051" }, true, func(*recordedImport) string { return "Hof" }, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			payer, iban := e.payer()
			csv := []byte("Datum;Betrag;Verwendungszweck;IBAN\n02.06.2026;50,00;" + e.uname + " " + tc.first(e, iban) + "\n")
			txns, err := bankimport.Parse(csv)
			if err != nil || len(txns) != 1 {
				t.Fatalf("CSV file: %d credits, %v", len(txns), err)
			}
			t.Cleanup(func() {
				_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=ANY($1)`, bankimport.Hashes(txns))
			})
			form := importForm(t, e.preview(csv))
			if tc.byHand {
				form.Set(assignField+txns[0].Hash, itoa64(e.invoice.ID))
			}
			e.post("/payments/import", form)
			if n := len(e.paymentsWith(payer)); n != 1 {
				t.Fatalf("%d payments after the CSV file", n)
			}
			camt, _ := e.camt("2026-06-03", "50.00", tc.second(e), iban)
			page := e.preview(camt)
			hint := fmt.Sprintf(`>evtl. bereits importiert</span> <span class="muted small">Eingang vom 02.06.2026 bei %s%s, Abrechnungsjahr %d<`, tc.names, e.uname, e.year)
			if got := strings.Contains(page, hint); got != (tc.booked == 1) {
				t.Errorf("the preview names the credit that may be imported already: %v", got)
			}
			e.post("/payments/import", importForm(t, page))
			if n := len(e.paymentsWith(payer)); n != tc.booked {
				t.Errorf("%d payments, want %d", n, tc.booked)
			}
		})
	}
}

// TestPaymentImportSeesLaterImportIntegration: the operator chose an invoice, and
// the same credit was imported from another file while the preview was open.
func TestPaymentImportSeesLaterImportIntegration(t *testing.T) {
	e := newRecordedImport(t)
	camt, hash := e.camt("2026-06-02", "10.00", "ohne Angabe", "")
	form := importForm(t, e.preview(camt))
	form.Set(assignField+hash, itoa64(e.invoice.ID))

	csv, hashes := e.statement("02.06.2026;10,00;ohne Angabe " + e.uname)
	other := importForm(t, e.preview(csv))
	other.Set(assignField+hashes[0], itoa64(e.invoice.ID))
	e.post("/payments/import", other)
	if got := e.payments(); len(got) != 1 {
		t.Fatalf("payments after the CSV file: %+v", got)
	}

	result := html.UnescapeString(e.post("/payments/import", form))
	if got := e.payments(); len(got) != 1 {
		t.Errorf("the credit was booked from both files: %+v", got)
	}
	if !strings.Contains(result, msgAssignmentChanged) {
		t.Error("the result does not say why the credit is left open")
	}
}

// TestErasureReachesOpenCreditIntegration: a credit that names the neighbor's
// invoice and was left open is on no account. The erasure finds it anyway.
func TestErasureReachesOpenCreditIntegration(t *testing.T) {
	e := newRecordedImport(t)
	csv, _ := e.statement("02.06.2026;10,00;" + e.invoice.PaymentReference + " " + e.uname)
	e.post("/payments/import", importForm(t, e.preview(csv)))
	camt, hash := e.camt("2026-06-02", "10.00", e.invoice.PaymentReference, "AT611904300234573201")
	e.post("/payments/import", importForm(t, e.preview(camt)))
	if got := e.payments(); len(got) != 1 {
		t.Fatalf("payments after both files: %+v", got)
	}
	batch := e.rowID(`SELECT batch_id FROM payment_import_rows WHERE transaction_hash=$1`, hash)
	if err := e.st.AnonymizeNeighbor(e.ctx, e.neighborID); err != nil {
		t.Fatal(err)
	}
	_, rows, err := e.st.GetPaymentImportBatch(e.ctx, batch)
	if err != nil || len(rows) != 1 {
		t.Fatalf("journal: %+v, %v", rows, err)
	}
	if left := rows[0].Reference + rows[0].PayerName + rows[0].PayerIBAN; left != "" {
		t.Errorf("the erasure leaves %q", left)
	}
}

// TestPaymentImportNamesPaidInvoicesIntegration: a credit without a reference is
// assigned by hand, and nothing said that the chosen invoice was paid already.
func TestPaymentImportNamesPaidInvoicesIntegration(t *testing.T) {
	e := newRecordedImport(t)
	raw, _ := e.statement("02.06.2026;1,23;ohne Angabe " + e.uname)
	option := func() string {
		_, rest, found := strings.Cut(e.preview(raw), fmt.Sprintf(`<option value="%d">`, e.invoice.ID))
		if !found {
			t.Fatal("the invoice is not offered")
		}
		text, _, _ := strings.Cut(rest, "</option>")
		return text
	}
	if got := option(); strings.Contains(got, "bezahlt") {
		t.Errorf("an open invoice is offered as %q", got)
	}
	e.markPaid("2026-06-05")
	if got := option(); !strings.HasSuffix(got, " · bezahlt") {
		t.Errorf("a paid invoice is offered as %q", got)
	}
}

// TestPaymentImportUnlinkIntegration: a credit that was linked to the wrong
// payment could only be corrected by a counter-entry, which took the money off
// the account of the recorded payment and left the credit imported for good.
func TestPaymentImportUnlinkIntegration(t *testing.T) {
	e := newRecordedImport(t)
	e.record(e.gross, "2026-06-03", "überweisung")
	recorded := e.payments()[0]
	raw, hashes := e.statement("02.06.2026;" + deDecimal(e.gross) + ";" + e.invoice.PaymentReference + " " + e.uname)
	form := importForm(t, e.preview(raw))
	form.Set("assign_"+hashes[0], linkTo(recorded))
	result := e.post("/payments/import", form)

	var rowID, batchID int64
	if err := e.pool.QueryRowContext(e.ctx, `SELECT id, batch_id FROM payment_import_rows WHERE transaction_hash=$1`, hashes[0]).Scan(&rowID, &batchID); err != nil {
		t.Fatal(err)
	}
	reverse, unlink := fmt.Sprintf("/payments/import/rows/%d/reverse", rowID), fmt.Sprintf("/payments/import/rows/%d/unlink", rowID)
	if strings.Contains(result, reverse) || !strings.Contains(result, unlink) {
		t.Error("the import does not offer to take the link back, but a counter-entry")
	}
	// A linked payment is locked, so its account has to lead to the import.
	account := e.get(neighborPaymentsURL(e.neighborID, e.yearID64))
	if !strings.Contains(account, fmt.Sprintf(`href="/payments/import/batches/%d"`, batchID)) {
		t.Error("the account does not lead to the import of the linked payment")
	}
	edit := fmt.Sprintf("/payments/%d/edit", recorded.ID)
	if strings.Contains(account, edit) || !strings.Contains(html.UnescapeString(e.get(edit)), "mit „Verknüpfung lösen“") {
		t.Error("changing a linked payment is offered, or refused without the way out")
	}
	if code, _ := e.status(http.MethodPost, reverse, url.Values{}); code != http.StatusNotFound {
		t.Errorf("a counter-entry for a linked credit is answered with %d", code)
	}
	if got := e.payments(); len(got) != 1 || got[0].ImportBatchID == nil {
		t.Fatalf("payments after a counter-entry for a linked credit = %+v", got)
	}

	if page := html.UnescapeString(e.post(unlink, url.Values{})); !strings.Contains(page, "Verknüpfung gelöst") {
		t.Error("the page does not say that the link is gone")
	}
	if got := e.payments(); len(got) != 1 || got[0].ImportBatchID != nil || !got[0].Amount.Equal(recorded.Amount) || got[0].Note != recorded.Note {
		t.Fatalf("payments after taking the link back = %+v, want the recorded one", got)
	}
	batch, rows, err := e.st.GetPaymentImportBatch(e.ctx, batchID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("batch: %+v, %v", rows, err)
	}
	if rows[0].Status != store.PaymentImportUnmatched || rows[0].PaymentID != 0 || rows[0].YearID != 0 || batch.BookedRows != 0 || batch.UnmatchedRows != 1 {
		t.Errorf("import after taking the link back = %+v %+v", batch, rows[0])
	}
	if exported, err := e.st.ListNeighborPaymentImportExport(e.ctx, e.yearID64, e.neighborID); err != nil || len(exported) != 0 {
		t.Errorf("the neighbor's data export still lists the credit: %+v, %v", exported, err)
	}
	if got := e.auditDetails("payment_import_unlink", "payment", recorded.ID); len(got) != 1 {
		t.Errorf("audit = %q", got)
	}
	if page := html.UnescapeString(e.post(unlink, url.Values{})); !strings.Contains(page, "bereits gelöst") {
		t.Error("a repeat is not answered with the reason")
	}

	// Both the credit and the payment are free again.
	form = importForm(t, e.preview(raw))
	form.Set("assign_"+hashes[0], fmt.Sprintf("extra-%d-%d-%d", e.neighborID, e.yearID64, e.invoice.ID))
	e.post("/payments/import", form)
	if got := e.payments(); len(got) != 2 {
		t.Fatalf("the credit was not booked after taking the link back: %+v", got)
	}
	if deleted, err := e.st.DeletePayment(e.ctx, recorded.ID); err != nil || !deleted {
		t.Errorf("the recorded payment cannot be deleted: %v, %v", deleted, err)
	}
}

// TestReversedCreditIsNotSharedIntegration: a credit was booked on the wrong
// account and booked back. That neighbor still got to read what another customer
// had written to the bank, on the public page, in the documents and the data export.
func TestReversedCreditIsNotSharedIntegration(t *testing.T) {
	e := newRecordedImport(t)
	raw := []byte("Datum;Betrag;Verwendungszweck;Name;IBAN\n" +
		"02.06.2026;12,34;Anzahlung Scheidung " + e.uname + ";Familie Maier;AT611904300234573201\n" +
		"03.06.2026;5,00;" + e.invoice.PaymentReference + " eigene " + e.uname + ";Eigener Zahler;AT021100000012345678\n")
	txns, err := bankimport.Parse(raw)
	if err != nil || len(txns) != 2 {
		t.Fatalf("statement: %+v, %v", txns, err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=ANY($1)`, bankimport.Hashes(txns))
	})
	form := importForm(t, e.preview(raw))
	form.Set(assignField+txns[0].Hash, itoa64(e.invoice.ID))
	e.post("/payments/import", form)
	if got := e.payments(); len(got) != 2 {
		t.Fatalf("payments = %+v, want both credits", got)
	}
	e.post(fmt.Sprintf("/payments/import/rows/%d/reverse",
		e.rowID(`SELECT id FROM payment_import_rows WHERE transaction_hash=$1 AND status='booked'`, txns[0].Hash)), url.Values{})

	_, _, public := newPortalClient(t, e.itEnv).do(http.MethodGet,
		fmt.Sprintf("/s/nachbar/%s/jahr/%d", e.createPortalLink(e.neighborID), e.yearID64), nil)
	for name, page := range map[string]string{
		"public page": public,
		"Beleg":       e.get(fmt.Sprintf("/neighbors/%d/beleg?year=%d", e.neighborID, e.yearID64)),
		"statement":   e.get(fmt.Sprintf("/neighbors/%d/overview", e.neighborID)), // printed as "Kontoauszug"
		"data export": e.get(fmt.Sprintf("/neighbors/%d/dsgvo-export.json", e.neighborID)),
	} {
		page = html.UnescapeString(page)
		for _, foreign := range []string{"Scheidung", "Familie Maier", "AT611904300234573201"} {
			if strings.Contains(page, foreign) {
				t.Errorf("%s: shows %q of another customer", name, foreign)
			}
		}
		if !strings.Contains(page, "eigene "+e.uname) || !strings.Contains(page, "Korrektur") {
			t.Errorf("%s: lacks the neighbor's own credit or the correction", name)
		}
	}
	// The operator still sees which credit it was.
	account := html.UnescapeString(e.get(neighborPaymentsURL(e.neighborID, e.yearID64)))
	if !strings.Contains(account, "Anzahlung Scheidung") {
		t.Error("the account page no longer names the credit that was booked back")
	}
}

// TestRefusedCreditIsNotExportedIntegration: a credit that was only assigned by
// hand and then refused may be anybody's.
func TestRefusedCreditIsNotExportedIntegration(t *testing.T) {
	e := newRecordedImport(t)
	row := func(no int, method, text string) store.PaymentImportRowInput {
		return store.PaymentImportRowInput{RowNo: no, TransactionHash: text + e.uname, Amount: decimal.NewFromInt(10), Status: store.PaymentImportPending,
			Reference: text, PayerName: "payer " + text, PayerIBAN: "iban " + text, MatchMethod: method, YearID: e.yearID64, NeighborID: e.neighborID}
	}
	_, ids, err := e.st.CreatePaymentImportBatch(e.ctx, 0, strings.Repeat("c", 64),
		[]store.PaymentImportRowInput{row(1, "manuell", "by hand"), row(2, "Referenz", "by number"), row(3, "IBAN", "by account"), row(4, "Referenz", "uploaded again")})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := e.st.MarkPaymentImportRowSkipped(e.ctx, id, "Jahr abgeschlossen"); err != nil {
			t.Fatal(err)
		}
	}
	// Until December 2026 the journal kept the texts of a credit that was uploaded
	// again. Whether the first one was booked back is not known there.
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE payment_import_rows SET status=$2 WHERE id=$1`, ids[3], store.PaymentImportDuplicate); err != nil {
		t.Fatal(err)
	}
	rows, err := e.st.ListNeighborPaymentImportExport(e.ctx, e.yearID64, e.neighborID)
	if err != nil || len(rows) != 4 {
		t.Fatalf("exported rows: %+v, %v", rows, err)
	}
	for _, r := range []store.NeighborPaymentImportExport{rows[0], rows[3]} {
		if r.Reference+r.PayerName+r.PayerIBAN != "" || r.Reason == "" {
			t.Errorf("a credit that may be anybody's is exported as %+v", r)
		}
	}
	for _, r := range rows[1:3] {
		if r.Reference == "" || r.PayerName == "" || r.PayerIBAN == "" {
			t.Errorf("the neighbor's own credit is exported as %+v", r)
		}
	}
}

// TestPaymentImportSeesLaterRecordIntegration: a payment recorded while the
// preview was open counts too. The operator has not seen the two side by side.
func TestPaymentImportSeesLaterRecordIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		choice     func(e *recordedImport) string
		reason     string
	}{
		{"reference", "", nil, "1 nicht verbucht, weil evtl. bereits erfasst"},
		{"manual", "ohne Angabe", func(e *recordedImport) string { return itoa64(e.invoice.ID) }, "Zahlung inzwischen von Hand erfasst oder geändert"},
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
			if !strings.Contains(result, tc.reason) {
				t.Errorf("the result does not give the reason %q", tc.reason)
			}
		})
	}
}

// TestPaymentImportFailedLinkIntegration: the operator links a credit to the
// recorded payment, which makes the first credit of the statement new money. If
// another import takes the linked one at that moment, the payment is left and may
// be the first credit after all, or the credit of a payment that then is.
func TestPaymentImportFailedLinkIntegration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(e *recordedImport, iban string) string // with those behind it
		also  int64                                       // recorded as well
	}{
		{"on the same account", func(e *recordedImport, _ string) string { return "12,00;" + e.invoice.PaymentReference + ";" }, 0},
		{"on another account", func(_ *recordedImport, iban string) string { return "10,00;Danke;" + iban }, 0},
		{"by way of another payment", func(e *recordedImport, iban string) string {
			return "12,00;Danke;" + iban + "\n02.06.2026;12,00;" + e.invoice.PaymentReference + ";"
		}, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			payer, iban := e.payer()
			if tc.also != 0 {
				e.record(decimal.NewFromInt(tc.also), "2026-06-04", "überweisung")
			}
			e.record(decimal.NewFromInt(10), "2026-06-03", "überweisung")
			payment := e.payments()[0] // the older one
			raw := []byte("Datum;Betrag;Verwendungszweck;IBAN\n02.06.2026;" + tc.first(e, iban) +
				"\n02.06.2026;10,00;" + e.invoice.PaymentReference + " " + e.uname + ";\n")
			txns, err := bankimport.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			linked := txns[len(txns)-1].Hash
			t.Cleanup(func() {
				_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=ANY($1)`, bankimport.Hashes(txns))
			})
			form := importForm(t, e.preview(raw))
			if form.Get(assignField+txns[0].Hash) == leftChoice {
				t.Fatal("the preview does not assign the first credit")
			}
			form.Set(assignField+linked, linkTo(payment))

			tx, err := e.pool.BeginTx(e.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			var pid int
			if err := tx.QueryRowContext(e.ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock($1)`, e.yearID64).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			result := make(chan string, 1)
			go func() {
				_, body := e.status(http.MethodPost, "/payments/import", form)
				result <- html.UnescapeString(body)
			}()
			e.waitForBlocked(pid)
			if _, err := tx.ExecContext(e.ctx, `INSERT INTO payment_imports (hash) VALUES ($1)`, linked); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if body := <-result; !strings.Contains(body, "Zahlung inzwischen von Hand erfasst oder geändert") {
				t.Error("the result does not say why the first credit is left open")
			}
			if got := e.paymentsWith(payer); slices.ContainsFunc(got, func(p models.Payment) bool { return p.ImportBatchID != nil }) {
				t.Errorf("payments after the failed link: %+v", got)
			}
		})
	}
}

// TestPaymentImportLinksWhatItShowedIntegration: somebody corrects the day of the
// chosen payment while the preview is open. It may be another transfer now, so the
// credit is not linked to it.
func TestPaymentImportLinksWhatItShowedIntegration(t *testing.T) {
	e := newRecordedImport(t)
	e.record(decimal.NewFromInt(10), "2026-06-03", "überweisung")
	raw, hashes := e.statement("02.06.2026;10,00;" + e.invoice.PaymentReference)
	form := importForm(t, e.preview(raw))
	payment := e.payments()[0]
	form.Set(assignField+hashes[0], linkTo(payment))
	if ok, err := e.st.UpdatePayment(e.ctx, payment.ID, payment.Amount, time.Date(2026, 6, 20, 0, 0, 0, 0, time.UTC), "", "überweisung"); err != nil || !ok {
		t.Fatalf("change the payment: %v, %v", ok, err)
	}
	if result := html.UnescapeString(e.post("/payments/import", form)); !strings.Contains(result, msgAssignmentChanged) {
		t.Errorf("the result does not say %q", msgAssignmentChanged)
	}
	if got := e.payments(); len(got) != 1 || got[0].Linked {
		t.Errorf("payments: %+v, want the recorded one, not linked", got)
	}
}

// TestPaymentImportLinkedTwiceIntegration: the operator chose the same payment for
// two credits. The first one is linked and the second one reported. The payment is
// accounted for, so the rest of the statement is booked.
func TestPaymentImportLinkedTwiceIntegration(t *testing.T) {
	e := newRecordedImport(t)
	e.record(decimal.NewFromInt(10), "2026-06-10", "überweisung")
	payment := linkTo(e.payments()[0])
	text := ";" + e.invoice.PaymentReference
	raw, hashes := e.statement("01.06.2026;10,00"+text, "05.06.2026;10,00"+text, "06.06.2026;3,00"+text)
	form := importForm(t, e.preview(raw))
	form.Set(assignField+hashes[0], payment)
	form.Set(assignField+hashes[1], payment)
	result := html.UnescapeString(e.post("/payments/import", form))
	if want := "1 Zahlung(en) importiert und zugeordnet. 1 mit einer erfassten Zahlung verknüpft. 1 übersprungen: 10,00 € (Erfasste Zahlung inzwischen geändert oder schon verknüpft)."; !strings.Contains(result, want) {
		t.Errorf("the result does not say %q", want)
	}
	if got := e.payments(); len(got) != 2 {
		t.Errorf("%d payments, want the recorded one and the third credit", len(got))
	}
}

// TestPaymentImportOneAtATimeIntegration: what one import books or links while
// another one is at work would change what the credits of that one are assigned by.
func TestPaymentImportOneAtATimeIntegration(t *testing.T) {
	e := newRecordedImport(t)
	forms := make([]url.Values, 2)
	for i := range forms {
		raw, _ := e.statement(fmt.Sprintf("02.06.2026;%d,00;%s", 10+i, e.invoice.PaymentReference))
		forms[i] = importForm(t, e.preview(raw))
	}
	tx, err := e.pool.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var pid int
	if err := tx.QueryRowContext(e.ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock($1)`, e.yearID64).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	first := make(chan string, 1)
	go func() {
		_, body := e.status(http.MethodPost, "/payments/import", forms[0])
		first <- html.UnescapeString(body)
	}()
	e.waitForBlocked(pid)
	if _, body := e.status(http.MethodPost, "/payments/import", forms[1]); !strings.Contains(html.UnescapeString(body), msgImportRunning) {
		t.Error("the second import does not say that another one is at work")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	const booked = "1 Zahlung(en) importiert und zugeordnet."
	if body := <-first; !strings.Contains(body, booked) {
		t.Error("the first import is not booked")
	}
	if got := e.payments(); len(got) != 1 {
		t.Errorf("%d payments while the second import was refused, want 1", len(got))
	}
	if body := html.UnescapeString(e.post("/payments/import", forms[1])); !strings.Contains(body, booked) {
		t.Error("the second import is not booked after the first one")
	}
}

// TestPaymentImportEndsWithItsLockIntegration: without its lock an import must not
// book anything more, because another one may be at work by then.
func TestPaymentImportEndsWithItsLockIntegration(t *testing.T) {
	e := newRecordedImport(t)
	raw, _ := e.statement("02.06.2026;10,00;" + e.invoice.PaymentReference)
	form := importForm(t, e.preview(raw))
	tx, err := e.pool.BeginTx(e.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var pid int
	if err := tx.QueryRowContext(e.ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock($1)`, e.yearID64).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	status := make(chan int, 1)
	go func() {
		code, _ := e.status(http.MethodPost, "/payments/import", form)
		status <- code
	}()
	e.waitForBlocked(pid)
	const lock = 472019261225 // of the import
	if n := e.rowID(`SELECT count(pg_terminate_backend(l.pid)) FROM pg_locks l JOIN pg_database d ON d.oid=l.database
		WHERE d.datname=current_database() AND l.locktype='advisory' AND (l.classid::bigint<<32)+l.objid::bigint=$1 AND l.granted`, lock); n != 1 {
		t.Fatalf("%d sessions have the lock of the import, want 1", n)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if code := <-status; code != http.StatusInternalServerError {
		t.Errorf("the import without its lock ends with %d", code)
	}
	if got := e.payments(); len(got) != 0 {
		t.Errorf("%d payments booked without the lock", len(got))
	}
	if body := html.UnescapeString(e.post("/payments/import", form)); !strings.Contains(body, "1 Zahlung(en) importiert und zugeordnet.") {
		t.Error("the statement cannot be imported afterwards")
	}
}

// waitForBlocked returns when a statement waits for the transaction of that
// database session.
func (e *itEnv) waitForBlocked(pid int) {
	e.t.Helper()
	for range 1000 {
		if e.rowID(`SELECT count(*) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, pid) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.t.Fatal("nothing waits for the transaction")
}

// TestPaymentImportSeesLaterChangeIntegration: a credit is assigned by hand next to
// the payments that the preview was based on. One that only counts since then,
// because it was restored, changed or unlinked, stops it. One that the preview
// showed does not, nor does one that is gone.
func TestPaymentImportSeesLaterChangeIntegration(t *testing.T) {
	ten := decimal.NewFromInt(10)
	change := func(amount decimal.Decimal, day int) func(*recordedImport, int64) {
		return func(e *recordedImport, id int64) {
			if ok, err := e.st.UpdatePayment(e.ctx, id, amount, time.Date(2026, 6, day, 0, 0, 0, 0, time.UTC), "", "überweisung"); err != nil || !ok {
				e.t.Fatalf("change: %v, %v", ok, err)
			}
		}
	}
	remove := func(e *recordedImport, id int64) {
		if ok, err := e.st.DeletePayment(e.ctx, id); err != nil || !ok {
			e.t.Fatalf("delete: %v, %v", ok, err)
		}
	}
	forOther := func(amount int64, erased bool) func(*recordedImport, int64) {
		return func(e *recordedImport, _ int64) {
			other := e.secondNeighbor("Other")
			if err := e.st.AddPayment(e.ctx, e.yearID64, other, decimal.NewFromInt(amount), time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC), "", "überweisung"); err != nil {
				e.t.Fatal(err)
			}
			if erased {
				if err := e.st.AnonymizeNeighbor(e.ctx, other); err != nil {
					e.t.Fatal(err)
				}
			}
		}
	}
	for _, tc := range []struct {
		name              string
		method            string
		before, meanwhile func(e *recordedImport, id int64)
		booked            bool
	}{
		{"nothing", "überweisung", nil, nil, true},
		{"recorded during the upload", "überweisung", nil, func(e *recordedImport, _ int64) {
			if _, err := e.pool.ExecContext(e.ctx, `UPDATE import_uploads SET created_at=created_at - interval '1 minute' WHERE kind='payment'`); err != nil {
				e.t.Fatal(err)
			}
		}, true},
		{"deleted", "überweisung", nil, remove, true},
		{"restored", "überweisung", remove, func(e *recordedImport, id int64) {
			if ok, err := e.st.RestorePayment(e.ctx, id); err != nil || !ok {
				e.t.Fatalf("restore: %v, %v", ok, err)
			}
		}, false},
		{"other amount", "überweisung", nil, change(ten.Add(ten), 3), false},
		{"other day", "überweisung", nil, change(ten, 2), false},
		{"no longer cash", "bar", nil, change(ten, 3), false},
		{"recorded for another neighbor", "überweisung", nil, forOther(30, false), false},
		{"known for another neighbor", "überweisung", forOther(30, false), nil, true},
		{"another amount for another neighbor", "überweisung", nil, forOther(40, false), true},
		{"recorded for a neighbor who is erased", "überweisung", forOther(30, true), nil, true},
		{"unlinked", "überweisung", func(e *recordedImport, id int64) {
			raw, hashes := e.statement("01.06.2026;10,00;ohne Angabe A " + e.uname)
			page, choice := e.preview(raw), linkTo(e.payments()[0])
			if !strings.Contains(page, `<option value="`+choice+`">`) {
				e.t.Error("the open credit cannot be linked to the payment")
			}
			form := importForm(e.t, page)
			form.Set("assign_"+hashes[0], choice)
			e.post("/payments/import", form)
		}, func(e *recordedImport, id int64) {
			if _, err := e.st.UnlinkImportedPayment(e.ctx, e.rowID(`SELECT id FROM payment_import_rows WHERE payment_id=$1`, id)); err != nil {
				e.t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecordedImport(t)
			e.record(ten, "2026-06-03", tc.method)
			id := e.payments()[0].ID
			if tc.before != nil {
				tc.before(e, id)
			}
			raw, hashes := e.statement("02.06.2026;30,00;ohne Angabe B " + e.uname)
			form := importForm(t, e.preview(raw))
			form.Set("assign_"+hashes[0], itoa64(e.invoice.ID))
			if tc.meanwhile != nil {
				tc.meanwhile(e, id)
			}
			result := html.UnescapeString(e.post("/payments/import", form))
			booked := slices.ContainsFunc(e.payments(), func(p models.Payment) bool { return p.Amount.Equal(decimal.NewFromInt(30)) })
			if booked != tc.booked {
				t.Errorf("booked: %v, want %v", booked, tc.booked)
			}
			if refused := strings.Contains(result, "Zahlung inzwischen von Hand erfasst oder geändert"); refused == tc.booked {
				t.Errorf("the result gives the reason: %v", refused)
			}
		})
	}
}
