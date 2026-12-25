package server

import (
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// statementBeleg is the public projection of the annual Beleg behind a
// running-statement link ("Zwischenstand teilen"). It copies only what the Beleg
// document itself shows a neighbor: dated lines, Verrechnung, payments, totals
// and the Kostengrundlage. Calculation paths, meter readings, signatures,
// document history and every operator action stay behind the login. The public
// page renders from these fields alone, so a field added to belegView later
// cannot reach it by accident.
type statementBeleg struct {
	Days                  []statementDay
	TotalCost             decimal.Decimal
	TotalHours            decimal.Decimal
	Bookings              int
	Ledger                []statementPosting
	LedgerSum             decimal.Decimal
	IssuedVAT             decimal.Decimal
	Credits               []statementCredit
	InvoiceReconciliation decimal.Decimal
	Payments              []statementPayment
	PaidSum               decimal.Decimal
	Remaining             decimal.Decimal
	Saldo                 decimal.Decimal
	Credit                bool
	// ShowSaldo mirrors the Beleg: a closing Saldo row when Verrechnung or
	// documents exist but no payment row already closes the account.
	ShowSaldo             bool
	BaseName              string
	BaseYear              int
	GrundTractors         []BelegTractor
	GrundMachines         []BelegMachine
	GrundCatalogReference bool
}

// statementDay keeps the Beleg's one-date-per-day grouping.
type statementDay struct {
	Date  string
	Lines []statementLine
}

// statementLine is one booking as the Beleg prints it. Invoiced marks work an
// issued invoice already covers, so the neighbor can tell what is still open.
type statementLine struct {
	Label          string
	FieldLabel     string
	Unit           string
	Quantity       decimal.Decimal
	UnitPrice      decimal.Decimal
	Hours          decimal.Decimal
	Cost           decimal.Decimal
	PriceTermPct   decimal.Decimal
	PriceTermLabel string
	Voided         bool
	Invoiced       bool
}

type statementPosting struct {
	Date   time.Time
	Text   string
	Amount decimal.Decimal
	Voided bool
}

type statementCredit struct {
	Number   string
	IssuedOn time.Time
	Gross    decimal.Decimal
}

// statementPayment carries a positive amount; Reversal decides the sign shown.
type statementPayment struct {
	PaidOn   time.Time
	Text     string
	Amount   decimal.Decimal
	Reversal bool
}

// publicPaymentNote returns the note only when the application wrote it: from the
// bank import, its counter-entry, or a settled balance. The first two cannot be
// edited. Any other note was typed by the operator, who is not told that a
// neighbor could read it, and stays behind the login. That includes the note of
// a payment that was only linked to a bank credit.
func publicPaymentNote(p models.Payment) string {
	if p.ImportBatchID != nil && !p.Linked || p.Reversal || p.Note == noteBalanceSettled {
		return p.SharedNote()
	}
	return ""
}

// newStatementBeleg projects the authenticated Beleg onto the public fields.
// Labels follow the Beleg and the invoice builder: task label, else the
// booking note, else "Sonstige", so a line reads as it will on the invoice.
func newStatementBeleg(v belegView, year *models.BillingYear) statementBeleg {
	out := statementBeleg{
		TotalCost: v.TotalCost, TotalHours: v.TotalHours, Bookings: v.Bookings,
		LedgerSum: v.LedgerSum, IssuedVAT: v.IssuedVAT,
		InvoiceReconciliation: v.InvoiceReconciliation,
		PaidSum:               v.PaidSum, Remaining: v.Remaining, Saldo: v.Saldo, Credit: v.Credit,
		ShowSaldo:     (len(v.Ledger) > 0 || v.HasDocuments) && !v.HasPayments,
		GrundTractors: v.GrundTractors, GrundMachines: v.GrundMachines,
		GrundCatalogReference: v.GrundCatalogReference,
	}
	if year != nil && year.Base != nil {
		out.BaseName, out.BaseYear = year.Base.Name, year.Base.Year
	}
	for _, day := range v.Days {
		d := statementDay{Date: day.Date}
		for _, e := range day.Entries {
			label := e.TaskLabel
			if label == "" {
				label = e.Note
			}
			if label == "" {
				label = "Sonstige"
			}
			d.Lines = append(d.Lines, statementLine{
				Label: label, FieldLabel: e.FieldLabel, Unit: e.Unit,
				Quantity: e.Quantity, UnitPrice: e.UnitPrice, Hours: e.Hours, Cost: e.Cost,
				PriceTermPct: e.PriceTermPct, PriceTermLabel: e.PriceTermLabel,
				Voided: e.Voided, Invoiced: e.InvoiceLocked,
			})
		}
		out.Days = append(out.Days, d)
	}
	for _, l := range v.Ledger {
		if l.Booking != nil { // its note is typed for the operator, like that of a payment
			b := *l.Booking
			b.Note, l.Booking = "", &b
		}
		text := l.DisplayDescription()
		if l.Amount.IsNegative() && l.Booking == nil {
			text = "Ich schulde · " + text
		}
		out.Ledger = append(out.Ledger, statementPosting{Date: l.Date, Text: text, Amount: l.Amount, Voided: l.Voided})
	}
	for _, d := range v.Documents {
		if d.Kind == "gutschrift" && d.Status == "issued" && d.Content != nil {
			out.Credits = append(out.Credits, statementCredit{Number: d.Number, IssuedOn: d.IssuedOn, Gross: d.Content.Gross})
		}
	}
	for _, p := range v.Payments {
		text := "Zahlung"
		if p.Reversal {
			text = "Korrektur"
		}
		if note := publicPaymentNote(p); note != "" {
			text += " · " + note
		}
		out.Payments = append(out.Payments, statementPayment{PaidOn: p.PaidOn, Text: text, Amount: p.DisplayAmount(), Reversal: p.Reversal})
	}
	return out
}
