package pdf

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/testutil/pdftext"
)

const payCodeText = "BCD\n002\n1\nSCT\n\nTestbetrieb\nAT611904300234573201\nEUR177.20\n\n\n2026-002"

// TestInvoicePaymentCode moves the payment block over the end of the page: the
// code always says its text, keeps the blank margin a scanner needs, and costs
// no extra page. The bank details name the same reference as the code.
func TestInvoicePaymentCode(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*models.Invoice){
		"plain": func(*models.Invoice) {},
		"skonto": func(iv *models.Invoice) {
			iv.Content.SkontoPct, iv.Content.SkontoUntil = decimal.NewFromInt(2), iv.IssuedOn
		},
		"no reference": func(iv *models.Invoice) { iv.PaymentReference = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pages := map[int]bool{}
			for rows := 12; rows <= 30; rows++ {
				iv := paymentTestInvoice()
				change(iv)
				iv.Content.Lines = slices.Repeat(iv.Content.Lines[:1], rows)
				status := InvoicePaymentStatus{AsOf: iv.IssuedOn, Remaining: decimal.RequireFromString("177.20")}
				before := invoiceRuns(t, iv, status)
				status.PaymentCode = payCodeText
				page, last := checkPayCode(t, iv, status)
				pages[page] = true
				if was := before[len(before)-1].Page; last != was {
					t.Errorf("%d rows: %d pages with the code, %d without", rows, last, was)
				}
				if !slices.ContainsFunc(before, func(r pdftext.Run) bool { return r.Text == "Verwendungszweck: 2026-002" }) {
					t.Errorf("%d rows: the bank details do not name the reference", rows)
				}
			}
			if !pages[1] || !pages[2] {
				t.Fatalf("the code only appeared on pages %v, the test must cross the page break", pages)
			}
		})
	}
}

// checkPayCode renders the invoice and checks its code: text, size, hint, and a
// margin of four modules to everything else. It returns the page of the code and
// the last page.
func checkPayCode(t *testing.T, iv *models.Invoice, status InvoicePaymentStatus) (page, last int) {
	t.Helper()
	data, err := RenderInvoiceWithPaymentStatus(iv, status)
	if err != nil {
		t.Fatal(err)
	}
	code, err := pdftext.FindCode(data)
	if err != nil || code == nil || !code.Says(status.PaymentCode) {
		t.Fatalf("%v, error %v; want %q", code, err, status.PaymentCode)
	}
	side := code.Right - code.Left
	for _, off := range []float64{side - payCodeSize, code.Top - code.Bottom - payCodeSize, code.Right - pageW + marginR} {
		if math.Abs(off) > 0.02 {
			t.Fatalf("%v; want %v points at the right margin", code, payCodeSize)
		}
	}
	margin := 4 * side / float64(code.Size)
	if code.Bottom-margin < 841.89-footerTop {
		t.Fatalf("the margin reaches the footer: %v", code)
	}
	doc, err := newDoc()
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.SetFont(fontRegular, "", 9.5); err != nil {
		t.Fatal(err)
	}
	hints := 0
	for _, r := range invoiceRuns(t, iv, status) {
		last = max(last, r.Page)
		if r.Page != code.Page {
			continue
		}
		if r.Text == "Oder den QR-Code mit der Banking-App scannen." {
			hints++
		}
		width, err := doc.MeasureTextWidth(r.Text)
		if err != nil {
			t.Fatal(err)
		}
		// Letters reach up to 10 points above their baseline and 3 below it.
		if r.Y-3 < code.Top+margin && r.Y+10 > code.Bottom-margin && r.X+width > code.Left-margin {
			t.Fatalf("text %+v is too close to the %v", r, code)
		}
	}
	if hints != 1 {
		t.Fatalf("%d hints next to the code, want 1", hints)
	}
	return code.Page, last
}

// TestInvoicePaymentCodeLongest prints the longest text the EPC allows.
func TestInvoicePaymentCodeLongest(t *testing.T) {
	t.Parallel()
	text := payCodeText + strings.Repeat("ä", (331-len(payCodeText))/2)
	iv := paymentTestInvoice()
	checkPayCode(t, iv, InvoicePaymentStatus{AsOf: iv.IssuedOn, Remaining: iv.Content.Gross, PaymentCode: text})
}

// TestInvoiceWithoutPaymentCode: neither the archive copy nor a customer copy
// without a code shows one or speaks of one.
func TestInvoiceWithoutPaymentCode(t *testing.T) {
	t.Parallel()
	iv := paymentTestInvoice()
	archive, err := RenderInvoice(iv)
	if err != nil {
		t.Fatal(err)
	}
	customer, err := RenderInvoiceWithPaymentStatus(iv, InvoicePaymentStatus{AsOf: iv.IssuedOn, Remaining: iv.Content.Gross})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"archive": archive, "customer": customer} {
		if code, err := pdftext.FindCode(data); err != nil || code != nil {
			t.Errorf("%s: %v, error %v; want no code", name, code, err)
		}
		if text, err := pdftext.Text(data); err != nil || strings.Contains(text, "QR-Code") {
			t.Errorf("%s: mentions a code, or error %v", name, err)
		}
	}
}
