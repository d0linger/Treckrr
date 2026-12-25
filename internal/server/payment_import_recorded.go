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
// second limit only counts for the accounts of other years and other neighbors.
const (
	recordedDaysBefore = 14
	recordedDaysAfter  = 31
)

// accountOf tells whose account a recorded payment is on, seen from a credit. The
// likeliest one comes first. An open credit has no account yet, so any one of the
// neighbor that it names counts as its own.
type accountOf int

const (
	ownAccount    accountOf = iota // the one that the credit is assigned to
	otherYear                      // another year's of the same neighbor
	otherNeighbor                  // anybody else's
)

// searchStep tells how far the search for the credit of a recorded payment is. It
// goes on as long as other payments may be all the credits found so far.
type searchStep int

const (
	exactAmount    searchStep = iota // the credits of its amount on its own account
	exactOtherYear                   // those on another year's
	anyCredit                        // all that it may be
	neverFound
)

// recordedPair is a credit and a recorded payment that may be the same money.
type recordedPair struct {
	row        *paymentImportRow
	payment    int // index of the recorded payment
	account    accountOf
	days       int // from the credit to the recorded payment; 0 for a credit without a date
	sameAmount bool
	foundIn    searchStep
}

// searchStep returns the step that finds the credit. overpays means that its
// invoices are paid without it, so that it may be any payment of its account,
// however long before that was recorded. Of other neighbors' payments there are
// only those of its amount, see pairRecorded. An open credit is found last, so
// that no search ends with it: nobody knows yet whose money it is.
func (p recordedPair) searchStep(overpays bool) searchStep {
	longBefore := p.days < -recordedDaysBefore
	around := !longBefore && p.days <= recordedDaysAfter
	switch {
	case p.account == ownAccount && longBefore && !overpays:
		return neverFound
	case p.account == ownAccount && p.sameAmount && p.row.NeighborID != 0:
		return exactAmount
	case p.account == otherYear && p.sameAmount && !longBefore:
		return exactOtherYear
	case p.account == ownAccount, p.account == otherYear && around,
		p.account == otherNeighbor && around && !p.row.Txn.Date.IsZero():
		return anyCredit
	}
	return neverFound
}

// likelierPair orders pairs by step, by account, then like closerPair.
func likelierPair(a, b recordedPair) int {
	return cmp.Or(cmp.Compare(a.foundIn, b.foundIn), cmp.Compare(a.account, b.account), closerPair(a, b))
}

// closerPair puts those of the same amount first and orders by closeness of the
// days.
func closerPair(a, b recordedPair) int {
	if a.sameAmount != b.sameAmount {
		if a.sameAmount {
			return -1
		}
		return 1
	}
	return cmp.Compare(max(a.days, -a.days), max(b.days, -b.days))
}

// pairRecorded returns the pairs of one neighbor or one amount, the likeliest
// first. A credit that names an invoice was paid for the neighbor of that invoice,
// but the payment may be recorded for the one who paid. Without one, its bank
// account says who paid, not for whom. An open credit may be anybody's.
func pairRecorded(rows []paymentImportRow, recorded []store.RecordedPayment, overpays map[*paymentImportRow]bool) []recordedPair {
	var pairs, offers []recordedPair
	for i := range rows {
		row := &rows[i]
		if row.AlreadyImported || row.Confirmed || row.LinkTo != nil {
			continue
		}
		offers = offers[:0]
		for j, p := range recorded {
			pair := recordedPair{row: row, payment: j, account: otherNeighbor, sameAmount: p.Amount.Equal(row.Txn.Amount)}
			switch {
			case p.NeighborID == row.neighbor() && (row.NeighborID == 0 || p.YearID == row.YearID):
				pair.account = ownAccount
			case p.NeighborID == row.neighbor():
				pair.account = otherYear
			case row.NeighborID != 0 && row.MatchedBy != store.MatchIBAN && p.NeighborID != row.Payer:
				continue
			}
			if pair.account == otherNeighbor && !pair.sameAmount {
				continue
			}
			if !row.Txn.Date.IsZero() {
				pair.days = int(p.PaidOn.Sub(row.Txn.Date) / (24 * time.Hour))
			}
			switch pair.foundIn = pair.searchStep(overpays[row]); {
			case pair.foundIn != neverFound || pair.account == ownAccount:
				pairs = append(pairs, pair)
			case pair.sameAmount:
				offers = append(offers, pair)
			}
		}
		// Those that cannot hold it only offer a link, and the preview has room for few.
		slices.SortStableFunc(offers, likelierPair)
		pairs = append(pairs, offers[:min(len(offers), maxRecordedShown)]...)
	}
	slices.SortStableFunc(pairs, likelierPair)
	return pairs
}

// searchCredits searches the credits that each recorded payment may be, step by
// step, and returns how far each search went. It ends when the payment has a credit
// of its amount for itself that no other payment may be. One that has to look at
// all of them never has, because it may even stand for several.
func searchCredits(pairs []recordedPair, payments int) (reached []searchStep) {
	reached = make([]searchStep, payments)
	for searching := true; searching; {
		searching = false
		for payment, settled := range settledPayments(pairs, reached) {
			if !settled && reached[payment] < anyCredit {
				reached[payment]++
				searching = true
			}
		}
	}
	return reached
}

// settledPayments tells which payments have such a credit among those found.
func settledPayments(pairs []recordedPair, reached []searchStep) []bool {
	settled := make([]bool, len(reached))
	holder := make(map[*paymentImportRow]int)
	for _, p := range pairs {
		if p.foundIn > reached[p.payment] {
			continue
		}
		if _, taken := holder[p.row]; !taken && !settled[p.payment] && reached[p.payment] < anyCredit {
			holder[p.row], settled[p.payment] = p.payment, true
		}
	}
	// Of two payments that may be one credit, either can be the one left over.
	for again := true; again; {
		again = false
		for _, p := range pairs {
			other, taken := holder[p.row]
			if taken && settled[other] && !settled[p.payment] && p.foundIn <= reached[p.payment] {
				settled[other], again = false, true
			}
		}
	}
	return settled
}

// holdRecorded leaves an assigned credit to the operator when its money may
// already be on the account. A transfer that was recorded by hand appears on a
// statement as well, so each recorded payment that no import accounts for yet
// holds back every credit that it may be, because only the operator can tell
// which one it is. It is searched in steps (see searchCredits):
//
//  1. the credits of its amount, unless it was recorded long before them, on its
//     own account;
//  2. those on another year's;
//  3. those of its amount dated around that day on another neighbor's account,
//     because one may have paid for the other, all credits of its account up to
//     that day and those of another year's around it: "als bezahlt" records what
//     was open, not what was transferred, and one entry may sum up several
//     transfers.
//
// The credits that the invoices have no room for wait as well. They may be any
// recorded payment of the account, however long before it was recorded. What the
// invoices still lack goes to the credits that the operator confirmed, then to the
// newest: the older a transfer is, the sooner somebody has recorded it.
//
// A credit that waits names the payments that hold it, then all others of its
// neighbor that it may be: seeing only those that it is not, the operator would
// book it on top of the right one. It also gets the payments of its amount that it
// can be linked to. An open credit waits for the operator anyway. It accounts for
// no payment and is not Held, but it names and offers them in the same way.
//
// The answers of the operator come first: a credit that is confirmed or linked is
// out of the question, and so is the payment that it is linked to.
func holdRecorded(rows []paymentImportRow, recorded []store.RecordedPayment, open invoicesOpen) error {
	linked := make(map[int64]bool)
	for _, row := range rows {
		if row.LinkTo != nil {
			linked[row.LinkTo.ID] = true
		}
	}
	recorded = slices.DeleteFunc(slices.Clone(recorded), func(p store.RecordedPayment) bool { return linked[p.ID] })
	rooms, err := invoiceRooms(rows, recorded, open)
	if err != nil {
		return err
	}
	var credits []*paymentImportRow // on accounts with recorded payments
	overpays := make(map[*paymentImportRow]bool)
	for i := range rows {
		if row := &rows[i]; row.mayBeRecorded() && rooms[row.account()] != nil {
			credits = append(credits, row)
			overpays[row] = !rooms[row.account()].fits(row)
		}
	}
	pairs := pairRecorded(rows, recorded, overpays)
	reached := searchCredits(pairs, len(recorded))
	for i := range rows {
		if rows[i].Left {
			rows[i].hold()
		}
	}
	found, foundBy := make([]int, len(recorded)), make(map[*paymentImportRow]int)
	for _, p := range pairs {
		if p.foundIn <= reached[p.payment] {
			if p.row.NeighborID != 0 {
				p.row.hold()
			}
			found[p.payment]++
			foundBy[p.row]++
		}
	}
	slices.SortStableFunc(credits, func(a, b *paymentImportRow) int { return b.Txn.Date.Compare(a.Txn.Date) })
	for _, row := range credits {
		room := rooms[row.account()]
		if !room.fits(row) {
			overpays[row] = true
			row.hold()
		}
		if !row.Held { // it takes nothing as long as it waits
			room.take(row)
		}
	}
	closest := slices.SortedStableFunc(slices.Values(pairs), closerPair)
	for _, p := range closest {
		if p.foundIn <= reached[p.payment] {
			p.row.Recorded = append(p.row.Recorded, recorded[p.payment])
			p.row.Obvious = reached[p.payment] < anyCredit && found[p.payment] == 1 && foundBy[p.row] == 1
		}
	}
	for i := range rows {
		takeTurns(rows[i].Recorded, rows[i].neighbor())
	}
	for _, p := range closest {
		if (p.row.Held || p.row.Recorded != nil) && p.foundIn > reached[p.payment] &&
			(p.account != otherNeighbor && p.foundIn != neverFound || p.account == ownAccount && overpays[p.row]) {
			p.row.Recorded = append(p.row.Recorded, recorded[p.payment])
		}
	}
	for i := range rows {
		row := &rows[i]
		for _, p := range row.Recorded {
			row.offerLink(p)
		}
	}
	for _, p := range pairs {
		p.row.offerLink(recorded[p.payment])
	}
	return nil
}

// takeTurns puts the first payment of each neighbor before the second one of any,
// and so on. In each turn, the credit's own neighbor comes first. The preview has
// room for few payments, and many of one kind would hide the right one of another.
func takeTurns(payments []store.RecordedPayment, own int64) {
	count, place := make(map[int64]int), make(map[int64]int)
	for _, p := range payments {
		count[p.NeighborID]++
		place[p.ID] = 2 * count[p.NeighborID]
		if p.NeighborID == own {
			place[p.ID]--
		}
	}
	slices.SortStableFunc(payments, func(a, b store.RecordedPayment) int { return cmp.Compare(place[a.ID], place[b.ID]) })
}

// invoicesOpen returns what each invoice of an account still lacks. A missing one
// counts as paid.
type invoicesOpen func(yearID, neighborID int64) (map[int64]decimal.Decimal, error)

// yearAccount is the account of a neighbor in a year.
type yearAccount struct{ yearID, neighborID int64 }

func (r paymentImportRow) account() yearAccount { return yearAccount{r.YearID, r.NeighborID} }

// invoiceRoom is what the invoices of an account still lack, by invoice. 0 is all
// of them together, as for a credit that names no invoice.
type invoiceRoom map[int64]decimal.Decimal

func (m invoiceRoom) fits(row *paymentImportRow) bool {
	return !m[0].LessThan(row.Txn.Amount) && !m[row.InvoiceID].LessThan(row.Txn.Amount)
}

func (m invoiceRoom) take(row *paymentImportRow) {
	m[0] = m[0].Sub(row.Txn.Amount)
	if row.InvoiceID != 0 {
		m[row.InvoiceID] = m[row.InvoiceID].Sub(row.Txn.Amount)
	}
}

// invoiceRooms returns the room next to the confirmed credits, for the accounts of
// the credits that have recorded payments.
func invoiceRooms(rows []paymentImportRow, recorded []store.RecordedPayment, open invoicesOpen) (map[yearAccount]invoiceRoom, error) {
	rooms := make(map[yearAccount]invoiceRoom)
	hasRecorded := make(map[yearAccount]bool)
	for _, p := range recorded {
		hasRecorded[yearAccount{p.YearID, p.NeighborID}] = true
	}
	for i := range rows {
		row := &rows[i]
		key := row.account()
		if !hasRecorded[key] || !row.mayBeRecorded() && !row.Confirmed {
			continue
		}
		if rooms[key] == nil {
			invoices, err := open(key.yearID, key.neighborID)
			if err != nil {
				return nil, err
			}
			rooms[key] = invoiceRoom{0: decimal.Zero}
			for id, amount := range invoices {
				rooms[key][id], rooms[key][0] = amount, rooms[key][0].Add(amount)
			}
		}
		if row.Confirmed {
			rooms[key].take(row)
		}
	}
	return rooms, nil
}
