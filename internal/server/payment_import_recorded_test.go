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
	imported := credit("2026-06-02", "100", 1)
	imported.AlreadyImported = true
	payment := func(id, neighborID int64, on, amount string) store.RecordedPayment {
		return store.RecordedPayment{ID: id, YearID: 7, NeighborID: neighborID, PaidOn: day(on), Amount: decimal.RequireFromString(amount)}
	}
	lastYear := payment(1, 1, "2026-01-05", "200")
	lastYear.YearID = 6
	type open map[int64]string // what each invoice still lacks; a missing one is paid
	for _, tc := range []struct {
		name     string
		rows     []paymentImportRow
		recorded []store.RecordedPayment
		open     open
		want     []string // per row: booked, held by a payment, or open; then the links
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
		{"the closest credit of two", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100")}, open{71: "500"}, []string{"booked [1]", "held by 1 [1]"}},
		{"one payment each", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100"), payment(2, 1, "2026-06-22", "100")}, open{71: "500"},
			[]string{"held by 2 [1 2]", "held by 1 [1 2]"}},
		{"another neighbor's payment", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-01", "100", 0)},
			[]store.RecordedPayment{payment(1, 2, "2026-06-01", "100")}, nil, []string{"booked []", "open [1]"}},
		{"already imported", []paymentImportRow{imported}, []store.RecordedPayment{payment(1, 1, "2026-06-02", "100")}, nil,
			[]string{"booked []"}},
		{"other amount within a month", []paymentImportRow{credit("2026-05-31", "280", 1), credit("2026-06-01", "280", 1), credit("2026-06-20", "50", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-07-02", "277.2")}, open{71: "500"}, []string{"booked []", "held by 1 []", "held by 1 []"}},
		{"the same amount goes first", []paymentImportRow{credit("2026-06-03", "50", 1), credit("2026-06-15", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-04", "100")}, open{71: "500"}, []string{"booked []", "held by 1 [1]"}},
		{"other amount, paid long ago", []paymentImportRow{credit("2026-06-01", "280", 1), credit("2026-06-02", "20", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-01-05", "100"), payment(2, 1, "2026-02-01", "200")}, open{71: "20"},
			[]string{"held by 2 []", "booked []"}},
		{"other amount, another year's account", []paymentImportRow{credit("2026-06-01", "300", 1)},
			[]store.RecordedPayment{lastYear}, nil, []string{"booked []"}},
		{"paid in two parts", []paymentImportRow{credit("2026-06-01", "200", 1), credit("2026-06-10", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-12", "300")}, nil, []string{"held by 1 []", "held by 1 []"}},
		{"two of three installments recorded together", []paymentImportRow{credit("2026-04-01", "100", 1), credit("2026-05-01", "100", 1), credit("2026-06-01", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-05-10", "200")}, open{71: "100"}, []string{"held by 1 []", "held by 1 []", "booked []"}},
		{"installments recorded together, more to come", []paymentImportRow{credit("2026-03-01", "100", 1), credit("2026-04-01", "100", 1), credit("2026-05-01", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-30", "200")}, open{71: "500"}, []string{"booked []", "held by 1 []", "held by 1 []"}},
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
					got = fmt.Sprint("held by ", row.Recorded.ID)
				}
				links := []int64{}
				for _, p := range row.Links {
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
	for _, tc := range []struct {
		name   string
		row    paymentImportRow
		choice string
		want   string
	}{
		{"left open", held, "", "waiting"},
		{"linked", held, "link-9", "linked to 9 on 1/8"},
		{"linked to another payment", held, "link-8", "changed"},
		{"additional money", held, "extra-1-7-5", "booked on 1/7 for 5 manuell"},
		{"additional money, no longer held", base, "extra-1-7-5", "booked on 1/7 for 5 manuell"},
		{"additional money, other assignment", held, "extra-1-7-6", "changed"},
		{"invoice chosen by hand, held since", held, "5", "booked on 1/7 for 5 manuell"},
		{"automatic, held since", held, "auto-1-7-5", "changed"},
		{"automatic", base, "auto-1-7-5", "booked on 1/7 for 5 Referenz"},
		{"left open, no longer held", base, "", "open"},
		{"nothing found", paymentImportRow{Txn: bankimport.Txn{Hash: "h"}}, "extra-0-0-0", "changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := tc.row
			row.confirm(url.Values{assignField + "h": {tc.choice}}, issued)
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
