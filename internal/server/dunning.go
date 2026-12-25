package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/mail"
	"github.com/d0linger/treckrr/internal/metrics"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/pdf"
	"github.com/d0linger/treckrr/internal/store"
)

// dunningStage maps a stage code to its German document heading + intro line.
// Stage 0 = friendly reminder (no fee), 1/2 = escalating Mahnungen. Chosen at
// print time; no state is persisted.
func dunningStage(stage int) (title, intro string) {
	// Title from the single source (models.DunningStageTitle) — the history
	// list's stageName template func reads the same switch, so a renamed stage
	// cannot drift between letter and list.
	title = models.DunningStageTitle(stage)
	switch stage {
	case 1:
		return title, "Trotz unserer Zahlungserinnerung ist der folgende Betrag noch offen. Wir bitten Sie, den Ausgleich umgehend vorzunehmen."
	case 2:
		return title, "Der folgende Betrag ist weiterhin offen. Bitte begleichen Sie ihn unverzüglich, um weitere Schritte zu vermeiden."
	default:
		return title, "Vermutlich haben Sie es übersehen – der folgende Betrag ist noch offen. Bitte gleichen Sie ihn bei Gelegenheit aus."
	}
}

// validDunningStage reports the stages the app can print and record:
// 0 = Zahlungserinnerung, 1/2 = Mahnungen — the range dunning_notices' CHECK
// constraint allows.
func validDunningStage(stage int) bool { return stage >= 0 && stage <= 2 }

// dunningStageParam reads the "stufe" parameter. Absent means the reminder
// (stage 0), as the links always did; anything else must be exactly 0, 1 or 2.
// An out-of-range stage used to print the reminder text and send it, after
// which recording it in the history failed on the CHECK constraint — the
// neighbor got a letter the app then listed nowhere.
func dunningStageParam(r *http.Request) (int, bool) {
	raw := strings.TrimSpace(r.FormValue("stufe"))
	if raw == "" {
		return 0, true
	}
	if len(raw) > 50 {
		return 0, false
	}
	stage, err := strconv.Atoi(raw)
	if err != nil || !validDunningStage(stage) {
		return 0, false
	}
	return stage, true
}

// msgInvalidDunningStage is the 400 text for a stage outside 0-2.
const msgInvalidDunningStage = "Ungültige Mahnstufe — erlaubt sind nur Zahlungserinnerung, 1. und 2. Mahnung."

// dunningYearParam accepts only positive billing-year IDs, including a checked
// parse so an overflowing value cannot become a saturated, apparently valid ID.
func dunningYearParam(r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.FormValue("year"))
	if len(raw) > 50 {
		return 0, false
	}
	yearID, err := strconv.ParseInt(raw, 10, 64)
	return yearID, err == nil && yearID > 0
}

// noOpenAmountMsg explains why a reminder for a settled account is refused.
func noOpenAmountMsg(name string) string {
	return "Für " + name + " ist kein Betrag offen — es wird keine Mahnung versendet oder vermerkt."
}

// handleMahnwesen renders the dunning list: neighbors in the selected billing
// year whose issued invoice is unpaid and past due (issue date + payment term).
func (s *Server) handleMahnwesen(w http.ResponseWriter, r *http.Request) {
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	// A configured term of 0 (due immediately) is valid; only a negative value —
	// which the settings form never stores — falls back to the default.
	term := company.EffectiveTermDays()
	// scope=alle switches to the cross-year open-items list (Nr. 37): the same
	// overdue definition, but yearID 0 pulls every year and the rows carry their
	// year so the Altersstaffel (30/60/90 tags in the template) means something.
	scopeYear, allYears := dunningScope(r, year.ID)
	rows, err := s.store.DunningRows(r.Context(), scopeYear, term, time.Now())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	lastNotices, err := s.store.LastDunningNoticesByInvoice(r.Context(), scopeYear)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}

	data := s.newPage(w, r, "Mahnwesen", "mahnwesen")
	data["Year"] = year
	data["Rows"] = rows
	data["Term"] = term
	data["AllYears"] = allYears
	data["LastNotices"] = lastNotices
	data["MailEnabled"] = s.cfg.MailEnabled()
	s.render(w, r, "mahnwesen", data)
}

// handleMahnwesenExport exports the overdue list of the selected year as a
// German-locale, semicolon-separated CSV (BOM + csvSafe), for the bookkeeping.
// Same overdue definition as the on-screen list (DunningRows).
func (s *Server) handleMahnwesenExport(w http.ResponseWriter, r *http.Request) {
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	term := company.EffectiveTermDays()
	scopeYear, allYears := dunningScope(r, year.ID)
	rows, err := s.store.DunningRows(r.Context(), scopeYear, term, time.Now())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}

	filename := fmt.Sprintf("treckrr_mahnwesen_%d.csv", year.Year)
	if allYears {
		filename = "treckrr_mahnwesen_alle_jahre.csv"
	}
	s.auditExport(r, filename, -1)
	cw, finish := csvDownload(w, r, filename)
	defer finish()
	header := []string{"Nachbar", "Rechnung", "Rechnungsdatum", "Fällig am", "Tage überfällig", "Offener Betrag (€)"}
	if allYears {
		header = append(header, "Abrechnungsjahr")
	}
	_ = cw.Write(header)
	for _, dr := range rows {
		record := []string{
			csvSafe(dr.Name),
			csvSafe(dr.InvoiceNo),
			dr.IssuedOn.Format("02.01.2006"),
			dr.DueOn.Format("02.01.2006"),
			strconv.Itoa(dr.DaysOverdue),
			deDecimal(dr.Open), // German decimal "1234,50", same as the other CSV exports
		}
		if allYears {
			record = append(record, strconv.Itoa(dr.YearNo))
		}
		_ = cw.Write(record)
	}
}

func dunningScope(r *http.Request, yearID int64) (int64, bool) {
	if r.URL.Query().Get("scope") == "alle" {
		return 0, true
	}
	return yearID, false
}

// handleNeighborMahnung renders a printable reminder/dunning letter for one
// neighbor. The stage (0 = Zahlungserinnerung, 1/2 = Mahnungen) is chosen at
// print time and sets the heading and wording — no state is persisted.
// mahnungView is the fully-resolved reminder, shared by the HTML page, the PDF and
// the e-mail send so all three show the same figures.
type mahnungView struct {
	Neighbor        *models.Neighbor
	Year            *models.BillingYear
	Company         models.Company
	Invoice         models.Invoice
	Title, Intro    string
	Stage           int
	Open, Paid      decimal.Decimal
	SettlementLines []models.SettlementLine
	// Unbooked fee settings never become payment demands. Fee remains zero;
	// TotalDue is the document's open amount. GraceUntil is the new deadline.
	Fee, TotalDue         decimal.Decimal
	GraceUntil            time.Time
	DueOn                 time.Time
	HasEpcQR              bool
	UnbookedFeeConfigured bool
}

// buildMahnungData resolves a reminder for a neighbor+year+stage. ok=false when
// there is nothing to dun (no neighbor/year/issued invoice → caller 404s).
func (s *Server) buildMahnungData(r *http.Request, neighborID, yearID int64, stage int) (*mahnungView, bool, error) {
	// (nil, false, nil) means "no such reminder" → 404; a real DB error must
	// propagate as (nil, false, err) → 500, not be masked as not-found.
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		return nil, false, err
	}
	return s.buildMahnungDataWith(r, neighborID, stage, company, year)
}

// buildMahnungDataWith is buildMahnungData with the loop-invariant company and
// year already in hand — the batch run resolves 30 neighbors and refetched the
// same two rows 30 times each before this split.
func (s *Server) buildMahnungDataWith(r *http.Request, neighborID int64, stage int, company models.Company, year *models.BillingYear) (*mahnungView, bool, error) {
	// Backstop for the handlers' own dunningStageParam check: a stage the
	// dunning history cannot store must never reach a letter or a send.
	if !validDunningStage(stage) {
		return nil, false, fmt.Errorf("invalid dunning stage %d", stage)
	}
	yearID := year.ID
	neighbor, err := s.store.GetNeighbor(r.Context(), neighborID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	// A reminder only makes sense for a formally issued invoice.
	iv, err := s.requestInvoice(r, yearID, neighborID, true)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	// Both displayed figures come from one repeatable-read allocation snapshot.
	settlement, err := s.store.ReadAccountSettlement(r.Context(), yearID, neighborID)
	if err != nil {
		return nil, false, err
	}
	var open, paid decimal.Decimal
	found := false
	for _, allocation := range settlement.Allocations.Invoices {
		if allocation.InvoiceID == iv.ID {
			open, paid, found = allocation.Remaining, allocation.Paid, true
			break
		}
	}
	if !found {
		return nil, false, nil
	}
	title, intro := dunningStage(stage)
	if iv.Content == nil {
		return nil, false, store.ErrNotFound
	}
	// Historical snapshots did not persist payment terms; retain the existing
	// due-date policy rather than interpreting a missing value as immediate.
	term := invoicePaymentTerm(iv, company, *neighbor)
	// Correspondence keeps current delivery address but displays frozen parties.
	neighborCopy := *neighbor
	neighborCopy.Name, neighborCopy.Address, neighborCopy.TaxID = iv.Content.Recipient.Name, iv.Content.Recipient.Address, iv.Content.Recipient.TaxID
	neighbor = &neighborCopy
	company.Name, company.Address, company.TaxID, company.IBAN = iv.Content.Issuer.Name,
		iv.Content.Issuer.Address, iv.Content.Issuer.TaxID, iv.Content.Issuer.IBAN
	v := &mahnungView{
		Neighbor: neighbor, Year: year, Company: company, Invoice: iv,
		Title: title, Intro: intro, Stage: stage, Open: open, Paid: paid,
		SettlementLines: settlement.Lines[iv.ID],
		HasEpcQR:        strings.TrimSpace(company.IBAN) != "" && open.IsPositive(),
	}
	// Explain retained fee settings without charging an unbooked receivable.
	switch stage {
	case 1:
		v.UnbookedFeeConfigured = company.DunningFee1.IsPositive()
	case 2:
		v.UnbookedFeeConfigured = company.DunningFee2.IsPositive()
	}
	// Fee settings are retained, but no fee is requested until it has a real
	// receivable. Otherwise a payment of that fee would become false credit.
	v.TotalDue = open
	// Nachfrist: a CONFIGURED 0 means "zahlbar sofort" — the letter then names
	// no new deadline at all. Only the letter changes; the column's default (14)
	// covers the unconfigured case, so no code-side fallback is needed. The old
	// grace<=0→14 silently overrode an explicit 0 the settings form accepts.
	if company.DunningGraceDays > 0 {
		v.GraceUntil = time.Now().AddDate(0, 0, company.DunningGraceDays)
	}
	if !iv.IssuedOn.IsZero() {
		v.DueOn = iv.IssuedOn.AddDate(0, 0, term)
	}
	return v, true, nil
}

// handleNeighborMahnung renders a reminder for the requested neighbor and year,
// including the outstanding balance, stage-specific fees, and payment actions.
// A missing year is a bad request; unknown stages use the initial reminder.
func (s *Server) handleNeighborMahnung(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	yearID, validYear := dunningYearParam(r)
	if !validYear {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	// The page echoes the stage into the PDF, QR and e-mail links, so an
	// out-of-range value is refused here rather than printed as a reminder.
	stage, ok := dunningStageParam(r)
	if !ok {
		s.badRequest(w, msgInvalidDunningStage)
		return
	}
	v, ok, err := s.buildMahnungData(r, neighborID, yearID, stage)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	if !ok || !v.Open.IsPositive() {
		s.notFound(w, r)
		return
	}
	data := s.newPage(w, r, v.Title, "")
	data["Neighbor"] = v.Neighbor
	data["Year"] = v.Year
	data["Today"] = time.Now()
	data["Company"] = v.Company
	data["Title"] = v.Title
	data["Intro"] = v.Intro
	data["Stage"] = v.Stage
	data["Open"] = v.Open
	data["Paid"] = v.Paid
	data["SettlementLines"] = v.SettlementLines
	data["Fee"] = v.Fee
	data["TotalDue"] = v.TotalDue
	data["GraceUntil"] = v.GraceUntil
	data["InvoiceNo"] = v.Invoice.Number
	data["InvoiceID"] = v.Invoice.ID
	data["IssuedOn"] = v.Invoice.IssuedOn
	if !v.DueOn.IsZero() {
		data["DueOn"] = v.DueOn
	}
	data["HasEpcQR"] = v.HasEpcQR
	data["UnbookedFeeConfigured"] = v.UnbookedFeeConfigured
	data["MailEnabled"] = s.cfg.MailEnabled()
	data["NeighborEmail"] = v.Neighbor.Email
	s.render(w, r, "mahnung", data)
}

// mahnungPDF renders the reminder view to a PDF.
func (v *mahnungView) toPDF() ([]byte, error) {
	return pdf.RenderMahnung(pdf.MahnungData{
		IssuerName: v.Company.Name, IssuerAddress: v.Company.Address, IssuerIBAN: v.Company.IBAN,
		RecipientName: v.Neighbor.Name, RecipientAddr: v.Neighbor.Address,
		Title: v.Title, Intro: v.Intro, InvoiceNo: v.Invoice.Number,
		IssuedOn: v.Invoice.IssuedOn, DueOn: v.DueOn, Open: v.Open, Paid: v.Paid,
		Fee: v.Fee, GraceUntil: v.GraceUntil, Today: time.Now(),
		SettlementLines: v.SettlementLines,
	})
}

// handleMahnungPDF serves the reminder as a PDF.
func (s *Server) handleMahnungPDF(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	yearID, validYear := dunningYearParam(r)
	if !validYear {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	stage, ok := dunningStageParam(r)
	if !ok {
		s.badRequest(w, msgInvalidDunningStage)
		return
	}
	v, ok, err := s.buildMahnungData(r, neighborID, yearID, stage)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	if !ok || !v.Open.IsPositive() {
		s.notFound(w, r)
		return
	}
	blob, err := v.toPDF()
	if err != nil {
		s.serverError(w, "mahnung pdf", err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `inline; filename="Mahnung_`+sanitizeFilename(v.Invoice.Number)+`.pdf"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(blob)
}

// handleMahnungEmail sends the reminder PDF to the neighbor's e-mail.
func (s *Server) handleMahnungEmail(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	yearID, validYear := dunningYearParam(r)
	if !validYear {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	stage, ok := dunningStageParam(r)
	if !ok {
		s.badRequest(w, msgInvalidDunningStage)
		return
	}
	back := fmt.Sprintf("/neighbors/%d/mahnung?year=%d&stufe=%d", neighborID, yearID, stage)
	if invoiceID, selected, err := requestedInvoiceID(r); err != nil {
		s.invoiceRequestError(w, r, err)
		return
	} else if selected {
		back += "&invoice_id=" + itoa64(invoiceID)
	}
	v, ok, err := s.buildMahnungData(r, neighborID, yearID, stage)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	if !ok {
		s.notFound(w, r)
		return
	}
	if !v.Open.IsPositive() {
		s.setFlash(w, r, "error", noOpenAmountMsg(v.Neighbor.Name))
		redirect(w, r, invoiceDocumentURL(v.Invoice))
		return
	}
	if !s.cfg.MailEnabled() {
		s.setFlash(w, r, "error", "E-Mail-Versand ist nicht konfiguriert (SMTP_HOST/SMTP_FROM).")
		redirect(w, r, back)
		return
	}
	if strings.TrimSpace(v.Neighbor.Email) == "" {
		s.setFlash(w, r, "error", "Für "+v.Neighbor.Name+" ist keine E-Mail-Adresse hinterlegt.")
		redirect(w, r, back)
		return
	}
	// PDF render, the intent write and one bounded SMTP attempt must all fit
	// before the redirect; the global 30s WriteTimeout is shorter than that.
	extendWriteDeadline(w, 2*store.MailDeliveryBudget)
	status, err := s.deliverMahnung(r.Context(), v, true)
	if err != nil {
		slog.Error("mahnung email intent failed", "neighbor", v.Neighbor.ID, "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Versand fehlgeschlagen.")
		redirect(w, r, back)
		return
	}
	switch status {
	case "sent":
		s.setFlash(w, r, "success", v.Title+" an "+v.Neighbor.Email+" gesendet.")
	case "alreadySent":
		s.setFlash(w, r, "success", v.Title+" wurde bereits per E-Mail versendet.")
	case "queued":
		s.setFlash(w, r, "error", "Versand fehlgeschlagen — zur automatischen Wiederholung eingeplant.")
	case "ambiguous":
		s.setFlash(w, r, "error", "Zustellung unklar — keine automatische Wiederholung. Bitte Empfänger und Audit-Log prüfen.")
	case "held":
		s.setFlash(w, r, "error", heldMailFlash)
	default:
		s.setFlash(w, r, "error", "Versand endgültig fehlgeschlagen. Bitte im Audit-Log prüfen.")
	}
	redirect(w, r, back)
}

// deliverMahnung persists a durable, idempotent intent before SMTP and then
// attempts only a newly-created row. The store settles delivery history and
// outbox state in one transaction; ambiguous SMTP outcomes are never retried.
// explicitResend is reserved for a single-recipient POST; a batch can never
// reopen a terminal failed or ambiguous outcome by being submitted twice. It
// also marks the single-send request path, whose CC copy is sent
// asynchronously; the batch sends its copies in line with its own deadline.
func (s *Server) deliverMahnung(ctx context.Context, v *mahnungView, explicitResend bool) (string, error) {
	blob, err := v.toPDF()
	if err != nil {
		return "", err
	}
	body := mailBody(v.Company, v.Neighbor.Name, "anbei "+v.Title+" zur Rechnung "+v.Invoice.Number+" als PDF.")
	att := mail.Attachment{Filename: "Mahnung_" + sanitizeFilename(v.Invoice.Number) + ".pdf", ContentType: "application/pdf", Data: blob}
	subject := v.Title + " · Rechnung " + v.Invoice.Number
	messageID := mail.StableMessageID(s.cfg.SMTPFrom, v.Neighbor.Email, subject, body, []mail.Attachment{att})
	intent, created, err := s.store.CreateMailIntent(ctx, store.OutboxMail{
		Kind: "mahnung", NeighborID: v.Neighbor.ID, BillingYearID: v.Invoice.BillingYearID, InvoiceID: v.Invoice.ID,
		Recipient: v.Neighbor.Email, Subject: subject, Body: body,
		AttName: att.Filename, AttType: att.ContentType, AttData: att.Data,
		Meta: store.OutboxMeta{Stage: v.Stage, Fee: v.Fee, GraceUntil: v.GraceUntil,
			InvoiceNumber: v.Invoice.Number, OpenAmount: &v.Open},
		DeliveryKey: fmt.Sprintf("mahnung:%d:%d:%s", v.Invoice.ID, v.Stage,
			strings.ToLower(strings.TrimSpace(v.Neighbor.Email))),
		MessageID: messageID, RetryFailed: explicitResend, ForceResend: explicitResend,
	})
	if err != nil {
		return "", err
	}
	status := intent.Status
	if created {
		status, created, err = s.store.AttemptMail(ctx, intent,
			func(sendCtx context.Context, messageID, to, subject, body, attName, attType string, attData []byte) error {
				return mail.SendWithMessageID(sendCtx, s.cfg, to, subject, body, []mail.Attachment{{
					Filename: attName, ContentType: attType, Data: attData,
				}}, messageID)
			})
		if err != nil {
			return "", err
		}
	}
	switch status {
	case store.MailStatusSent:
		if created {
			if explicitResend {
				s.sendMailCopyAsync(ctx, v.Company, subject, body, []mail.Attachment{att})
			} else {
				s.sendMailCopy(ctx, v.Company, subject, body, []mail.Attachment{att})
			}
			return "sent", nil
		}
		return "alreadySent", nil
	case store.MailStatusHeld:
		return "held", nil
	case store.MailStatusPending, store.MailStatusSending:
		metrics.Inc(metrics.MailFailed)
		return "queued", nil
	case store.MailStatusAmbiguous:
		metrics.Inc(metrics.MailFailed)
		return "ambiguous", nil
	default:
		metrics.Inc(metrics.MailFailed)
		return "failed", nil
	}
}

// handleMahnungEpcQR serves the EPC/GiroCode QR for a reminder, encoding the
// remaining payable on the issued invoice, matching the letter and PDF.
func (s *Server) handleMahnungEpcQR(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	yearID, validYear := dunningYearParam(r)
	if !validYear {
		http.Error(w, "Ungültige Anfrage", http.StatusBadRequest)
		return
	}
	_, ok := dunningStageParam(r)
	if !ok {
		http.Error(w, msgInvalidDunningStage, http.StatusBadRequest)
		return
	}
	// Require a formally issued invoice: the QR carries its number as the payment
	// reference, and there is nothing to dun without one. Mirrors handleNeighborMahnung.
	iv, err := s.requestInvoice(r, yearID, neighborID, true)
	if err != nil {
		s.notFound(w, r)
		return
	}
	open, err := s.store.InvoiceDocumentRemaining(r.Context(), iv.ID)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	if !open.IsPositive() {
		s.notFound(w, r)
		return
	}
	if iv.Content == nil || strings.TrimSpace(iv.Content.Issuer.IBAN) == "" {
		s.notFound(w, r)
		return
	}
	png, err := qrPNG(epcPayload(iv.Content.Issuer.Name, iv.Content.Issuer.IBAN, open, iv.Number))
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

// handleMahnungMarkSent records a reminder that left the house OUTSIDE the app
// (printed and posted, handed over in person). Without it the history only knew
// about e-mails, and the list's "Zuletzt:" line lied for everyone who prints.
func (s *Server) handleMahnungMarkSent(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	yearID, validYear := dunningYearParam(r)
	if !validYear {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	back := fmt.Sprintf("/mahnwesen?year=%d", yearID)
	stage, ok := dunningStageParam(r)
	if !ok {
		s.badRequest(w, msgInvalidDunningStage)
		return
	}
	v, ok, err := s.buildMahnungData(r, neighborID, yearID, stage)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	if !ok {
		s.notFound(w, r)
		return
	}
	if !v.Open.IsPositive() {
		s.setFlash(w, r, "error", noOpenAmountMsg(v.Neighbor.Name))
		redirect(w, r, back)
		return
	}
	if err := s.store.RecordDunningNotice(r.Context(), store.DunningNotice{
		BillingYearID: v.Invoice.BillingYearID, NeighborID: v.Neighbor.ID,
		InvoiceNumber: v.Invoice.Number, Stage: v.Stage, Channel: "manuell",
		GraceUntil: v.GraceUntil, Fee: v.Fee,
	}); err != nil {
		s.serverError(w, "mahnung mark-sent", err)
		return
	}
	s.audit(r, "mahnung_marked_sent", "neighbor", v.Neighbor.ID,
		v.Neighbor.Name+" · "+v.Title+" · Rechnung "+v.Invoice.Number)
	s.setFlash(w, r, "success", v.Title+" für "+v.Neighbor.Name+" im Verlauf vermerkt.")
	redirect(w, r, back)
}

// handleMahnwesenBatchEmail sends one chosen stage to every overdue neighbor
// with an e-mail address (Nr. 35). Neighbors without one are skipped and named
// in the summary; a failed send is parked in the outbox like the single-send
// path, so the batch never silently loses anyone.
func (s *Server) handleMahnwesenBatchEmail(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	yearID, validYear := dunningYearParam(r)
	if !validYear {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	stage, ok := dunningStageParam(r)
	if !ok {
		s.badRequest(w, msgInvalidDunningStage)
		return
	}
	back := fmt.Sprintf("/mahnwesen?year=%d", yearID)
	if !s.cfg.MailEnabled() {
		s.setFlash(w, r, "error", "E-Mail-Versand ist nicht konfiguriert (SMTP_HOST/SMTP_FROM).")
		redirect(w, r, back)
		return
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	term := company.EffectiveTermDays()
	rows, err := s.store.DunningRows(r.Context(), yearID, term, time.Now())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	// A batch of SMTP dialogs does not fit the server's 30s write timeout, and
	// once the operator kicked the run off, a closed tab must not strand the
	// remaining letters half-sent with their trail unwritten: the deadline is
	// extended and the loop runs detached from the request's cancellation.
	extendWriteDeadline(w, 10*time.Minute)
	bctx, cancelBatch := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
	defer cancelBatch()

	var sent, alreadySent, queued, ambiguous, held, settled, skipped, failed int
	ran := false
	s.BackgroundTask(bctx, func(taskCtx context.Context) {
		ran = true
		for i, row := range rows {
			if taskCtx.Err() != nil {
				failed += len(rows) - i
				break
			}
			// Company and year are loop-invariant (see buildMahnungDataWith); only
			// the per-neighbor rows are fetched inside the loop.
			request := r.Clone(taskCtx)
			request.Form = make(url.Values, len(r.Form)+1)
			for key, values := range r.Form {
				request.Form[key] = append([]string(nil), values...)
			}
			request.Form.Set("invoice_id", itoa64(row.InvoiceID))
			v, ok, err := s.buildMahnungDataWith(request, row.NeighborID, stage, company, year)
			if err != nil {
				slog.Error("mahnwesen batch data failed", "neighbor", row.NeighborID, "err", sanitizeLog(err.Error()))
				failed++
				continue
			}
			if !ok {
				continue
			}
			// The row list was read before the loop; a payment booked meanwhile
			// can settle the account, and a settled account gets no reminder.
			if !v.Open.IsPositive() {
				settled++
				continue
			}
			if strings.TrimSpace(v.Neighbor.Email) == "" {
				skipped++
				continue
			}
			status, err := s.deliverMahnung(taskCtx, v, false)
			if err != nil {
				slog.Error("mahnwesen batch delivery failed", "neighbor", row.NeighborID, "err", sanitizeLog(err.Error()))
				failed++
				continue
			}
			switch status {
			case "sent":
				sent++
			case "alreadySent":
				alreadySent++
			case "queued":
				queued++
			case "ambiguous":
				ambiguous++
			case "held":
				held++
			default:
				failed++
			}
		}
	})
	if !ran {
		failed = len(rows)
	}

	msg := fmt.Sprintf("Sammel-Mahnlauf: %d gesendet", sent)
	if alreadySent > 0 {
		msg += fmt.Sprintf(", %d bereits zuvor versendet", alreadySent)
	}
	if queued > 0 {
		msg += fmt.Sprintf(", %d zur Wiederholung eingeplant", queued)
	}
	if ambiguous > 0 {
		msg += fmt.Sprintf(", %d mit unklarem Zustellstatus (manuell prüfen)", ambiguous)
	}
	if held > 0 {
		msg += fmt.Sprintf(", %d nach einer Wiederherstellung angehalten (unter Backup freigeben oder verwerfen)", held)
	}
	if settled > 0 {
		msg += fmt.Sprintf(", %d inzwischen ausgeglichen", settled)
	}
	if failed > 0 {
		msg += fmt.Sprintf(", %d fehlgeschlagen (bitte prüfen und nur betroffene Nachbarn erneut senden)", failed)
	}
	if skipped > 0 {
		msg += fmt.Sprintf(", %d ohne E-Mail-Adresse übersprungen", skipped)
	}
	kind := "success"
	if failed > 0 || ambiguous > 0 || held > 0 {
		kind = "error"
	}
	s.setFlash(w, r, kind, msg+".")
	redirect(w, r, back)
}
