package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/bankimport"
	"github.com/d0linger/treckrr/internal/store"
)

// bankImportNote formats an imported payment note and bounds untrusted
// remittance text to the same rune limit as manually entered payment notes.
func bankImportNote(reference string) string {
	note := "Bank-Import"
	if ref := strings.TrimSpace(reference); ref != "" {
		note += ": " + ref
	}
	if utf8.RuneCountInString(note) <= maxNoteLen {
		return note
	}
	return string([]rune(note)[:maxNoteLen])
}

// paymentImportRow is one parsed bank credit with its match result, for the
// dry-run preview.
type paymentImportRow struct {
	Txn bankimport.Txn
	// Concerns is the neighbor whom text or bank account of the credit name, 0 if
	// they name none or several. It stays whatever becomes of the credit.
	Concerns        int64
	Payer           int64 // whose bank account it came from, 0 if unknown
	Matched         bool
	MatchedBy       string // store.MatchReference, store.MatchIBAN or "manuell"
	NeighborID      int64
	NeighborName    string
	YearID          int64
	InvoiceID       int64
	InvoiceNumber   string
	AlreadyImported bool
	// MaybeImported marks a credit that an earlier import may have booked. Only
	// the operator can tell, so it is never matched automatically. Imported is
	// that credit, if it came from another file.
	MaybeImported bool
	Imported      *store.ImportedCredit
	// Suggested are the invoices named by a credit that is left to the operator,
	// offered even when the list of recent invoices leaves them out.
	Suggested []store.InvoiceRefTarget
	// Changed marks a credit whose assignment in the preview no longer holds. It
	// is not booked, whatever the statement would match now.
	Changed bool
	// Recorded are the payments recorded by hand that the credit may be, in the
	// order of takeTurns. Obvious means that the search found nothing but each
	// other for this credit and the first of them. Held marks a credit that would be
	// booked without them. It keeps the assignment that was found, but is not
	// Matched.
	Recorded []store.RecordedPayment
	Obvious  bool
	Held     bool
	// Links are recorded payments of its amount. The operator can link the credit
	// to one of them instead of booking it.
	Links []store.RecordedPayment
	// The answer of the operator: the credit is LinkTo, a recorded payment. It is
	// Confirmed, as money for an invoice or in addition to all recorded payments.
	// Or it was Left open although the preview held it back.
	LinkTo    int64
	Confirmed bool
	Left      bool
}

func (r paymentImportRow) Importable() bool { return r.Matched && !r.AlreadyImported }

// neighbor is whom the credit is assigned to, else whom it names, 0 if unknown.
func (r paymentImportRow) neighbor() int64 { return cmp.Or(r.NeighborID, r.Concerns) }

func (r *paymentImportRow) assign(t store.InvoiceRefTarget, by string) {
	r.Matched, r.MatchedBy = true, by
	r.NeighborID, r.NeighborName, r.YearID = t.NeighborID, t.NeighborName, t.YearID
	r.InvoiceID, r.InvoiceNumber = t.ID, t.Number // empty for an IBAN match
}

// mayBeRecorded reports whether the assignment is automatic, so that the operator
// has not decided yet whether the credit is new money.
func (r paymentImportRow) mayBeRecorded() bool {
	return r.NeighborID != 0 && !r.AlreadyImported && !r.Confirmed && r.LinkTo == 0
}

// hold takes back an automatic assignment because of a recorded payment.
func (r *paymentImportRow) hold() { r.Matched, r.MatchedBy, r.Held = false, "", true }

// maxRecordedShown bounds the recorded payments that the preview names, and those
// that it offers as links.
const maxRecordedShown = 5

// RecordedShown returns the payments in Recorded that the preview names.
func (r paymentImportRow) RecordedShown() []store.RecordedPayment {
	if r.Obvious {
		return r.Recorded[:1]
	}
	return r.Recorded[:min(len(r.Recorded), maxRecordedShown)]
}

// RecordedMore is the number of those that it leaves out.
func (r paymentImportRow) RecordedMore() int { return len(r.Recorded) - len(r.RecordedShown()) }

// offerLink adds a payment to Links if its amount is that of the credit, unless
// there are enough already.
func (r *paymentImportRow) offerLink(p store.RecordedPayment) {
	if len(r.Links) < maxRecordedShown && p.Amount.Equal(r.Txn.Amount) &&
		!slices.ContainsFunc(r.Links, func(q store.RecordedPayment) bool { return q.ID == p.ID }) {
		r.Links = append(r.Links, p)
	}
}

// link accounts for the credit with a recorded payment.
func (r *paymentImportRow) link(p store.RecordedPayment) {
	*r = paymentImportRow{Txn: r.Txn, MaybeImported: r.MaybeImported, MatchedBy: "manuell",
		NeighborID: p.NeighborID, NeighborName: p.NeighborName, YearID: p.YearID, LinkTo: p.ID}
}

// assignField and the hash of a credit name its field in the preview form, and
// warnedField the one that says that the preview showed it as MaybeImported.
// recordedField lists the recorded payments that the preview is based on.
const (
	assignField   = "assign_"
	warnedField   = "warned_"
	recordedField = "recorded"
)

// previewListsOnly reports whether the file still yields every credit that the
// preview showed. After an update it may be read differently, and a credit
// missing now would be left out without a word.
func previewListsOnly(form url.Values, txns []bankimport.Txn) bool {
	listed := make(map[string]bool, len(txns))
	for _, t := range txns {
		listed[t.Hash] = true
	}
	for field := range form {
		if hash, ok := strings.CutPrefix(field, assignField); ok && !listed[hash] {
			return false
		}
	}
	return true
}

// automaticChoice starts what the preview submits for an automatic assignment.
const automaticChoice = "auto-"

// Choice is what the preview submits for an automatic assignment. The invoice ID
// alone means that the operator chose it.
func (r paymentImportRow) Choice() string {
	if !r.Matched {
		return ""
	}
	return automaticChoice + r.target()
}

// Extra is the operator's choice to book a held credit after all, as money that
// came in addition to the recorded payment.
func (r paymentImportRow) Extra() string { return "extra-" + r.target() }

func (r paymentImportRow) target() string {
	return fmt.Sprintf("%d-%d-%d", r.NeighborID, r.YearID, r.InvoiceID)
}

// linkChoice and the ID of a recorded payment are the operator's choice to link
// the credit to it, leftChoice is to leave open a credit that is held back.
const (
	linkChoice = "link-"
	leftChoice = "wait"
)

// answer applies what the preview submitted for the credit: the assignment shown
// there, the invoice or recorded payment chosen by the operator, or none.
func (r *paymentImportRow) answer(choices url.Values, issued map[int64]store.InvoiceRefTarget, recorded map[int64]store.RecordedPayment) {
	field := assignField + r.Txn.Hash
	choice := choices.Get(field)
	switch {
	case choice == r.Choice():
		return
	case r.Matched && choice == r.Extra():
		r.MatchedBy, r.Confirmed = "manuell", true
		return
	case r.Matched && choice == leftChoice:
		r.Left = true
		return
	}
	// Imported from another file since the preview: the operator chose without
	// knowing it.
	if !r.MaybeImported || choices.Has(warnedField+r.Txn.Hash) {
		link, _ := strconv.ParseInt(strings.TrimPrefix(choice, linkChoice), 10, 64)
		if p, ok := recorded[link]; ok && choice == linkChoice+itoa64(link) && p.Amount.Equal(r.Txn.Amount) {
			r.link(p)
			return
		}
		id, _ := strconv.ParseInt(choice, 10, 64)
		if t, ok := issued[id]; ok {
			r.assign(t, "manuell")
			r.Confirmed = true
			return
		}
	}
	*r = paymentImportRow{Txn: r.Txn, Concerns: r.Concerns, MaybeImported: r.MaybeImported,
		Changed: choice != "" && choice != leftChoice || !choices.Has(field)}
}

// Suggests reports whether the invoice is one of the suggested ones.
func (r paymentImportRow) Suggests(id int64) bool {
	return slices.ContainsFunc(r.Suggested, func(t store.InvoiceRefTarget) bool { return t.ID == id })
}

// refPattern finds one invoice's payment reference in a remittance text.
type refPattern struct {
	re *regexp.Regexp
	t  store.InvoiceRefTarget
}

// refPatterns prepares the references for namedInvoices, longest first. A
// reference must stand on non-alphanumeric boundaries.
func refPatterns(targets []store.InvoiceRefTarget) []refPattern {
	patterns := make([]refPattern, 0, len(targets))
	for _, t := range targets {
		if t.PaymentReference = strings.TrimSpace(t.PaymentReference); t.PaymentReference == "" {
			continue
		}
		re, err := regexp.Compile(`(^|[^0-9A-Za-z])` + regexp.QuoteMeta(t.PaymentReference) + `([^0-9A-Za-z]|$)`)
		if err == nil {
			patterns = append(patterns, refPattern{re: re, t: t})
		}
	}
	sort.SliceStable(patterns, func(i, j int) bool {
		return len(patterns[i].t.PaymentReference) > len(patterns[j].t.PaymentReference)
	})
	return patterns
}

// namedInvoices returns the invoices that the text names. A reference that was
// found is cut out, so a shorter one inside it (2026-1 in 2026-1-B) does not
// count as another invoice.
func namedInvoices(patterns []refPattern, text string) []store.InvoiceRefTarget {
	var named []store.InvoiceRefTarget
	found := make(map[string]bool) // two years may use the same number
	for _, p := range patterns {
		for p.re.MatchString(text) {
			found[p.t.PaymentReference] = true
			text = p.re.ReplaceAllString(text, "$1 $2")
		}
		if found[p.t.PaymentReference] {
			named = append(named, p.t)
		}
	}
	return named
}

// severalAccounts reports whether the invoices belong to more than one neighbor
// or year.
func severalAccounts(invoices []store.InvoiceRefTarget) bool {
	return slices.ContainsFunc(invoices, func(t store.InvoiceRefTarget) bool {
		return t.NeighborID != invoices[0].NeighborID || t.YearID != invoices[0].YearID
	})
}

// importedDaysApart is how far the dates of one credit may lie apart in two file
// formats: one names the booking day, another the value day.
const importedDaysApart = 5

// importedElsewhere returns the credit that an earlier import booked from another
// file and that may be this one, nil if there is none. The id of a credit depends
// on the format, so it does not recognize it there. others are the imported
// credits that this file does not list, and neighborID is whom the credit
// concerns, 0 if unknown.
func importedElsewhere(t bankimport.Txn, neighborID int64, others []store.ImportedCredit) *store.ImportedCredit {
	var found *store.ImportedCredit
	closest := 0
	for i, c := range others {
		days := int(c.Date.Sub(t.Date) / (24 * time.Hour))
		days = max(days, -days)
		if !c.Amount.Equal(t.Amount) || days > importedDaysApart {
			continue
		}
		if neighborID != 0 && neighborID != c.NeighborID {
			// One file may lack the payer or the reference that the other one has.
			samePayer := c.ByHand
			if t.IBAN != "" && c.PayerIBAN != "" {
				samePayer = t.IBAN == c.PayerIBAN
			}
			if !samePayer {
				continue
			}
			days += importedDaysApart + 1 // less likely than any on the own account
		}
		if found == nil || days < closest {
			found, closest = &others[i], days
		}
	}
	return found
}

// importedCredits returns the credits that earlier imports booked in the period
// of the statement, without those that it lists itself.
func (s *Server) importedCredits(ctx context.Context, txns []bankimport.Txn) ([]store.ImportedCredit, error) {
	var from, to time.Time
	for _, t := range txns {
		if from.IsZero() || !t.Date.IsZero() && t.Date.Before(from) {
			from = t.Date
		}
		if t.Date.After(to) {
			to = t.Date
		}
	}
	credits, err := s.store.ListImportedCredits(ctx, from.AddDate(0, 0, -importedDaysApart), to.AddDate(0, 0, importedDaysApart))
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool, len(txns))
	for _, hash := range bankimport.Hashes(txns) {
		listed[hash] = true
	}
	return slices.DeleteFunc(credits, func(c store.ImportedCredit) bool { return listed[c.Hash] }), nil
}

// matchTxns resolves each transaction by the invoice reference in the remittance
// text, then by the payer IBAN against the neighbor master data (choosing an
// unambiguous billing-year account for FIFO). Already-imported credits are
// flagged and never re-booked. A possibly imported one, one naming invoices of
// several accounts, or one that may already be recorded by hand is left to the
// operator. choices is the form submitted from the preview (nil when rendering
// it): the commit books only what it confirms. recorded are the payments that the
// rows are based on.
func (s *Server) matchTxns(r *http.Request, txns []bankimport.Txn, choices url.Values) (rows []paymentImportRow, recorded []store.RecordedPayment, err error) {
	// Five set queries for the WHOLE statement — the per-transaction path (an
	// EXISTS, a regex scan, an unindexable IBAN scan and a name SELECT per
	// credit) cost a 400-line statement ~1600 round trips per preview and the
	// same again on commit. Matching itself happens here in Go.
	seen, err := s.store.SeenPaymentHashes(r.Context(), bankimport.Hashes(txns))
	if err != nil {
		return nil, nil, err
	}
	targets, err := s.store.IssuedInvoiceTargets(r.Context())
	if err != nil {
		return nil, nil, err
	}
	ibans, err := s.store.NeighborIBANMap(r.Context())
	if err != nil {
		return nil, nil, err
	}
	recorded, err = s.store.ListRecordedPayments(r.Context())
	if err != nil {
		return nil, nil, err
	}
	others, err := s.importedCredits(r.Context(), txns)
	if err != nil {
		return nil, nil, err
	}
	// An IBAN identifies a neighbor, not a chosen invoice. It is an automatic
	// account match only when that neighbor has one invoiced year.
	patterns := refPatterns(targets)
	accounts := ibanInvoiceAccounts(targets) // neighbor ID → one unambiguous year
	issued := make(map[int64]store.InvoiceRefTarget, len(targets))
	for _, t := range targets {
		issued[t.ID] = t
	}
	payments := make(map[int64]store.RecordedPayment, len(recorded))
	for _, p := range recorded {
		payments[p.ID] = p
	}

	rows = make([]paymentImportRow, 0, len(txns))
	states := bankimport.ImportStates(txns, seen)
	for n, t := range txns {
		row := paymentImportRow{Txn: t, AlreadyImported: states[n] == bankimport.Imported}
		named := namedInvoices(patterns, t.Reference)
		row.Payer = ibans[strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(t.IBAN), " ", ""))]
		row.Concerns = row.Payer
		if len(named) > 0 {
			row.Concerns = named[0].NeighborID
			if slices.ContainsFunc(named, func(t store.InvoiceRefTarget) bool { return t.NeighborID != row.Concerns }) {
				row.Concerns = 0
			}
		}
		if states[n] == bankimport.New {
			row.Imported = importedElsewhere(t, row.Concerns, others)
		}
		row.MaybeImported = states[n] == bankimport.Unclear || row.Imported != nil
		switch {
		case row.MaybeImported || severalAccounts(named):
			row.Suggested = named
		case len(named) > 0:
			row.assign(named[0], store.MatchReference)
		default:
			// A payer IBAN requests FIFO in one year, never a preference for an
			// arbitrary invoice. Multiple years require explicit manual selection.
			if account, ok := accounts[row.Concerns]; ok {
				row.assign(account, store.MatchIBAN)
			}
		}
		if choices != nil && !row.AlreadyImported {
			row.answer(choices, issued, payments)
		}
		rows = append(rows, row)
	}
	err = holdRecorded(rows, recorded, func(yearID, neighborID int64) (map[int64]decimal.Decimal, error) {
		return s.store.InvoicesOpen(r.Context(), yearID, neighborID)
	})
	return rows, recorded, err
}

// ibanInvoiceAccounts only resolves the account. Invoice identity is cleared so
// an IBAN match cannot accidentally become an explicit newest-invoice choice.
func ibanInvoiceAccounts(targets []store.InvoiceRefTarget) map[int64]store.InvoiceRefTarget {
	accounts := make(map[int64]store.InvoiceRefTarget)
	ambiguous := make(map[int64]bool)
	for _, target := range targets {
		if ambiguous[target.NeighborID] {
			continue
		}
		if current, ok := accounts[target.NeighborID]; ok {
			if current.YearID != target.YearID {
				delete(accounts, target.NeighborID)
				ambiguous[target.NeighborID] = true
			}
			continue
		}
		target.ID, target.Number, target.PaymentReference = 0, "", ""
		accounts[target.NeighborID] = target
	}
	return accounts
}

// handlePaymentImportForm renders the upload form.
func (s *Server) handlePaymentImportForm(w http.ResponseWriter, r *http.Request) {
	batches, err := s.store.ListPaymentImportBatches(r.Context(), 20)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	data := s.newPage(w, r, "Zahlungen importieren", "payimport")
	data["Batches"] = batches
	s.render(w, r, "payment_import", data)
}

// msgImportTooLarge is the flash for an import file over maxImportPayloadLen.
const msgImportTooLarge = "Die Datei ist zu groß — höchstens 4 MB sind möglich. Bitte den Export auf einen kürzeren Zeitraum beschränken."

// msgImportExpired is the flash for a commit whose server-side upload is gone
// (expired, already purged, or never made on this account).
const msgImportExpired = "Die Vorschau ist abgelaufen oder ungültig — bitte die Datei erneut hochladen und prüfen."

// msgImportRunning is the flash for a commit next to another one, which may be the
// same statement sent twice.
const msgImportRunning = "Gerade wird schon ein Kontoauszug verbucht, das Ergebnis steht gleich unter „Letzte Importläufe“. Einen anderen Auszug danach bitte erneut hochladen."

// readImportFile reads an uploaded import file, reporting (nil, false, nil)
// when it exceeds maxImportPayloadLen. The old io.LimitReader silently
// truncated such a file and parsed whatever prefix fit.
func readImportFile(file io.Reader) ([]byte, bool, error) {
	raw, err := io.ReadAll(io.LimitReader(file, maxImportPayloadLen+1))
	if err != nil {
		return nil, false, err
	}
	if len(raw) > maxImportPayloadLen {
		return nil, false, nil
	}
	return raw, true, nil
}

// currentUserID is the id of the signed-in user, 0 without one.
func (s *Server) currentUserID(r *http.Request) int64 {
	if u := s.currentUser(r); u != nil {
		return u.ID
	}
	return 0
}

// handlePaymentImportPreview parses the uploaded statement and shows which credits
// match an invoice. No payment is written; the file itself is parked server-side
// (store.SaveImportUpload) and the commit names it by token. Echoing the raw
// file through a hidden field made a medium-sized statement exceed the body cap
// on its way back and fail as a bogus CSRF error.
func (s *Server) handlePaymentImportPreview(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(maxImportPayloadLen); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			s.setFlash(w, r, "error", msgImportTooLarge)
			redirect(w, r, "/payments/import")
			return
		}
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	file, _, err := r.FormFile("file")
	if err != nil {
		s.setFlash(w, r, "error", "Bitte eine CSV- oder camt.053-Datei wählen.")
		redirect(w, r, "/payments/import")
		return
	}
	defer file.Close()
	raw, fits, err := readImportFile(file)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	if !fits {
		s.setFlash(w, r, "error", msgImportTooLarge)
		redirect(w, r, "/payments/import")
		return
	}
	txns, excluded, perr := bankimport.ParseStatement(raw)
	if perr != nil {
		s.setFlash(w, r, "error", perr.Error())
		redirect(w, r, "/payments/import")
		return
	}
	rows, recorded, err := s.matchTxns(r, txns, nil)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	token, err := s.store.SaveImportUpload(r.Context(), store.ImportUploadPayment, s.currentUserID(r), 0, raw)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	// Offer manual assignment for whatever stayed unmatched.
	importable, unmatched, maybeImported, maybeRecorded := 0, false, false, false
	for _, row := range rows {
		if row.Importable() {
			importable++
		}
		unmatched = unmatched || !row.Matched && !row.AlreadyImported && !row.Held
		maybeImported = maybeImported || row.MaybeImported
		maybeRecorded = maybeRecorded || row.Held || row.Recorded != nil
	}
	data := s.newPage(w, r, "Zahlungs-Import Vorschau", "payimport")
	if unmatched {
		assignable, err := s.store.ListAssignableInvoices(r.Context())
		if err != nil {
			s.serverError(w, r.URL.Path, err)
			return
		}
		data["Assignable"] = assignable
		if data["Settled"], err = s.store.SettledInvoices(r.Context()); err != nil {
			s.serverError(w, r.URL.Path, err)
			return
		}
	}
	data["Rows"] = rows
	data["Importable"] = importable
	data["Total"] = len(rows)
	data["Excluded"] = excluded
	data["MaybeImported"] = maybeImported
	data["MaybeRecorded"] = maybeRecorded
	data["RecordedMarks"] = store.RecordedMarks(recorded)
	data["UploadToken"] = token
	s.render(w, r, "payment_import", data)
}

const (
	// msgAssignmentChanged is the reason for not booking a paymentImportRow.Changed.
	msgAssignmentChanged = "Zuordnung hat sich seit der Vorschau geändert"
	// msgMaybeRecorded is the reason for leaving a paymentImportRow.Held.
	msgMaybeRecorded = "Zahlung evtl. bereits erfasst"
)

// paymentImportSkip is a credit the commit could not book, with the reason.
type paymentImportSkip struct {
	Label  string // invoice number, or amount when there is none
	Reason string
}

// paymentImportSkipReason classifies a per-credit ImportPayment failure. A
// business refusal (erased account, invoice no longer issued, neighbor no
// longer in the year) concerns that credit alone: it is reported and the rest
// of the statement is still booked. ok=false means an infrastructure error.
func paymentImportSkipReason(err error) (string, bool) {
	switch {
	case errors.Is(err, store.ErrNeighborAnonymized):
		return "Nachbar anonymisiert", true
	case errors.Is(err, store.ErrNotFound):
		return "Rechnung oder Nachbar nicht mehr buchbar", true
	case errors.Is(err, store.ErrYearCompleted):
		return "Abrechnungsjahr abgeschlossen", true
	case errors.Is(err, store.ErrInvoiceLocked):
		return "Rechnung gesperrt", true
	case errors.Is(err, store.ErrPaymentRecordedSince):
		return "Zahlung inzwischen von Hand erfasst oder geändert", true
	case errors.Is(err, store.ErrRecordedPaymentChanged):
		return "Erfasste Zahlung inzwischen geändert oder schon verknüpft", true
	}
	return "", false
}

// paymentImportResult counts what became of the credits of one statement.
type paymentImportResult struct {
	Booked, Linked int
	Waiting        int // may already be recorded, see holdRecorded
	Skipped        []paymentImportSkip
}

// Summary is the commit's flash text: booked count first, then every skipped
// credit with its reason (the first few by name).
func (res paymentImportResult) Summary() string {
	msg := itoa(res.Booked) + " Zahlung(en) importiert und zugeordnet."
	if res.Linked > 0 {
		msg += " " + itoa(res.Linked) + " mit einer erfassten Zahlung verknüpft."
	}
	if res.Waiting > 0 {
		msg += " " + itoa(res.Waiting) + " nicht verbucht, weil evtl. bereits erfasst."
	}
	if len(res.Skipped) == 0 {
		return msg
	}
	const named = 5
	parts := make([]string, 0, named)
	for i, sk := range res.Skipped {
		if i == named {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, sk.Label+" ("+sk.Reason+")")
	}
	return msg + " " + itoa(len(res.Skipped)) + " übersprungen: " + strings.Join(parts, ", ") + "."
}

// handlePaymentImportCommit re-parses the statement parked by the preview and
// books each matched, not-yet-imported credit as a payment. ImportPayment dedups
// by hash, so a re-submit (or re-uploading the same statement) never
// double-books. A credit the store refuses for a business reason is skipped and
// named in the summary; only an infrastructure error aborts with a 500.
func (s *Server) handlePaymentImportCommit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	token := trimmed(r, "upload_token")
	if token == "" || len(token) > maxNameLen {
		s.setFlash(w, r, "error", msgImportExpired)
		redirect(w, r, "/payments/import")
		return
	}
	raw, err := s.store.LoadImportUpload(r.Context(), token, store.ImportUploadPayment, s.currentUserID(r), 0)
	if errors.Is(err, store.ErrNotFound) {
		s.setFlash(w, r, "error", msgImportExpired)
		redirect(w, r, "/payments/import")
		return
	} else if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	txns, perr := bankimport.Parse(raw)
	if perr != nil {
		s.setFlash(w, r, "error", perr.Error())
		redirect(w, r, "/payments/import")
		return
	}
	if !previewListsOnly(r.PostForm, txns) {
		s.setFlash(w, r, "error", msgImportExpired)
		redirect(w, r, "/payments/import")
		return
	}
	run, err := s.store.StartPaymentImport(r.Context())
	if errors.Is(err, store.ErrImportRunning) {
		s.setFlash(w, r, "error", msgImportRunning)
		redirect(w, r, "/payments/import")
		return
	} else if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	defer run.End()
	rows, _, err := s.matchTxns(r, txns, r.PostForm)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	batchRows := make([]store.PaymentImportRowInput, 0, len(rows))
	for i, row := range rows {
		status, reason := store.PaymentImportPending, ""
		switch {
		case row.AlreadyImported:
			status, reason = store.PaymentImportDuplicate, "Bereits in einem früheren Import verbucht"
		case row.Changed:
			status, reason = store.PaymentImportUnmatched, msgAssignmentChanged
		case row.LinkTo != 0:
		case row.Held:
			status, reason = store.PaymentImportUnmatched, msgMaybeRecorded
		case !row.Matched && row.MaybeImported:
			status, reason = store.PaymentImportUnmatched, "Möglicherweise bereits importiert"
		case !row.Matched:
			status, reason = store.PaymentImportUnmatched, "Keine Rechnung zugeordnet"
		}
		batchRows = append(batchRows, store.PaymentImportRowInput{
			RowNo: i + 1, TransactionHash: row.Txn.Hash, TransactionDate: row.Txn.Date,
			Amount: row.Txn.Amount, Reference: row.Txn.Reference, PayerName: row.Txn.Name,
			PayerIBAN: row.Txn.IBAN, MatchMethod: row.MatchedBy, Status: status, Reason: reason,
			YearID: row.YearID, NeighborID: row.neighbor(), InvoiceID: row.InvoiceID,
		})
	}
	sourceHash := sha256.Sum256(raw)
	batchID, batchRowIDs, err := s.store.CreatePaymentImportBatch(
		r.Context(), s.currentUserID(r), fmt.Sprintf("%x", sourceHash), batchRows,
	)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	known := make(map[string]bool)
	for _, mark := range strings.Fields(r.PostForm.Get(recordedField)) {
		known[mark] = true
	}
	s.commitPaymentImportBatch(w, r, run, batchID, batchRowIDs, rows, known)
}

// commitPaymentImportBatch links the credits that are recorded already, then books
// those that rows assign. known has the marks of the recorded payments that the
// preview was based on.
func (s *Server) commitPaymentImportBatch(w http.ResponseWriter, r *http.Request, run *store.PaymentImport, batchID int64, batchRowIDs []int64, rows []paymentImportRow, known map[string]bool) {
	finish := func(failed bool) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		defer cancel()
		return s.store.FinishPaymentImportBatch(ctx, batchID, failed)
	}
	finished := false
	resultURL := "/payments/import/batches/" + itoa64(batchID)
	reportFailure := func(err error) {
		if errors.Is(err, store.ErrImportBatchClosed) {
			finished = true
			redirect(w, r, resultURL)
			return
		}
		s.serverError(w, r.URL.Path, err)
	}
	defer func() {
		if !finished {
			if err := finish(true); err != nil {
				slog.Error("finalize interrupted payment import", "batch_id", batchID, "err", err)
			}
		}
	}()
	var linked []int64
	// Atomic: hash + payment are booked together, so a failure never leaves the
	// credit marked-imported-but-unbooked (which would skip it forever).
	commit := func(rowID int64, row paymentImportRow) (bool, error) {
		if row.LinkTo != 0 {
			return run.LinkImportedPayment(r.Context(), rowID, row.Txn.Hash, row.LinkTo)
		}
		// A statement without a parseable date carries the zero time; book it as
		// received today. The de-dup hash is unaffected (it never uses time.Now()).
		paidOn := row.Txn.Date
		if paidOn.IsZero() {
			paidOn = time.Now()
		}
		return run.ImportPayment(r.Context(), rowID, row.Txn.Hash, row.YearID, row.NeighborID, row.InvoiceID, row.Txn.Amount, paidOn, bankImportNote(row.Txn.Reference), known, linked)
	}
	var result paymentImportResult
	var links, bookings []int
	for i, row := range rows {
		switch {
		case row.Changed:
			result.Skipped = append(result.Skipped, paymentImportSkip{Label: deDecimal(row.Txn.Amount) + " €", Reason: msgAssignmentChanged})
		case row.Held:
			result.Waiting++
		case row.LinkTo != 0:
			links, linked = append(links, i), append(linked, row.LinkTo)
		case row.Importable():
			bookings = append(bookings, i)
		}
	}
	for _, i := range append(links, bookings...) {
		row := rows[i]
		fresh, err := commit(batchRowIDs[i], row)
		if err != nil {
			reason, business := paymentImportSkipReason(err)
			if !business {
				// Rows booked so far are committed and audited (ImportPayment
				// writes its audit row in the same transaction).
				reportFailure(err)
				return
			}
			// The transaction rolled back, hash included: once the cause is
			// fixed, a re-import books this credit.
			label := row.InvoiceNumber
			if label == "" {
				label = deDecimal(row.Txn.Amount) + " €"
			}
			result.Skipped = append(result.Skipped, paymentImportSkip{Label: label, Reason: reason})
			if err := s.store.MarkPaymentImportRowSkipped(r.Context(), batchRowIDs[i], reason); err != nil {
				reportFailure(err)
				return
			}
			continue
		}
		switch {
		case !fresh: // a concurrent/earlier import already booked it
		case row.LinkTo != 0:
			result.Linked++
		default:
			result.Booked++
		}
	}
	if err := finish(false); err != nil {
		reportFailure(err)
		return
	}
	finished = true
	kind := "success"
	switch {
	case len(result.Skipped) > 0:
		kind = "error"
	case result.Waiting > 0:
		kind = "info"
	}
	s.setFlash(w, r, kind, result.Summary())
	redirect(w, r, resultURL)
}

// handlePaymentImportBatch renders the durable outcome of one statement run.
func (s *Server) handlePaymentImportBatch(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	batch, rows, err := s.store.GetPaymentImportBatch(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	data := s.newPage(w, r, "Zahlungsimport #"+itoa64(id), "payimport")
	data["Batch"], data["Rows"] = batch, rows
	s.render(w, r, "payment_import_batch", data)
}

// handlePaymentImportReport exports the exact stored outcomes, not a newly
// parsed approximation of the source file.
func (s *Server) handlePaymentImportReport(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	batch, rows, err := s.store.GetPaymentImportBatch(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	s.auditExport(r, "zahlungsimport-"+itoa64(id)+".csv", -1)
	cw, finish := csvDownload(w, r, "zahlungsimport-"+itoa64(id)+".csv")
	defer finish()
	_ = cw.Write([]string{"Import", "Quell-Fingerabdruck", "Position", "Datum", "Betrag (EUR)", "Status", "Grund", "Zuordnung", "Verwendungszweck", "Zahler", "IBAN", "Zahlungs-ID", "Korrektur-ID"})
	for _, row := range rows {
		date := ""
		if row.TransactionDate != nil {
			date = row.TransactionDate.Format("2006-01-02")
		}
		_ = cw.Write([]string{
			strconv.FormatInt(batch.ID, 10), batch.SourceSHA256, strconv.Itoa(row.RowNo), date,
			deDecimal(row.Amount), row.StatusLabel(), csvSafe(row.Reason), csvSafe(row.MatchMethod),
			csvSafe(row.Reference), csvSafe(row.PayerName), csvSafe(row.PayerIBAN),
			strconv.FormatInt(row.PaymentID, 10), strconv.FormatInt(row.ReversalPaymentID, 10),
		})
	}
}

// handlePaymentImportReverse corrects one imported credit through an equal
// counter-entry. The original payment and import row remain unchanged evidence.
func (s *Server) handlePaymentImportReverse(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	_, batchID, err := s.store.ReverseImportedPayment(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrImportAlreadyReversed):
		s.setFlash(w, r, "info", "Diese Importzahlung wurde bereits durch eine Gegenbuchung korrigiert.")
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
		return
	case err != nil:
		s.serverError(w, r.URL.Path, err)
		return
	default:
		s.setFlash(w, r, "success", "Korrektur als Gegenbuchung erfasst. Die ursprüngliche Zahlung bleibt im Journal erhalten.")
	}
	redirect(w, r, "/payments/import/batches/"+itoa64(batchID))
}

// handlePaymentImportUnlink separates a credit from the recorded payment that it
// was linked to by mistake.
func (s *Server) handlePaymentImportUnlink(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	batchID, err := s.store.UnlinkImportedPayment(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrImportNotLinked):
		s.setFlash(w, r, "info", "Diese Verknüpfung ist bereits gelöst.")
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
		return
	case err != nil:
		s.serverError(w, r.URL.Path, err)
		return
	default:
		s.setFlash(w, r, "success", "Verknüpfung gelöst. Die erfasste Zahlung bleibt bestehen. Der Eingang ist damit nicht verbucht; dafür die Datei erneut hochladen.")
	}
	redirect(w, r, "/payments/import/batches/"+itoa64(batchID))
}
