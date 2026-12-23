package bankimport

import (
	"slices"
	"strings"
	"testing"
	"time"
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
			if ids := Hashes(txns); !slices.Contains(ids, tc.hash) {
				t.Errorf("ids = %v, want the one stored by earlier imports %s", ids, tc.hash)
			}
		})
	}
}

// TestCSVHashTellsCreditsApart: credits that differ in a column the old hash
// missed must not be taken for each other when they come in separate files.
func TestCSVHashTellsCreditsApart(t *testing.T) {
	parse := func(csv string) Txn {
		t.Helper()
		txns, err := ParseCSV([]byte(csv))
		if err != nil || len(txns) != 1 {
			t.Fatalf("parsed %d credits, %v", len(txns), err)
		}
		return txns[0]
	}
	const byDate = "Buchungstext;Datum;Betrag (EUR);Verwendungszweck\nGutschrift;%;100,00;RE-2026-0001\n"
	const byReference = "Buchungsdatum;Buchungstext;Betrag (EUR);Referenz;Verwendungszweck\n02.01.2026;Gutschrift;100,00;;%\n"
	const byName = "Datum;Betrag;Verwendungszweck;Auftraggeber-IBAN;Auftraggeber\n02.01.2026;100,00;Mähen;;%\n"
	for _, tc := range [][3]string{
		{byDate, "02.01.2026", "02.02.2026"}, {byReference, "RE-2026-0001", "RE-2026-0002"}, {byName, "Huber", "Maier"},
	} {
		first, second := parse(strings.Replace(tc[0], "%", tc[1], 1)), parse(strings.Replace(tc[0], "%", tc[2], 1))
		if first.legacyHash != second.legacyHash || first.legacyHash == "" {
			t.Errorf("%s and %s: fixture no longer shows the old collision", tc[1], tc[2])
		}
		if first.Hash == second.Hash {
			t.Errorf("%s and %s share one hash", tc[1], tc[2])
		}
	}
	// The usual columns keep one hash, so nothing changes for those files.
	if usual := parse("Datum;Betrag;Verwendungszweck;Name\n02.01.2026;100,00;RE-1;Huber\n"); len(Hashes([]Txn{usual})) != 1 {
		t.Error("an unaffected column order got a second hash")
	}
}

// TestLegacyImportStates covers credits stored under the old hash, which is the
// same for every installment in this column order. Which one was imported is not
// known, so none may be hidden and none booked without asking.
func TestLegacyImportStates(t *testing.T) {
	statement := func(days ...string) []Txn {
		t.Helper()
		csv := "Buchungstext;Datum;Betrag (EUR);Verwendungszweck\n"
		for _, day := range days {
			csv += "Gutschrift;" + day + ";100,00;RE-2026-0001\n"
		}
		txns, err := ParseCSV([]byte(csv))
		if err != nil {
			t.Fatal(err)
		}
		return txns
	}
	const jan, feb, mar = "02.01.2026", "02.02.2026", "02.03.2026"
	for name, tc := range map[string]struct {
		booked []string // hashes stored by the import on that day
		on     string
		file   []string
		want   []ImportState
	}{
		"same file":                {[]string{jan, feb}, "2026-02-05", []string{jan, feb}, []ImportState{Unclear, Unclear}},
		"next month alone":         {[]string{jan}, "2026-01-05", []string{feb}, []ImportState{New}},
		"next month, newest first": {[]string{jan}, "2026-01-05", []string{feb, jan}, []ImportState{New, Unclear}},
		"overlap":                  {[]string{jan, feb}, "2026-02-05", []string{feb, mar}, []ImportState{Unclear, New}},
		"earlier month added":      {[]string{feb}, "2026-02-05", []string{feb, jan}, []ImportState{Unclear, Unclear}},
		"earlier month alone":      {[]string{feb}, "2026-02-05", []string{jan}, []ImportState{Unclear}},
		"listed before its date":   {[]string{jan}, "2026-01-01", []string{jan}, []ImportState{Unclear}},
		"no readable date":         {[]string{"offen"}, "2026-01-05", []string{"offen"}, []ImportState{Imported}},
		"nothing imported":         {nil, "2026-01-05", []string{jan, feb}, []ImportState{New, New}},
	} {
		on, err := time.Parse("2006-01-02", tc.on)
		if err != nil {
			t.Fatal(err)
		}
		importedAt := map[string]time.Time{}
		if tc.booked != nil {
			for _, credit := range statement(tc.booked...) {
				importedAt[credit.legacyHash] = on
			}
		}
		if got := ImportStates(statement(tc.file...), importedAt); !slices.Equal(got, tc.want) {
			t.Errorf("%s: states = %v, want %v", name, got, tc.want)
		}
	}

	// Only the second of two credits was booked back then: its number still
	// leads to the group.
	file := statement(jan, feb)
	importedAt := map[string]time.Time{file[1].legacyHash: file[1].Date}
	if got := ImportStates(file, importedAt); !slices.Equal(got, []ImportState{Unclear, Unclear}) {
		t.Errorf("second credit booked: states = %v, want both unclear", got)
	}
	// A credit booked under the new hash is certain, and says nothing about others.
	importedAt = map[string]time.Time{file[0].Hash: file[1].Date}
	if got := ImportStates(file, importedAt); !slices.Equal(got, []ImportState{Imported, New}) {
		t.Errorf("new hash: states = %v, want imported and new", got)
	}
}

// TestLegacyImportStatesOfMixedRows: a credit whose old and new ids agree can
// share the old id with one whose ids differ, here for an empty reference.
func TestLegacyImportStatesOfMixedRows(t *testing.T) {
	const header = "Datum;Betrag;Referenz;Verwendungszweck\n"
	const bare, named = "02.01.2026;100,00;;\n", "02.01.2026;100,00;;RE-2026-0001\n"
	parse := func(rows string) []Txn {
		t.Helper()
		txns, err := ParseCSV([]byte(header + rows))
		if err != nil {
			t.Fatal(err)
		}
		return txns
	}
	on := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	both := []ImportState{Unclear, Unclear}
	for name, tc := range map[string]struct {
		imported, file string
		row            int // the credit of the old file that was booked
		want           []ImportState
	}{
		"second of the same file":  {bare + named, bare + named, 1, both},
		"first of the same file":   {bare + named, bare + named, 0, both},
		"other one alone":          {named, bare + named, 0, both},
		"other one alone, swapped": {named, named + bare, 0, both},
		"two equal credits":        {bare + bare, bare + bare, 0, []ImportState{Imported, New}},
	} {
		importedAt := map[string]time.Time{parse(tc.imported)[tc.row].legacyHash: on}
		if got := ImportStates(parse(tc.file), importedAt); !slices.Equal(got, tc.want) {
			t.Errorf("%s: states = %v, want %v", name, got, tc.want)
		}
	}
	// Once booked under its own id, the named credit is certain.
	file := parse(bare + named)
	if got := ImportStates(file, map[string]time.Time{file[1].Hash: on}); !slices.Equal(got, []ImportState{New, Imported}) {
		t.Errorf("new id: states = %v, want new and imported", got)
	}
}

// TestExcludedCreditsAreCounted: a credit left out of the preview is reported
// for camt and MT940 too.
func TestExcludedCreditsAreCounted(t *testing.T) {
	const camtOpen = `<?xml version="1.0"?><Document><BkToCstmrStmt><Stmt>`
	const camtClose = `</Stmt></BkToCstmrStmt></Document>`
	entry := func(currency, amount, details string) string {
		return `<Ntry><Amt Ccy="` + currency + `">` + amount + `</Amt><CdtDbtInd>CRDT</CdtDbtInd>` + details + `</Ntry>`
	}
	good := entry("EUR", "10.00", "")
	batch := `<NtryDtls><TxDtls><RmtInf><Ustrd>a</Ustrd></RmtInf></TxDtls><TxDtls><RmtInf><Ustrd>b</Ustrd></RmtInf></TxDtls></NtryDtls>`
	const mt = ":20:X\n:60F:C260101EUR0,00\n:61:260102C10,00NTRF\n:86:RE-1\n"
	for name, tc := range map[string]struct {
		file string
		want int
	}{
		"camt complete":          {camtOpen + good + camtClose, 0},
		"camt foreign currency":  {camtOpen + good + entry("USD", "5.00", "") + camtClose, 1},
		"camt unreadable amount": {camtOpen + good + entry("EUR", "zehn", "") + camtClose, 1},
		"camt batch, no amounts": {camtOpen + good + entry("EUR", "20.00", batch) + camtClose, 1},
		"mt940 complete":         {mt + ":61:260103D5,00NTRF\n", 0},
		"mt940 malformed line":   {mt + ":61:26-01-03 C 5.00\n", 1},
		"mt940 fraction of cent": {mt + ":61:260103C5,005NTRF\n", 1},
	} {
		txns, excluded, err := ParseStatement([]byte(tc.file))
		if err != nil || len(txns) != 1 || excluded != (Excluded{Unreadable: tc.want}) {
			t.Errorf("%s: credits %d, excluded %+v, %v, want one credit and %d excluded", name, len(txns), excluded, err, tc.want)
		}
	}
	if _, err := ParseCamt([]byte(camtOpen + entry("USD", "5.00", "") + camtClose)); err == nil || !strings.Contains(err.Error(), "1 Eintrag") {
		t.Errorf("a file with only a foreign credit reports %v", err)
	}
}

// TestCSVAmountFormats: spellings banks use are read, and what stays unreadable
// is counted instead of disappearing.
func TestCSVAmountFormats(t *testing.T) {
	for in, want := range map[string]string{
		"1\u00a0234,56": "1234.56", "1\u202f234,56": "1234.56", "1'234.56": "1234.56", "1’234,56": "1234.56",
		"100,00 EUR": "100", "EUR 100,00": "100", "€ 5,50": "5.5", "5,50 €": "5.5", "-5,00 eur": "-5", "-1.000 €": "-1", "1.000,00 EUR": "1000",
	} {
		if got, ok := parseCSVAmount(in); !ok || got.String() != want {
			t.Errorf("parseCSVAmount(%q) = %s, %v, want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"1E5", "1E5 EUR", "10 USD", "EUR", "10 EUR 5", "zehn",
		"1.000 EUR", "€ 2.500", "1,000 EUR", "1.000", "2,500", "10.000"} {
		if got, ok := parseCSVAmount(in); ok {
			t.Errorf("parseCSVAmount(%q) = %s, want rejection", in, got)
		}
	}
	const header = "Datum;Betrag;Verwendungszweck\n"
	txns, excluded, err := ParseStatement([]byte(header + "02.01.2026;100,00 EUR;a\n02.01.2026;zehn;b\n02.01.2026;-5,00;c\n;;Summe\n"))
	if err != nil || len(txns) != 1 || excluded != (Excluded{Unreadable: 1}) {
		t.Errorf("credits %d, excluded %+v, %v, want one credit and one unreadable row", len(txns), excluded, err)
	}
	if _, err := ParseCSV([]byte(header + "02.01.2026;zehn;b\n")); err == nil || !strings.Contains(err.Error(), "1 Eintrag/Einträge ohne eindeutigen Eurobetrag") {
		t.Errorf("a file with only unreadable amounts reports %v", err)
	}
}
