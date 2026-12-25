package server

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/d0linger/treckrr/internal/models"
)

// newBookingValues starts a new form without copying another party's rates.
func newBookingValues() map[string]string {
	return map[string]string{"booking_kind": "equipment", "booking_direction": "out", "mode": "gespann",
		"unit": "h", "entry_date": time.Now().Format("2006-01-02")}
}

// entryBookingKind recognizes historical free-name labor as well as linked people.
func entryBookingKind(entry *models.Entry) string {
	if entry.Unit == models.UnitMannstunde {
		return "labor"
	}
	if entry.Unit == "h" || entry.Unit == "" {
		return "equipment"
	}
	return "quantity"
}

// entryFormPeople preserves every linked component instead of choosing LIMIT 1.
func (s *Server) entryFormPeople(r *http.Request, entry *models.Entry) ([]models.BookingPerson, error) {
	people := []models.BookingPerson{}
	if entryBookingKind(entry) == "labor" {
		people = append(people, entryBookingPerson(*entry))
	}
	helpers, err := s.store.EntryCompanions(r.Context(), entry.ID)
	if err != nil {
		return nil, err
	}
	for _, helper := range helpers {
		people = append(people, entryBookingPerson(helper))
	}
	return people, nil
}

// setEntryBookingForm supplies the same controls for create, edit and copy.
func (s *Server) setEntryBookingForm(r *http.Request, data pageData, entry *models.Entry, copyMode bool) error {
	v := newBookingValues()
	v["booking_kind"], v["unit"] = entryBookingKind(entry), entry.Unit
	v["entry_date"], v["task_label"], v["note"] = entry.Date.Format("2006-01-02"), formText(entry.TaskLabel, maxNameLen), entry.Note
	v["hours"], v["quantity"], v["unit_price"] = entry.Hours.String(), entry.Quantity.String(), entry.UnitPrice.String()
	if entry.Unit == models.UnitMannstunde {
		v["hours"] = entry.Quantity.String()
	}
	if unitIsCustom(entry.Unit) {
		v["unit_custom"] = entry.Unit
	}
	v["mode"] = "manual"
	if entry.GespannID != nil {
		v["mode"], v["gespann_id"] = "gespann", strconv.FormatInt(*entry.GespannID, 10)
	}
	if entry.TractorID != nil {
		v["tractor_id"] = strconv.FormatInt(*entry.TractorID, 10)
	}
	if entry.LoadLevelID != nil {
		v["load_level_id"] = strconv.FormatInt(*entry.LoadLevelID, 10)
	}
	ids, err := s.store.EntryMachineIDs(r.Context(), entry.ID)
	if err != nil {
		return err
	}
	if v["booking_kind"] == "equipment" && entry.TractorID == nil && len(ids) == 0 {
		v["mode"], v["partner_label"], v["partner_rate"] = "free", formText(entry.MachineLabels, maxNameLen), entry.HourlyRate.String()
	}
	people, err := s.entryFormPeople(r, entry)
	if err != nil {
		return err
	}
	switch {
	case entry.FieldID != nil:
		v["field_id"] = strconv.FormatInt(*entry.FieldID, 10)
	case entry.FieldLabel != "":
		v["field_id"], v["field_label"] = "other", entry.FieldLabel
	}
	// A copy is new work on the same tractor: its readings start fresh, from
	// the tractor's last end reading.
	if entry.HasMeter() && !copyMode {
		v["meter_start"], v["meter_end"] = entry.MeterStart.Decimal.String(), entry.MeterEnd.Decimal.String()
	}
	if copyMode {
		year, err := s.store.GetBillingYear(r.Context(), entry.BillingYearID)
		if err != nil {
			return err
		}
		if data["MeterReadingsJSON"], err = s.meterReadingsAttr(r.Context(), year.BaseID); err != nil {
			return err
		}
	}
	if err := s.priceTermsData(r.Context(), data, entry.NeighborID); err != nil {
		return err
	}
	fields, err := s.store.ListFields(r.Context(), entry.NeighborID)
	if err != nil {
		return err
	}
	data["Fields"] = fields
	data["BookingAction"] = "/entries/" + strconv.FormatInt(entry.ID, 10) + "/update"
	if copyMode {
		data["BookingAction"] = "/entries"
		people = copyBookingPeople(people)
	}
	if data["Persons"], err = s.bookablePersons(r.Context(), people); err != nil {
		return err
	}
	data["BookingValues"], data["BookingPeople"], data["SelectedMachineIDs"] = v, people, ids
	data["BookingHasOptionalPeople"] = optionalBookingPeople(v["booking_kind"], people)
	data["BookingEdit"], data["BookingCopy"] = !copyMode, copyMode
	data["PhotoAction"], data["RecurringAction"] = "/entries/"+strconv.FormatInt(entry.ID, 10)+"/photos", "/entries/"+strconv.FormatInt(entry.ID, 10)+"/recur"
	data["BookingVoided"] = entry.Voided
	if !copyMode {
		return s.signatureView(r, data, entry)
	}
	return nil
}

// copyBookingPeople excludes canceled work and discards source component IDs.
func copyBookingPeople(people []models.BookingPerson) []models.BookingPerson {
	copied := make([]models.BookingPerson, 0, len(people))
	for _, p := range people {
		if p.Voided {
			continue
		}
		p.ID = 0
		copied = append(copied, p)
	}
	return copied
}

// loadBookingCatalog supplies active catalogs for new work and historical
// choices for edits, so an archived person does not disappear from an old bill.
func (s *Server) loadBookingCatalog(r *http.Request, data pageData, year *models.BillingYear) error {
	catalog, err := s.loadPriceCatalog(r.Context(), year.Base.ID, false)
	if err != nil {
		return err
	}
	catalog.bind(data)
	data["Base"], data["Year"], data["Today"] = year.Base, year, time.Now().Format("2006-01-02")
	return nil
}

// bookablePersons lists the helpers a form offers: the active ones, and an
// archived one only where the booking already names that person.
func (s *Server) bookablePersons(ctx context.Context, booked []models.BookingPerson) ([]models.Person, error) {
	persons, err := s.store.ListPersons(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(persons, func(p models.Person) bool {
		return p.Archived && !slices.ContainsFunc(booked, func(b models.BookingPerson) bool {
			return b.PersonID != nil && *b.PersonID == p.ID
		})
	}), nil
}

// setLedgerBookingForm reads snapshots without inventing references for legacy names.
func (s *Server) setLedgerBookingForm(r *http.Request, data pageData, entry *models.LedgerEntry, year *models.BillingYear, neighborID int64, copyMode bool) error {
	if entry.Booking == nil {
		return nil
	}
	if err := s.loadBookingCatalog(r, data, year); err != nil {
		return err
	}
	if err := s.priceTermsData(r.Context(), data, neighborID); err != nil {
		return err
	}
	b := entry.Booking
	v := newBookingValues()
	v["booking_kind"], v["booking_direction"] = b.Kind, "out"
	if entry.Amount.IsNegative() {
		v["booking_direction"] = "in"
	}
	v["mode"] = orDefault(b.Mode, "free")
	v["entry_date"], v["task_label"], v["note"] = entry.Date.Format("2006-01-02"), formText(b.TaskLabel, maxNameLen), b.Note
	v["unit"], v["quantity"], v["unit_price"], v["amount"] = b.Unit, b.Quantity.String(), b.UnitPrice.String(), b.UnitPrice.String()
	v["hours"], v["partner_rate"], v["partner_label"] = b.Quantity.String(), b.UnitPrice.String(), formText(b.PartnerLabel, maxNameLen)
	if unitIsCustom(b.Unit) {
		v["unit_custom"] = b.Unit
	}
	if b.GespannID != nil {
		v["gespann_id"] = strconv.FormatInt(*b.GespannID, 10)
	}
	if b.TractorID != nil {
		v["tractor_id"] = strconv.FormatInt(*b.TractorID, 10)
	}
	if b.LoadLevelID != nil {
		v["load_level_id"] = strconv.FormatInt(*b.LoadLevelID, 10)
	}
	people := b.BookingPeople()
	data["BookingAction"] = "/ledger/" + strconv.FormatInt(entry.ID, 10) + "/update"
	if copyMode {
		data["BookingAction"] = "/entries"
		people = copyBookingPeople(people)
	}
	var err error
	if data["Persons"], err = s.bookablePersons(r.Context(), people); err != nil {
		return err
	}
	data["BookingValues"], data["BookingPeople"], data["SelectedMachineIDs"] = v, people, b.MachineIDs
	data["BookingHasOptionalPeople"] = optionalBookingPeople(b.Kind, people)
	data["BookingEdit"], data["BookingCopy"], data["BookingVoided"] = !copyMode, copyMode, entry.Voided
	if !copyMode {
		// Editing a historical account posting must never move it to entries.
		data["BookingFormVersion"] = "2"
	}
	data["PhotoAction"], data["RecurringAction"] = "/ledger/"+strconv.FormatInt(entry.ID, 10)+"/photos", "/ledger/"+strconv.FormatInt(entry.ID, 10)+"/recur"
	data["NextWeek"] = time.Now().AddDate(0, 0, 7).Format("2006-01-02")
	data["BookingLocked"] = year.Completed()
	if !copyMode {
		photos, err := s.store.ListLedgerPhotos(r.Context(), entry.ID)
		if err != nil {
			return err
		}
		data["Photos"] = photos
	}
	return nil
}

func optionalBookingPeople(kind string, people []models.BookingPerson) bool {
	for i, person := range people {
		if person.Voided || (kind == "labor" && i == 0) {
			continue
		}
		return true
	}
	return false
}

// updateBookingEntryV2 edits all parts together; standalone helper links remain intact.
func (s *Server) updateBookingEntryV2(w http.ResponseWriter, r *http.Request, existing *models.Entry) {
	back := entryEditURL(existing.ID)
	r.Form.Set("year_id", strconv.FormatInt(existing.BillingYearID, 10))
	r.Form.Set("neighbor_id", strconv.FormatInt(existing.NeighborID, 10))
	if trimmed(r, "booking_kind") != entryBookingKind(existing) || trimmed(r, "booking_direction") != "out" {
		s.rejectUnifiedBooking(w, r, back, "Art und Richtung bleiben beim Bearbeiten erhalten.")
		return
	}
	previous, err := s.entryFormPeople(r, existing)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	draft, msg, err := s.parseBookingV2(r, previous, false)
	if err != nil {
		s.unifiedBookingError(w, r, back, err)
		return
	}
	if msg != "" {
		s.rejectUnifiedBooking(w, r, back, msg)
		return
	}
	if draft.LedgerInput != nil || draft.Entry == nil {
		s.rejectUnifiedBooking(w, r, back, "Diese Buchung ist keine eigene Leistung.")
		return
	}
	lost, err := s.lostEntryEquipment(r.Context(), existing)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	if msg := lost.message(draft.Entry.GespannID, draft.Entry.TractorID, draft.MachineIDs); msg != "" {
		s.rejectUnifiedBooking(w, r, back, msg)
		return
	}
	draft.Entry.ID = existing.ID
	helpers := bookingHelpers(draft.Entry, draft.BookedPeople)
	if existing.LinkedEntryID != nil {
		if len(helpers) > 0 {
			s.rejectUnifiedBooking(w, r, back, "Weitere Personen bitte über die zugehörige Hauptbuchung hinzufügen.")
			return
		}
		err = s.store.UpdateEntry(r.Context(), draft.Entry, draft.MachineIDs)
	} else {
		err = s.store.UpdateEntryGroup(r.Context(), draft.Entry, draft.MachineIDs, helpers)
	}
	if err != nil {
		s.bookingEditError(w, r, back, existing.NeighborID, existing.BillingYearID, err)
		return
	}
	if existing.LinkedEntryID != nil {
		// UpdateEntryGroup audits itself; a single linked helper does not.
		s.audit(r, "update", "entry", existing.ID,
			s.neighborName(r, existing.NeighborID)+" · "+entryUpdateDetail(existing, draft.Entry))
	}
	s.setFlash(w, r, "success", "Buchung und Personen aktualisiert.")
	redirect(w, r, neighborBookingsURL(existing.NeighborID, existing.BillingYearID))
}

// updateBookingLedgerV2 preserves direction and every independently priced component.
func (s *Server) updateBookingLedgerV2(w http.ResponseWriter, r *http.Request, existing *models.LedgerEntry, yearID, neighborID int64) {
	back := ledgerEditURL(existing.ID)
	r.Form.Set("year_id", strconv.FormatInt(yearID, 10))
	r.Form.Set("neighbor_id", strconv.FormatInt(neighborID, 10))
	if trimmed(r, "booking_kind") != existing.Booking.Kind || (trimmed(r, "booking_direction") == "in") != existing.Amount.IsNegative() {
		s.rejectUnifiedBooking(w, r, back, "Art und Richtung bleiben beim Bearbeiten erhalten.")
		return
	}
	// The persisted source, not the submitted version, owns edit semantics.
	r.Form.Set("booking_form_version", "2")
	draft, msg, err := s.parseBookingV2(r, existing.Booking.BookingPeople(), false)
	if err != nil {
		s.unifiedBookingError(w, r, back, err)
		return
	}
	if msg != "" {
		s.rejectUnifiedBooking(w, r, back, msg)
		return
	}
	if draft.LedgerInput == nil {
		s.rejectUnifiedBooking(w, r, back, "Diese Buchung ist eine Verrechnungsposition.")
		return
	}
	lost, err := s.lostPostingEquipment(r.Context(), existing.Booking)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	booking := draft.LedgerInput.Booking
	if msg := lost.message(booking.GespannID, booking.TractorID, booking.MachineIDs); msg != "" {
		s.rejectUnifiedBooking(w, r, back, msg)
		return
	}
	preserveLegacyEquipmentSnapshot(&draft.LedgerInput.Booking, existing.Booking)
	if err := s.store.UpdateLedgerBooking(r.Context(), existing.ID, *draft.LedgerInput); err != nil {
		s.bookingEditError(w, r, back, neighborID, yearID, err)
		return
	}
	s.setFlash(w, r, "success", "Buchung und Personen aktualisiert.")
	redirect(w, r, neighborBookingsURL(neighborID, yearID))
}

// preserveLegacyEquipmentSnapshot keeps retired foreign-equipment metadata
// readable when a historical booking is edited through the shared catalog UI.
func preserveLegacyEquipmentSnapshot(target, source *models.LedgerBooking) {
	target.NeighborEquipmentID = source.NeighborEquipmentID
	target.EquipmentCapacity = source.EquipmentCapacity
	target.EquipmentCapacityUnit = source.EquipmentCapacityUnit
	target.EquipmentBillingUnit = source.EquipmentBillingUnit
}
