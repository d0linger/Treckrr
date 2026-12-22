package server

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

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
		"settled balance": {models.Payment{Note: noteBalanceSettled}, "Zahlung · Restbetrag beglichen"},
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
