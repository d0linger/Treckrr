package server

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// The operator's inbox for portal requests ("Anfragen"). Nothing a neighbor
// sends is booked or applied on its own: every request is decided here, and a
// decision that leads to a booking only pre-fills the booking form.

const portalInboxLimit = 200

// portalInboxItem is one request with what its review needs.
type portalInboxItem struct {
	store.PortalRequest
	NeighborURL    string
	BookURL        string // pre-filled booking form of the request's year
	CurrentEmail   string // contact request: the neighbor's data today
	CurrentAddress string
	LastMeter      decimal.NullDecimal // usage of a tractor: last booked end reading
	ProposeDefault string              // job: start value of the appointment field
}

// MeterMatches reports whether the reported start continues the last booked
// reading of the tractor.
func (i portalInboxItem) MeterMatches() bool {
	return i.LastMeter.Valid && i.MeterStart.Valid && i.LastMeter.Decimal.Equal(i.MeterStart.Decimal)
}

// portalProposeDefault is the appointment the proposal form starts with: the
// one already proposed while its day has not passed, else 08:00 on the first
// day the neighbor asked for, or tomorrow when that day is not ahead (a past
// default would be refused).
func portalProposeDefault(req store.PortalRequest, tomorrow time.Time) string {
	const day = "2006-01-02"
	// An appointment whose day has passed would be refused when sent again.
	if req.ProposedAt != nil && req.ProposedAt.Format(day) >= tomorrow.AddDate(0, 0, -1).Format(day) {
		return req.ProposedAt.Format(day + "T15:04")
	}
	start := tomorrow.Format(day)
	if req.DateFrom != nil && req.DateFrom.Format(day) > start {
		start = req.DateFrom.Format(day)
	}
	return start + "T08:00"
}

// portalBookURL is the booking form pre-filled from a request.
func portalBookURL(req store.PortalRequest) string {
	target := "/neighbors/" + itoa64(req.NeighborID) + "?view=booking&anfrage=" + itoa64(req.ID)
	if req.YearID != nil {
		target += "&year=" + itoa64(*req.YearID)
	}
	return target
}

// handlePortalInbox lists the requests from all neighbors, or shows the one
// request a notification names.
func (s *Server) handlePortalInbox(w http.ResponseWriter, r *http.Request) {
	filter := store.PortalRequestFilter{Limit: portalInboxLimit, Closed: r.URL.Query().Get("ansicht") == "erledigt"}
	switch kind := r.URL.Query().Get("art"); kind {
	case store.PortalKindJob, store.PortalKindContact, store.PortalKindUsage:
		filter.Kind = kind
	}
	var requests []store.PortalRequest
	single := false
	if id, perr := strconv.ParseInt(r.URL.Query().Get("anfrage"), 10, 64); perr == nil && id > 0 {
		// Shown on its own, so the request is found however long the lists
		// have grown since the notification was written.
		req, err := s.store.GetPortalRequest(r.Context(), id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			redirect(w, r, "/anfragen")
			return
		case err != nil:
			s.serverError(w, "portal inbox: request", err)
			return
		}
		requests, single = []store.PortalRequest{req}, true
		filter = store.PortalRequestFilter{Closed: req.Closed()}
	} else {
		var err error
		if requests, err = s.store.ListPortalRequests(r.Context(), filter); err != nil {
			s.serverError(w, "portal inbox: list", err)
			return
		}
	}
	counts, err := s.store.CountPortalRequests(r.Context())
	if err != nil {
		s.serverError(w, "portal inbox: counts", err)
		return
	}
	items := make([]portalInboxItem, 0, len(requests))
	tomorrow := time.Now().AddDate(0, 0, 1)
	neighbors := map[int64]*models.Neighbor{}
	lastMeter := map[int64]map[int64]decimal.Decimal{} // year -> tractor -> reading
	for _, req := range requests {
		item := portalInboxItem{PortalRequest: req, NeighborURL: neighborURL(req.NeighborID, 0)}
		if req.YearID != nil {
			item.NeighborURL = neighborURL(req.NeighborID, *req.YearID)
		}
		if !req.Closed() && req.Kind != store.PortalKindContact {
			item.BookURL = portalBookURL(req)
		}
		if req.Kind == store.PortalKindJob {
			item.ProposeDefault = portalProposeDefault(req, tomorrow)
		}
		if req.Kind == store.PortalKindContact && !req.Closed() {
			neighbor, seen := neighbors[req.NeighborID]
			if !seen {
				if neighbor, err = s.store.GetNeighbor(r.Context(), req.NeighborID); err != nil {
					s.serverError(w, "portal inbox: neighbor", err)
					return
				}
				neighbors[req.NeighborID] = neighbor
			}
			item.CurrentEmail, item.CurrentAddress = neighbor.Email, neighbor.Address
		}
		if req.Kind == store.PortalKindUsage && !req.Closed() && req.HasMeter() && req.TractorID != nil && req.YearID != nil {
			readings, seen := lastMeter[*req.YearID]
			if !seen {
				// Best-effort: without the comparison the readings still show.
				if year, err := s.store.GetBillingYear(r.Context(), *req.YearID); err == nil {
					readings, _ = s.store.LastMeterReadings(r.Context(), year.BaseID)
				}
				lastMeter[*req.YearID] = readings
			}
			if last, ok := readings[*req.TractorID]; ok {
				item.LastMeter = decimal.NewNullDecimal(last)
			}
		}
		items = append(items, item)
	}
	data := s.newPage(w, r, "Anfragen", "requests")
	data["Requests"], data["Counts"], data["Filter"], data["Single"] = items, counts, filter, single
	s.render(w, r, "portal_inbox", data)
}

// portalInboxAction loads the request of an inbox action. The request id is
// the only input every action shares.
func (s *Server) portalInboxAction(w http.ResponseWriter, r *http.Request) (int64, string, bool) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return 0, "", false
	}
	note := trimmed(r, "note")
	if utf8.RuneCountInString(note) > maxNoteLen {
		s.setFlash(w, r, "error", "Die Nachricht ist zu lang (höchstens 500 Zeichen).")
		redirect(w, r, "/anfragen#anfrage-"+itoa64(id))
		return 0, "", false
	}
	return id, note, true
}

// portalInboxDecided reports a decision's outcome to the operator. A request
// that is gone is a 404; one decided in the meantime is only a notice.
func (s *Server) portalInboxDecided(w http.ResponseWriter, r *http.Request, id int64, what string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	case errors.Is(err, store.ErrPortalRequestState):
		s.setFlash(w, r, "info", "Diese Anfrage ist bereits entschieden oder lässt diese Aktion nicht zu.")
		redirect(w, r, "/anfragen")
	case errors.Is(err, store.ErrNeighborAnonymized):
		s.setFlash(w, r, "error", "Die Daten dieses Nachbarn wurden gelöscht; die Anfrage kann nicht übernommen werden.")
		redirect(w, r, "/anfragen")
	default:
		s.serverError(w, what+" #"+itoa64(id), err)
	}
	return false
}

func portalKindLabel(kind string) string {
	switch kind {
	case store.PortalKindContact:
		return "Kontaktdaten"
	case store.PortalKindUsage:
		return "Maschinennutzung"
	default:
		return "Arbeit"
	}
}

// portalAuditDetail names a request in the audit trail without repeating the
// neighbor's free text.
func portalAuditDetail(req store.PortalRequest, action string) string {
	detail := req.NeighborName + " · Anfrage " + portalKindLabel(req.Kind)
	if req.ItemLabel != "" && req.Kind != store.PortalKindContact {
		detail += " · " + req.ItemLabel
	}
	return detail + " · " + action
}

func (s *Server) portalDecide(w http.ResponseWriter, r *http.Request, id int64, decision store.PortalDecision, auditAction, auditText, flash string) {
	if u := userFromCtx(r); u != nil {
		decision.By = u.Username
	}
	req, err := s.store.DecidePortalRequest(r.Context(), id, decision)
	if !s.portalInboxDecided(w, r, id, "portal inbox: "+decision.Action, err) {
		return
	}
	s.audit(r, auditAction, "neighbor", req.NeighborID, portalAuditDetail(req, auditText))
	s.setFlash(w, r, "success", flash)
	redirect(w, r, "/anfragen")
}

// handlePortalInboxPropose proposes an appointment for a job request.
func (s *Server) handlePortalInboxPropose(w http.ResponseWriter, r *http.Request) {
	id, note, ok := s.portalInboxAction(w, r)
	if !ok {
		return
	}
	when, err := time.Parse("2006-01-02T15:04", trimmed(r, "proposed_at"))
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if err != nil || when.Before(today) || when.After(today.AddDate(2, 0, 0)) {
		s.setFlash(w, r, "error", "Bitte einen Termin ab heute angeben.")
		redirect(w, r, "/anfragen#anfrage-"+itoa64(id))
		return
	}
	s.portalDecide(w, r, id, store.PortalDecision{
		Action: store.PortalActionPropose, Note: note, ProposedAt: when.Format("2006-01-02 15:04"),
	}, "portal_request_propose", "Termin vorgeschlagen: "+when.Format("02.01.2006 15:04"),
		"Termin vorgeschlagen. Der Nachbar sieht ihn im Portal und kann zusagen.")
}

// handlePortalInboxAsk sends a question back to the neighbor.
func (s *Server) handlePortalInboxAsk(w http.ResponseWriter, r *http.Request) {
	id, note, ok := s.portalInboxAction(w, r)
	if !ok {
		return
	}
	if note == "" {
		s.setFlash(w, r, "error", "Bitte die Rückfrage eintragen.")
		redirect(w, r, "/anfragen#anfrage-"+itoa64(id))
		return
	}
	s.portalDecide(w, r, id, store.PortalDecision{Action: store.PortalActionAsk, Note: note},
		"portal_request_question", "Rückfrage gestellt", "Rückfrage gesendet. Die Antwort erscheint wieder hier.")
}

// handlePortalInboxDecline declines a request with a reason the neighbor sees.
func (s *Server) handlePortalInboxDecline(w http.ResponseWriter, r *http.Request) {
	id, note, ok := s.portalInboxAction(w, r)
	if !ok {
		return
	}
	if note == "" {
		s.setFlash(w, r, "error", "Bitte einen Grund eintragen. Der Nachbar sieht ihn im Portal.")
		redirect(w, r, "/anfragen#anfrage-"+itoa64(id))
		return
	}
	s.portalDecide(w, r, id, store.PortalDecision{Action: store.PortalActionDecline, Note: note},
		"portal_request_decline", "abgelehnt", "Anfrage abgelehnt. Der Nachbar sieht den Grund im Portal.")
}

// handlePortalInboxDone closes a request without a booking link, for work
// that was booked by hand or settled another way.
func (s *Server) handlePortalInboxDone(w http.ResponseWriter, r *http.Request) {
	id, note, ok := s.portalInboxAction(w, r)
	if !ok {
		return
	}
	s.portalDecide(w, r, id, store.PortalDecision{Action: store.PortalActionDone, Note: note},
		"portal_request_done", "erledigt", "Anfrage als erledigt markiert.")
}

// handlePortalInboxContact applies the ticked fields of a contact request to
// the neighbor's master data. This is the only portal decision that writes
// master data, and only by the operator's explicit choice per field.
func (s *Server) handlePortalInboxContact(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.portalInboxAction(w, r)
	if !ok {
		return
	}
	email, address := r.FormValue("apply_email") == "1", r.FormValue("apply_address") == "1"
	if !email && !address {
		s.setFlash(w, r, "error", "Bitte mindestens eine Angabe zum Übernehmen auswählen oder die Anfrage ablehnen.")
		redirect(w, r, "/anfragen#anfrage-"+itoa64(id))
		return
	}
	by := ""
	if u := userFromCtx(r); u != nil {
		by = u.Username
	}
	change, err := s.store.ApplyPortalContact(r.Context(), id, email, address, by)
	if !s.portalInboxDecided(w, r, id, "portal inbox: contact", err) {
		return
	}
	// Like a manual edit of the master data: the address is logged as a diff,
	// the e-mail address only as changed.
	detail := change.NeighborName + " · Kontaktdaten aus dem Nachbarportal übernommen"
	if change.Address {
		if d := diffFields(fieldChange{Label: "Adresse", Old: change.OldAddress, New: change.NewAddress}); d != "" {
			detail += " · " + d
		}
	}
	if change.Email {
		detail += " · E-Mail geändert"
	}
	s.audit(r, "portal_contact_apply", "neighbor", change.NeighborID, detail)
	s.setFlash(w, r, "success", "Kontaktdaten übernommen.")
	redirect(w, r, "/anfragen")
}

// portalBookingPrefill pre-fills the booking form of the account page from
// an undecided request of the same neighbor. It only sets form values; the
// booking is created by the normal form submit, which carries the request id
// so the request can be closed with it.
func (s *Server) portalBookingPrefill(r *http.Request, view *neighborDetailView, values map[string]string) *store.PortalRequest {
	id, err := strconv.ParseInt(r.URL.Query().Get("anfrage"), 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	req, err := s.store.GetPortalRequest(r.Context(), id)
	if err != nil || req.NeighborID != view.Neighbor.ID || req.Closed() || req.Kind == store.PortalKindContact {
		return nil
	}
	view.BookingPrefilled, view.Section = true, "booking"
	// Only items bookable in this year's basis are preselected.
	switch {
	case req.GespannID != nil:
		for _, g := range view.Gespanne {
			if g.ID == *req.GespannID {
				values["mode"], values["gespann_id"] = "gespann", itoa64(g.ID)
				break
			}
		}
	case req.TractorID != nil:
		for _, t := range view.Tractors {
			if t.ID == *req.TractorID {
				values["mode"], values["tractor_id"] = "manual", itoa64(t.ID)
				break
			}
		}
	case req.MachineID != nil:
		for _, m := range view.Machines {
			if m.ID == *req.MachineID {
				values["mode"] = "manual"
				view.SelectedMachineIDs = []int64{m.ID}
				break
			}
		}
	}
	switch {
	case req.Kind == store.PortalKindUsage && req.DateFrom != nil:
		values["entry_date"] = req.DateFrom.Format("2006-01-02")
	case req.ProposedAt != nil && !req.ProposedAt.After(time.Now().AddDate(0, 0, 1)):
		values["entry_date"] = req.ProposedAt.Format("2006-01-02")
	}
	if req.Hours.Valid {
		values["hours"] = req.Hours.Decimal.String()
	}
	if req.HasMeter() && req.TractorID != nil {
		values["meter_start"], values["meter_end"] = req.MeterStart.Decimal.String(), req.MeterEnd.Decimal.String()
	}
	switch {
	case req.FieldID != nil:
		values["field_id"] = itoa64(*req.FieldID)
	case req.FieldLabel != "":
		values["field_id"], values["field_label"] = "other", req.FieldLabel
	}
	return &req
}

// closePortalRequestWithBooking closes the request a saved booking was
// prepared from. Best-effort: the booking is stored either way, and a request
// that stays open is visible in the inbox.
func (s *Server) closePortalRequestWithBooking(r *http.Request, neighborID, entryID int64) {
	id := formInt64(r, "portal_request")
	if id <= 0 {
		return
	}
	req, err := s.store.GetPortalRequest(r.Context(), id)
	if err != nil || req.NeighborID != neighborID || req.Closed() {
		return
	}
	decision := store.PortalDecision{Action: store.PortalActionDone}
	if entryID > 0 {
		decision.EntryID = &entryID
	}
	if u := userFromCtx(r); u != nil {
		decision.By = u.Username
	}
	req, err = s.store.DecidePortalRequest(r.Context(), id, decision)
	if err != nil {
		slog.Warn("portal request not closed after booking", "request", id, "err", sanitizeLog(err.Error()))
		return
	}
	s.audit(r, "portal_request_done", "neighbor", req.NeighborID, portalAuditDetail(req, "gebucht"))
}
