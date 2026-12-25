package server

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/bankimport"
	"github.com/d0linger/treckrr/internal/store"
)

// TestHoldRecorded pins which credits wait for the operator because their money
// may already be recorded by hand. Neighbors are 1 and 2, the years 7 and 8, and
// invoice 71 is the one of neighbor 1 in year 7 (171 is a second one).
func TestHoldRecorded(t *testing.T) {
	day := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	credit := func(on, amount string, neighborID int64) paymentImportRow {
		row := paymentImportRow{Txn: bankimport.Txn{Amount: decimal.RequireFromString(amount)}}
		if on != "" {
			row.Txn.Date = day(on)
		}
		if neighborID != 0 {
			row.assign(store.InvoiceRefTarget{ID: 70 + neighborID, YearID: 7, NeighborID: neighborID}, "Referenz")
		}
		return row
	}
	nextYear := func(on, amount string) paymentImportRow {
		row := credit(on, amount, 0)
		row.assign(store.InvoiceRefTarget{ID: 81, YearID: 8, NeighborID: 1}, "Referenz")
		return row
	}
	byIBAN := func(on, amount string) paymentImportRow {
		row := credit(on, amount, 0)
		row.assign(store.InvoiceRefTarget{YearID: 7, NeighborID: 1}, "IBAN")
		return row
	}
	paidBy := func(row paymentImportRow, neighborID int64) paymentImportRow {
		row.Payer = neighborID
		return row
	}
	imported := credit("2026-06-02", "100", 1)
	imported.AlreadyImported = true
	payment := func(id, neighborID int64, on, amount string) store.RecordedPayment {
		return store.RecordedPayment{ID: id, YearID: 7, NeighborID: neighborID, PaidOn: day(on), Amount: decimal.RequireFromString(amount)}
	}
	otherYear := func(p store.RecordedPayment) store.RecordedPayment {
		p.YearID = 6
		return p
	}
	june2025 := otherYear(payment(3, 1, "2026-06-04", "200"))
	type open map[int64]string // what each invoice still lacks; a missing one is paid
	for _, tc := range []struct {
		name     string
		rows     []paymentImportRow
		recorded []store.RecordedPayment
		open     open
		want     []string // per row: booked, held by payments, or open; then the links
	}{
		{"nothing recorded", []paymentImportRow{credit("2026-06-02", "100", 1), credit("2026-06-02", "100", 0)}, nil, nil,
			[]string{"booked []", "open []"}},
		{"two weeks before", []paymentImportRow{credit("2026-06-15", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-01", "100")}, open{71: "500"}, []string{"held by 1 [1]"}},
		{"the installment before", []paymentImportRow{credit("2026-06-16", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-01", "100")}, open{71: "500"}, []string{"booked [1]"}},
		{"recorded at the end of the year", []paymentImportRow{credit("2026-02-01", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-12-30", "100")}, open{71: "500"}, []string{"held by 1 [1]"}},
		{"no date", []paymentImportRow{credit("", "100", 1), credit("", "50", 1)},
			[]store.RecordedPayment{payment(1, 1, "2020-01-01", "100")}, open{71: "500"}, []string{"held by 1 [1]", "booked []"}},
		{"either credit of two", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100")}, open{71: "500"}, []string{"held by 1 [1]", "held by 1 [1]"}},
		{"either credit of two, before and after", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-15", "100", 1), credit("2026-07-01", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-10", "100")}, open{71: "500"}, []string{"held by 1 [1]", "held by 1 [1]", "booked [1]"}},
		{"one payment each", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100"), payment(2, 1, "2026-06-22", "100")}, open{71: "500"},
			[]string{"held by 1 2 [1 2]", "held by 1 2 [1 2]"}},
		{"two payments, one credit of their amount", []paymentImportRow{credit("2026-06-01", "103", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100"), payment(2, 1, "2026-06-22", "100")}, open{71: "500"},
			[]string{"held by 1 2 []", "held by 1 2 [1 2]"}},
		{"three payments, two credits of their amount", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-20", "100", 1), credit("2026-06-30", "103", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-05-25", "100"), payment(2, 1, "2026-06-07", "100"), payment(3, 1, "2026-06-21", "100")}, open{71: "500"},
			[]string{"held by 2 1 3 [2 1 3]", "held by 3 2 [3 2 1]", "held by 3 []"}},
		{"another year's payment may be the credit of its amount", []paymentImportRow{credit("2026-06-10", "103", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100"), otherYear(payment(2, 1, "2026-06-22", "100"))}, open{71: "500"},
			[]string{"held by 1 2 []", "held by 1 2 [1 2]"}},
		{"another neighbor's payment may be the credit of its amount", []paymentImportRow{byIBAN("2026-06-02", "100"), byIBAN("2026-06-04", "103")},
			[]store.RecordedPayment{payment(1, 1, "2026-06-05", "100"), payment(2, 2, "2026-06-03", "100")}, open{71: "500"},
			[]string{"held by 1 2 [1 2]", "held by 1 []"}},
		{"a payment for two transfers may be the credit of its amount", []paymentImportRow{credit("2026-06-01", "50", 1), credit("2026-06-02", "100", 1), credit("2026-06-18", "103", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-03", "150"), payment(2, 1, "2026-06-20", "100")}, open{71: "500"},
			[]string{"held by 1 2 []", "held by 2 1 [2]", "held by 2 []"}},
		{"the other one of two payments was recorded long before", []paymentImportRow{credit("2026-06-06", "100", 1), credit("2026-06-17", "103", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-05-28", "100"), payment(2, 1, "2026-06-08", "100")}, nil,
			[]string{"held by 2 1 [2 1]", "held by 2 1 []"}},
		{"another amount recorded long before, one credit too many", []paymentImportRow{credit("2026-06-03", "50", 1), credit("2026-06-04", "50", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-05", "50"), payment(2, 1, "2026-05-10", "52")}, nil,
			[]string{"held by 1 2 [1]", "held by 1 2 [1]"}},
		{"recorded long before, next to another neighbor's payment", []paymentImportRow{byIBAN("2026-06-02", "103")},
			[]store.RecordedPayment{payment(1, 1, "2026-05-14", "102"), payment(2, 2, "2026-06-03", "103")}, nil, []string{"held by 2 1 [2]"}},
		{"recorded long before, next to a small one", []paymentImportRow{credit("2026-06-02", "103", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-05-14", "102"), payment(2, 1, "2026-06-04", "5")}, nil, []string{"held by 2 1 []"}},
		{"only each other", []paymentImportRow{credit("2026-06-04", "50", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-05", "50"), payment(2, 1, "2026-03-10", "80")}, nil, []string{"held by 1 [1]"}},
		{"another neighbor's payment", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-01", "100", 0)},
			[]store.RecordedPayment{payment(1, 2, "2026-06-01", "100")}, nil, []string{"booked []", "open [1]"}},
		{"paid for another neighbor", []paymentImportRow{byIBAN("2026-06-02", "50"), byIBAN("2026-05-20", "50"), byIBAN("2026-06-02", "60")},
			[]store.RecordedPayment{payment(1, 2, "2026-06-03", "50")}, nil, []string{"held by 1 [1]", "held by 1 [1]", "booked []"}},
		{"paid for another neighbor, too long ago or too late", []paymentImportRow{byIBAN("2026-05-02", "50"), byIBAN("2026-06-18", "50")},
			[]store.RecordedPayment{payment(1, 2, "2026-06-03", "50")}, nil, []string{"booked [1]", "booked [1]"}},
		{"the other neighbor paid the amount as well", []paymentImportRow{byIBAN("2026-06-02", "50"), credit("2026-05-20", "50", 2)},
			[]store.RecordedPayment{payment(1, 2, "2026-06-03", "50")}, nil, []string{"booked [1]", "held by 1 [1]"}},
		{"the other neighbor paid another amount", []paymentImportRow{byIBAN("2026-06-02", "50"), credit("2026-05-20", "49", 2)},
			[]store.RecordedPayment{payment(1, 2, "2026-06-03", "50")}, open{72: "500"}, []string{"held by 1 [1]", "held by 1 []"}},
		{"recorded for the payer, but names the invoice of another neighbor", []paymentImportRow{paidBy(credit("2026-06-02", "50", 1), 2), paidBy(credit("2026-06-02", "50", 1), 3)},
			[]store.RecordedPayment{payment(1, 2, "2026-06-03", "50")}, nil, []string{"held by 1 [1]", "booked []"}},
		{"paid for another neighbor, no date", []paymentImportRow{byIBAN("", "50")},
			[]store.RecordedPayment{payment(1, 2, "2026-06-03", "50")}, nil, []string{"booked [1]"}},
		{"a payment of its amount for another neighbor, another amount on its own account", []paymentImportRow{byIBAN("2026-06-02", "52")},
			[]store.RecordedPayment{payment(1, 1, "2026-06-05", "51.98"), payment(2, 2, "2026-06-03", "52")}, nil, []string{"held by 1 2 [2]"}},
		{"its amount on every account", []paymentImportRow{byIBAN("2026-06-02", "200")},
			[]store.RecordedPayment{payment(2, 2, "2026-06-03", "200"), june2025, payment(4, 1, "2026-06-05", "200")}, nil, []string{"held by 4 3 2 [4 3 2]"}},
		{"already imported", []paymentImportRow{imported}, []store.RecordedPayment{payment(1, 1, "2026-06-02", "100")}, nil,
			[]string{"booked []"}},
		{"other amount", []paymentImportRow{credit("2026-01-31", "280", 1), credit("2026-07-16", "50", 1), credit("2026-07-17", "50", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-07-02", "277.2")}, open{71: "500"}, []string{"held by 1 []", "held by 1 []", "booked []"}},
		{"other amount within a month on another year's account", []paymentImportRow{nextYear("2026-05-31", "280"), nextYear("2026-06-01", "280")},
			[]store.RecordedPayment{payment(1, 1, "2026-07-02", "277.2")}, open{81: "600"}, []string{"booked []", "held by 1 []"}},
		{"the same amount goes first", []paymentImportRow{credit("2026-06-03", "50", 1), credit("2026-06-15", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-04", "100")}, open{71: "500"}, []string{"booked []", "held by 1 [1]"}},
		{"other amount, paid long ago", []paymentImportRow{credit("2026-06-01", "280", 1), credit("2026-06-02", "20", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-01-05", "100"), payment(2, 1, "2026-02-01", "200")}, open{71: "20"},
			[]string{"held by 2 1 []", "booked []"}},
		{"other amount, another year's account", []paymentImportRow{credit("2026-06-01", "300", 1)},
			[]store.RecordedPayment{otherYear(payment(1, 1, "2026-01-05", "200"))}, nil, []string{"booked []"}},
		{"paid in two parts", []paymentImportRow{credit("2026-06-01", "200", 1), credit("2026-06-10", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-12", "300")}, nil, []string{"held by 1 []", "held by 1 []"}},
		{"two of three installments recorded together", []paymentImportRow{credit("2026-04-01", "100", 1), credit("2026-05-01", "100", 1), credit("2026-06-01", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-05-10", "200")}, open{71: "100"}, []string{"held by 1 []", "held by 1 []", "booked []"}},
		{"installments recorded together, more to come", []paymentImportRow{credit("2026-03-01", "100", 1), credit("2026-04-01", "100", 1), credit("2026-05-01", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-30", "200")}, open{71: "500"}, []string{"held by 1 []", "held by 1 []", "held by 1 []"}},
		{"another amount for the next invoice is closer", []paymentImportRow{byIBAN("2026-06-01", "60"), byIBAN("2026-06-06", "104")},
			[]store.RecordedPayment{payment(1, 1, "2026-06-05", "52")}, open{171: "200"}, []string{"held by 1 []", "held by 1 []"}},
		{"recorded together on another year's account", []paymentImportRow{nextYear("2026-04-01", "100"), nextYear("2026-06-01", "100")},
			[]store.RecordedPayment{payment(1, 1, "2026-06-30", "200")}, open{81: "500"}, []string{"booked []", "held by 1 []"}},
		{"no date goes last", []paymentImportRow{credit("", "100", 1), credit("", "100", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-01-01", "100")}, open{71: "100"}, []string{"held by 1 [1]", "held by 1 [1]", "booked [1]"}},
		{"the same amount in two years", []paymentImportRow{credit("2026-06-01", "300", 1), nextYear("2026-06-20", "300")},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "300")}, open{81: "300"}, []string{"held by 1 [1]", "booked [1]"}},
		{"by IBAN for all invoices", []paymentImportRow{byIBAN("2026-06-01", "100"), byIBAN("2026-06-20", "100")},
			[]store.RecordedPayment{payment(1, 1, "2026-01-01", "500")}, open{71: "60", 171: "60"}, []string{"held by 1 []", "booked []"}},
		{"by IBAN next to a named invoice", []paymentImportRow{credit("2026-06-01", "100", 1), byIBAN("2026-06-10", "100"), byIBAN("2026-06-20", "100")},
			[]store.RecordedPayment{payment(1, 1, "2026-01-01", "500")}, open{71: "100", 171: "100"}, []string{"held by 1 []", "booked []", "booked []"}},
		{"at most five links", []paymentImportRow{credit("2026-06-01", "100", 0)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-07", "100"), payment(2, 1, "2026-06-02", "100"), payment(3, 2, "2026-06-03", "100"),
				payment(4, 1, "2026-06-04", "100"), payment(5, 1, "2026-06-05", "100"), payment(6, 1, "2026-06-06", "100")}, nil,
			[]string{"open [2 3 4 5 6]"}},
		{"the payment that holds a credit is among the links", []paymentImportRow{byIBAN("2026-06-02", "50")},
			[]store.RecordedPayment{payment(1, 1, "2026-01-03", "50"), payment(2, 1, "2026-02-03", "50"), payment(3, 1, "2026-03-03", "50"),
				payment(4, 1, "2026-04-03", "50"), payment(5, 1, "2026-05-03", "50"), payment(6, 2, "2026-06-03", "50")}, open{71: "500"},
			[]string{"held by 6 [6 5 4 3 2]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := slices.Clone(tc.rows)
			err := holdRecorded(rows, tc.recorded, func(yearID, neighborID int64) (map[int64]decimal.Decimal, error) {
				lacks := make(map[int64]decimal.Decimal)
				for id, amount := range tc.open {
					if id%100 == yearID*10+neighborID {
						lacks[id] = decimal.RequireFromString(amount)
					}
				}
				return lacks, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for i, row := range rows {
				got := "open"
				switch {
				case row.Matched:
					got = "booked"
				case row.Recorded != nil:
					got = "held by"
					for _, p := range row.Recorded {
						got = fmt.Sprint(got, " ", p.ID)
					}
				}
				links := []int64{}
				for _, p := range row.LinksShown() {
					links = append(links, p.ID)
				}
				if got = fmt.Sprint(got, " ", links); got != tc.want[i] {
					t.Errorf("credit %d is %s, want %s", i+1, got, tc.want[i])
				}
			}
		})
	}
	failed := errors.New("no balance")
	if err := holdRecorded([]paymentImportRow{credit("2026-06-01", "300", 1)}, []store.RecordedPayment{payment(1, 1, "2026-01-01", "200")},
		func(int64, int64) (map[int64]decimal.Decimal, error) { return nil, failed }); !errors.Is(err, failed) {
		t.Errorf("a failed balance query is not reported: %v", err)
	}
}

// TestRecordedMoneyIsBookedOnce plays through many small accounts: some of their
// transfers are already recorded, two of them perhaps as one payment, the others
// are new money. An operator who answers truthfully must never book a recorded
// transfer again, and no new money may get lost without a word.
func TestRecordedMoneyIsBookedOnce(t *testing.T) {
	type payment struct {
		day, amount        int
		neighborID, yearID int64
	}
	type transfer struct {
		day, amount int
		recorded    int // number of the payment that it is, 0 for new money
	}
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	check := func(transfers []transfer, payments []payment, byIBAN bool, invoices []int) (held int) {
		t.Helper()
		by, recorded, paid := store.MatchReference, []store.RecordedPayment{}, 0
		if byIBAN {
			by = store.MatchIBAN
		}
		for i, p := range payments {
			recorded = append(recorded, store.RecordedPayment{ID: int64(i + 1), YearID: p.yearID, NeighborID: p.neighborID, PaidOn: start.AddDate(0, 0, p.day), Amount: decimal.NewFromInt(int64(p.amount))})
			if p.neighborID == 1 && p.yearID == 7 {
				paid += p.amount
			}
		}
		run := func(choices url.Values) []paymentImportRow {
			rows := make([]paymentImportRow, len(transfers))
			for i, tr := range transfers {
				rows[i].Txn = bankimport.Txn{Hash: fmt.Sprint(i), Date: start.AddDate(0, 0, tr.day), Amount: decimal.NewFromInt(int64(tr.amount))}
				target := store.InvoiceRefTarget{YearID: 7, NeighborID: 1}
				if !byIBAN {
					target.ID = 71
					if tr.recorded == 0 && len(invoices) > 1 {
						target.ID = 171
					}
				}
				rows[i].assign(target, by)
				rows[i].Additional = choices.Get(assignField+rows[i].Txn.Hash) == rows[i].Extra()
			}
			err := holdRecorded(rows, recorded, func(int64, int64) (map[int64]decimal.Decimal, error) {
				lacks, rest := make(map[int64]decimal.Decimal), paid
				for i, total := range invoices {
					used := min(rest, total)
					rest -= used
					lacks[int64(71+100*i)] = decimal.NewFromInt(int64(total - used))
				}
				return lacks, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return rows
		}
		form := url.Values{}
		for i, row := range run(nil) {
			choice := row.Choice()
			if !row.Matched {
				held++
				// Money that is none of the named payments looks new.
				if !slices.ContainsFunc(row.RecordedShown(), func(p store.RecordedPayment) bool { return p.ID == int64(transfers[i].recorded) }) {
					choice = row.Extra()
				}
			}
			form.Set(assignField+row.Txn.Hash, choice)
		}
		for i, row := range run(form) {
			row.confirm(form, nil)
			problem := ""
			switch isNew := transfers[i].recorded == 0; {
			case !isNew && row.Matched:
				problem = "booked again"
			case isNew && !row.Matched && row.Recorded == nil:
				problem = "neither booked nor waiting"
			}
			if problem != "" {
				t.Errorf("%+v, recorded as %+v, by IBAN %v, invoices %v: transfer %d is %s", transfers, payments, byIBAN, invoices, i+1, problem)
			}
		}
		return held
	}
	accounts, held := 0, 0
	for _, late := range []int{0, 5, 12, 19, 30, 40, 90} { // days from the transfer to the recorded payment
		for _, byIBAN := range []bool{false, true} {
			for _, day := range []int{0, 15, 31, 45} { // of another transfer, which is new money
				for _, other := range []int{40, 100, 150} {
					// "Als bezahlt" records what was open, and people round up.
					for _, sent := range []int{98, 100, 103, 120} {
						for _, invoices := range [][]int{{100, other}, {500}, {100, 500}} {
							accounts++
							held += check([]transfer{{20, sent, 1}, {day, other, 0}}, []payment{{20 + late, 100, 1, 7}}, byIBAN, invoices)
						}
					}
					// Two transfers recorded as one payment.
					for _, first := range []int{60, 100} {
						for _, invoices := range [][]int{{200, other}, {500}} {
							accounts++
							held += check([]transfer{{5, first, 1}, {20, 200 - first, 1}, {day, other, 0}}, []payment{{20 + late, 200, 1, 7}}, byIBAN, invoices)
						}
					}
				}
			}
		}
	}
	// The amount of a payment is that of a transfer which is another payment, on
	// whatever account that one is.
	for _, second := range []payment{{0, 100, 1, 7}, {0, 100, 1, 6}, {0, 100, 2, 7}, {0, 150, 1, 7}} {
		for _, day := range []int{0, 10, 30} {
			for _, late := range [][2]int{{0, 0}, {1, 20}, {20, 1}, {-10, 5}, {5, -10}, {-10, -10}, {30, 30}} {
				for _, sent := range []int{98, 103} {
					for _, byIBAN := range []bool{false, true} {
						if second.neighborID != 1 && !byIBAN {
							continue // the text names the neighbor whom the money is for
						}
						for _, invoices := range [][]int{{500}, {100}, {250, 40}} {
							transfers := []transfer{{day, sent, 1}, {15, 100, 2}, {20, 40, 0}}
							if second.amount == 150 {
								transfers = append(transfers, transfer{12, 50, 2})
							}
							second.day = 15 + late[1]
							accounts++
							held += check(transfers, []payment{{day + late[0], 100, 1, 7}, second}, byIBAN, invoices)
						}
					}
				}
			}
		}
	}
	if accounts < 2500 || held == 0 {
		t.Errorf("%d accounts with %d waiting credits prove nothing", accounts, held)
	}
}

// TestImportedElsewhere: a credit counts as imported from another file by its
// amount, its day and whom it concerns.
func TestImportedElsewhere(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 6, n, 0, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		name       string
		iban       string // of the payer in this file
		imported   string // the same for the credit on the account of neighbor 1
		byHand     bool   // the operator chose that account
		neighborID int64
		want       bool
	}{
		{"same neighbor from two accounts", "A", "B", false, 1, true},
		{"another neighbor", "A", "", false, 2, false},
		{"another neighbor, chosen by hand", "A", "", true, 2, true},
		{"another neighbor, chosen by hand, no account here", "", "A", true, 2, true},
		{"another neighbor, the payer's account", "A", "A", false, 2, true},
		{"another neighbor, chosen by hand, another payer", "A", "B", true, 2, false},
		{"unknown payer", "", "", false, 0, true},
	} {
		credit := bankimport.Txn{Date: day(10), Amount: decimal.RequireFromString("100"), IBAN: tc.iban}
		others := []store.ImportedCredit{{NeighborID: 1, Date: day(10), Amount: credit.Amount, PayerIBAN: tc.imported, ByHand: tc.byHand}}
		if got := importedElsewhere(credit, tc.neighborID, others) != nil; got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	// Of several, the preview names the one on the same account, then the closest.
	credit := bankimport.Txn{Date: day(10), Amount: decimal.RequireFromString("100")}
	others := []store.ImportedCredit{{NeighborID: 1, Date: day(7), Amount: credit.Amount}, {NeighborID: 2, Date: day(10), Amount: credit.Amount, ByHand: true},
		{NeighborID: 1, Date: day(12), Amount: credit.Amount}}
	if got := importedElsewhere(credit, 1, others); got != &others[2] {
		t.Errorf("credit of neighbor 1: %+v", got)
	}
	if got := importedElsewhere(credit, 0, others); got != &others[1] {
		t.Errorf("credit of an unknown payer: %+v", got)
	}
	imported := []store.ImportedCredit{{NeighborID: 1, Date: day(10), Amount: decimal.RequireFromString("100")}}
	for _, tc := range []struct {
		name       string
		on         time.Time
		amount     string
		neighborID int64
		want       bool
	}{
		{"same day", day(10), "100.00", 1, true},
		{"five days before", day(5), "100", 1, true},
		{"five days after", day(15), "100", 1, true},
		{"six days before", day(4), "100", 1, false},
		{"six days after", day(16), "100", 1, false},
		{"another amount", day(10), "100.01", 1, false},
		{"no date", time.Time{}, "100", 1, false},
	} {
		if got := importedElsewhere(bankimport.Txn{Date: tc.on, Amount: decimal.RequireFromString(tc.amount)}, tc.neighborID, imported) != nil; got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestConfirmRecorded: the commit accepts only what the preview could offer for
// a credit that may already be recorded.
func TestConfirmRecorded(t *testing.T) {
	recorded := store.RecordedPayment{ID: 9, YearID: 8, NeighborID: 1, NeighborName: "Testnachbar"}
	invoice := store.InvoiceRefTarget{ID: 5, YearID: 7, NeighborID: 1, Number: "2026-005"}
	issued := map[int64]store.InvoiceRefTarget{5: invoice}
	base := paymentImportRow{Txn: bankimport.Txn{Hash: "h"}, Links: []store.RecordedPayment{recorded}}
	base.assign(invoice, "Referenz")
	held := base
	held.hold(recorded)
	doubtful := paymentImportRow{Txn: base.Txn, Concerns: 1, MaybeImported: true, Links: base.Links}
	warned := doubtful
	warned.Txn.Hash = "warned"
	many := held
	for id := int64(11); id <= 20; id++ { // another choice may have moved the shown one down
		many.Links = append(many.Links, store.RecordedPayment{ID: id, YearID: 8, NeighborID: 1})
	}
	for _, tc := range []struct {
		name   string
		row    paymentImportRow
		choice string
		want   string
	}{
		{"left open", held, "", "waiting"},
		{"linked", held, "link-9", "linked to 9 on 1/8"},
		{"linked to another payment", held, "link-8", "changed"},
		{"linked, no longer shown", many, "link-20", "linked to 20 on 1/8"},
		{"additional money", held, "extra-1-7-5", "booked on 1/7 for 5 manuell"},
		{"additional money, no longer held", base, "extra-1-7-5", "booked on 1/7 for 5 manuell"},
		{"additional money, other assignment", held, "extra-1-7-6", "changed"},
		{"invoice chosen by hand, held since", held, "5", "booked on 1/7 for 5 manuell"},
		{"automatic, held since", held, "auto-1-7-5", "waiting"},
		{"automatic, held since on another account", held, "auto-1-8-5", "changed"},
		{"automatic", base, "auto-1-7-5", "booked on 1/7 for 5 Referenz"},
		{"left open, no longer held", base, "", "open"},
		{"nothing found", paymentImportRow{Txn: bankimport.Txn{Hash: "h"}}, "extra-0-0-0", "changed"},
		{"chosen by hand, maybe imported", warned, "5", "booked on 1/7 for 5 manuell"},
		{"linked, maybe imported", warned, "link-9", "linked to 9 on 1/8"},
		{"chosen by hand, imported since", doubtful, "5", "changed"},
		{"linked, imported since", doubtful, "link-9", "changed"},
		{"automatic, imported since", doubtful, "auto-1-7-5", "changed"},
		{"left open, imported since", doubtful, "", "open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := tc.row
			row.confirm(url.Values{assignField + row.Txn.Hash: {tc.choice}, warnedField + "warned": {"1"}}, issued)
			if row.Concerns != tc.row.Concerns && row.NeighborID == 0 {
				t.Error("the row forgets whom the credit concerns")
			}
			got := "open"
			switch {
			case row.Changed:
				got = "changed"
			case row.LinkTo != 0:
				got = fmt.Sprintf("linked to %d on %d/%d", row.LinkTo, row.NeighborID, row.YearID)
			case row.Matched && row.Recorded != nil:
				got = "booked and waiting"
			case row.Matched:
				got = fmt.Sprintf("booked on %d/%d for %d %s", row.NeighborID, row.YearID, row.InvoiceID, row.MatchedBy)
			case row.Recorded != nil:
				got = "waiting"
			}
			if got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
		})
	}
}
