//go:build integration

package server

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/testutil/pdftext"
	"github.com/d0linger/treckrr/internal/web"
)

// TestPaymentDetailsAgreeIntegration: the invoice and its reminder, each as page,
// PDF, code and mail, ask for the same open amount with the same reference, and
// every copy of the invoice names the same due date.
func TestPaymentDetailsAgreeIntegration(t *testing.T) {
	e := newItEnv(t)
	company, err := e.st.GetCompany(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	company.IBAN, company.PaymentTermDays = "AT611904300234573201", 14
	if err := e.st.UpdateCompany(e.ctx, company); err != nil {
		t.Fatal(err)
	}
	invoice := issuePaymentDeliveryInvoice(t, e, "100", "1")
	// A reference that is not the number shows which of the two a document uses.
	const reference = "RF18539007547034"
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE invoices SET payment_reference=$1 WHERE id=$2`, reference, invoice.ID); err != nil {
		t.Fatal(err)
	}
	path := func(document string) string {
		return fmt.Sprintf("/neighbors/%d/%s?year=%d&invoice_id=%d&stufe=1", e.neighborID, document, e.yearID64, invoice.ID)
	}
	match := regexp.MustCompile(`/s/portal/([a-f0-9]+)`).FindStringSubmatch(e.post(path("beleg/share"), url.Values{"days": {"30"}}))
	if len(match) != 2 {
		t.Fatal("fresh invoice share was not displayed")
	}
	share := "/s/portal/" + match[1]
	queued := func(kind string) (body string, attachment []byte) {
		t.Helper()
		if err := e.pool.QueryRowContext(e.ctx, `SELECT body, att_data FROM mail_outbox
			WHERE neighbor_id=$1 AND kind=$2 ORDER BY id DESC LIMIT 1`, e.neighborID, kind).Scan(&body, &attachment); err != nil {
			t.Fatal(err)
		}
		return body, attachment
	}
	check := func(t *testing.T, open, due string) {
		t.Helper()
		amount := decimal.RequireFromString(open)
		settled := web.Money(invoice.Content.Gross.Sub(amount))
		code := epcPayload(invoice.Content.Issuer.Name, company.IBAN, amount, reference)
		png, err := qrPNG(code)
		if err != nil {
			t.Fatal(err)
		}
		for _, image := range []string{path("invoice/epc-qr.png"), path("mahnung/epc-qr.png"), share + "/epc-qr.png"} {
			if got := getBytes(t, e, image); !bytes.Equal(got, png) {
				t.Errorf("GET %s: not the code of the open amount", image)
			}
		}
		for _, page := range []string{path("beleg"), share} {
			if html := e.get(page); !strings.Contains(html, "Fällig am "+due) || !strings.Contains(html, "Referenz: "+reference) {
				t.Errorf("GET %s: due date or reference is missing", page)
			}
		}
		if html := e.get(path("mahnung")); !strings.Contains(html, "fällig war "+due) || !strings.Contains(html, "Referenz <strong>"+reference+"<") ||
			!strings.Contains(html, "bereits bezahlt / verrechnet "+settled) {
			t.Error("reminder page: due date, reference or settled amount is missing")
		}
		e.post(path("beleg/email"), url.Values{})
		e.post(path("mahnung/email"), url.Values{})
		invoiceBody, invoiceMail := queued("beleg")
		if !strings.Contains(invoiceBody, "\nFällig am: "+due+"\n") {
			t.Errorf("invoice mail does not name the due date %s:\n%s", due, invoiceBody)
		}
		_, reminderMail := queued("mahnung")
		for name, document := range map[string]struct {
			data []byte
			due  string
		}{
			"invoice": {getBytes(t, e, path("beleg.pdf")), "Fällig am " + due}, "shared invoice": {getBytes(t, e, share+"/invoice.pdf"), "Fällig am " + due},
			"invoice mail": {invoiceMail, "Fällig am " + due}, "reminder": {getBytes(t, e, path("mahnung.pdf")), "fällig war der " + due},
			"reminder mail": {reminderMail, "fällig war der " + due},
		} {
			if printed, err := pdftext.FindCode(document.data); err != nil || printed == nil || !printed.Says(code) {
				t.Errorf("%s: %v, error %v; want the code of the page", name, printed, err)
			}
			text, err := pdftext.Text(document.data)
			if err != nil || !strings.Contains(text, document.due) || !strings.Contains(text, "Verwendungszweck: "+reference+"\n") ||
				!strings.Contains(text, "Bereits bezahlt / verrechnet\n"+settled+"\n") {
				t.Errorf("%s: due date, reference or settled amount is missing, or error %v:\n%s", name, err, text)
			}
		}
	}
	frozen := invoice.IssuedOn.AddDate(0, 0, 14).Format("02.01.2006")
	check(t, "177.20", frozen)

	// A credit note and a service of the neighbor reduce the invoice like a payment.
	e.post(fmt.Sprintf("/neighbors/%d/invoice/gutschrift", e.neighborID), url.Values{
		"year_id": {itoa64(e.yearID64)}, "invoice_id": {itoa64(invoice.ID)}, "amount": {"10"}, "note": {"synthetic"},
	})
	check(t, "167.20", frozen)
	if _, err := e.st.AddNeighborLedger(e.ctx, e.yearID64, e.neighborID, decimal.NewFromInt(-21), "synthetic service", time.Now()); err != nil {
		t.Fatal(err)
	}
	check(t, "147.20", frozen)

	// Later settings do not move a frozen due date.
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE company SET payment_term_days=90`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE neighbors SET payment_term_days=30 WHERE id=$1`, e.neighborID); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddPayment(e.ctx, e.yearID64, e.neighborID, decimal.NewFromInt(50), time.Now(), "synthetic", "bank"); err != nil {
		t.Fatal(err)
	}
	check(t, "97.20", frozen)

	// Old invoices have no term of their own: all documents use the neighbor's.
	// The payment makes the waiting mails outdated, so they are replaced.
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE invoices SET payment_term_days=NULL WHERE id=$1`, invoice.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddPayment(e.ctx, e.yearID64, e.neighborID, decimal.NewFromInt(7), time.Now(), "synthetic", "bank"); err != nil {
		t.Fatal(err)
	}
	check(t, "90.20", invoice.IssuedOn.AddDate(0, 0, 30).Format("02.01.2006"))

	// Nothing is due once the invoice is paid.
	if err := e.st.AddPayment(e.ctx, e.yearID64, e.neighborID, decimal.RequireFromString("90.20"), time.Now(), "synthetic", "bank"); err != nil {
		t.Fatal(err)
	}
	e.post(path("beleg/email"), url.Values{})
	body, attachment := queued("beleg")
	text, err := pdftext.Text(attachment)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"page": e.get(path("beleg")), "shared page": e.get(share), "mail": body, "PDF": text} {
		if strings.Contains(content, "Fällig am") {
			t.Errorf("%s of a paid invoice still names a due date", name)
		}
	}
}

func getBytes(t *testing.T, e *itEnv, path string) []byte {
	t.Helper()
	response, err := e.client.Get(e.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, error %v", path, response.StatusCode, err)
	}
	return data
}
