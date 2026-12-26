package pdf

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/testutil/pdftext"
)

const payCodeText = "BCD\n002\n1\nSCT\n\nTestbetrieb\nAT611904300234573201\nEUR177.20\n\n\n2026-002"

// TestInvoicePaymentCode moves the payment block over the end of the page: the
// code always says its text and keeps the blank margin a scanner needs, and it
// costs no extra page, nor does the due date. The bank details name the same
// reference as the code.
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
				iv.Content.TaxNote = strings.Repeat("Absatz\n", rows%7) // for steps smaller than a row
				status := InvoicePaymentStatus{AsOf: iv.IssuedOn, Remaining: decimal.RequireFromString("177.20")}
				before := invoiceRuns(t, iv, status)
				status.PaymentCode, status.DueOn = payCodeText, iv.IssuedOn.AddDate(0, 0, 14)
				data, err := RenderInvoiceWithPaymentStatus(iv, status)
				if err != nil {
					t.Fatal(err)
				}
				page, last := checkPayCode(t, data, payCodeText)
				pages[page] = true
				if was := before[len(before)-1].Page; last != was {
					t.Errorf("%d rows: %d pages with code and due date, %d without", rows, last, was)
				}
				if text, err := pdftext.Text(data); err != nil || strings.Count(text, "Fällig am 27.10.2026\n") != 1 {
					t.Errorf("%d rows: the payment block does not name the due date once, or error %v", rows, err)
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

// checkPayCode checks the code of a rendered document: text, size, hint, and a
// margin of four modules to everything else, and that no text reaches the
// footer. It returns the page of the code and
// the last page.
func checkPayCode(t *testing.T, data []byte, want string) (page, last int) {
	t.Helper()
	code, err := pdftext.FindCode(data)
	if err != nil || code == nil || !code.Says(want) {
		t.Fatalf("%v, error %v; want %q", code, err, want)
	}
	runs, err := pdftext.Extract(data)
	if err != nil {
		t.Fatal(err)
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
	for _, r := range runs {
		last = max(last, r.Page)
		if r.Y < 841.89-790 && !strings.HasPrefix(r.Text, "Testbetrieb  ") {
			t.Fatalf("text %+v reaches the footer", r)
		}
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
	data, err := RenderInvoiceWithPaymentStatus(iv, InvoicePaymentStatus{AsOf: iv.IssuedOn, Remaining: iv.Content.Gross, PaymentCode: text})
	if err != nil {
		t.Fatal(err)
	}
	checkPayCode(t, data, text)
}

// TestReminderPaymentCode moves the payment block of a reminder over the end of
// the page, with every combination of the lines above it.
func TestReminderPaymentCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		paid, grace bool
	}{{"plain", false, false}, {"partly paid", true, false}, {"deadline", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pages := map[int]bool{}
			for lines := 1; lines <= 45; lines++ {
				m := reminderWithCode()
				m.Intro = strings.Repeat("Mahntext.\n", lines)
				if tc.paid {
					m.Settled = decimal.NewFromInt(100)
				}
				if tc.grace {
					m.GraceUntil = m.Today.AddDate(0, 0, 14)
				}
				data, err := RenderMahnung(m)
				if err != nil {
					t.Fatal(err)
				}
				page, last := checkPayCode(t, data, payCodeText)
				pages[page] = true
				if last != page {
					t.Fatalf("%d lines: code on page %d of %d, want it at the end", lines, page, last)
				}
				runs, err := pdftext.Extract(data)
				if err != nil {
					t.Fatal(err)
				}
				block := map[string]int{}
				for _, r := range runs {
					block[r.Text] = r.Page
				}
				for _, want := range []string{"Offener Betrag", "Zahlung", "IBAN AT611904300234573201", "Verwendungszweck: 2026-002", "Betrag: 177,20 €"} {
					if block[want] != page {
						t.Fatalf("%d lines: %q on page %d, the code on page %d", lines, want, block[want], page)
					}
				}
			}
			if !pages[1] || !pages[2] {
				t.Fatalf("the code only appeared on pages %v, the test must cross the page break", pages)
			}
		})
	}
}

func reminderWithCode() MahnungData {
	return MahnungData{
		IssuerName: "Testbetrieb", IssuerAddress: "Testweg 1\nTestort", IssuerIBAN: "AT611904300234573201",
		RecipientName: "Testnachbar", RecipientAddr: "Testweg 2", Title: "1. Mahnung", Intro: "Mahntext.",
		InvoiceNo: "2026-002", Open: decimal.RequireFromString("177.20"),
		Today:            time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC),
		PaymentReference: "2026-002", PaymentCode: payCodeText,
	}
}

// TestReminderWithoutPaymentCode: without an account there is nothing to scan,
// and a code that cannot be printed is an error, not a letter without one.
func TestReminderWithoutPaymentCode(t *testing.T) {
	t.Parallel()
	m := reminderWithCode()
	m.IssuerIBAN = " "
	if _, err := RenderMahnung(m); err == nil {
		t.Error("a code without an account was printed")
	}
	m.PaymentCode = ""
	data, err := RenderMahnung(m)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := pdftext.FindCode(data); err != nil || code != nil {
		t.Errorf("%v, error %v; want no code", code, err)
	}
	if text, err := pdftext.Text(data); err != nil || strings.Contains(text, "QR-Code") || strings.Contains(text, "Verwendungszweck") {
		t.Errorf("asks for a transfer without an account, or error %v:\n%s", err, text)
	}
	m = reminderWithCode()
	m.PaymentCode = strings.Repeat("ä", 3000)
	if _, err := RenderMahnung(m); err == nil {
		t.Error("a code that is too long was accepted")
	}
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
		if text, err := pdftext.Text(data); err != nil || strings.Contains(text, "QR-Code") || strings.Contains(text, "Fällig") {
			t.Errorf("%s: mentions a code or a due date that is not set, or error %v", name, err)
		}
	}
}
