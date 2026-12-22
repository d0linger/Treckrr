package pdf

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/testutil/pdftext"
)

func invoiceRuns(t *testing.T, iv *models.Invoice) []pdftext.Run {
	t.Helper()
	data, err := RenderInvoice(iv)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := pdftext.Extract(data)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// TestInvoiceHeadingAndPaymentByKind: a reversal or credit note must not look
// like an invoice, nor ask for a transfer of its negative amount.
func TestInvoiceHeadingAndPaymentByKind(t *testing.T) {
	for kind, heading := range map[string]string{
		"invoice": "RECHNUNG", "anzahlung": "ABSCHLAG", "storno": "STORNO", "gutschrift": "GUTSCHRIFT",
	} {
		iv := paymentTestInvoice()
		iv.Kind = kind
		iv.Content.SkontoPct, iv.Content.SkontoUntil = decimal.NewFromInt(2), iv.IssuedOn
		text := ""
		for _, r := range invoiceRuns(t, iv) {
			text += r.Text + "\n"
		}
		if !strings.Contains(text, heading+"\n") || (kind != "invoice" && strings.Contains(text, "RECHNUNG")) {
			t.Errorf("%s: heading %q missing or wrong", kind, heading)
		}
		pays := kind == "invoice" || kind == "anzahlung"
		for _, part := range []string{"Zahlung\n", "Betrag: ", "Verwendungszweck: ", "% Skonto"} {
			if strings.Contains(text, part) != pays {
				t.Errorf("%s: payment text %q shown = %v, want %v", kind, part, !pays, pays)
			}
		}
	}
}

// TestInvoiceLongTextsStayInTheirArea checks measured positions: a label ends
// before its quantity, rows do not overlap, and nothing reaches the footer.
func TestInvoiceLongTextsStayInTheirArea(t *testing.T) {
	doc, err := newDoc()
	if err != nil {
		t.Fatal(err)
	}
	width := func(size float64, s string) float64 {
		t.Helper()
		if err := doc.SetFont(fontRegular, "", size); err != nil {
			t.Fatal(err)
		}
		w, err := doc.MeasureTextWidth(s)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	for rows := 1; rows <= 45; rows++ {
		iv := paymentTestInvoice()
		line := iv.Content.Lines[0]
		line.Label = strings.Repeat("Großflächenmähwerk ", 9) + strings.Repeat("Q", 90)
		line.Unit, line.Quantity = "Großballen", decimal.RequireFromString("1234.5678")
		iv.Content.Lines = nil
		for range rows {
			iv.Content.Lines = append(iv.Content.Lines, line)
		}
		iv.Content.TaxNote = strings.Repeat("Steuerhinweis mit vielen Wörtern ", 40) + "\n\nLetzter Absatz"
		letters, notes := 0, 0
		previous := map[int]float64{}
		for _, r := range invoiceRuns(t, iv) {
			isLabel := strings.Contains(r.Text, "mähwerk") || strings.Contains(r.Text, "QQ")
			isNote := strings.Contains(r.Text, "Steuerhinweis") || strings.Contains(r.Text, "Wörtern") || r.Text == "Letzter Absatz"
			isPayment := strings.HasPrefix(r.Text, "IBAN AT") || strings.HasPrefix(r.Text, "Betrag: ")
			if (isLabel || isNote || isPayment) && r.Y < 841.89-footerTop {
				t.Fatalf("%d rows: text reaches the footer: %+v", rows, r)
			}
			if isLabel {
				letters += strings.Count(r.Text, "Q")
				if end, limit := r.X+width(9.5, r.Text), marginL+318-width(9.5, "1234,5678 Großballen"); end > limit {
					t.Fatalf("%d rows: label ends at %.1f, quantity starts at %.1f", rows, end, limit)
				}
				if last, ok := previous[r.Page]; ok && last-r.Y < 11 {
					t.Fatalf("%d rows: label lines overlap at %.1f and %.1f", rows, last, r.Y)
				}
				previous[r.Page] = r.Y
			}
			if isNote {
				notes += strings.Count(r.Text, "Steuerhinweis")
				if r.X+width(9, r.Text) > pageW-marginR+0.1 {
					t.Fatalf("%d rows: tax note leaves the page: %+v", rows, r)
				}
			}
		}
		if letters != 90*rows || notes != 40 {
			t.Fatalf("%d rows: text lost, %d letters and %d notes", rows, letters, notes)
		}
	}
}
