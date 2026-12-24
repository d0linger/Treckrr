package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/store"
)

// pricesBehindBasis compares the bookings of an open year (optionally of one
// neighbor) with its price basis: stale ones would cost something else today,
// kept ones stay as they are because the basis does not have their equipment.
//
// One indexed count (0040) answers "could anything be behind?" first. It says no
// in the normal case, since a basis is rarely edited, and spares every page the
// repricing. Best-effort: a failed lookup reports nothing.
func (s *Server) pricesBehindBasis(ctx context.Context, yearID int64, neighborID *int64) (stale map[int64]bool, kept int) {
	stale = map[int64]bool{}
	if maybe, err := s.store.CountPotentiallyStale(ctx, yearID, neighborID); err != nil || maybe == 0 {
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
	}
	return stale, keptPrices(rows)
}

// keptPrices counts the bookings that a recalculation leaves alone because the
// basis does not have their equipment.
func keptPrices(rows []store.RecalcRow) int {
	n := 0
	for _, row := range rows {
		if row.Unresolved {
			n++
		}
	}
	return n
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
	for _, ro := range rows {
		if ro.Changed {
			count++
			oldTotal = oldTotal.Add(ro.OldCost)
			newTotal = newTotal.Add(ro.NewCost)
		}
	}
	// Warn when the change touches already-settled neighbors. Surface a lookup
	// failure rather than silently dropping the warning.
	payments, err := s.store.YearPayments(r.Context(), yearID)
	if err != nil {
		s.serverError(w, "recalc preview: payments", err)
		return
	}
	paid := false
	if neighborID != nil {
		paid = payments[*neighborID]
	} else {
		for _, p := range payments {
			if p {
				paid = true
				break
			}
		}
	}
	data := s.newPage(w, r, "Neu berechnen", "dashboard")
	data["Scope"] = title
	data["YearScope"] = neighborID == nil
	data["YearID"] = yearID
	data["YearLabel"] = year.Year
	data["Rows"] = rows
	data["Count"] = count
	data["KeptCount"] = keptPrices(rows)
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
	updated, oldTotal, newTotal, err := s.store.ApplyRecalc(r.Context(), yearID, neighborID, confirmed)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrYearCompleted):
			s.setFlash(w, r, "error", "Das Abrechnungsjahr wurde zwischenzeitlich abgeschlossen.")
			redirect(w, r, backURL)
		case errors.Is(err, store.ErrRecalcConflict):
			s.setFlash(w, r, "error", "Eine Buchung wurde zwischenzeitlich geändert – bitte erneut prüfen.")
			redirect(w, r, backURL)
		default:
			s.serverError(w, "recalc apply", err)
		}
		return
	}
	if updated == 0 {
		s.setFlash(w, r, "info", "Keine Buchung war zu ändern – bereits auf dem Stand der Grundlage.")
		redirect(w, r, backURL)
		return
	}
	diff := newTotal.Sub(oldTotal)
	scope := "Jahr " + s.yearLabel(r, yearID)
	if neighborID != nil {
		scope = s.neighborName(r, *neighborID) + " · Jahr " + s.yearLabel(r, yearID)
	}
	s.audit(r, "recalc", entity, entityID,
		fmt.Sprintf("%s · %d Buchungen · Δ %s €", scope, updated, diff.StringFixed(2)))
	msg := fmt.Sprintf("%d Buchungen neu berechnet (Δ %s €).", updated, diff.StringFixed(2))
	if rows, err := s.store.RecalcPreview(r.Context(), yearID, neighborID); err == nil {
		if kept := keptPrices(rows); kept > 0 {
			msg += fmt.Sprintf(" %d Buchung(en) behalten ihren Preis, weil ihr Traktor oder ihre Maschinen nicht zur Grundlage dieses Jahres gehören.", kept)
		}
	}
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
