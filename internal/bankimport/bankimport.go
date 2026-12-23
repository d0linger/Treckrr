// Package bankimport parses incoming bank credits from a CSV export, an ISO
// 20022 message (camt.052 report, camt.053 statement, camt.054 notification) or
// a minimal MT940 statement, so payments can be matched to invoices by
// reference or to neighbors by payer IBAN.
package bankimport

import (
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shopspring/decimal"
)

// MaxRows bounds the bookings (credits and debits) one statement may carry.
// 4 MB of short CSV lines is ~160,000 bookings, each matched against every
// invoice reference and rendered in the preview; a real statement is far
// below this and can always be exported for a shorter period.
const MaxRows = 10_000

// errTooManyRows is shown to the operator as is, like the other parse errors.
var errTooManyRows = fmt.Errorf("die Datei enthält mehr als %d Buchungen — bitte den Export auf einen kürzeren Zeitraum beschränken", MaxRows)

// Txn is one incoming credit (debits are dropped — only money received matters).
type Txn struct {
	Date      time.Time
	Amount    decimal.Decimal
	Reference string // Verwendungszweck / remittance info
	Name      string // payer, when available
	IBAN      string // payer account, when available — matcher fallback key.
	// IBAN is deliberately NOT part of the de-dup hash: adding it would change
	// the hash of every previously imported credit and re-book old statements.
	Hash string // stable per-transaction id for import de-duplication
	// legacyHash is the id a CSV credit got while date, reference or payer name
	// could come from the wrong column. Credits that differ only in those share
	// legacyKey and were numbered by their place in the file. It finds earlier
	// imports, new ones are stored under Hash; mostly both are the same.
	legacyHash, legacyKey string
}

// Hashes lists the ids under which the credits may have been imported before.
func Hashes(txns []Txn) []string {
	out := make([]string, 0, len(txns))
	for _, t := range txns {
		out = append(out, t.Hash)
		if t.legacyHash != "" && t.legacyHash != t.Hash {
			out = append(out, t.legacyHash)
		}
	}
	return out
}

// ImportState tells whether a credit was imported before.
type ImportState int

// The states of a credit in a new statement.
const (
	New      ImportState = iota
	Unclear              // it or one just like it was imported; the old id cannot tell
	Imported             // this very credit was imported
)

// legacyImportSlack covers time zones and statements that already list a credit
// a few days before its booking date.
const legacyImportSlack = 7 * 24 * time.Hour

// ImportStates compares the credits with the ids already imported, given with
// the time of their import. Where old and new ids differ, an old id only proves
// that one of the credits sharing its key was imported, and never one dated
// after that import.
func ImportStates(txns []Txn, importedAt map[string]time.Time) []ImportState {
	ambiguous := map[string]bool{} // by legacyKey
	for _, t := range txns {
		if t.legacyHash != t.Hash {
			ambiguous[t.legacyKey] = true
		}
	}
	oldIDs, lastImport := map[string]bool{}, map[string]time.Time{}
	for _, t := range txns {
		if !ambiguous[t.legacyKey] {
			continue
		}
		oldIDs[t.legacyHash] = true
		if at, ok := importedAt[t.legacyHash]; ok && at.After(lastImport[t.legacyKey]) {
			lastImport[t.legacyKey] = at
		}
	}
	states := make([]ImportState, len(txns))
	for i, t := range txns {
		_, seen := importedAt[t.Hash]
		at, old := lastImport[t.legacyKey]
		switch {
		case seen && !oldIDs[t.Hash]:
			states[i] = Imported
		case seen, old && !t.Date.After(at.Add(legacyImportSlack)):
			states[i] = Unclear
		}
	}
	return states
}

func (t *Txn) setHash() {
	sum := sha256.Sum256([]byte(t.Date.Format("2006-01-02") + "|" + t.Amount.StringFixed(2) + "|" + strings.TrimSpace(t.Reference) + "|" + strings.TrimSpace(t.Name)))
	t.Hash = hex.EncodeToString(sum[:])
}

// disambiguateDuplicateHashes re-hashes the 2nd, 3rd, … occurrence of an
// identical hash with its occurrence index. Two legitimately identical credits
// in one statement (same payer, day, amount and text — routine for split
// transfers) would otherwise collapse to one hash, and ImportPayment's
// ON CONFLICT would silently drop the second: money received but never booked,
// shown forever as "bereits importiert". Statements list transactions in a
// stable order, so a re-import of the same file reproduces the same suffixes
// and de-duplication still works; the first occurrence keeps its historical
// hash, so statements imported before this fix stay recognized.
func disambiguateDuplicateHashes(txns []Txn) {
	number := func(seen map[string]int, h string) string {
		n := seen[h]
		seen[h]++
		if n == 0 || h == "" {
			return h
		}
		sum := sha256.Sum256([]byte(h + "#dup" + strconv.Itoa(n)))
		return hex.EncodeToString(sum[:])
	}
	seen, legacySeen := make(map[string]int, len(txns)), map[string]int{}
	for i := range txns {
		txns[i].Hash = number(seen, txns[i].Hash)
		txns[i].legacyHash = number(legacySeen, txns[i].legacyKey)
	}
}

// maxAmountLen bounds the raw amount text handed to the decimal parser. The
// longest plausible statement amount ("-999.999.999,99") is 15 characters; 32
// leaves room for odd grouping while keeping the parse trivially cheap.
const maxAmountLen = 32

// maxAmount is the exclusive upper bound for a credit's magnitude. A single
// bank transfer of a billion euros does not occur in this application, and the
// bound keeps every later decimal operation (hashing, matching, NUMERIC
// storage) on small numbers.
var maxAmount = decimal.NewFromInt(1_000_000_000)

// parseAmount accepts German ("1.234,56") or plain ("1234.56") decimals. Banks
// also group with spaces (often non-breaking) or apostrophes and may write the
// currency next to the number. Any other text makes the amount unreadable.
//
// Scientific notation is refused BEFORE the decimal parser sees it: shopspring
// accepts exponents up to 2^31, parses them cheaply, and then setHash's
// StringFixed(2) materializes a billion-digit number — one crafted statement
// line would exhaust the container's memory. The same rule guards the server's
// form decimals (parseGermanDecimalOK). Beyond syntax, an amount must stay
// below maxAmount and carry at most two significant decimal places (cents);
// anything else is not a euro amount and is skipped like any unparsable cell.
// Every amount valid under these rules parses to exactly the value it did
// before, so the de-duplication hash of already imported statements is stable.
func parseAmount(raw string) (decimal.Decimal, bool) {
	s := compactAmount(raw)
	if s == "" || len(s) > maxAmountLen || strings.ContainsAny(s, "eE") {
		return decimal.Zero, false
	}
	// Which separator is the decimal one? The LAST of the two decides:
	// "1.234,56" (German) vs "1,234.56" (en-US bank exports) — treating every
	// comma as German silently divided an en-US amount by 1000 and booked the
	// wrong figure with nothing to warn anyone. A lone comma stays the German
	// decimal comma (the dominant case for AT statements).
	di, ci := strings.LastIndex(s, "."), strings.LastIndex(s, ",")
	switch {
	case ci >= 0 && di >= 0 && ci > di: // German: 1.234,56
		s = strings.ReplaceAll(s, ".", "")
		s = strings.ReplaceAll(s, ",", ".")
	case ci >= 0 && di >= 0: // en-US: 1,234.56
		s = strings.ReplaceAll(s, ",", "")
	case ci >= 0: // 12,5
		s = strings.ReplaceAll(s, ",", ".")
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, false
	}
	if d.Abs().GreaterThanOrEqual(maxAmount) || !d.Equal(d.Truncate(2)) {
		return decimal.Zero, false
	}
	return d, true
}

// parseCSVAmount refuses "1.000", which may mean one euro or a thousand: unlike
// camt and MT940, a CSV does not say which separator it uses. The row is then
// reported to the operator. A debit is not booked in either reading.
func parseCSVAmount(raw string) (decimal.Decimal, bool) {
	if s := compactAmount(raw); amountAmbiguous.MatchString(s) && !strings.HasPrefix(s, "-") {
		return decimal.Zero, false
	}
	return parseAmount(raw)
}

// compactAmount removes spaces, apostrophes and the euro sign or code.
func compactAmount(raw string) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '\'' || r == '’' {
			return -1
		}
		return r
	}, raw)
	return amountEuro.ReplaceAllString(s, "")
}

// amountEuro is the only text allowed beside the digits. It is removed before
// the exponent check, which would otherwise refuse the E of EUR.
var amountEuro = regexp.MustCompile(`^(?i:EUR|€)|(?i:EUR|€)$`)

// amountAmbiguous is a lone separator followed by exactly three digits.
var amountAmbiguous = regexp.MustCompile(`^[+-]?\d+[.,]\d{3}$`)

// parseDate returns (t, true) for a recognized layout. On an absent or malformed
// date it returns the zero time and false — never time.Now(), which would make
// setHash non-deterministic (the same credit re-imported later would get a
// different "today" and thus a different hash, defeating de-duplication and
// double-booking the payment). Callers substitute a booking date at book time.
func parseDate(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{"2006-01-02", "02.01.2006", "02.01.06", "2006/01/02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// csvMoneyColumns selects an unambiguous EUR amount. Legacy exports without a
// currency indicator use the documented EUR-account convention.
func csvMoneyColumns(headers []string) (amount, currency int, err error) {
	amount, currency = -1, -1
	legacy := true
	for i, header := range headers {
		h := strings.ToLower(strings.TrimSpace(header))
		switch {
		case strings.Contains(h, "währ"), strings.Contains(h, "waehr"),
			strings.Contains(h, "currency"), strings.Contains(h, "devise"),
			strings.Contains(h, "ccy"), h == "whrg", h == "wrg", h == "whg":
			if currency >= 0 {
				return -1, -1, errors.New("mehrere Währungsspalten im CSV: bitte einen eindeutigen EUR-Auszug verwenden")
			}
			currency = i
		case strings.Contains(h, "betrag"), strings.Contains(h, "amount"), h == "umsatz", strings.HasPrefix(h, "umsatz "), strings.HasPrefix(h, "umsatz("):
			// A second amount or an unknown currency qualifier is ambiguous,
			// even if another column explicitly names euros.
			if amount >= 0 || !csvEuroAmountHeader.MatchString(h) {
				return -1, -1, errors.New("uneindeutige Betragsspalte oder Währung im CSV: nur EUR wird unterstützt")
			}
			amount = i
		default:
			// Only the documented legacy format can assume EUR without a
			// currency column or explicit EUR amount header. An unfamiliar
			// column might be the bank's own currency indicator.
			legacy = legacy && csvLegacyField.MatchString(h)
		}
	}
	if amount >= 0 && currency < 0 && !legacy {
		h := strings.ToLower(headers[amount])
		if !strings.Contains(h, "eur") && !strings.Contains(h, "€") {
			return -1, -1, errors.New("unbekannte CSV-Spalten ohne Währungsangabe: bitte eine Spalte Währung oder Betrag (EUR) verwenden")
		}
	}
	return amount, currency, nil
}

var csvEuroAmountHeader = regexp.MustCompile(`^(betrag|buchungsbetrag|umsatzbetrag|umsatz|amount)(\s*(in\s+)?(eur|euro|€|\(eur\)|\[eur\]|\(€\)))?$`)
var csvLegacyField = regexp.MustCompile(`^(datum|buchung|buchungsdatum|buchungstag|valuta|valutadatum|wertstellung|wertstellungsdatum|date|verwendungszweck|zweck|referenz|zahlungsreferenz|reference|auftraggeber|name|empfänger|zahler|iban|auftraggeber[- /]iban|auftraggeber[- /]name)$`)

// ParseCSV reads a bank CSV, detecting the delimiter and the columns by header
// name (Datum/Buchung, Betrag/Umsatz, Verwendungszweck/Referenz, Auftraggeber/Name).
// Only positive amounts (credits) are returned.
func ParseCSV(data []byte) ([]Txn, error) {
	txns, _, err := parseCSV(data)
	return txns, err
}

// csvDelimiter returns the separator of the header. Only the header decides:
// amounts and texts below it may hold more commas. Quoted column names do not
// count, and one may contain a line break.
func csvDelimiter(text string) rune {
	quoted, surplus := false, 0
scan:
	for _, c := range strings.TrimLeft(text, "\r\n") {
		switch {
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == ',':
			surplus++
		case c == ';':
			surplus--
		case c == '\n':
			break scan
		}
	}
	if surplus > 0 {
		return ','
	}
	return ';'
}

// parseCSV also counts the rows whose amount cell holds something unreadable.
func parseCSV(data []byte) ([]Txn, int, error) {
	text := strings.TrimPrefix(string(data), "\uFEFF")
	cr := csv.NewReader(strings.NewReader(text))
	cr.Comma = csvDelimiter(text)
	cr.FieldsPerRecord = -1
	var rows [][]string
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, fmt.Errorf("CSV konnte nicht gelesen werden: %w", err)
		}
		if len(rows) > MaxRows { // header plus MaxRows bookings
			return nil, 0, errTooManyRows
		}
		rows = append(rows, rec)
	}
	if len(rows) < 2 {
		return nil, 0, fmt.Errorf("CSV enthält keine Datenzeilen")
	}
	find := func(skip int, keys ...string) int {
		for i, h := range rows[0] {
			if i == skip {
				continue
			}
			hl := strings.ToLower(strings.TrimSpace(h))
			for _, k := range keys {
				if strings.Contains(hl, k) {
					return i
				}
			}
		}
		return -1
	}
	// The first header naming any of these keys used to supply date and
	// reference, so "Buchungstext" won over a later "Datum" and an often empty
	// "Referenz" over a later "Verwendungszweck". The better columns are used for
	// booking, matching and Hash; legacyHash keeps the old ones.
	legacyDateIndex := find(-1, "datum", "buchung")
	di := slices.IndexFunc(rows[0], func(header string) bool {
		h := strings.ToLower(strings.TrimSpace(header))
		return h == "buchung" || strings.Contains(h, "datum") || strings.Contains(h, "buchungstag")
	})
	if di < 0 {
		di = legacyDateIndex
	}
	ai, ci, err := csvMoneyColumns(rows[0])
	if err != nil {
		return nil, 0, err
	}
	legacyReferenceIndex := find(-1, "verwendungszweck", "zweck", "referenz", "reference")
	pi := find(-1, "zweck")
	ri := find(pi, "referenz", "reference")
	ii := find(-1, "iban")
	nameKeys := []string{"auftraggeber", "name", "empfänger", "zahler"}
	legacyNameIndex := find(-1, nameKeys...)
	ni := find(ii, nameKeys...)
	if ai < 0 || legacyReferenceIndex < 0 {
		return nil, 0, fmt.Errorf("es braucht mindestens die Spalten Betrag und Verwendungszweck")
	}
	var out []Txn
	unreadable := 0
	for i, rec := range rows[1:] {
		if ci >= 0 && !strings.EqualFold(col(rec, ci), "EUR") {
			return nil, 0, fmt.Errorf("CSV-Datenzeile %d: nur eine eindeutige Währung EUR wird unterstützt", i+1)
		}
		rawAmount := col(rec, ai)
		amt, ok := parseCSVAmount(rawAmount)
		if !ok && rawAmount != "" {
			unreadable++
		}
		if !ok || !amt.IsPositive() {
			continue // skip non-credits / unparsable
		}
		date, _ := parseDate(col(rec, di))
		t := Txn{Amount: amt, Reference: joinReferences(col(rec, pi), col(rec, ri)),
			Name: col(rec, ni), IBAN: normIBAN(col(rec, ii)), Date: date}
		hashTxn := t
		hashTxn.Date, _ = parseDate(col(rec, legacyDateIndex))
		hashTxn.Reference = col(rec, legacyReferenceIndex)
		if legacyNameIndex == ii {
			// This header order historically omitted the payer name.
			hashTxn.Name = ""
		}
		hashTxn.setHash()
		t.legacyKey = hashTxn.Hash
		t.setHash()
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, 0, Excluded{Unreadable: unreadable}.explain("keine Zahlungseingänge (Gutschriften) gefunden")
	}
	disambiguateDuplicateHashes(out)
	return out, unreadable, nil
}

// joinReferences keeps both texts when a bank fills both fields: either one may
// carry the invoice number.
func joinReferences(purpose, reference string) string {
	switch {
	case purpose == "":
		return reference
	case reference == "" || reference == purpose:
		return purpose
	}
	return purpose + " · " + reference
}

func col(rec []string, i int) string {
	if i >= 0 && i < len(rec) {
		return strings.TrimSpace(rec[i])
	}
	return ""
}

// normIBAN strips spaces and uppercases, so stored and parsed IBANs compare.
func normIBAN(s string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
}

// ---- camt.052 / .053 / .054 (ISO 20022) ------------------------------------
//
// The three messages differ only in the envelope around the same Ntry element:
// 052 is an intraday report, 053 the end-of-day statement, 054 a credit
// notification. One struct collects the entries from whichever root is present.

type camtDoc struct {
	Stmt   []camtEntry `xml:"BkToCstmrStmt>Stmt>Ntry"`
	Rpt    []camtEntry `xml:"BkToCstmrAcctRpt>Rpt>Ntry"`
	Ntfctn []camtEntry `xml:"BkToCstmrDbtCdtNtfctn>Ntfctn>Ntry"`
}

func (d camtDoc) entries() []camtEntry {
	out := make([]camtEntry, 0, len(d.Stmt)+len(d.Rpt)+len(d.Ntfctn))
	out = append(out, d.Stmt...)
	out = append(out, d.Rpt...)
	out = append(out, d.Ntfctn...)
	return out
}

type camtEntry struct {
	Status      *camtStatus  `xml:"Sts"`
	Amt         camtAmt      `xml:"Amt"`
	CdtDbtInd   string       `xml:"CdtDbtInd"`
	BookgDt     camtDt       `xml:"BookgDt"`
	AcctSvcrRef string       `xml:"AcctSvcrRef"` // bank's unique reference for the entry
	Details     []camtTxDtls `xml:"NtryDtls>TxDtls"`
}
type camtStatus struct {
	Text        string  `xml:",chardata"`
	Code        string  `xml:"Cd"`
	Proprietary *string `xml:"Prtry"`
}

func (s *camtStatus) booked() bool {
	if s == nil {
		return true // Historical exports without entry status remain supported.
	}
	text, code := strings.TrimSpace(s.Text), strings.TrimSpace(s.Code)
	return s.Proprietary == nil && ((text == "BOOK" && code == "") || (code == "BOOK" && text == ""))
}

type camtAmt struct {
	Value string `xml:",chardata"`
	Ccy   string `xml:"Ccy,attr"`
}
type camtDt struct {
	Dt   string `xml:"Dt"`
	DtTm string `xml:"DtTm"`
}
type camtTxDtls struct {
	Ustrd    []string `xml:"RmtInf>Ustrd"`
	Strd     []string `xml:"RmtInf>Strd>CdtrRefInf>Ref"` // Zahlungsreferenz
	DbtrNm   string   `xml:"RltdPties>Dbtr>Nm"`
	DbtrIBAN string   `xml:"RltdPties>DbtrAcct>Id>IBAN"`
	// Per-transaction amount, present on batch entries. camt.054 tends to put it
	// directly in Amt, statements in AmtDtls>TxAmt.
	Amt   camtAmt `xml:"Amt"`
	TxAmt camtAmt `xml:"AmtDtls>TxAmt>Amt"`
}

// reference returns the detail's texts: the payer enters the invoice number as
// Verwendungszweck or as Zahlungsreferenz.
func (d camtTxDtls) reference() string {
	return joinReferences(strings.TrimSpace(strings.Join(d.Ustrd, " ")), strings.TrimSpace(strings.Join(d.Strd, " ")))
}

// amount returns the detail's own EUR amount, or false when it has none.
func (d camtTxDtls) amount() (decimal.Decimal, bool) {
	for _, a := range []camtAmt{d.Amt, d.TxAmt} {
		if strings.TrimSpace(a.Value) == "" {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(a.Ccy), "EUR") {
			return decimal.Zero, false
		}
		amt, ok := parseAmount(a.Value)
		if ok && amt.IsPositive() {
			return amt, true
		}
		return decimal.Zero, false
	}
	return decimal.Zero, false
}

// ParseCamt reads a camt.052/.053/.054 message and returns the incoming credits.
func ParseCamt(data []byte) ([]Txn, error) {
	txns, _, err := parseCamt(data)
	return txns, err
}

func parseCamt(data []byte) ([]Txn, Excluded, error) {
	var doc camtDoc
	var excluded Excluded
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, excluded, fmt.Errorf("camt-Datei konnte nicht gelesen werden: %w", err)
	}
	// A batch entry splits into one booking per detail (splitBatch), so it
	// counts once per detail; one entry must not carry the file past MaxRows.
	entries := doc.entries()
	bookings := 0
	for _, e := range entries {
		bookings += max(1, len(e.Details))
		if bookings > MaxRows {
			return nil, excluded, errTooManyRows
		}
	}
	var out []Txn
	for _, e := range entries {
		if !strings.EqualFold(strings.TrimSpace(e.CdtDbtInd), "CRDT") {
			continue // only money received
		}
		if !e.Status.booked() {
			excluded.Unbooked++
			continue
		}
		// Book only explicit-EUR credits: the amount carries a Ccy attribute and the
		// app books plain euro. Reject a foreign currency (would be mis-booked as EUR)
		// and also a blank/absent Ccy (ambiguous — real camt.053 always states it).
		amt, ok := parseAmount(e.Amt.Value)
		if !ok || !strings.EqualFold(strings.TrimSpace(e.Amt.Ccy), "EUR") {
			excluded.Unreadable++
			continue
		}
		if !amt.IsPositive() {
			continue
		}
		date := e.BookgDt.Dt
		if date == "" && len(e.BookgDt.DtTm) >= 10 {
			date = e.BookgDt.DtTm[:10]
		}
		bookg, _ := parseDate(date)
		// A batch entry (several TxDtls) carries one aggregate Amt but multiple
		// remittance texts. When every detail states its own EUR amount, split the
		// batch into one Txn per detail — that is what a SEPA Sammler in camt.054
		// looks like. When any detail lacks its amount the whole entry is skipped:
		// booking the batch total against a merged reference would mis-attribute
		// the money.
		if len(e.Details) > 1 {
			split := splitBatch(e, bookg)
			total := decimal.Zero
			for _, t := range split {
				total = total.Add(t.Amount)
			}
			// Every detail must account for the entry's entire credited amount.
			if total.Equal(amt) {
				out = append(out, split...)
			} else {
				excluded.Unreadable++
			}
			continue
		}
		var d camtTxDtls
		if len(e.Details) == 1 {
			d = e.Details[0]
		}
		t := d.credit(amt, bookg)
		// Prefer the bank's own unique entry reference for de-duplication: the
		// date/amount/reference/name tuple collides for two legitimately identical
		// credits (same payer, same amount, same day) and would silently drop the
		// second. Fall back to the tuple hash only when no bank reference exists.
		if ref := strings.TrimSpace(e.AcctSvcrRef); ref != "" {
			sum := sha256.Sum256([]byte("camt:acctsvcrref:" + ref))
			t.Hash = hex.EncodeToString(sum[:])
		}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil, excluded, excluded.explain("keine gebuchten EUR-Zahlungseingänge in der camt-Datei")
	}
	disambiguateDuplicateHashes(out)
	return out, excluded, nil
}

// credit builds the booking of one detail. Its id comes from the Verwendungszweck
// alone, as it did before the Zahlungsreferenz was read, so that credits imported
// earlier are still recognized.
func (d camtTxDtls) credit(amount decimal.Decimal, date time.Time) Txn {
	t := Txn{Amount: amount, Reference: strings.TrimSpace(strings.Join(d.Ustrd, " ")),
		Name: strings.TrimSpace(d.DbtrNm), IBAN: normIBAN(d.DbtrIBAN), Date: date}
	t.setHash()
	t.Reference = d.reference()
	return t
}

// splitBatch turns one batch entry into per-detail credits. Returns nil unless
// EVERY detail states its own positive EUR amount — a partial split would book
// some money twice (details + a later manual booking of the rest).
func splitBatch(e camtEntry, bookg time.Time) []Txn {
	txns := make([]Txn, 0, len(e.Details))
	for i, d := range e.Details {
		amt, ok := d.amount()
		if !ok {
			return nil
		}
		t := d.credit(amt, bookg)
		// De-dup: the bank's entry reference plus the detail's position. The
		// single-detail form keeps its historical hash (no suffix), so statements
		// imported before batch support stay recognized.
		if ref := strings.TrimSpace(e.AcctSvcrRef); ref != "" {
			sum := sha256.Sum256([]byte("camt:acctsvcrref:" + ref + "#" + fmt.Sprint(i)))
			t.Hash = hex.EncodeToString(sum[:])
		}
		txns = append(txns, t)
	}
	return txns
}

// ---- MT940 (SWIFT) ---------------------------------------------------------

// mt61 matches the start of a :61: statement line: value date YYMMDD, optional
// entry date MMDD, debit/credit mark (C, D, RC, RD), optional funds code letter,
// then the comma-decimal amount.
var mt61 = regexp.MustCompile(`^(\d{6})(\d{4})?(R?[CD])[A-Z]?(\d+,\d*)`)
var mtBalance = regexp.MustCompile(`^[CD][0-9]{6}([A-Z]{3})[0-9]+,[0-9]*$`)

// mt86Structured is the start of a structured :86: text: an optional business
// code and the first field. Any other text may contain a question mark of its own.
var mt86Structured = regexp.MustCompile(`^\d{0,3}\?\d{2}`)

// mt86Width is the length at which a bank must break an :86: line.
const mt86Width = 65

// read86 joins the lines of an :86: block and reads its parts. A full line was
// broken wherever it was full, possibly inside an invoice number.
func read86(lines []string) (ref, name, iban string) {
	var b strings.Builder
	for i, line := range lines {
		if i > 0 && utf8.RuneCountInString(lines[i-1]) < mt86Width {
			b.WriteByte(' ')
		}
		b.WriteString(line)
	}
	text := strings.TrimSpace(b.String())
	if !mt86Structured.MatchString(text) {
		return text, "", ""
	}
	return parse86(text)
}

// parse86 splits a structured SEPA :86: text (?20-?29 plus ?60-?63 remittance,
// ?32/?33 payer name, ?31 payer IBAN) into its parts. Unstructured text passes
// through as the reference.
func parse86(s string) (ref, name, iban string) {
	if !strings.Contains(s, "?") {
		return strings.TrimSpace(s), "", ""
	}
	var refs []string
	for _, part := range strings.Split(s, "?") {
		if len(part) < 2 {
			continue
		}
		code, text := part[:2], strings.TrimSpace(part[2:])
		switch {
		// ?20-?29 hold the Verwendungszweck and ?60-?63 CONTINUE it — German
		// banks spill into the 60s as soon as the text outgrows ten fields.
		// Dropping them truncated exactly the tail an invoice number lands in,
		// so a long remittance text matched nothing.
		case (code >= "20" && code <= "29") || (code >= "60" && code <= "63"):
			text = strings.TrimPrefix(text, "SVWZ+")
			if text != "" {
				refs = append(refs, text)
			}
		case code == "31":
			iban = normIBAN(text)
		case code == "32" || code == "33":
			if name == "" {
				name = text
			} else {
				name += " " + text
			}
		}
	}
	return strings.Join(refs, " "), name, iban
}

// ParseMT940 reads a minimal MT940 statement: :61: lines carry date, direction
// and amount, the following :86: block the remittance text. Credits only ("C" —
// RC/RD reversals are corrections, not income).
func ParseMT940(data []byte) ([]Txn, error) {
	txns, _, err := parseMT940(data)
	return txns, err
}

// parseMT940 also counts the :61: lines that cannot be read. A malformed line
// may have been a credit, so it is reported whatever its direction was.
func parseMT940(data []byte) ([]Txn, int, error) {
	unreadable := 0
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	var out []Txn
	var cur *Txn
	var lines86 []string
	flush := func() {
		if cur == nil {
			return
		}
		// The id keeps the way these lines were read before read86, so that
		// credits imported earlier are still recognized.
		raw := make([]string, len(lines86))
		for i, line := range lines86 {
			raw[i] = strings.TrimSpace(line)
		}
		cur.Reference, cur.Name, _ = parse86(strings.Join(raw, "\n"))
		cur.setHash()
		cur.Reference, cur.Name, cur.IBAN = read86(lines86)
		out = append(out, *cur)
		cur, lines86 = nil, nil
	}
	in86 := false
	bookings := 0
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln, ":60F:"), strings.HasPrefix(ln, ":60M:"),
			strings.HasPrefix(ln, ":62F:"), strings.HasPrefix(ln, ":62M:"),
			strings.HasPrefix(ln, ":64:"), strings.HasPrefix(ln, ":65:"):
			// A foreign or malformed balance anywhere invalidates the entire file,
			// including credits already parsed from preceding statement blocks.
			_, value, _ := strings.Cut(ln[1:], ":")
			match := mtBalance.FindStringSubmatch(value)
			if match == nil || match[1] != "EUR" {
				return nil, 0, errors.New("MT940-Auszug abgelehnt: Jeder ausgewiesene Saldo muss in EUR angegeben sein")
			}
			flush()
			in86 = false
		case strings.HasPrefix(ln, ":61:"):
			if bookings++; bookings > MaxRows {
				return nil, 0, errTooManyRows
			}
			flush()
			in86 = false
			m := mt61.FindStringSubmatch(ln[4:])
			if m == nil {
				unreadable++
				continue
			}
			if m[3] != "C" {
				continue
			}
			amt, ok := parseAmount(m[4])
			if !ok {
				unreadable++
			}
			if !ok || !amt.IsPositive() {
				continue
			}
			date, _ := time.Parse("060102", m[1])
			cur = &Txn{Date: date, Amount: amt}
		case strings.HasPrefix(ln, ":86:"):
			if cur != nil {
				lines86 = []string{ln[4:]}
				in86 = true
			}
		case in86 && cur != nil && !strings.HasPrefix(ln, ":") && !strings.HasPrefix(ln, "-") && strings.TrimSpace(ln) != "":
			// :86: continuation lines (no tag) belong to the running text.
			lines86 = append(lines86, ln)
		default:
			in86 = false
			if strings.HasPrefix(ln, ":") {
				flush()
			}
		}
	}
	flush()
	if len(out) == 0 {
		return nil, unreadable, Excluded{Unreadable: unreadable}.explain("keine Zahlungseingänge in der MT940-Datei")
	}
	disambiguateDuplicateHashes(out)
	return out, unreadable, nil
}

// Parse picks the parser by sniffing the content: XML → camt.052/053/054,
// SWIFT tags → MT940, else CSV.
func Parse(data []byte) ([]Txn, error) {
	txns, _, err := ParseStatement(data)
	return txns, err
}

// Excluded counts what a statement contains but the preview cannot offer.
type Excluded struct {
	Unbooked   int // CAMT credits the bank has not booked yet
	Unreadable int // entries without one unambiguous euro amount per credit
}

// explain is the error for a file without any usable credit.
func (e Excluded) explain(message string) error {
	if e.Unreadable > 0 {
		return fmt.Errorf("%s; %d Eintrag/Einträge ohne eindeutigen Eurobetrag", message, e.Unreadable)
	}
	return errors.New(message)
}

// ParseStatement also reports the entries excluded from the preview and from
// the payment deduplication journal.
func ParseStatement(data []byte) (txns []Txn, excluded Excluded, err error) {
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(data), "\uFEFF"))
	if strings.HasPrefix(trimmed, "<?xml") || strings.HasPrefix(trimmed, "<Document") {
		return parseCamt(data)
	}
	if strings.HasPrefix(trimmed, ":20:") || strings.HasPrefix(trimmed, "{1:") || strings.Contains(trimmed, "\n:61:") {
		txns, excluded.Unreadable, err = parseMT940(data)
	} else {
		txns, excluded.Unreadable, err = parseCSV(data)
	}
	return txns, excluded, err
}
