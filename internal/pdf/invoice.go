package pdf

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"github.com/signintech/gopdf"

	"github.com/d0linger/treckrr/internal/models"
)

// A4 layout constants (points).
const (
	pageW    = 595.28
	marginL  = 42.0
	marginR  = 42.0
	contentW = pageW - marginL - marginR
)

// InvoicePaymentStatus is a dated settlement supplement, not part of the frozen
// invoice. Remaining is the invoice-specific outstanding amount after payments,
// credits and offsets, and must be between zero and the positive invoice gross.
type InvoicePaymentStatus struct {
	AsOf      time.Time
	Remaining decimal.Decimal
	Lines     []models.SettlementLine
	// DueOn is the day Remaining is due; zero prints no date.
	DueOn time.Time
	// PaymentCode is the text of the QR code that pays Remaining to the issuer;
	// empty prints no code.
	PaymentCode string
}

// money formats a decimal in German notation with a trailing € (e.g. 1.234,56 €).
func money(d decimal.Decimal) string {
	s := d.StringFixed(2) // "1234.56" / "-50.00"
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	intPart, frac := s, "00"
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, frac = s[:i], s[i+1:]
	}
	var b strings.Builder
	n := len(intPart)
	for i, c := range intPart {
		if i > 0 && (n-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(c)
	}
	out := b.String() + "," + frac + " €"
	if neg {
		out = "-" + out
	}
	return out
}

// RenderInvoice builds the festgeschriebene Rechnung as a one-or-more-page A4 PDF
// from the frozen invoice snapshot — never from live data, so a re-issue is
// byte-stable. iv.Content must be non-nil.
func RenderInvoice(iv *models.Invoice) ([]byte, error) {
	if iv == nil || iv.Content == nil {
		return nil, fmt.Errorf("kein Rechnungs-Snapshot vorhanden")
	}
	pdf, err := newDoc()
	if err != nil {
		return nil, err
	}
	if err := invoicePage(pdf, iv); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if _, err := pdf.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RenderInvoiceWithPaymentStatus adds a current settlement supplement to a
// customer copy without changing the snapshot or the archival RenderInvoice PDF.
func RenderInvoiceWithPaymentStatus(iv *models.Invoice, status InvoicePaymentStatus) ([]byte, error) {
	if iv == nil || iv.Content == nil {
		return nil, fmt.Errorf("invoice payment status requires a frozen snapshot")
	}
	if iv.Kind != "invoice" {
		return nil, fmt.Errorf("invoice payment status does not support document kind %q", iv.Kind)
	}
	if iv.Status != "issued" && iv.Status != "canceled" {
		return nil, fmt.Errorf("invoice payment status does not support status %q", iv.Status)
	}
	if status.AsOf.IsZero() {
		return nil, fmt.Errorf("invoice payment status requires an observation date")
	}
	positiveGross := decimal.Max(iv.Content.Gross, decimal.Zero)
	if status.Remaining.IsNegative() || status.Remaining.GreaterThan(positiveGross) {
		return nil, fmt.Errorf("invoice remaining amount is outside the invoice gross")
	}
	if !status.Remaining.Equal(status.Remaining.Round(2)) {
		return nil, fmt.Errorf("invoice remaining amount must use whole cents")
	}
	if iv.Status == "canceled" && !status.Remaining.IsZero() {
		return nil, fmt.Errorf("canceled invoice must not request a payment")
	}
	if status.PaymentCode != "" && (!status.Remaining.IsPositive() || strings.TrimSpace(iv.Content.Issuer.IBAN) == "") {
		return nil, fmt.Errorf("invoice payment code requires an open amount and an issuer account")
	}
	if !status.DueOn.IsZero() && !status.Remaining.IsPositive() {
		return nil, fmt.Errorf("invoice due date requires an open amount")
	}
	applied := decimal.Zero
	if iv.Status == "issued" {
		applied = positiveGross.Sub(status.Remaining)
	}
	lines, err := models.SettlementLines(status.Lines, applied)
	if err != nil {
		return nil, fmt.Errorf("invoice payment lines: %w", err)
	}
	status.Lines = lines

	doc, err := newDoc()
	if err != nil {
		return nil, err
	}
	if err := invoicePageWithPaymentStatus(doc, iv, &status); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if _, err := doc.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RenderInvoices paints SEVERAL invoices into one document, a page each
// (Ausbaukarte 98). A Sammel-PDF is what an operator hands to the tax adviser
// or prints in one go; the ZIP of separate files (Nr. 50) is the archive.
// Documents without a frozen snapshot are skipped and reported by name, never
// silently dropped.
func RenderInvoices(invoices []*models.Invoice) ([]byte, []string, error) {
	pdf, err := newDoc()
	if err != nil {
		return nil, nil, err
	}
	var skipped []string
	pages := 0
	for _, iv := range invoices {
		if iv == nil || iv.Content == nil {
			if iv != nil {
				skipped = append(skipped, iv.Number)
			}
			continue
		}
		if err := invoicePage(pdf, iv); err != nil {
			skipped = append(skipped, iv.Number)
			continue
		}
		pages++
	}
	if pages == 0 {
		return nil, skipped, fmt.Errorf("keine Rechnung mit Snapshot vorhanden")
	}
	var buf bytes.Buffer
	if _, err := pdf.WriteTo(&buf); err != nil {
		return nil, skipped, err
	}
	return buf.Bytes(), skipped, nil
}

// invoicePage paints one invoice onto a fresh page of an existing document.
func invoicePage(pdf *gopdf.GoPdf, iv *models.Invoice) error {
	return invoicePageWithPaymentStatus(pdf, iv, nil)
}

// invoicePageWithPaymentStatus keeps archival output on the unchanged nil path.
func invoicePageWithPaymentStatus(pdf *gopdf.GoPdf, iv *models.Invoice, status *InvoicePaymentStatus) error {
	c := iv.Content
	setFooter(pdf, c.Issuer.Name, c.Issuer.Address, c.Issuer.TaxID, c.Issuer.IBAN)
	pdf.AddPage()
	y := 48.0

	text := func(x, yy, size float64, bold bool, s string) {
		f := fontRegular
		if bold {
			f = fontBold
		}
		_ = pdf.SetFont(f, "", size)
		pdf.SetXY(x, yy)
		_ = pdf.Cell(nil, s)
	}
	// right-aligned text ending at x=right
	textR := func(right, yy, size float64, bold bool, s string) {
		f := fontRegular
		if bold {
			f = fontBold
		}
		_ = pdf.SetFont(f, "", size)
		w, _ := pdf.MeasureTextWidth(s)
		pdf.SetXY(right-w, yy)
		_ = pdf.Cell(nil, s)
	}
	block := func(x, yy, size float64, s string) float64 {
		for _, line := range strings.Split(s, "\n") {
			if strings.TrimSpace(line) == "" {
				yy += size * 0.6
				continue
			}
			text(x, yy, size, false, strings.TrimSpace(line))
			yy += size * 1.25
		}
		return yy
	}

	// Header: issuer (sender) block, left.
	text(marginL, y, 15, true, firstNonEmpty(c.Issuer.Name, "Rechnung"))
	gaccent(pdf, marginL, y+18)
	y += 24
	yIssuer := block(marginL, y, 9.5, c.Issuer.Address)
	if strings.TrimSpace(c.Issuer.TaxID) != "" {
		text(marginL, yIssuer, 9.5, false, "UID/Steuernr.: "+c.Issuer.TaxID)
		yIssuer += 12
	}

	// Invoice meta, right.
	right := pageW - marginR
	textR(right, y, 18, true, invoiceHeading(iv.Kind))
	textR(right, y+22, 10, false, "Nr. "+iv.Number)
	textR(right, y+35, 10, false, "Datum: "+iv.IssuedOn.Format("02.01.2006"))
	if !c.ServiceFrom.IsZero() {
		period := c.ServiceFrom.Format("02.01.2006")
		if !c.ServiceTo.IsZero() && !c.ServiceTo.Equal(c.ServiceFrom) {
			period += "–" + c.ServiceTo.Format("02.01.2006")
		}
		textR(right, y+48, 10, false, "Leistungszeitraum: "+period)
	}

	// Recipient block.
	y = maxf(yIssuer, y+62) + 16
	text(marginL, y, 9, false, "An")
	y += 13
	y = block(marginL, y, 10.5, c.Recipient.Name+"\n"+c.Recipient.Address)
	if strings.TrimSpace(c.Recipient.TaxID) != "" {
		text(marginL, y, 9.5, false, "UID: "+c.Recipient.TaxID)
		y += 12
	}
	y += 14

	// Line-item table header.
	colDate := marginL
	colQty := marginL + 300
	colPrice := marginL + 370
	colCost := pageW - marginR
	pdf.SetLineWidth(0.6)
	pdf.SetStrokeColor(120, 120, 120)
	tableHead := func() {
		text(colDate, y, 9, true, "Datum · Leistung")
		textR(colQty+18, y, 9, true, "Menge")
		textR(colPrice+18, y, 9, true, "Einzel")
		textR(colCost, y, 9, true, "Betrag")
		y += 13
		pdf.Line(marginL, y, pageW-marginR, y)
		y += 8
	}
	tableHead()

	for _, l := range c.Lines {
		label := l.Label
		if label == "" {
			label = "Leistung"
		}
		unit := l.Unit
		if unit == "" || unit == "h" {
			unit = "h"
		}
		date, quantity := l.Date.Format("02.01.2006")+" · ", trimZeros(l.Quantity)+" "+unit
		indent, labelLines, err := invoiceLabelLines(pdf, date, label, quantity, colQty+18-colDate)
		if err != nil {
			return err
		}
		if y+12*float64(len(labelLines)-1) > 760 { // new page
			pdf.AddPage()
			y = 56
			tableHead()
		}
		text(colDate, y, 9.5, false, date+labelLines[0])
		textR(colQty+18, y, 9.5, false, quantity)
		textR(colPrice+18, y, 9.5, false, money(l.UnitPrice))
		textR(colCost, y, 9.5, false, money(l.Cost))
		for _, line := range labelLines[1:] {
			if y += 12; y > 760 { // an old label, longer than a page
				pdf.AddPage()
				y = 56
				tableHead()
			}
			text(colDate+indent, y, 9.5, false, line)
		}
		y += 14
	}

	// Totals. Keep the whole totals + tax-note + payment block together above the
	// footer: if the line list ended near the page bottom there isn't room, so start
	// a fresh page rather than letting it collide with / spill past the footer.
	if y > 640 {
		pdf.AddPage()
		y = 56
	}
	y += 4
	pdf.Line(colQty, y, pageW-marginR, y)
	y += 10
	if c.ShowVAT {
		textR(colPrice+18, y, 9.5, false, "Netto")
		textR(colCost, y, 9.5, false, money(c.Net))
		y += 14
		textR(colPrice+18, y, 9.5, false, "USt "+trimZeros(c.VATRate)+" %")
		textR(colCost, y, 9.5, false, money(c.VATAmount))
		y += 14
	}
	textR(colPrice+18, y, 11, true, "Gesamt")
	textR(colCost, y, 11, true, money(c.Gross))
	y += 22

	if strings.TrimSpace(c.TaxNote) != "" {
		var err error
		if y, err = invoiceTaxNote(pdf, c.TaxNote, y); err != nil {
			return err
		}
	}
	if status != nil {
		return invoicePaymentBlock(pdf, iv, *status, y)
	}
	// A reversal or credit note asks for no payment: its amount is negative and
	// the frozen terms belong to the invoice it refers to.
	if iv.Kind == "storno" || iv.Kind == "gutschrift" {
		return nil
	}
	// Payment info, on a fresh page if a long tax note left no room above the footer.
	hasIBAN := strings.TrimSpace(c.Issuer.IBAN) != ""
	hasSkonto := c.SkontoPct.IsPositive() && !c.SkontoUntil.IsZero()
	bottom := y
	if hasIBAN {
		bottom += 13 + 14 + 10
	}
	if hasSkonto {
		bottom += 14
	}
	if (hasIBAN || hasSkonto) && bottom > footerTop {
		pdf.AddPage()
		y = 56
	}
	if hasIBAN {
		text(marginL, y, 9.5, true, "Zahlung")
		y += 13
		line := "IBAN " + c.Issuer.IBAN
		if strings.TrimSpace(iv.PaymentReference) != "" {
			line += " · Verwendungszweck: " + iv.PaymentReference
		}
		text(marginL, y, 9.5, false, line)
		y += 14
		text(marginL, y, 9.5, false, "Betrag: "+money(c.Gross))
		y += 14
	}
	// Frozen payment terms also apply to cash invoices without an IBAN.
	if hasSkonto {
		text(marginL, y, 9.5, false,
			"Bei Zahlung bis "+c.SkontoUntil.Format("02.01.2006")+": "+trimZeros(c.SkontoPct)+" % Skonto")
	}
	return nil
}

// footerTop is the lowest point body text may reach above gfooter's line.
const footerTop = 804.0

// invoiceHeading names the document as the invoice page does.
func invoiceHeading(kind string) string {
	switch kind {
	case "storno":
		return "STORNO"
	case "gutschrift":
		return "GUTSCHRIFT"
	case "anzahlung":
		return "ABSCHLAG"
	}
	return "RECHNUNG"
}

// invoiceLabelLines wraps a line label in the space the date and the quantity
// leave free in a column of the given width. Labels that fit stay untouched.
// indent is where continuation lines start, below the label.
func invoiceLabelLines(pdf *gopdf.GoPdf, date, label, quantity string, width float64) (indent float64, lines []string, err error) {
	if err := pdf.SetFont(fontRegular, "", 9.5); err != nil {
		return 0, nil, err
	}
	var widths [3]float64
	for i, s := range []string{date, label, quantity} {
		if widths[i], err = pdf.MeasureTextWidth(s); err != nil {
			return 0, nil, err
		}
	}
	const gap = 6
	free := width - widths[0] - widths[2] - gap
	if widths[1] <= free {
		return widths[0], []string{label}, nil
	}
	lines, err = settlementTextLines(pdf, label, 9.5, free)
	if err == nil && len(lines) == 0 { // only blanks
		lines = []string{""}
	}
	return widths[0], lines, err
}

// invoiceTaxNote prints the note with its own line breaks, wrapped to the page
// width, and continues on a new page before it reaches the footer.
func invoiceTaxNote(pdf *gopdf.GoPdf, note string, y float64) (float64, error) {
	const size = 9.0
	for _, paragraph := range strings.Split(note, "\n") {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" {
			y += size * 0.6
			continue
		}
		if err := pdf.SetFont(fontRegular, "", size); err != nil {
			return y, err
		}
		width, err := pdf.MeasureTextWidth(paragraph)
		if err != nil {
			return y, err
		}
		lines := []string{paragraph}
		if width > pageW-marginL-marginR {
			if lines, err = settlementTextLines(pdf, paragraph, size, pageW-marginL-marginR); err != nil {
				return y, err
			}
		}
		for _, line := range lines {
			if y+size > footerTop {
				pdf.AddPage()
				y = 56
			}
			gtext(pdf, marginL, y, size, false, line)
			y += size * 1.25
		}
	}
	return y + 6, nil
}

// invoicePaymentBlock keeps the dated live settlement visibly separate from
// immutable invoice totals and keeps the entire supplement clear of the footer.
func invoicePaymentBlock(pdf *gopdf.GoPdf, iv *models.Invoice, status InvoicePaymentStatus, y float64) error {
	c := iv.Content
	hasPayment := status.Remaining.IsPositive()
	hasIBAN := strings.TrimSpace(c.Issuer.IBAN) != ""
	hasSkonto := c.SkontoPct.IsPositive() && !c.SkontoUntil.IsZero()
	// Heading, settled/open rows, explanation, and optional bank/terms lines.
	if len(status.Lines) > 0 {
		var err error
		y, err = settlementTable(pdf, "Rechnung "+iv.Number+" - Einzelnachweis", status.Lines, y+8)
		if err != nil {
			return err
		}
	}
	height := 132.0 // with the due date
	if hasPayment && hasIBAN {
		// Also enough for the payment code beside these lines, which ends 175
		// points into the block. So the code never costs another page.
		height += 48
	}
	if hasSkonto {
		height += 16
	}
	if y+height > 790 {
		pdf.AddPage()
		y = 56
		gtext(pdf, marginL, y, 10, true, "Rechnung "+iv.Number)
		y += 22
	}
	y += 10
	pdf.SetStrokeColor(17, 86, 56)
	pdf.SetLineWidth(1)
	pdf.Line(marginL, y, pageW-marginR, y)
	y += 12
	gtext(pdf, marginL, y, 11, true, "Zahlungsstand vom "+status.AsOf.Format("02.01.2006 15:04 MST"))
	y += 23
	if iv.Status == "canceled" {
		gtext(pdf, marginL, y, 11, true, "Storniert - keine Zahlung erforderlich.")
		y += 20
	} else {
		settled := decimal.Max(c.Gross, decimal.Zero).Sub(status.Remaining)
		gtext(pdf, marginL, y, 9.5, false, "Bereits bezahlt / verrechnet")
		gtextR(pdf, pageW-marginR, y, 9.5, false, money(settled))
		y += 20
		gtext(pdf, marginL, y, 11, true, "Noch zu überweisen")
		gtextR(pdf, pageW-marginR, y, 13, true, money(status.Remaining))
		y += 22
		if !hasPayment {
			gtext(pdf, marginL, y, 9.5, false, "Keine Zahlung erforderlich.")
			y += 16
		}
	}
	if status.PaymentCode != "" {
		if err := drawPayCode(pdf, status.PaymentCode, pageW-marginR-payCodeSize, y+3); err != nil {
			return fmt.Errorf("invoice payment code: %w", err)
		}
	}
	gtext(pdf, marginL, y, 8.5, false, "Ergänzung zum unveränderten Rechnungsinhalt; Stand zum angegebenen Datum.")
	y += 18
	if !status.DueOn.IsZero() {
		gtext(pdf, marginL, y, 9.5, true, "Fällig am "+status.DueOn.Format("02.01.2006"))
		y += 16
	}
	if hasPayment && hasIBAN {
		gtext(pdf, marginL, y, 9.5, false, "IBAN "+c.Issuer.IBAN)
		y += 16
		gtext(pdf, marginL, y, 9.5, false, "Verwendungszweck: "+iv.TransferReference())
		y += 16
	}
	if status.PaymentCode != "" {
		gtext(pdf, marginL, y, 9.5, false, "Oder den QR-Code mit der Banking-App scannen.")
		y += 16
	}
	if hasSkonto {
		// Terms stay visible as frozen, including after settlement or cancellation.
		line := "Festgeschriebene Kondition: " + trimZeros(c.SkontoPct) + " % Skonto bis " +
			c.SkontoUntil.Format("02.01.2006")
		gtext(pdf, marginL, y, 9, false, line)
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func trimZeros(d decimal.Decimal) string {
	s := d.String()
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return strings.ReplaceAll(s, ".", ",")
}
