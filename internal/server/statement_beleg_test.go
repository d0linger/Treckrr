package server

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// TestStatementBookingNotes: a booking from the neighbor is described without
// the operator's note, which stays in the authenticated account.
func TestStatementBookingNotes(t *testing.T) {
	booking := &models.LedgerBooking{Kind: "fixed", TaskLabel: "Pressen", Unit: "Ballen",
		Quantity: decimal.NewFromInt(3), UnitPrice: decimal.NewFromInt(2), Note: "privat vermerkt"}
	entry := models.LedgerEntry{Booking: booking, Description: booking.Summary()}
	got := newStatementBeleg(belegView{Ledger: []models.LedgerEntry{entry}}, nil).Ledger
	if len(got) != 1 || got[0].Text != "Pressen · 3 Ballen × 2 €" {
		t.Errorf("postings = %+v, want the work without its note", got)
	}
	if !strings.Contains(entry.DisplayDescription(), "privat vermerkt") {
		t.Error("the operator's own view lost the note")
	}
}

// TestStatementPaymentNotes: a shared statement keeps the notes the application
// wrote and drops those the operator typed.
func TestStatementPaymentNotes(t *testing.T) {
	batch := int64(4)
	for name, tc := range map[string]struct {
		payment models.Payment
		want    string
	}{
		"typed":             {models.Payment{Note: "bar vom Schwager"}, "Zahlung"},
		"typed like import": {models.Payment{Note: "Bank-Import: privat"}, "Zahlung"},
		"none":              {models.Payment{}, "Zahlung"},
		"bank import":       {models.Payment{Note: "Bank-Import: RE-1", ImportBatchID: &batch}, "Zahlung · Bank-Import: RE-1"},
		"counter-entry": {models.Payment{Note: "Korrektur Bankimport #4 / Position 1", ImportBatchID: &batch, Reversal: true},
			"Korrektur · Korrektur Bankimport #4 / Position 1"},
		"settled balance":                {models.Payment{Note: noteBalanceSettled}, "Zahlung · Restbetrag beglichen"},
		"typed, linked to a bank credit": {models.Payment{Note: "bar vom Schwager", ImportBatchID: &batch, Linked: true}, "Zahlung"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.payment.Amount = decimal.NewFromInt(5)
			got := newStatementBeleg(belegView{Payments: []models.Payment{tc.payment}}, nil).Payments
			if len(got) != 1 || got[0].Text != tc.want {
				t.Fatalf("payments = %+v, want text %q", got, tc.want)
			}
		})
	}
}
