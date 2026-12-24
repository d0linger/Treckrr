package server

import (
	"context"
	"errors"
	"net/http"
	netmail "net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/calc"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// Requests a neighbor files through the portal: a job ("Arbeit anfragen"),
// hours on a machine they drove themselves ("Nutzung melden") and new contact
// data. Every one of them is stored as a request only. Nothing is booked and
// no master data changes until an operator decides in the inbox.

const (
	portalItemOther    = "other"
	maxPortalHours     = 999
	maxPortalPlaceLen  = 100
	portalRequestLimit = 100 // requests shown on "Meine Anfragen"
)

// portalCatalogItem is one catalog item a request can name. The key is what
// the form submits; the label and rate are frozen on the request.
type portalCatalogItem struct {
	Key       string // "g:12", "t:3" or "m:7"
	Label     string
	Parts     string
	Rate      decimal.NullDecimal
	GespannID *int64
	TractorID *int64
	MachineID *int64
}

// portalCatalog is what a neighbor can choose from: the active items of the
// open year's price basis. Rates are the price sheet's.
type portalCatalog struct {
	Year     *models.BillingYear
	Rigs     []portalCatalogItem
	Tractors []portalCatalogItem
	Machines []portalCatalogItem
}

func (c portalCatalog) find(key string, lists ...[]portalCatalogItem) (portalCatalogItem, bool) {
	for _, list := range lists {
		for _, item := range list {
			if item.Key == key {
				return item, true
			}
		}
	}
	return portalCatalogItem{}, false
}

// loadPortalCatalog reads the bookable items of a year's basis. A rig is
// offered only while all of its parts are active, like in the booking form.
func (s *Server) loadPortalCatalog(ctx context.Context, year *models.BillingYear) (portalCatalog, error) {
	catalog := portalCatalog{Year: year}
	tractors, err := s.store.ListActiveTractors(ctx, year.BaseID)
	if err != nil {
		return catalog, err
	}
	loads, err := s.store.ListLoadLevels(ctx, year.BaseID)
	if err != nil {
		return catalog, err
	}
	machines, err := s.store.ListActiveMachines(ctx, year.BaseID)
	if err != nil {
		return catalog, err
	}
	rigs, err := s.store.ListGespanne(ctx, year.BaseID)
	if err != nil {
		return catalog, err
	}
	tractorByID := make(map[int64]models.Tractor, len(tractors))
	for _, t := range tractors {
		id := t.ID
		tractorByID[t.ID] = t
		catalog.Tractors = append(catalog.Tractors, portalCatalogItem{Key: "t:" + itoa64(t.ID), Label: t.Label(), TractorID: &id})
	}
	machineByID := make(map[int64]models.Machine, len(machines))
	for _, m := range machines {
		id := m.ID
		machineByID[m.ID] = m
		catalog.Machines = append(catalog.Machines, portalCatalogItem{
			Key: "m:" + itoa64(m.ID), Label: m.Name, MachineID: &id, Rate: decimal.NewNullDecimal(calc.MachineRate(m)),
		})
	}
	loadByID := make(map[int64]models.LoadLevel, len(loads))
	for _, l := range loads {
		loadByID[l.ID] = l
	}
rigs:
	for _, g := range rigs {
		// Without its load level a tractor costs nothing, and the reverse: the
		// neighbor would see and be charged the price of the machines alone.
		if (g.TractorID == nil) != (g.LoadLevelID == nil) {
			continue
		}
		id := g.ID
		item := portalCatalogItem{Key: "g:" + itoa64(g.ID), Label: g.Name, GespannID: &id}
		var tractor *models.Tractor
		var load *models.LoadLevel
		var parts []string
		if g.TractorID != nil {
			t, ok := tractorByID[*g.TractorID]
			if !ok {
				continue
			}
			tractor, item.TractorID = &t, g.TractorID
			parts = append(parts, t.Label())
		}
		if g.LoadLevelID != nil {
			l, ok := loadByID[*g.LoadLevelID]
			if !ok {
				continue
			}
			load = &l
			parts = append(parts, l.Name)
		}
		rigMachines := make([]models.Machine, 0, len(g.MachineIDs))
		for _, mid := range g.MachineIDs {
			m, ok := machineByID[mid]
			if !ok {
				continue rigs
			}
			rigMachines = append(rigMachines, m)
			parts = append(parts, m.Name)
		}
		item.Parts = strings.Join(parts, " · ")
		if rate := calc.GespannRate(tractor, load, rigMachines); rate.IsPositive() {
			item.Rate = decimal.NewNullDecimal(rate)
		}
		catalog.Rigs = append(catalog.Rigs, item)
	}
	return catalog, nil
}

// portalForm is the state of a request form: what can be chosen, what was
// typed and, after a rejected submit, why.
type portalForm struct {
	Issuer  string
	Catalog portalCatalog
	Fields  []models.Field
	Values  map[string]string
	Error   string
	Today   string
	MinDate string
	MaxDate string
}

// portalFormAccess resolves the link, checks that it allows this kind of
// request and loads what the form offers. Without an open year there is no
// catalog to choose from, so the form is a 404 like a link without the right.
func (s *Server) portalFormAccess(w http.ResponseWriter, r *http.Request, allowed func(store.PortalPermissions) bool) (portalAccess, portalForm, bool) {
	var form portalForm
	access, ok := s.resolveNeighborPortal(w, r)
	if !ok {
		return access, form, false
	}
	if !allowed(access.Share.PortalPermissions) {
		s.notFound(w, r)
		return access, form, false
	}
	statement, err := s.store.ReadNeighborStatement(r.Context(), access.Neighbor.ID)
	if err != nil {
		s.serverError(w, "neighbor portal: years", err)
		return access, form, false
	}
	year, err := s.portalRequestYear(r, statement.Years)
	if err != nil {
		s.serverError(w, "neighbor portal: request year", err)
		return access, form, false
	}
	if year == nil {
		s.notFound(w, r)
		return access, form, false
	}
	if form.Catalog, err = s.loadPortalCatalog(r.Context(), year); err != nil {
		s.serverError(w, "neighbor portal: catalog", err)
		return access, form, false
	}
	fields, err := s.store.ListFields(r.Context(), access.Neighbor.ID)
	if err != nil {
		s.serverError(w, "neighbor portal: fields", err)
		return access, form, false
	}
	for _, f := range fields {
		if !f.Archived {
			form.Fields = append(form.Fields, f)
		}
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, "neighbor portal: company", err)
		return access, form, false
	}
	now := time.Now()
	form.Issuer, form.Today, form.Values = company.Name, now.Format("2006-01-02"), map[string]string{}
	return access, form, true
}

// renderPortalForm shows a request form; with an error it answers 400 and
// keeps what the neighbor typed.
func (s *Server) renderPortalForm(w http.ResponseWriter, r *http.Request, access portalAccess, page, title string, form portalForm) {
	data := s.portalPage(r, access, title)
	data["Form"] = form
	if form.Error != "" {
		w.WriteHeader(http.StatusBadRequest)
	}
	s.render(w, r, page, data)
}

// portalFormValues copies the submitted fields a form re-renders after an error.
func portalFormValues(r *http.Request, names ...string) map[string]string {
	values := make(map[string]string, len(names))
	for _, name := range names {
		value := formText(r, name)
		if utf8.RuneCountInString(value) > maxNoteLen {
			value = string([]rune(value)[:maxNoteLen])
		}
		values[name] = value
	}
	return values
}

// portalPlace resolves the "field" and "place" inputs: one of the neighbor's
// own listed fields, or a free-text place. An unknown field id is ignored.
func portalPlace(r *http.Request, fields []models.Field) (*int64, string, string) {
	if id, err := strconv.ParseInt(trimmed(r, "field"), 10, 64); err == nil && id > 0 {
		for _, f := range fields {
			if f.ID == id {
				return &id, f.Name, ""
			}
		}
	}
	place := trimmed(r, "place")
	if utf8.RuneCountInString(place) > maxPortalPlaceLen {
		return nil, "", "Der Ort ist zu lang (höchstens 100 Zeichen)."
	}
	return nil, place, ""
}

// portalHours reads an optional number of hours with at most two decimals.
func portalHours(r *http.Request) (decimal.NullDecimal, string) {
	if trimmed(r, "hours") == "" {
		return decimal.NullDecimal{}, ""
	}
	hours, ok := positiveBookingDecimal(r, "hours")
	if !ok || hours.GreaterThan(decimal.NewFromInt(maxPortalHours)) || !hours.Equal(hours.Round(2)) {
		return decimal.NullDecimal{}, "Bitte die Stunden als Zahl angeben, zum Beispiel 3,5."
	}
	return decimal.NewNullDecimal(hours), ""
}

// portalNote reads the optional free-text note.
func portalNote(r *http.Request) (string, string) {
	note := formText(r, "note")
	if utf8.RuneCountInString(note) > maxNoteLen {
		return "", "Der Hinweis ist zu lang (höchstens 500 Zeichen)."
	}
	return note, ""
}

// portalRequestStored maps the outcome of filing a request or a reply to the
// public answer: a dead or insufficient link is a 404, an exhausted allowance
// a 429.
func (s *Server) portalRequestStored(w http.ResponseWriter, r *http.Request, what string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	case errors.Is(err, store.ErrPortalRequestLimit):
		writeErrorPage(w, http.StatusTooManyRequests, "Zu viele Anfragen",
			"Über diesen Link wurden bereits viele Anfragen gesendet. Bitte warten, bis offene Anfragen beantwortet sind, oder morgen erneut versuchen.")
	case errors.Is(err, store.ErrPortalRequestState):
		s.badRequest(w, "Diese Anfrage wurde inzwischen beantwortet. Bitte die Seite neu laden.")
	default:
		s.serverError(w, what, err)
	}
	return false
}

// handlePortalJobForm shows the form to ask for work.
func (s *Server) handlePortalJobForm(w http.ResponseWriter, r *http.Request) {
	access, form, ok := s.portalFormAccess(w, r, func(p store.PortalPermissions) bool { return p.Jobs })
	if !ok {
		return
	}
	form.MinDate = form.Today
	form.MaxDate = time.Now().AddDate(1, 0, 0).Format("2006-01-02")
	form.Values["date_from"] = form.Today
	s.renderPortalForm(w, r, access, "portal_job", "Arbeit anfragen", form)
}

// handlePortalJobCreate files a job request. It books nothing.
func (s *Server) handlePortalJobCreate(w http.ResponseWriter, r *http.Request) {
	access, form, ok := s.portalFormAccess(w, r, func(p store.PortalPermissions) bool { return p.Jobs })
	if !ok {
		return
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	form.MinDate, form.MaxDate = form.Today, today.AddDate(1, 0, 0).Format("2006-01-02")
	form.Values = portalFormValues(r, "item", "date_from", "date_to", "field", "place", "hours", "note")
	reject := func(msg string) {
		form.Error = msg
		s.renderPortalForm(w, r, access, "portal_job", "Arbeit anfragen", form)
	}
	req := store.PortalRequest{Kind: store.PortalKindJob, YearID: &form.Catalog.Year.ID}
	var msg string
	if req.Note, msg = portalNote(r); msg != "" {
		reject(msg)
		return
	}
	switch key := trimmed(r, "item"); key {
	case portalItemOther:
		if req.Note == "" {
			reject("Bitte im Hinweis beschreiben, was gemacht werden soll.")
			return
		}
		req.ItemLabel = "Sonstige Arbeit"
	default:
		item, found := form.Catalog.find(key, form.Catalog.Rigs)
		if !found {
			reject("Bitte auswählen, was gemacht werden soll.")
			return
		}
		req.GespannID, req.TractorID, req.ItemLabel, req.Rate = item.GespannID, item.TractorID, item.Label, item.Rate
	}
	from, err := time.Parse("2006-01-02", trimmed(r, "date_from"))
	if err != nil || from.Before(today) || from.After(today.AddDate(1, 0, 0)) {
		reject("Bitte bei „Frühestens“ ein Datum ab heute innerhalb eines Jahres angeben.")
		return
	}
	req.DateFrom = &from
	if raw := trimmed(r, "date_to"); raw != "" {
		to, err := time.Parse("2006-01-02", raw)
		if err != nil || to.Before(from) || to.After(today.AddDate(1, 0, 0)) {
			reject("„Spätestens“ darf nicht vor „Frühestens“ liegen und höchstens ein Jahr in der Zukunft.")
			return
		}
		req.DateTo = &to
	}
	if req.FieldID, req.FieldLabel, msg = portalPlace(r, form.Fields); msg != "" {
		reject(msg)
		return
	}
	if req.Hours, msg = portalHours(r); msg != "" {
		reject(msg)
		return
	}
	_, err = s.store.CreatePortalRequest(r.Context(), access.Share.ID, access.Neighbor.ID, req)
	if !s.portalRequestStored(w, r, "neighbor portal: job request", err) {
		return
	}
	redirect(w, r, access.Base+"/anfragen?gesendet="+store.PortalKindJob)
}

// handlePortalUsageForm shows the form to report hours on a machine the
// neighbor drove.
func (s *Server) handlePortalUsageForm(w http.ResponseWriter, r *http.Request) {
	access, form, ok := s.portalFormAccess(w, r, func(p store.PortalPermissions) bool { return p.Usage })
	if !ok {
		return
	}
	form.MaxDate = form.Today
	form.MinDate = time.Now().AddDate(-1, 0, 0).Format("2006-01-02")
	form.Values["date"] = form.Today
	s.renderPortalForm(w, r, access, "portal_usage", "Maschinennutzung melden", form)
}

// handlePortalUsageCreate files a machine-use report. The hours are either
// typed or the difference of the meter readings. It books nothing.
func (s *Server) handlePortalUsageCreate(w http.ResponseWriter, r *http.Request) {
	access, form, ok := s.portalFormAccess(w, r, func(p store.PortalPermissions) bool { return p.Usage })
	if !ok {
		return
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	form.MaxDate, form.MinDate = form.Today, today.AddDate(-1, 0, 0).Format("2006-01-02")
	form.Values = portalFormValues(r, "item", "date", "field", "place", "meter_start", "meter_end", "hours", "note")
	reject := func(msg string) {
		form.Error = msg
		s.renderPortalForm(w, r, access, "portal_usage", "Maschinennutzung melden", form)
	}
	req := store.PortalRequest{Kind: store.PortalKindUsage, YearID: &form.Catalog.Year.ID}
	item, found := form.Catalog.find(trimmed(r, "item"), form.Catalog.Rigs, form.Catalog.Tractors, form.Catalog.Machines)
	if !found {
		reject("Bitte die Maschine auswählen.")
		return
	}
	req.GespannID, req.TractorID, req.MachineID = item.GespannID, item.TractorID, item.MachineID
	req.ItemLabel, req.Rate = item.Label, item.Rate
	day, err := time.Parse("2006-01-02", trimmed(r, "date"))
	if err != nil || day.After(today) || day.Before(today.AddDate(-1, 0, 0)) {
		reject("Bitte den Tag der Nutzung angeben. Er darf nicht in der Zukunft und höchstens ein Jahr zurück liegen.")
		return
	}
	req.DateFrom = &day
	var msg string
	if req.FieldID, req.FieldLabel, msg = portalPlace(r, form.Fields); msg != "" {
		reject(msg)
		return
	}
	if req.MeterStart, req.MeterEnd, msg = meterFromForm(r); msg != "" {
		reject("Bitte Anfangs- und Endstand des Betriebsstundenzählers angeben (Ende nicht kleiner als Anfang) oder beide leer lassen.")
		return
	}
	if req.Hours, msg = portalHours(r); msg != "" {
		reject(msg)
		return
	}
	if req.HasMeter() {
		// With both readings their difference is the report, as the form
		// says. Typed hours may repeat it but not contradict it.
		diff := req.MeterEnd.Decimal.Sub(req.MeterStart.Decimal)
		if req.Hours.Valid && !req.Hours.Decimal.Equal(diff) {
			reject("Die Stunden passen nicht zu den Zählerständen. Bitte entweder beide Zählerstände oder die gefahrenen Stunden eintragen.")
			return
		}
		req.Hours = decimal.NullDecimal{}
		if diff.IsPositive() && diff.LessThanOrEqual(decimal.NewFromInt(maxPortalHours)) {
			req.Hours = decimal.NewNullDecimal(diff)
		}
	}
	if !req.Hours.Valid {
		reject("Bitte die gefahrenen Stunden oder Anfangs- und Endstand des Zählers angeben.")
		return
	}
	if req.Note, msg = portalNote(r); msg != "" {
		reject(msg)
		return
	}
	_, err = s.store.CreatePortalRequest(r.Context(), access.Share.ID, access.Neighbor.ID, req)
	if !s.portalRequestStored(w, r, "neighbor portal: usage report", err) {
		return
	}
	redirect(w, r, access.Base+"/anfragen?gesendet="+store.PortalKindUsage)
}

// handlePortalRequests lists the neighbor's own requests with the operator's
// answers and holds the contact form.
func (s *Server) handlePortalRequests(w http.ResponseWriter, r *http.Request) {
	access, ok := s.resolveNeighborPortal(w, r)
	if !ok {
		return
	}
	s.renderPortalRequests(w, r, access, "", nil)
}

func (s *Server) renderPortalRequests(w http.ResponseWriter, r *http.Request, access portalAccess, contactError string, contact map[string]string) {
	var before int64
	if cursor := r.URL.Query().Get("before"); cursor != "" {
		id, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || id < 1 {
			s.notFound(w, r)
			return
		}
		before = id
	}
	requests, err := s.store.NeighborPortalRequestsBefore(r.Context(), access.Neighbor.ID, before, portalRequestLimit+1)
	if err != nil {
		s.serverError(w, "neighbor portal: requests", err)
		return
	}
	company, err := s.store.GetCompany(r.Context())
	if err != nil {
		s.serverError(w, "neighbor portal: company", err)
		return
	}
	data := s.portalPage(r, access, "Meine Anfragen")
	data["OlderPage"] = before > 0
	if len(requests) > portalRequestLimit {
		requests = requests[:portalRequestLimit]
		data["NextBefore"] = requests[len(requests)-1].ID
	}
	data["Issuer"], data["Requests"], data["PortalSent"] = company.Name, requests, portalSentNotice(r)
	data["ContactError"], data["Contact"] = contactError, contact
	if contactError != "" {
		w.WriteHeader(http.StatusBadRequest)
	}
	s.render(w, r, "portal_requests", data)
}

// handlePortalContactCreate files proposed contact data. The neighbor's
// master data stays as it is until an operator applies the change.
func (s *Server) handlePortalContactCreate(w http.ResponseWriter, r *http.Request) {
	access, ok := s.resolveNeighborPortal(w, r)
	if !ok {
		return
	}
	if !access.Share.Contact {
		s.notFound(w, r)
		return
	}
	values := portalFormValues(r, "email", "address", "note")
	reject := func(msg string) { s.renderPortalRequests(w, r, access, msg, values) }
	req := store.PortalRequest{Kind: store.PortalKindContact, ItemLabel: "Kontaktdaten"}
	email, address := trimmed(r, "email"), formText(r, "address")
	if email != "" {
		parsed, err := netmail.ParseAddress(email)
		if err != nil || parsed.Address != email || utf8.RuneCountInString(email) > maxNameLen {
			reject("Bitte eine gültige E-Mail-Adresse angeben.")
			return
		}
	}
	if utf8.RuneCountInString(address) > maxNoteLen {
		reject("Die Anschrift ist zu lang (höchstens 500 Zeichen).")
		return
	}
	if email == access.Neighbor.Email {
		email = ""
	}
	if address == singleBreaks(access.Neighbor.Address) {
		address = ""
	}
	if email == "" && address == "" {
		reject("Bitte mindestens eine neue Angabe eintragen, die sich von der bisherigen unterscheidet.")
		return
	}
	req.NewEmail, req.NewAddress = email, address
	var msg string
	if req.Note, msg = portalNote(r); msg != "" {
		reject(msg)
		return
	}
	_, err := s.store.CreatePortalRequest(r.Context(), access.Share.ID, access.Neighbor.ID, req)
	if !s.portalRequestStored(w, r, "neighbor portal: contact request", err) {
		return
	}
	redirect(w, r, access.Base+"/anfragen?gesendet="+store.PortalKindContact)
}

// handlePortalRequestReply records the neighbor's answer to a proposed
// appointment or to a question.
func (s *Server) handlePortalRequestReply(w http.ResponseWriter, r *http.Request) {
	access, ok := s.resolveNeighborPortal(w, r)
	if !ok {
		return
	}
	requestID, err := formInt64FromPath(r, "id")
	if err != nil {
		s.notFound(w, r)
		return
	}
	action := trimmed(r, "action")
	if action != store.PortalReplyAccept && action != store.PortalReplyCounter && action != store.PortalReplyAnswer {
		s.badRequest(w, "Ungültige Antwort.")
		return
	}
	reply := formText(r, "reply")
	if utf8.RuneCountInString(reply) > maxNoteLen {
		s.badRequest(w, "Die Antwort ist zu lang (höchstens 500 Zeichen).")
		return
	}
	if action != store.PortalReplyAccept && reply == "" {
		s.badRequest(w, "Bitte eine kurze Antwort eintragen.")
		return
	}
	// The form carries the state it was rendered for. An answer to an
	// appointment or question the operator has replaced since is not stored:
	// the neighbor sees the current state instead of agreeing to it unseen.
	// A missing or malformed value is 0, which no request ever has.
	revision, _ := strconv.ParseInt(trimmed(r, "rev"), 10, 64)
	err = s.store.ReplyPortalRequest(r.Context(), access.Share.ID, access.Neighbor.ID, requestID, revision, action, reply)
	if errors.Is(err, store.ErrPortalRequestState) {
		redirect(w, r, access.Base+"/anfragen?gesendet="+portalSentChanged+"#anfrage-"+itoa64(requestID))
		return
	}
	if !s.portalRequestStored(w, r, "neighbor portal: reply", err) {
		return
	}
	redirect(w, r, access.Base+"/anfragen?gesendet=antwort")
}
