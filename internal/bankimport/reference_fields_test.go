package bankimport

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// historicalID is the id a credit got from the given reading of its texts.
func historicalID(reference, name string) string {
	t := Txn{Date: time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC), Amount: decimal.NewFromInt(150), Reference: reference, Name: name}
	t.setHash()
	return t.Hash
}

// TestMT940RemittanceLines: line breaks and question marks in a text do not hide
// the invoice number, and the ids of earlier imports stay valid.
func TestMT940RemittanceLines(t *testing.T) {
	full := "?00GUTSCHRIFT?20SVWZ+" + strings.Repeat("x", 33) + " Rg 2026-" // with the code: 65 characters
	for _, tc := range []struct{ name, block, reference, payer, id string }{
		{"full line", "166" + full + "\n004?32Huber\nFranz", strings.Repeat("x", 33) + " Rg 2026-004", "Huber Franz",
			historicalID(strings.Repeat("x", 33)+" Rg 2026-\n004", "Huber\nFranz")},
		{"short line", "Rechnung 2026-004\n  Danke", "Rechnung 2026-004   Danke", "", historicalID("Rechnung 2026-004\nDanke", "")},
		{"question mark", "Rechnung 2026-004? Danke", "Rechnung 2026-004? Danke", "", historicalID("", "")},
		{"without business code", "?20SVWZ+Rechnung 2026-004?32Huber", "Rechnung 2026-004", "Huber", historicalID("Rechnung 2026-004", "Huber")},
	} {
		txns, err := ParseMT940([]byte(":20:X\n:61:260603C150,00NTRFNONREF\n:86:" + tc.block + "\n-\n"))
		if err != nil || len(txns) != 1 {
			t.Fatalf("%s: %v, %v", tc.name, txns, err)
		}
		if got := txns[0]; got.Reference != tc.reference || got.Name != tc.payer || got.Hash != tc.id {
			t.Errorf("%s: reference %q, payer %q, known id = %v", tc.name, got.Reference, got.Name, got.Hash == tc.id)
		}
	}
}

// TestCamtCreditorReference: a payer may enter the invoice number as
// Zahlungsreferenz instead of Verwendungszweck.
func TestCamtCreditorReference(t *testing.T) {
	detail := func(info string) string {
		return `<TxDtls><Amt Ccy="EUR">150.00</Amt><RltdPties><Dbtr><Nm>Huber</Nm></Dbtr></RltdPties><RmtInf>` + info + `</RmtInf></TxDtls>`
	}
	const structured = "<Strd><CdtrRefInf><Ref>2026-004</Ref></CdtrRefInf></Strd>"
	entry := func(total, details string) string {
		return `<Document><BkToCstmrStmt><Stmt><Ntry><Amt Ccy="EUR">` + total + `</Amt><CdtDbtInd>CRDT</CdtDbtInd>` +
			`<BookgDt><Dt>2026-06-03</Dt></BookgDt><NtryDtls>` + details + `</NtryDtls></Ntry></Stmt></BkToCstmrStmt></Document>`
	}
	for _, tc := range []struct {
		name, xml  string
		references []string
		id         string
	}{
		{"structured", entry("150.00", detail(structured)), []string{"2026-004"}, historicalID("", "Huber")},
		{"both", entry("150.00", detail("<Ustrd>Danke</Ustrd>"+structured)), []string{"Danke · 2026-004"}, historicalID("Danke", "Huber")},
		{"batch", entry("300.00", detail("<Ustrd>Danke</Ustrd>")+detail(structured)), []string{"Danke", "2026-004"}, historicalID("Danke", "Huber")},
	} {
		txns, err := ParseCamt([]byte(tc.xml))
		if err != nil || len(txns) != len(tc.references) {
			t.Fatalf("%s: %v, %v", tc.name, txns, err)
		}
		for i, want := range tc.references {
			if txns[i].Reference != want {
				t.Errorf("%s: reference %d = %q, want %q", tc.name, i, txns[i].Reference, want)
			}
		}
		if txns[0].Hash != tc.id {
			t.Errorf("%s: a credit imported earlier is not recognized", tc.name)
		}
	}
}

// TestCSVDelimiterFromHeader: commas in amounts and texts do not outvote the
// semicolons of the header.
func TestCSVDelimiterFromHeader(t *testing.T) {
	txns, err := ParseCSV([]byte("\n\nDatum;Betrag;Verwendungszweck\n03.06.2026;150,00;Heu, Stroh, Silage, Mais, Weizen\n"))
	if err != nil || len(txns) != 1 || txns[0].Amount.String() != "150" || txns[0].Reference != "Heu, Stroh, Silage, Mais, Weizen" {
		t.Fatalf("semicolon file = %+v, %v", txns, err)
	}
	txns, err = ParseCSV([]byte("Datum;Betrag (EUR);\"Verwendungszweck, Rechnung, Kunde, Notiz\"\n03.06.2026;150,00;Heu\n"))
	if err != nil || len(txns) != 1 || txns[0].Amount.String() != "150" {
		t.Fatalf("commas in a quoted column name = %+v, %v", txns, err)
	}
	txns, err = ParseCSV([]byte("\"Datum, Buchungsdatum\",\"Betrag (EUR)\",\"Verwendungszweck; Info; Mehr\nText\"\n03.06.2026,\"150,00\",Heu\n"))
	if err != nil || len(txns) != 1 || txns[0].Amount.String() != "150" {
		t.Fatalf("line break in a quoted column name = %+v, %v", txns, err)
	}
	txns, err = ParseCSV([]byte("Datum,Betrag,Verwendungszweck\n03.06.2026,150.00,Heu; Stroh; Silage; Mais; Weizen\n"))
	if err != nil || len(txns) != 1 || txns[0].Amount.String() != "150" {
		t.Fatalf("comma file = %+v, %v", txns, err)
	}
}
