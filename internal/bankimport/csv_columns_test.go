package bankimport

import (
	"strings"
	"testing"
)

// TestCSVColumnChoiceKeepsHashes covers header orders whose date or reference
// used to come from the wrong column. The hashes are literals produced by the
// parser before that fix: a different one would book an imported credit again.
func TestCSVColumnChoiceKeepsHashes(t *testing.T) {
	for name, tc := range map[string]struct{ csv, date, reference, hash string }{
		"booking text before date": {
			"Buchungstext;Datum;Betrag (EUR);Verwendungszweck\nGutschrift;02.01.2026;100,00;RE-2026-0001\n",
			"2026-01-02", "RE-2026-0001", "5a02e7b222f0a63b72d403482673df34741f7b10bfc29a8dca1f87103cca48fe",
		},
		"blank reference before purpose": {
			"Buchungsdatum;Buchungstext;Betrag (EUR);Referenz;Verwendungszweck\n02.01.2026;Gutschrift;100,00;;RE-2026-0001\n",
			"2026-01-02", "RE-2026-0001", "615da1e01ddd45ed4aea01ad2e0a48f110dce87d511a67ad9c9eb81c0d1765a0",
		},
		"bank reference before purpose": {
			"Datum;Betrag;Zahlungsreferenz;Verwendungszweck\n02.01.2026;100,00;E2E-77;RE-2026-0001\n",
			"2026-01-02", "RE-2026-0001 · E2E-77", "3e3226b42ed8604bfb82e7f5bc7ca60bad91a64053d51a2f43b65ac6677d17ad",
		},
		"blank purpose": {
			"Datum;Betrag;Zahlungsreferenz;Verwendungszweck\n02.01.2026;100,00;RE-2026-0001;\n",
			"2026-01-02", "RE-2026-0001", "130ec07d2340b14e5162cf703565086afd2bb4cc65a980e1daadcc4bd3c9dc77",
		},
		"booking day before value date": {
			"Buchungstag;Valutadatum;Betrag;Verwendungszweck\n02.01.2026;05.01.2026;100,00;RE-2026-0001\n",
			"2026-01-02", "RE-2026-0001", "130ec07d2340b14e5162cf703565086afd2bb4cc65a980e1daadcc4bd3c9dc77",
		},
	} {
		t.Run(name, func(t *testing.T) {
			txns, err := ParseCSV([]byte(tc.csv))
			if err != nil || len(txns) != 1 {
				t.Fatalf("parsed %d credits, %v", len(txns), err)
			}
			got := txns[0]
			if got.Date.Format("2006-01-02") != tc.date || got.Reference != tc.reference {
				t.Errorf("date %s, reference %q, want %s, %q", got.Date.Format("2006-01-02"), got.Reference, tc.date, tc.reference)
			}
			if got.Hash != tc.hash {
				t.Errorf("hash = %s, want the one stored by earlier imports %s", got.Hash, tc.hash)
			}
		})
	}
}

// TestCSVAmountFormats: spellings banks use are read, and what stays unreadable
// is counted instead of disappearing.
func TestCSVAmountFormats(t *testing.T) {
	for in, want := range map[string]string{
		"1\u00a0234,56": "1234.56", "1\u202f234,56": "1234.56", "1'234.56": "1234.56", "1’234,56": "1234.56",
		"100,00 EUR": "100", "EUR 100,00": "100", "€ 5,50": "5.5", "5,50 €": "5.5", "-5,00 eur": "-5", "1.000,00 EUR": "1000",
	} {
		if got, ok := parseAmount(in); !ok || got.String() != want {
			t.Errorf("parseAmount(%q) = %s, %v, want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"1E5", "1E5 EUR", "10 USD", "EUR", "10 EUR 5", "zehn",
		"1.000 EUR", "€ 2.500", "1,000 EUR", "-1.000 €"} {
		if got, ok := parseAmount(in); ok {
			t.Errorf("parseAmount(%q) = %s, want rejection", in, got)
		}
	}
	const header = "Datum;Betrag;Verwendungszweck\n"
	txns, excluded, err := ParseStatement([]byte(header + "02.01.2026;100,00 EUR;a\n02.01.2026;zehn;b\n02.01.2026;-5,00;c\n;;Summe\n"))
	if err != nil || len(txns) != 1 || excluded != (Excluded{Unreadable: 1}) {
		t.Errorf("credits %d, excluded %+v, %v, want one credit and one unreadable row", len(txns), excluded, err)
	}
	if _, err := ParseCSV([]byte(header + "02.01.2026;zehn;b\n")); err == nil || !strings.Contains(err.Error(), "1 Zeile(n) haben einen unlesbaren Betrag") {
		t.Errorf("a file with only unreadable amounts reports %v", err)
	}
}
