package server

import (
	"cmp"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/store"
)

// A payment recorded by hand carries the day of the transfer or the day somebody
// saw it: rarely long before the bank has the money, often some weeks later. The
// second limit only counts for the accounts of other years.
const (
	recordedDaysBefore = 14
	recordedDaysAfter  = 31
	// maxRecordedLinks bounds the recorded payments offered for one credit.
	maxRecordedLinks = 5
)

// recordedPair is a credit and a recorded payment that may be the same money.
type recordedPair struct {
	row         *paymentImportRow
	payment     int  // index of the recorded payment
	days        int  // from the credit to the recorded payment; 0 for a credit without a date
	sameAccount bool // the credit is assigned to the year of the recorded payment
}

// pairRecorded returns the related pairs, those of one account first, then by
// closeness of the days. A credit that is assigned to a neighbor pairs with
// payments of that neighbor only.
func pairRecorded(rows []paymentImportRow, recorded []store.RecordedPayment, related func(row paymentImportRow, p store.RecordedPayment, days int) bool) []recordedPair {
	var pairs []recordedPair
	for i := range rows {
		row := &rows[i]
		if row.AlreadyImported || row.Additional {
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
				pairs = append(pairs, recordedPair{row, j, days, row.Matched && p.YearID == row.YearID})
			}
		}
	}
	slices.SortStableFunc(pairs, func(a, b recordedPair) int {
		if a.sameAccount != b.sameAccount {
			if a.sameAccount {
				return -1
			}
			return 1
		}
		return cmp.Compare(max(a.days, -a.days), max(b.days, -b.days))
	})
	return pairs
}

// invoicesOpen returns what each invoice of an account still lacks. A missing one
// counts as paid.
type invoicesOpen func(yearID, neighborID int64) (map[int64]decimal.Decimal, error)

// holdRecorded leaves an assigned credit to the operator when its money may
// already be on the account. A transfer that was recorded by hand appears on a
// statement as well, so each recorded payment that no import accounts for yet
// holds back every credit that it may be, because only the operator can tell
// which one it is:
//
//  1. the credits of its amount, unless it was recorded long before them, on its
//     own account or else on another year's;
//  2. if there is none, all credits of its account up to that day and those of
//     another year's around it: "als bezahlt" records what was open, not what was
//     transferred, and one entry may sum up several transfers;
//  3. all that the invoices have no room for, see holdOverpaying.
//
// Each credit also gets the payments of its amount that it can be linked to.
func holdRecorded(rows []paymentImportRow, recorded []store.RecordedPayment, open invoicesOpen) error {
	found := make([]bool, len(recorded)) // the payment holds the credits that it may be
	hold := func(pairs []recordedPair) {
		before := slices.Clone(found)
		// One credit for each payment first, so that the rows name different ones.
		for _, p := range pairs {
			if p.row.Matched && !found[p.payment] {
				p.row.hold(recorded[p.payment])
				found[p.payment] = true
			}
		}
		for _, p := range pairs {
			if p.row.Matched && !before[p.payment] {
				p.row.hold(recorded[p.payment])
			}
		}
	}
	var ownAccount, otherYear []recordedPair
	for _, p := range pairRecorded(rows, recorded, func(row paymentImportRow, p store.RecordedPayment, _ int) bool {
		return p.Amount.Equal(row.Txn.Amount)
	}) {
		if len(p.row.Links) < maxRecordedLinks {
			p.row.Links = append(p.row.Links, recorded[p.payment])
		}
		switch {
		case p.days < -recordedDaysBefore:
		case p.sameAccount:
			ownAccount = append(ownAccount, p)
		default:
			otherYear = append(otherYear, p)
		}
	}
	hold(ownAccount)
	hold(otherYear)
	hold(pairRecorded(rows, recorded, func(row paymentImportRow, p store.RecordedPayment, days int) bool {
		return row.Matched && days >= -recordedDaysBefore && (days <= recordedDaysAfter || p.YearID == row.YearID)
	}))
	return holdOverpaying(rows, recorded, open)
}

// holdOverpaying holds back the credits that would pay the invoices of an account
// with recorded payments again. What these still lack goes to the credits that the
// operator confirmed as new money, then to the newest: the older a transfer is,
// the sooner somebody has recorded it.
func holdOverpaying(rows []paymentImportRow, recorded []store.RecordedPayment, open invoicesOpen) error {
	closest := make(map[*paymentImportRow]store.RecordedPayment)
	var credits []*paymentImportRow
	for _, p := range pairRecorded(rows, recorded, func(row paymentImportRow, p store.RecordedPayment, _ int) bool {
		return row.Matched && p.YearID == row.YearID
	}) {
		if _, known := closest[p.row]; !known {
			closest[p.row] = recorded[p.payment]
			credits = append(credits, p.row)
		}
	}
	slices.SortStableFunc(credits, func(a, b *paymentImportRow) int { return b.Txn.Date.Compare(a.Txn.Date) })
	var confirmed []*paymentImportRow
	for i := range rows {
		if rows[i].Additional {
			confirmed = append(confirmed, &rows[i])
		}
	}

	type account struct{ yearID, neighborID int64 }
	accounts := make(map[account]map[int64]decimal.Decimal)
	for _, row := range append(confirmed, credits...) {
		key := account{row.YearID, row.NeighborID}
		lacks := accounts[key]
		if lacks == nil {
			invoices, err := open(row.YearID, row.NeighborID)
			if err != nil {
				return err
			}
			// 0 is all of them together, as for a credit that names no invoice.
			lacks = map[int64]decimal.Decimal{0: decimal.Zero}
			for id, amount := range invoices {
				lacks[id], lacks[0] = amount, lacks[0].Add(amount)
			}
			accounts[key] = lacks
		}
		if !row.Additional && (lacks[0].LessThan(row.Txn.Amount) || lacks[row.InvoiceID].LessThan(row.Txn.Amount)) {
			row.hold(closest[row])
			continue
		}
		lacks[0] = lacks[0].Sub(row.Txn.Amount)
		if row.InvoiceID != 0 {
			lacks[row.InvoiceID] = lacks[row.InvoiceID].Sub(row.Txn.Amount)
		}
	}
	return nil
}
