package pdf

import (
	"bytes"
	"errors"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// MahnungData is everything the reminder PDF renders (no live recomputation).
type MahnungData struct {
	IssuerName    string
	IssuerAddress string
	IssuerIBAN    string
	RecipientName string
	RecipientAddr string
	Title         string // "Zahlungserinnerung" / "1. Mahnung" …
	Intro         string
	InvoiceNo     string
	IssuedOn      time.Time
	DueOn         time.Time // zero = omit
	Open          decimal.Decimal
	Settled       decimal.Decimal // payments, credits and offsets
	// Fee is the Mahnspesen for this stage (0 = no fee line). GraceUntil is the
	// Nachfrist ("zahlbar bis"); zero = omit.
	Fee             decimal.Decimal
	GraceUntil      time.Time
	Today           time.Time
	SettlementLines []models.SettlementLine
	// PaymentReference is what the customer writes on the transfer; empty = omit.
	PaymentReference string
	// PaymentCode is the text of the QR code that pays Open to the issuer; empty
	// prints no code.
	PaymentCode string
}

// RenderMahnung builds an A4 reminder PDF.
func RenderMahnung(m MahnungData) ([]byte, error) {
	if !m.Open.IsPositive() || !m.Fee.IsZero() {
		return nil, errors.New("reminder requires an open invoice and no unbooked fee")
	}
	if m.PaymentCode != "" && strings.TrimSpace(m.IssuerIBAN) == "" {
		return nil, errors.New("reminder payment code requires an issuer account")
	}
	if m.SettlementLines != nil {
		if _, err := models.SettlementLines(m.SettlementLines, m.Settled); err != nil {
			return nil, err
		}
	}
	pdf, err := newDoc()
	if err != nil {
		return nil, err
	}
	setFooter(pdf, m.IssuerName, m.IssuerAddress, "", m.IssuerIBAN)
	pdf.AddPage()
	right := pageW - marginR
	y := 48.0

	gtext(pdf, marginL, y, 15, true, firstNonEmpty(m.IssuerName, "Mahnung"))
	gaccent(pdf, marginL, y+18)
	y += 24
	yIss := gblock(pdf, marginL, y, 9.5, m.IssuerAddress)

	gtextR(pdf, right, y, 18, true, strings.ToUpper(firstNonEmpty(m.Title, "Mahnung")))
	if !m.Today.IsZero() {
		gtextR(pdf, right, y+22, 10, false, "Datum: "+m.Today.Format("02.01.2006"))
	}

	// recipient
	y = maxf(yIss, y+40) + 16
	gtext(pdf, marginL, y, 9, false, "An")
	y += 13
	y = gblock(pdf, marginL, y, 10.5, m.RecipientName+"\n"+m.RecipientAddr) + 18

	// reference line
	ref := "Rechnung " + m.InvoiceNo
	if !m.IssuedOn.IsZero() {
		ref += " vom " + m.IssuedOn.Format("02.01.2006")
	}
	if !m.DueOn.IsZero() {
		ref += " · fällig war der " + m.DueOn.Format("02.01.2006")
	}
	gtext(pdf, marginL, y, 10, true, ref)
	y += 22

	// intro text (wraps at ~95 chars per line manually — gopdf has no auto-wrap).
	// Break to a new page before a line would run into the footer for a long intro.
	for _, line := range wrap(m.Intro, 95) {
		if y > 720 {
			pdf.AddPage()
			y = 56
		}
		gtext(pdf, marginL, y, 10.5, false, line)
		y += 16
	}
	y += 8
	if len(m.SettlementLines) > 0 {
		y, err = settlementTable(pdf, "Rechnung "+m.InvoiceNo+" - Einzelnachweis", m.SettlementLines, y)
		if err != nil {
			return nil, err
		}
	}

	// Reserve every optional line before drawing this indivisible block. The
	// footer starts at 806; leave a gap and include the last line's text height.
	total := m.Open.Add(m.Fee)
	showPayment := strings.TrimSpace(m.IssuerIBAN) != "" && total.IsPositive()
	blockHeight := 18.0 + 10
	if m.Settled.IsPositive() {
		blockHeight += 16
	}
	if m.Fee.IsPositive() {
		blockHeight += 34
	}
	if !m.GraceUntil.IsZero() {
		blockHeight += 16
	}
	switch {
	case m.PaymentCode != "":
		blockHeight += payCodeSize // taller than the lines beside it
	case showPayment:
		blockHeight += 13 + 14 + 14 + 12
	}
	if y+blockHeight > 790 {
		pdf.AddPage()
		y = 56
	}
	// amount box
	gtext(pdf, marginL, y, 11, true, "Offener Betrag")
	gtextR(pdf, right, y, 13, true, money(m.Open))
	y += 18
	if m.Settled.IsPositive() {
		gtext(pdf, marginL, y, 9.5, false, "Bereits bezahlt / verrechnet")
		gtextR(pdf, right, y, 9.5, false, money(m.Settled))
		y += 16
	}
	if m.Fee.IsPositive() {
		gtext(pdf, marginL, y, 9.5, false, "Mahnspesen")
		gtextR(pdf, right, y, 9.5, false, money(m.Fee))
		y += 16
		gtext(pdf, marginL, y, 11, true, "Zu zahlen gesamt")
		gtextR(pdf, right, y, 13, true, money(total))
		y += 18
	}
	if !m.GraceUntil.IsZero() {
		// The Nachfrist is what makes a Mahnung legally usable: it names the new
		// deadline instead of only pointing at the missed one.
		gtext(pdf, marginL, y, 10, true, "Zahlbar bis "+m.GraceUntil.Format("02.01.2006"))
		y += 16
	}
	y += 10

	if m.PaymentCode != "" {
		if err := drawPayCode(pdf, m.PaymentCode, right-payCodeSize, y); err != nil {
			return nil, err
		}
	}
	if showPayment {
		gtext(pdf, marginL, y, 9.5, true, "Zahlung")
		y += 13
		gtext(pdf, marginL, y, 9.5, false, "IBAN "+m.IssuerIBAN)
		y += 14
		if strings.TrimSpace(m.PaymentReference) != "" {
			gtext(pdf, marginL, y, 9.5, false, "Verwendungszweck: "+m.PaymentReference)
			y += 14
		}
		gtext(pdf, marginL, y, 9.5, false, "Betrag: "+money(total))
		y += 14
	}
	if m.PaymentCode != "" {
		gtext(pdf, marginL, y, 9.5, false, "Oder den QR-Code mit der Banking-App scannen.")
	}

	var buf bytes.Buffer
	if _, err := pdf.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// wrap breaks text into lines of at most n runes on word boundaries.
func wrap(s string, n int) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	for _, para := range strings.Split(s, "\n") {
		words := strings.Fields(para)
		line := ""
		for _, wd := range words {
			if line == "" {
				line = wd
			} else if len([]rune(line))+1+len([]rune(wd)) <= n {
				line += " " + wd
			} else {
				out = append(out, line)
				line = wd
			}
		}
		out = append(out, line)
	}
	return out
}
