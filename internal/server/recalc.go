package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/store"
)

// pricesBehindBasis compares the bookings of an open year (optionally of one
// neighbor) with its price basis: stale ones would cost something else today,
// kept ones stay as they are because the basis does not have their equipment, and
// nobody has confirmed their price since it changed.
//
// One indexed lookup (0040) answers "could anything be behind?" first. It says no
// in the normal case, since a basis is rarely edited, and spares every page the
// repricing. Best-effort: a failed lookup reports nothing.
func (s *Server) pricesBehindBasis(ctx context.Context, yearID int64, neighborID *int64) (stale map[int64]bool, kept int) {
	stale = map[int64]bool{}
	if maybe, err := s.store.PricedBeforeBasis(ctx, yearID, neighborID); err != nil || len(maybe) == 0 {
		return stale, 0
	}
	rows, err := s.store.RecalcPreview(ctx, yearID, neighborID)
	if err != nil {
		return stale, 0
	}
	for _, row := range rows {
		if row.Changed {
			stale[row.EntryID] = true
		}
		if row.Unconfirmed() {
			kept++
		}
	}
	return stale, kept
}

// recalcPreview renders the before/after table for re-pricing a year's bookings
// (optionally one neighbor) against the current basis. Blocked on a completed
// year. neighborID nil = whole year.
func (s *Server) recalcPreview(w http.ResponseWriter, r *http.Request, yearID int64, neighborID *int64, title, backURL, applyURL string) {
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if year.Completed() {
		s.setFlash(w, r, "error", "Das Abrechnungsjahr ist abgeschlossen.")
		redirect(w, r, backURL)
		return
	}
	rows, err := s.store.RecalcPreview(r.Context(), yearID, neighborID)
	if err != nil {
		s.serverError(w, "recalc preview", err)
		return
	}
	var oldTotal, newTotal decimal.Decimal
	count := 0
	var kept, confirmed []store.RecalcRow // without a price of the basis
	for _, ro := range rows {
		switch {
		case ro.Changed:
			count++
			oldTotal = oldTotal.Add(ro.OldCost)
			newTotal = newTotal.Add(ro.NewCost)
		case ro.Unconfirmed():
			kept = append(kept, ro)
		case ro.Unresolved:
			confirmed = append(confirmed, ro)
		}
	}
	// Warn when the change touches neighbors who have paid. Surface a lookup
	// failure rather than silently dropping the warning.
	payments, err := s.store.YearPayments(r.Context(), yearID)
	if err != nil {
		s.serverError(w, "recalc preview: payments", err)
		return
	}
	paid := slices.ContainsFunc(rows, func(ro store.RecalcRow) bool { return ro.Changed && payments[ro.NeighborID] })
	data := s.newPage(w, r, "Neu berechnen", "dashboard")
	data["Scope"] = title
	data["YearScope"] = neighborID == nil
	data["YearID"] = yearID
	data["YearLabel"] = year.Year
	data["Rows"] = rows
	data["Count"] = count
	data["Kept"], data["Confirmed"] = kept, confirmed
	data["OldTotal"] = oldTotal
	data["NewTotal"] = newTotal
	data["Diff"] = newTotal.Sub(oldTotal)
	data["Paid"] = paid
	data["Fingerprint"] = store.RecalcFingerprint(rows)
	data["ApplyURL"] = applyURL
	data["BackURL"] = backURL
	s.render(w, r, "recalc", data)
}

// recalcApply applies the recalculation and audits the result.
func (s *Server) recalcApply(w http.ResponseWriter, r *http.Request, yearID int64, neighborID *int64, entity string, entityID int64, backURL string) {
	year, err := s.store.GetBillingYear(r.Context(), yearID)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if year.Completed() {
		s.setFlash(w, r, "error", "Das Abrechnungsjahr ist abgeschlossen.")
		redirect(w, r, backURL)
		return
	}
	// Apply exactly what the preview showed. A form without the preview's
	// fingerprint (a page from before it existed) is treated like a change.
	confirmed := r.PostFormValue("preview")
	if confirmed == "" {
		s.setFlash(w, r, "error", "Eine Buchung wurde zwischenzeitlich geändert – bitte erneut prüfen.")
		redirect(w, r, backURL)
		return
	}
	result, err := s.store.ApplyRecalc(r.Context(), yearID, neighborID, confirmed)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrYearCompleted):
			s.setFlash(w, r, "error", "Das Abrechnungsjahr wurde zwischenzeitlich abgeschlossen.")
			redirect(w, r, backURL)
		case errors.Is(err, store.ErrRecalcConflict):
			s.setFlash(w, r, "error", "Eine Buchung wurde zwischenzeitlich geändert – bitte erneut prüfen.")
			redirect(w, r, backURL)
		case errors.Is(err, store.ErrNeighborAnonymized):
			s.setFlash(w, r, "error", "Buchungen eines anonymisierten Nachbarn werden nicht mehr neu berechnet.")
			redirect(w, r, backURL)
		default:
			s.serverError(w, "recalc apply", err)
		}
		return
	}
	if result.Updated+result.Kept == 0 {
		s.setFlash(w, r, "info", "Keine Buchung war zu ändern – bereits auf dem Stand der Grundlage.")
		redirect(w, r, backURL)
		return
	}
	diff := result.NewTotal.Sub(result.OldTotal).StringFixed(2)
	var detail, msg string
	switch {
	case result.Updated == 0:
		detail = fmt.Sprintf("%d Buchung(en) behalten ihren Preis", result.Kept)
		msg = detail + ". Der Hinweis erscheint erst wieder, wenn sich die Grundlage oder eine Preisvereinbarung ändert oder eine Buchung zum alten Preis dazukommt, etwa aus einer Serie."
	case result.Kept == 0:
		detail = fmt.Sprintf("%d Buchungen · Δ %s €", result.Updated, diff)
		msg = fmt.Sprintf("%d Buchungen neu berechnet (Δ %s €).", result.Updated, diff)
	default:
		detail = fmt.Sprintf("%d Buchungen · Δ %s € · %d weitere behalten ihren Preis", result.Updated, diff, result.Kept)
		msg = fmt.Sprintf("%d Buchungen neu berechnet (Δ %s €). %d Buchung(en) behalten ihren Preis, weil ihr Traktor oder ihre Maschinen nicht zur Grundlage dieses Jahres gehören.",
			result.Updated, diff, result.Kept)
	}
	scope := "Jahr " + s.yearLabel(r, yearID)
	if neighborID != nil {
		scope = s.neighborName(r, *neighborID) + " · " + scope
	}
	s.audit(r, "recalc", entity, entityID, scope+" · "+detail)
	s.setFlash(w, r, "success", msg)
	redirect(w, r, backURL)
}

// handleNeighborRecalcPreview scopes the price comparison to one neighbor and
// the requested year. The store excludes immutable invoice sources.
func (s *Server) handleNeighborRecalcPreview(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	yearID := formInt64(r, "year") // link uses ?year= like the rest of the neighbor flow
	if yearID == 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	back := neighborURL(neighborID, yearID)
	s.recalcPreview(w, r, yearID, &neighborID, s.neighborName(r, neighborID), back,
		fmt.Sprintf("/neighbors/%d/recalc", neighborID))
}

// handleNeighborRecalcApply reprices one neighbor's bookings in the submitted year
// after the store rechecks source claims, then returns to the account.
func (s *Server) handleNeighborRecalcApply(w http.ResponseWriter, r *http.Request) {
	neighborID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	yearID := s.yearIDFromForm(r)
	if yearID == 0 {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	s.recalcApply(w, r, yearID, &neighborID, "neighbor", neighborID, neighborURL(neighborID, yearID))
}

// handleYearRecalcPreview opens a year-wide price comparison without selecting
// a neighbor; the shared preview handler rejects completed years.
func (s *Server) handleYearRecalcPreview(w http.ResponseWriter, r *http.Request) {
	yearID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	s.recalcPreview(w, r, yearID, nil, "", dashboardURL(yearID), fmt.Sprintf("/years/%d/recalc", yearID))
}

// handleYearRecalcApply delegates year-wide repricing to the shared handler,
// which checks year status, audits changes, and returns to the year's dashboard.
func (s *Server) handleYearRecalcApply(w http.ResponseWriter, r *http.Request) {
	yearID, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	s.recalcApply(w, r, yearID, nil, "year", yearID, dashboardURL(yearID))
}
