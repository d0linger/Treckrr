package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
	"github.com/d0linger/treckrr/internal/web"
)

// The neighbor portal ("Nachbarportal") is one public link per neighbor across
// all billing years. It is composed of what the single-purpose links already
// show: the running statement of a year (statement_share.go) and the frozen
// invoice with PDF and GiroCode (invoice_document_page.go). On top of that the
// neighbor can file requests, which never book or change anything themselves
// (neighbor_portal_requests.go).
//
// The link follows the same rules as the other two: only the token hash is
// stored, the raw link reaches the creator once through a short-lived cookie,
// token misses are rate limited per client and revocation is immediate.

// portalAccess is a resolved portal link for one request.
type portalAccess struct {
	Share    store.PortalShare
	Neighbor *models.Neighbor
	Base     string // "/s/nachbar/{token}", the prefix of every portal route
}

// portalYear is one billing year on the portal overview.
type portalYear struct {
	ID        int64
	Year      int
	Completed bool
	Net       decimal.Decimal
	Paid      decimal.Decimal
	Remaining decimal.Decimal // negative for a credit
	Pending   *models.InvoiceContent
	Invoices  []portalInvoice
}

// Open is the amount still owed, zero for a settled year or a credit.
func (y portalYear) Open() decimal.Decimal { return decimal.Max(y.Remaining, decimal.Zero) }

// CreditAmount is the neighbor's credit as a positive amount.
func (y portalYear) CreditAmount() decimal.Decimal {
	return decimal.Max(y.Remaining.Neg(), decimal.Zero)
}

// portalInvoice is one issued invoice on the portal overview.
type portalInvoice struct {
	ID        int64
	Number    string
	IssuedOn  time.Time
	Gross     decimal.Decimal
	Remaining decimal.Decimal
	Viewable  bool // legacy invoices without a frozen snapshot have no public page
}

// portalHome is the public projection behind the portal overview. It holds
// this neighbor's own figures only.
type portalHome struct {
	Issuer       string
	Recipient    string
	AsOf         time.Time
	ExpiresAt    time.Time
	Remaining    decimal.Decimal // all years; negative for a credit
	Paid         decimal.Decimal
	Years        []portalYear
	RequestYear  *models.BillingYear // open year whose catalog requests use
	Permissions  store.PortalPermissions
	Undecided    int // requests the operator has not decided yet
	AwaitingMe   int // requests that wait for the neighbor's answer
	HasRequests  bool
	PriceSheetID int64 // year whose price sheet is offered, 0 for none
}

// Open is the amount still owed over all years.
func (h portalHome) Open() decimal.Decimal { return decimal.Max(h.Remaining, decimal.Zero) }

// CreditAmount is the neighbor's credit over all years as a positive amount.
func (h portalHome) CreditAmount() decimal.Decimal {
	return decimal.Max(h.Remaining.Neg(), decimal.Zero)
}

// resolveNeighborPortal applies the bounded, rate-limited token resolution of
// the other public links to every portal route and marks the response as
// uncacheable. Only the token hash reaches the store.
func (s *Server) resolveNeighborPortal(w http.ResponseWriter, r *http.Request) (portalAccess, bool) {
	token := r.PathValue("token")
	if token == "" || len(token) > maxBelegShareTokenLen {
		s.notFound(w, r)
		return portalAccess{}, false
	}
	clientIP := s.clientIP(r)
	if s.logins.shareBlocked(r.Context(), clientIP) {
		s.notFound(w, r)
		return portalAccess{}, false
	}
	share, ok, err := s.store.ResolvePortalShare(r.Context(), store.HashToken(token))
	if err != nil {
		s.serverError(w, "neighbor portal: resolve", err)
		return portalAccess{}, false
	}
	if !ok {
		s.logins.shareMiss(r.Context(), clientIP)
		s.notFound(w, r)
		return portalAccess{}, false
	}
	neighbor, err := s.store.GetNeighbor(r.Context(), share.NeighborID)
	if err != nil {
		s.notFound(w, r)
		return portalAccess{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	return portalAccess{Share: share, Neighbor: neighbor, Base: "/s/nachbar/" + token}, true
}

// portalYearAccess resolves the link and a billing year of its neighbor from
// the {year} path segment. A year the neighbor does not belong to is a 404.
func (s *Server) portalYearAccess(w http.ResponseWriter, r *http.Request) (portalAccess, int64, bool) {
	access, ok := s.resolveNeighborPortal(w, r)
	if !ok {
		return access, 0, false
	}
	yearID, err := formInt64FromPath(r, "year")
	if err != nil {
		s.notFound(w, r)
		return access, 0, false
	}
	member, err := s.store.NeighborInYear(r.Context(), yearID, access.Neighbor.ID)
	if err != nil {
		s.serverError(w, "neighbor portal: year", err)
		return access, 0, false
	}
	if !member {
		s.notFound(w, r)
		return access, 0, false
	}
	return access, yearID, true
}

// portalInvoiceAccess resolves the link and one issued invoice of its
// neighbor from the {invoice} path segment.
func (s *Server) portalInvoiceAccess(w http.ResponseWriter, r *http.Request) (portalAccess, models.Invoice, bool) {
	access, ok := s.resolveNeighborPortal(w, r)
	if !ok {
		return access, models.Invoice{}, false
	}
	invoiceID, err := formInt64FromPath(r, "invoice")
	if err != nil {
		s.notFound(w, r)
		return access, models.Invoice{}, false
	}
	invoice, err := s.store.GetInvoiceDocument(r.Context(), invoiceID)
	if err != nil || invoice.NeighborID != access.Neighbor.ID || invoice.Kind != "invoice" ||
		invoice.Status != "issued" || invoice.Content == nil {
		s.notFound(w, r)
		return access, models.Invoice{}, false
	}
	return access, invoice, true
}

// portalPage starts the template data of a public portal page. It carries no
// user, so the layout renders without navigation even for a signed-in operator.
func (s *Server) portalPage(r *http.Request, access portalAccess, title string) pageData {
	return pageData{
		"Title": title, "Theme": s.themeFromCookie(r),
		"PortalBase": access.Base, "PortalPermissions": access.Share.PortalPermissions,
	}
}

// recordPortalEvent logs an access or download. A link revoked since it was
// resolved is a 404, like any other dead link.
func (s *Server) recordPortalEvent(w http.ResponseWriter, r *http.Request, access portalAccess, event string) bool {
	err := s.store.RecordPortalEvent(r.Context(), access.Share.ID, access.Neighbor.ID, event)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return false
	}
	if err != nil {
		s.serverError(w, "neighbor portal: event", err)
		return false
	}
	return true
}

// loadPortalHome assembles the overview from the same sources the operator's
// pages use: the all-years statement, the payable balance per year, the
// active invoices with their open rest and the work not invoiced yet.
func (s *Server) loadPortalHome(r *http.Request, access portalAccess) (portalHome, error) {
	ctx := r.Context()
	home := portalHome{
		Recipient: access.Neighbor.Name, AsOf: time.Now(),
		ExpiresAt: access.Share.ExpiresAt, Permissions: access.Share.PortalPermissions,
	}
	company, err := s.store.GetCompany(ctx)
	if err != nil {
		return home, err
	}
	home.Issuer = company.Name
	statement, err := s.store.ReadNeighborStatement(ctx, access.Neighbor.ID)
	if err != nil {
		return home, err
	}
	for _, h := range statement.Years {
		year := portalYear{ID: h.YearID, Year: h.Year, Completed: h.Status == models.YearCompleted, Net: h.Net, Paid: h.PaidAmount}
		invoices, err := s.store.ListActiveInvoices(ctx, h.YearID, access.Neighbor.ID)
		if err != nil {
			return home, err
		}
		if len(invoices) == 0 {
			if year.Remaining, err = s.store.AccountRemaining(ctx, h.YearID, access.Neighbor.ID); err != nil {
				return home, err
			}
		} else {
			// The year's balance and the open rest of its invoices come from
			// one snapshot: a payment booked in between cannot make the year
			// say one amount and its only invoice another.
			account, err := s.store.ReadInvoiceAccountReconciliation(ctx, h.YearID, access.Neighbor.ID)
			if err != nil {
				return home, err
			}
			year.Remaining = account.AnnualRemaining
			open := make(map[int64]decimal.Decimal, len(account.Allocations.Invoices))
			for _, allocation := range account.Allocations.Invoices {
				open[allocation.InvoiceID] = allocation.Remaining
			}
			for _, invoice := range invoices {
				rest, known := open[invoice.ID]
				if !known {
					continue // issued after the snapshot: listed on the next load
				}
				row := portalInvoice{ID: invoice.ID, Number: invoice.Number, IssuedOn: invoice.IssuedOn, Remaining: rest}
				if invoice.Content != nil {
					row.Gross, row.Viewable = invoice.Content.Gross, true
				}
				year.Invoices = append(year.Invoices, row)
			}
		}
		if !year.Completed {
			content, err := s.store.BuildPendingInvoiceContent(ctx, h.YearID, access.Neighbor.ID)
			switch {
			case errors.Is(err, store.ErrNoPendingEntries):
			case err != nil:
				return home, err
			default:
				year.Pending = &content
			}
		}
		home.Remaining = home.Remaining.Add(year.Remaining)
		home.Paid = home.Paid.Add(year.Paid)
		home.Years = append(home.Years, year)
		if home.PriceSheetID == 0 {
			home.PriceSheetID = year.ID // newest year first
		}
	}
	if home.RequestYear, err = s.portalRequestYear(r, statement.Years); err != nil {
		return home, err
	}
	if home.RequestYear != nil {
		home.PriceSheetID = home.RequestYear.ID
	}
	requests, err := s.store.ListNeighborPortalRequests(ctx, access.Neighbor.ID, 100)
	if err != nil {
		return home, err
	}
	home.HasRequests = len(requests) > 0
	for _, req := range requests {
		switch {
		case req.AwaitsNeighbor() && home.Permissions.Allows(req.Kind):
			home.AwaitingMe++
		case !req.Closed():
			home.Undecided++
		}
	}
	return home, nil
}

// portalRequestYear picks the year whose catalog a request refers to: the
// newest year of the neighbor that is still open. Nil when every year is
// completed; requests for work are then not offered.
func (s *Server) portalRequestYear(r *http.Request, years []store.NeighborYearHistoryRow) (*models.BillingYear, error) {
	for _, h := range years { // newest first
		if h.Status == models.YearCompleted {
			continue
		}
		year, err := s.store.GetBillingYear(r.Context(), h.YearID)
		if err != nil {
			return nil, err
		}
		// The year may have been completed since the history was read.
		if year.Base == nil || year.Completed() {
			continue
		}
		return year, nil
	}
	return nil, nil
}

// handleNeighborPortal renders the portal overview for a valid link.
func (s *Server) handleNeighborPortal(w http.ResponseWriter, r *http.Request) {
	access, ok := s.resolveNeighborPortal(w, r)
	if !ok {
		return
	}
	if !s.recordPortalEvent(w, r, access, "access") {
		return
	}
	home, err := s.loadPortalHome(r, access)
	if err != nil {
		s.serverError(w, "neighbor portal: home", err)
		return
	}
	data := s.portalPage(r, access, "Nachbarportal")
	data["Portal"] = home
	data["PortalSent"] = portalSentNotice(r)
	s.render(w, r, "portal_home", data)
}

// portalSentChanged is the notice for an answer that was written against an
// older state of the request and therefore not stored.
const portalSentChanged = "geaendert"

// portalSentNotice accepts only the notices the portal's own forms produce.
func portalSentNotice(r *http.Request) string {
	switch sent := r.URL.Query().Get("gesendet"); sent {
	case store.PortalKindJob, store.PortalKindContact, store.PortalKindUsage, "antwort", portalSentChanged:
		return sent
	default:
		return ""
	}
}

// handlePortalStatement renders one year's running statement inside the
// portal. It is the statement link's page with portal routes.
func (s *Server) handlePortalStatement(w http.ResponseWriter, r *http.Request) {
	access, yearID, ok := s.portalYearAccess(w, r)
	if !ok {
		return
	}
	if !s.recordPortalEvent(w, r, access, "access") {
		return
	}
	view, err := s.loadStatementShareView(r, access.Neighbor.ID, yearID)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, "neighbor portal: statement", err)
		return
	}
	data := s.portalPage(r, access, "Zwischenstand "+strconv.Itoa(view.Year))
	data["Statement"], data["FeedbackResult"] = view, feedbackResult(r)
	data["StatementBase"], data["PortalHome"] = access.Base+"/jahr/"+itoa64(yearID), access.Base
	s.render(w, r, "statement_share", data)
}

// handlePortalPriceSheet serves the price list of one of the neighbor's years.
func (s *Server) handlePortalPriceSheet(w http.ResponseWriter, r *http.Request) {
	access, yearID, ok := s.portalYearAccess(w, r)
	if !ok {
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil || year.Base == nil {
		s.notFound(w, r)
		return
	}
	if !s.recordPortalEvent(w, r, access, "download") {
		return
	}
	s.writePriceSheet(w, r, year.Base)
}

// handlePortalStatementFeedback records a confirmation or an objection to a
// year's running statement. It never changes bookings or balances.
func (s *Server) handlePortalStatementFeedback(w http.ResponseWriter, r *http.Request) {
	access, yearID, ok := s.portalYearAccess(w, r)
	if !ok {
		return
	}
	feedback, ok := s.statementFeedbackFromForm(w, r, access.Neighbor.ID, yearID)
	if !ok {
		return
	}
	err := s.store.CreatePortalStatementFeedback(r.Context(), access.Share.ID, access.Neighbor.ID, yearID,
		feedback.Status, feedback.Label, feedback.Amount, feedback.Message)
	if !s.feedbackStored(w, r, "neighbor portal: statement feedback", err) {
		return
	}
	redirect(w, r, access.Base+"/jahr/"+itoa64(yearID)+"?feedback="+feedback.Status)
}

// handlePortalInvoice renders one frozen invoice inside the portal.
func (s *Server) handlePortalInvoice(w http.ResponseWriter, r *http.Request) {
	access, invoice, ok := s.portalInvoiceAccess(w, r)
	if !ok {
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), invoice.BillingYearID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if !s.recordPortalEvent(w, r, access, "access") {
		return
	}
	// Public output contains neither current neighbor fields nor annual data.
	neighbor := &models.Neighbor{ID: access.Neighbor.ID, Name: invoice.Content.Recipient.Name}
	s.renderInvoiceDocument(w, r, neighbor, year, invoice, invoicePublicLink{
		Base: access.Base + "/rechnung/" + itoa64(invoice.ID), Home: access.Base, Feedback: true,
	})
}

// handlePortalInvoicePDF serves the immutable invoice PDF through the portal.
func (s *Server) handlePortalInvoicePDF(w http.ResponseWriter, r *http.Request) {
	access, invoice, ok := s.portalInvoiceAccess(w, r)
	if !ok {
		return
	}
	view, err := s.loadInvoiceDocumentView(r.Context(), invoice)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	blob, err := s.documents().invoicePDF(view)
	if err != nil {
		s.serverError(w, "neighbor portal: pdf", err)
		return
	}
	if !s.recordPortalEvent(w, r, access, "download") {
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="Rechnung_`+sanitizeFilename(invoice.Number)+`.pdf"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(blob)
}

// handlePortalInvoiceEpcQR serves the GiroCode of an invoice's open rest.
func (s *Server) handlePortalInvoiceEpcQR(w http.ResponseWriter, r *http.Request) {
	_, invoice, ok := s.portalInvoiceAccess(w, r)
	if !ok {
		return
	}
	s.writeInvoiceEpcQR(w, r, invoice)
}

// handlePortalInvoiceFeedback records a confirmation or an objection against
// the immutable invoice snapshot; it never edits bookings or invoice values.
func (s *Server) handlePortalInvoiceFeedback(w http.ResponseWriter, r *http.Request) {
	access, invoice, ok := s.portalInvoiceAccess(w, r)
	if !ok {
		return
	}
	feedback, ok := s.invoiceFeedbackFromForm(w, r)
	if !ok {
		return
	}
	position, ok := feedback.linePosition(w, s, invoice)
	if !ok {
		return
	}
	err := s.store.CreatePortalInvoiceFeedback(r.Context(), access.Share.ID, invoice.ID, access.Neighbor.ID,
		invoice.Content.Hash, feedback.Status, position, feedback.Message)
	if !s.feedbackStored(w, r, "neighbor portal: invoice feedback", err) {
		return
	}
	redirect(w, r, access.Base+"/rechnung/"+itoa64(invoice.ID)+"?feedback="+feedback.Status)
}

// statementFeedback is a validated response to a running statement.
type statementFeedback struct {
	Status  string
	Label   string
	Amount  decimal.NullDecimal
	Message string
}

// statementFeedbackFromForm validates a statement response for both the
// statement link and the portal. A line choice is checked against the pending
// invoice lines and frozen as label and amount.
func (s *Server) statementFeedbackFromForm(w http.ResponseWriter, r *http.Request, neighborID, yearID int64) (statementFeedback, bool) {
	var out statementFeedback
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Rückmeldung konnte nicht verarbeitet werden.")
		return out, false
	}
	out.Status = r.FormValue("status")
	if out.Status != "confirmed" && out.Status != "disputed" {
		s.badRequest(w, "Ungültige Rückmeldung.")
		return out, false
	}
	out.Message = strings.TrimSpace(r.FormValue("message"))
	if utf8.RuneCountInString(out.Message) > maxNoteLen {
		s.badRequest(w, "Die Nachricht ist zu lang.")
		return out, false
	}
	if out.Status == "disputed" && out.Message == "" {
		s.badRequest(w, "Bitte den Einwand kurz beschreiben.")
		return out, false
	}
	if raw := strings.TrimSpace(r.FormValue("line")); raw != "" && out.Status == "disputed" {
		index, key, keyed := strings.Cut(raw, ":")
		idx, err := strconv.Atoi(index)
		if err != nil || idx < 0 || len(index) > 6 || !keyed || len(key) != 64 {
			s.badRequest(w, "Ungültige Position.")
			return out, false
		}
		content, err := s.store.BuildPendingInvoiceContent(r.Context(), yearID, neighborID)
		if err != nil && !errors.Is(err, store.ErrNoPendingEntries) {
			s.serverError(w, "statement feedback: lines", err)
			return out, false
		}
		if err != nil || idx >= len(content.Lines) || content.Lines[idx].FeedbackKey() != key {
			s.badRequest(w, "Die Positionen haben sich inzwischen geändert. Bitte die Seite neu laden und den Einwand erneut senden.")
			return out, false
		}
		line := content.Lines[idx]
		out.Label = web.Date(line.Date) + " · " + line.Label
		if utf8.RuneCountInString(out.Label) > 300 {
			out.Label = string([]rune(out.Label)[:300])
		}
		out.Amount = decimal.NullDecimal{Decimal: line.Cost, Valid: true}
	}
	if out.Status == "confirmed" {
		out.Message = ""
	}
	return out, true
}

// invoiceFeedback is the validated text of a response to an invoice. The line
// is resolved separately, because only that step needs the invoice.
type invoiceFeedback struct {
	Status  string
	Message string
	rawLine string
}

// invoiceFeedbackFromForm validates an invoice response for both the invoice
// link and the portal, before any invoice is read.
func (s *Server) invoiceFeedbackFromForm(w http.ResponseWriter, r *http.Request) (invoiceFeedback, bool) {
	var out invoiceFeedback
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Rückmeldung konnte nicht verarbeitet werden.")
		return out, false
	}
	out.Status = r.FormValue("status")
	if out.Status != "confirmed" && out.Status != "disputed" {
		s.badRequest(w, "Ungültige Rückmeldung.")
		return out, false
	}
	out.Message = strings.TrimSpace(r.FormValue("message"))
	if utf8.RuneCountInString(out.Message) > maxNoteLen {
		s.badRequest(w, "Die Nachricht ist zu lang.")
		return out, false
	}
	if out.Status == "disputed" && out.Message == "" {
		s.badRequest(w, "Bitte den Einwand kurz beschreiben.")
		return out, false
	}
	out.rawLine = strings.TrimSpace(r.FormValue("line"))
	if utf8.RuneCountInString(out.rawLine) > maxNameLen {
		s.badRequest(w, "Ungültige Rechnungsposition.")
		return out, false
	}
	return out, true
}

// linePosition resolves the chosen line against the invoice's frozen lines
// as a 1-based position. A confirmation refers to the whole invoice and
// carries no message.
func (f *invoiceFeedback) linePosition(w http.ResponseWriter, s *Server, invoice models.Invoice) (*int, bool) {
	var position *int
	if f.rawLine != "" {
		idx, err := strconv.Atoi(f.rawLine)
		if err != nil || idx < 0 || invoice.Content == nil || idx >= len(invoice.Content.Lines) {
			s.badRequest(w, "Ungültige Rechnungsposition.")
			return nil, false
		}
		line := idx + 1
		position = &line
	}
	if f.Status == "confirmed" {
		f.Message, position = "", nil
	}
	return position, true
}

// feedbackStored maps the outcome of storing a response to the public reply
// every link type gives: a dead link is a 404, an exhausted allowance a 429.
func (s *Server) feedbackStored(w http.ResponseWriter, r *http.Request, what string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	case errors.Is(err, store.ErrFeedbackLimit):
		writeErrorPage(w, http.StatusTooManyRequests, "Zu viele Rückmeldungen",
			"Über diesen Link wurden heute bereits viele Rückmeldungen gesendet. Bitte morgen erneut versuchen.")
	default:
		s.serverError(w, what, err)
	}
	return false
}
