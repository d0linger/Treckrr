package server

import (
	"cmp"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/store"
)

// A payment recorded by hand carries the day of the transfer or the day somebody
// saw it: rarely long before the bank has the money, often some weeks later.
const (
	recordedDaysBefore = 14
	recordedDaysAfter  = 31
	// maxRecordedLinks bounds the recorded payments offered for one credit.
	maxRecordedLinks = 5
)

// recordedPair is a credit and a recorded payment that may be the same money.
type recordedPair struct {
	row     *paymentImportRow
	payment int // index of the recorded payment
	days    int // from the credit to the recorded payment; 0 for a credit without a date
}

// pairRecorded returns the related pairs, closest days first. A credit that is
// assigned to a neighbor pairs with payments of that neighbor only.
func pairRecorded(rows []paymentImportRow, recorded []store.RecordedPayment, related func(row paymentImportRow, p store.RecordedPayment, days int) bool) []recordedPair {
	var pairs []recordedPair
	for i := range rows {
		row := &rows[i]
		if row.AlreadyImported {
			continue
		}
		for j, p := range recorded {
			if row.Matched && p.NeighborID != row.NeighborID {
				continue
			}
			days := 0
			if !row.Txn.Date.IsZero() {
				days = int(p.PaidOn.Sub(row.Txn.Date) / (24 * time.Hour))
			}
			if related(*row, p, days) {
				pairs = append(pairs, recordedPair{row, j, days})
			}
		}
	}
	slices.SortStableFunc(pairs, func(a, b recordedPair) int {
		return cmp.Compare(max(a.days, -a.days), max(b.days, -b.days))
	})
	return pairs
}

// holdRecorded leaves an assigned credit to the operator when its money may
// already be on the account. A transfer that was recorded by hand appears on a
// statement as well, so each one that no import accounts for yet waits for its
// credit. It is taken for
//
//  1. a credit of the same amount, unless it was recorded long before it;
//  2. else a credit of any amount around that day: "als bezahlt" records what
//     was open, whatever was transferred;
//  3. else any credit that would pay an invoice again.
//
// In the first two cases it holds back one credit, the closest. Every credit
// also gets the payments of its amount that it can be linked to. open returns
// what the invoice of a credit still lacks, or all invoices of its account when
// the credit names none.
func holdRecorded(rows []paymentImportRow, recorded []store.RecordedPayment, open func(row paymentImportRow) (decimal.Decimal, error)) error {
	taken := make(map[int]bool)
	hold := func(p recordedPair) {
		if p.row.Matched && !taken[p.payment] {
			p.row.hold(recorded[p.payment])
			taken[p.payment] = true
		}
	}
	for _, p := range pairRecorded(rows, recorded, func(row paymentImportRow, p store.RecordedPayment, _ int) bool {
		return p.Amount.Equal(row.Txn.Amount)
	}) {
		if len(p.row.Links) < maxRecordedLinks {
			p.row.Links = append(p.row.Links, recorded[p.payment])
		}
		if p.days >= -recordedDaysBefore {
			hold(p)
		}
	}
	for _, p := range pairRecorded(rows, recorded, func(row paymentImportRow, _ store.RecordedPayment, days int) bool {
		return row.Matched && days >= -recordedDaysBefore && days <= recordedDaysAfter
	}) {
		hold(p)
	}
	for _, p := range pairRecorded(rows, recorded, func(row paymentImportRow, p store.RecordedPayment, _ int) bool {
		return row.Matched && p.YearID == row.YearID
	}) {
		if !p.row.Matched || taken[p.payment] {
			continue
		}
		amount, err := open(*p.row)
		if err != nil {
			return err
		}
		if amount.LessThan(p.row.Txn.Amount) {
			p.row.hold(recorded[p.payment])
		}
	}
	return nil
}
