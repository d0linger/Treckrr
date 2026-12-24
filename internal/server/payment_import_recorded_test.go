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
// may already be recorded by hand. Neighbors are 1 and 2, the year is 7.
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
	imported := credit("2026-06-02", "100", 1)
	imported.AlreadyImported = true
	payment := func(id, neighborID int64, on, amount string) store.RecordedPayment {
		return store.RecordedPayment{ID: id, YearID: 7, NeighborID: neighborID, PaidOn: day(on), Amount: decimal.RequireFromString(amount)}
	}
	lastYear := payment(1, 1, "2026-01-05", "200")
	lastYear.YearID = 6
	for _, tc := range []struct {
		name     string
		rows     []paymentImportRow
		recorded []store.RecordedPayment
		open     string
		want     []string // per row: booked, held by a payment, or open; then the links
	}{
		{"nothing recorded", []paymentImportRow{credit("2026-06-02", "100", 1), credit("2026-06-02", "100", 0)}, nil, "0",
			[]string{"booked []", "open []"}},
		{"two weeks before", []paymentImportRow{credit("2026-06-15", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-01", "100")}, "500", []string{"held by 1 [1]"}},
		{"the installment before", []paymentImportRow{credit("2026-06-16", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-01", "100")}, "500", []string{"booked [1]"}},
		{"recorded at the end of the year", []paymentImportRow{credit("2026-02-01", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-12-30", "100")}, "500", []string{"held by 1 [1]"}},
		{"no date", []paymentImportRow{credit("", "100", 1), credit("", "50", 1)},
			[]store.RecordedPayment{payment(1, 1, "2020-01-01", "100")}, "500", []string{"held by 1 [1]", "booked []"}},
		{"the closest credit of two", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100")}, "500", []string{"booked [1]", "held by 1 [1]"}},
		{"one payment each", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-20", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-21", "100"), payment(2, 1, "2026-06-22", "100")}, "500",
			[]string{"held by 2 [1 2]", "held by 1 [1 2]"}},
		{"another neighbor's payment", []paymentImportRow{credit("2026-06-01", "100", 1), credit("2026-06-01", "100", 0)},
			[]store.RecordedPayment{payment(1, 2, "2026-06-01", "100")}, "0", []string{"booked []", "open [1]"}},
		{"already imported", []paymentImportRow{imported}, []store.RecordedPayment{payment(1, 1, "2026-06-02", "100")}, "0",
			[]string{"booked []"}},
		{"other amount within a month", []paymentImportRow{credit("2026-06-01", "280", 1), credit("2026-06-20", "50", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-07-02", "277.2")}, "500", []string{"booked []", "held by 1 []"}},
		{"the same amount goes first", []paymentImportRow{credit("2026-06-03", "50", 1), credit("2026-06-15", "100", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-04", "100")}, "500", []string{"booked []", "held by 1 [1]"}},
		{"other amount, paid long ago", []paymentImportRow{credit("2026-06-01", "280", 1), credit("2026-06-02", "20", 1)},
			[]store.RecordedPayment{payment(1, 1, "2026-01-05", "100"), payment(2, 1, "2026-02-01", "200")}, "20", []string{"held by 2 []", "booked []"}},
		{"other amount, another year's account", []paymentImportRow{credit("2026-06-01", "300", 1)},
			[]store.RecordedPayment{lastYear}, "0", []string{"booked []"}},
		{"at most five links", []paymentImportRow{credit("2026-06-01", "100", 0)},
			[]store.RecordedPayment{payment(1, 1, "2026-06-07", "100"), payment(2, 1, "2026-06-02", "100"), payment(3, 2, "2026-06-03", "100"),
				payment(4, 1, "2026-06-04", "100"), payment(5, 1, "2026-06-05", "100"), payment(6, 1, "2026-06-06", "100")}, "0",
			[]string{"open [2 3 4 5 6]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := slices.Clone(tc.rows)
			err := holdRecorded(rows, tc.recorded, func(row paymentImportRow) (decimal.Decimal, error) {
				if row.target() != "1-7-71" {
					t.Errorf("asked for %s", row.target())
				}
				return decimal.RequireFromString(tc.open), nil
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
		func(paymentImportRow) (decimal.Decimal, error) { return decimal.Zero, failed }); !errors.Is(err, failed) {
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
