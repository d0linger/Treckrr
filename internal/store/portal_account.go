package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// PortalAccountInvoice is an active invoice with what is still open on it.
type PortalAccountInvoice struct {
	models.Invoice
	Remaining decimal.Decimal
}

// PortalAccountYear is one billing year of a neighbor as the portal overview
// states it. Remaining is the payable balance that settling and carrying
// forward use.
type PortalAccountYear struct {
	NeighborYearHistoryRow
	Pending  *models.InvoiceContent
	Invoices []PortalAccountInvoice // oldest first
}

// PortalAccount holds the issuer and every year as seen in the same snapshot.
type PortalAccount struct {
	Issuer string
	Years  []PortalAccountYear
}

// ReadPortalAccount reads what the portal overview says about a neighbor's
// money in one snapshot: every year with its net, paid and open amount, and
// work awaiting issuance, and every active invoice with its open rest. A payment booked or an invoice
// issued while the page loads is in all of these figures or in none of them.
// It changes nothing.
func (s *Store) ReadPortalAccount(ctx context.Context, neighborID int64) (PortalAccount, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return PortalAccount{}, fmt.Errorf("portal account: begin: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only; no-op after Commit
	company, err := readCompany(ctx, tx, false)
	if err != nil {
		return PortalAccount{}, fmt.Errorf("portal account: company: %w", err)
	}
	rows, err := neighborYearHistory(ctx, tx, neighborID)
	if err != nil {
		return PortalAccount{}, fmt.Errorf("portal account: years: %w", err)
	}
	years := make([]PortalAccountYear, 0, len(rows))
	for _, row := range rows {
		year := PortalAccountYear{NeighborYearHistoryRow: row}
		if year.Remaining, err = remainingLocked(ctx, tx, row.YearID, neighborID); err != nil {
			return PortalAccount{}, fmt.Errorf("portal account: balance of year %d: %w", row.YearID, err)
		}
		year.Paid, year.Credit = models.BalanceState(year.Remaining)
		invoices, err := activeInvoices(ctx, tx, row.YearID, neighborID)
		if err != nil {
			return PortalAccount{}, fmt.Errorf("portal account: invoices of year %d: %w", row.YearID, err)
		}
		if len(invoices) > 0 {
			accounts, err := invoiceAllocationsTx(ctx, tx, row.YearID, neighborID)
			if err != nil {
				return PortalAccount{}, fmt.Errorf("portal account: %w", err)
			}
			open := make(map[int64]decimal.Decimal, len(invoices))
			for _, allocation := range accounts[accountKey{yearID: row.YearID, neighborID: neighborID}].Invoices {
				open[allocation.InvoiceID] = allocation.Remaining
			}
			year.Invoices = make([]PortalAccountInvoice, 0, len(invoices))
			for _, invoice := range invoices {
				rest, known := open[invoice.ID]
				if !known {
					// Both lists come from the same snapshot; a silent zero
					// would show an unpaid invoice as paid.
					return PortalAccount{}, fmt.Errorf("portal account: invoice %d has no allocation", invoice.ID)
				}
				year.Invoices = append(year.Invoices, PortalAccountInvoice{Invoice: invoice, Remaining: rest})
			}
		}
		if row.Status != models.YearCompleted {
			content, err := invoiceContentForSources(ctx, tx, company, row.YearID, neighborID, true)
			switch {
			case err == nil:
				year.Pending = &content
			case !errors.Is(err, ErrNoPendingEntries):
				return PortalAccount{}, fmt.Errorf("portal account: pending work of year %d: %w", row.YearID, err)
			}
		}
		years = append(years, year)
	}
	if err := tx.Commit(); err != nil {
		return PortalAccount{}, fmt.Errorf("portal account: finish: %w", err)
	}
	return PortalAccount{Issuer: company.Name, Years: years}, nil
}
