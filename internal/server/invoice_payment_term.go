package server

import (
	"context"
	"fmt"
	"time"

	"github.com/d0linger/treckrr/internal/models"
)

// invoicePaymentTerm uses frozen terms, including an explicit zero. Only
// historical documents with missing terms retain the established live fallback.
func invoicePaymentTerm(invoice models.Invoice, company models.Company, neighbor models.Neighbor) int {
	if c := invoice.Content; c != nil && (c.PaymentTermFrozen || c.PaymentTermDays > 0) {
		return c.PaymentTermDays
	}
	if neighbor.PaymentTermDays != nil {
		return *neighbor.PaymentTermDays
	}
	return company.EffectiveTermDays()
}

// invoiceDueOn is the day an invoice is due, zero if it has no issue date.
func invoiceDueOn(invoice models.Invoice, company models.Company, neighbor models.Neighbor) time.Time {
	if invoice.IssuedOn.IsZero() {
		return time.Time{}
	}
	return invoice.IssuedOn.AddDate(0, 0, invoicePaymentTerm(invoice, company, neighbor))
}

// mailDueOn is the due date as the outbox records it, empty for none.
func mailDueOn(due time.Time) string {
	if due.IsZero() {
		return ""
	}
	return due.Format(time.DateOnly)
}

// loadInvoiceDueOn is invoiceDueOn with the current settings of the company and
// the neighbor.
func (s *Server) loadInvoiceDueOn(ctx context.Context, invoice models.Invoice) (time.Time, error) {
	company, err := s.store.GetCompany(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("invoice payment term: %w", err)
	}
	neighbor, err := s.store.GetNeighbor(ctx, invoice.NeighborID)
	if err != nil {
		return time.Time{}, fmt.Errorf("invoice payment term: %w", err)
	}
	return invoiceDueOn(invoice, company, *neighbor), nil
}
