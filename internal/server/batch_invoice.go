package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// batchIssueRow is one neighbor's line in the Sammel-Festschreibung preview.
type batchIssueRow struct {
	Neighbor        models.Neighbor
	Bookings        int
	Gross           decimal.Decimal
	AlreadyInvoiced bool
	Missing         []string // mandatory fields still to fill (blocks issuing)
	Issuable        bool
	// ContentHash identifies the invoice content shown in the preview. The form
	// posts it back per neighbor, and the commit issues only when the content
	// is still exactly that (store.IssueInvoiceConfirmed).
	ContentHash string
}

// batchHashField is the form field carrying one neighbor's previewed content hash.
func batchHashField(neighborID int64) string { return "hash_" + itoa64(neighborID) }

// batchIssueRows builds the per-neighbor preview for a year: who would get an
// invoice for pending work, who lacks mandatory data and who has no new work.
// Neighbors with no bookings are excluded entirely.
func (s *Server) batchIssueRows(r *http.Request, yearID int64) ([]batchIssueRow, int, error) {
	neighbors, err := s.store.ListYearNeighbors(r.Context(), yearID)
	if err != nil {
		return nil, 0, err
	}
	var rows []batchIssueRow
	issuable := 0
	for _, n := range neighbors {
		cnt, err := s.store.CountEntriesForNeighborYear(r.Context(), yearID, n.ID)
		if err != nil {
			return nil, 0, err
		}
		if cnt == 0 {
			continue // nothing to bill
		}
		row := batchIssueRow{Neighbor: n, Bookings: cnt}
		content, err := s.store.BuildPendingInvoiceContent(r.Context(), yearID, n.ID)
		if errors.Is(err, store.ErrNoPendingEntries) {
			row.AlreadyInvoiced = true
			rows = append(rows, row)
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		row.Bookings = len(content.Lines)
		row.Gross = content.Gross
		row.ContentHash = content.Hash
		row.Missing = content.MissingMandatory()
		row.Issuable = len(row.Missing) == 0
		if row.Issuable {
			issuable++
		}
		rows = append(rows, row)
	}
	return rows, issuable, nil
}

// handleBatchIssuePreview shows the Sammel-Festschreibung preview: every neighbor
// with bookings, their gross, and whether they'd be issued, blocked or skipped.
func (s *Server) handleBatchIssuePreview(w http.ResponseWriter, r *http.Request) {
	yearID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	rows, issuable, err := s.batchIssueRows(r, yearID)
	if err != nil {
		s.serverError(w, "batch issue: preview", err)
		return
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, "batch issue: company", err)
		return
	}
	total := decimal.Zero
	for _, row := range rows {
		if row.Issuable {
			total = total.Add(row.Gross)
		}
	}
	data := s.newPage(w, r, "Sammel-Festschreibung · "+year.Label, "dashboard")
	data["Year"] = year
	data["Rows"] = rows
	data["Issuable"] = issuable
	data["Total"] = total
	data["CompanyOK"] = strings.TrimSpace(company.Name) != ""
	s.render(w, r, "batch_invoice", data)
}

// handleBatchIssueCommit issues invoices for every issuable neighbor in the year.
// Naturally idempotent: it re-checks and skips any neighbor already invoiced, so a
// re-submit issues nothing new. Blocked neighbors are left untouched. Irreversible
// per invoice (§131), so it's reached only via the preview's explicit confirm.
func (s *Server) handleBatchIssueCommit(w http.ResponseWriter, r *http.Request) {
	yearID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if !s.requireOpenYear(w, r, yearID, dashboardURL(yearID)) {
		return
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, "batch issue: company", err)
		return
	}
	if strings.TrimSpace(company.Name) == "" {
		s.setFlash(w, r, "error", "Bitte zuerst die Betriebsdaten (Absender) ausfüllen.")
		redirect(w, r, dashboardURL(yearID))
		return
	}
	rows, _, err := s.batchIssueRows(r, yearID)
	if err != nil {
		s.serverError(w, "batch issue: commit", err)
		return
	}
	// Selection (Ausbaukarte 70): with checkboxes present, only the ticked
	// neighbors are issued. An empty set means the form was submitted with
	// nothing ticked — issue nothing rather than everything, which is the one
	// mistake that cannot be undone without a Storno per invoice.
	selected := map[int64]bool{}
	hasSelection := len(r.PostForm["neighbor_id"]) > 0
	batchIDs, okIDs := formIDs(r, "neighbor_id")
	if !okIDs {
		s.setFlash(w, r, "error", "Zu viele Nachbarn auf einmal ausgewählt.")
		redirect(w, r, fmt.Sprintf("/years/%d/issue-all", yearID))
		return
	}
	for _, id := range batchIDs {
		selected[id] = true
	}
	if !hasSelection {
		s.setFlash(w, r, "info", "Keine Nachbarn ausgewählt.")
		redirect(w, r, fmt.Sprintf("/years/%d/issue-all", yearID))
		return
	}

	// Each ticked neighbor is issued only for the content its preview row showed.
	// A changed one is left alone and named, so the operator re-checks the
	// fresh preview; the others still go through.
	issued, skipped := 0, 0
	var changed []string
	var issuedOn time.Time
	limitNote := func() string { // the same warning a single invoice shows
		if issued == 0 {
			return ""
		}
		return s.kuIssueNote(r, company, issuedOn.Year())
	}
	for _, row := range rows {
		if !row.Issuable || row.AlreadyInvoiced || !selected[row.Neighbor.ID] {
			skipped++
			continue
		}
		confirmed := strings.TrimSpace(r.PostForm.Get(batchHashField(row.Neighbor.ID)))
		if confirmed != row.ContentHash {
			changed = append(changed, row.Neighbor.Name)
			continue
		}
		iv, err := s.store.IssueInvoiceConfirmed(r.Context(), yearID, row.Neighbor.ID, year.Year, time.Time{}, confirmed)
		if errors.Is(err, store.ErrInvoiceContentChanged) || errors.Is(err, store.ErrNoPendingEntries) {
			changed = append(changed, row.Neighbor.Name)
			continue
		}
		if err != nil {
			// One failure doesn't roll back the others (each invoice is its own
			// festgeschriebenes document); report progress and stop.
			s.audit(r, "invoice_issue_batch", "year", yearID, fmt.Sprintf("Abbruch nach %d Rechnung(en): %s", issued, row.Neighbor.Name))
			s.setFlash(w, r, "error", fmt.Sprintf("%d Rechnung(en) ausgestellt, dann Fehler bei %s. Bitte prüfen.", issued, row.Neighbor.Name)+limitNote())
			redirect(w, r, dashboardURL(yearID))
			return
		}
		issued++
		issuedOn = iv.IssuedOn
	}
	if len(changed) > 0 {
		s.audit(r, "invoice_issue_batch", "year", yearID, fmt.Sprintf("%d ausgestellt, %d übersprungen, %d seit der Vorschau geändert", issued, skipped, len(changed)))
		s.setFlash(w, r, "error", fmt.Sprintf("%d Rechnung(en) festgeschrieben (%d übersprungen). Die Buchungen haben sich seit der Vorschau geändert bei: %s — bitte die aktualisierte Vorschau prüfen und erneut festschreiben.",
			issued, skipped, strings.Join(changed, ", "))+limitNote())
		redirect(w, r, fmt.Sprintf("/years/%d/issue-all", yearID))
		return
	}
	s.audit(r, "invoice_issue_batch", "year", yearID, fmt.Sprintf("%d ausgestellt, %d übersprungen", issued, skipped))
	s.setFlash(w, r, "success", fmt.Sprintf("%d Rechnung(en) festgeschrieben (%d übersprungen).", issued, skipped)+limitNote())
	redirect(w, r, dashboardURL(yearID))
}
