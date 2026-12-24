package server

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/money"
	"github.com/d0linger/treckrr/internal/store"
)

const maxBookingPeople = 20

// bookingPeopleFromForm validates aligned component rows. Empty rows are optional;
// disabled controls must never shift one person's hours onto another person's ID.
func (s *Server) bookingPeopleFromForm(r *http.Request, kind, _ string, previous []models.BookingPerson) ([]models.BookingPerson, string, error) {
	fields := []string{"person_row_id", "person_id", "person_name", "person_hours", "person_rate", "person_state"}
	n := len(r.Form[fields[0]])
	if n > maxBookingPeople+3 {
		return nil, "Pro Buchung sind höchstens 20 Personen möglich.", nil
	}
	for _, name := range fields {
		if len(r.Form[name]) != n {
			return nil, "Die Personenzeilen sind unvollständig. Bitte die Buchung neu laden.", nil
		}
	}
	if trimmed(r, "copy_mode") == "1" && trimmed(r, "copy_people") != "1" && kind != "labor" {
		return nil, "", nil
	}
	old := make(map[int64]models.BookingPerson, len(previous))
	for _, person := range previous {
		old[person.ID] = person
	}
	seen := map[int64]bool{}
	people := make([]models.BookingPerson, 0, n)
	for i := range n {
		value := func(name string) string { return strings.TrimSpace(r.Form[name][i]) }
		state := value("person_state")
		if state != "active" && state != "void" && state != "remove" {
			return nil, "Bitte einen gültigen Personenstatus wählen.", nil
		}
		rowID, err := strconv.ParseInt(orDefault(value("person_row_id"), "0"), 10, 64)
		if err != nil || rowID < 0 || (rowID > 0 && seen[rowID]) {
			return nil, "Ungültige oder doppelte Personenzeile.", nil
		}
		prior, existed := old[rowID]
		if rowID > 0 && !existed {
			return nil, "Die Personenzeile gehört nicht zu dieser Buchung.", nil
		}
		seen[rowID] = true
		if state == "remove" {
			if existed {
				prior.Voided, prior.Removed = true, true
				people = append(people, prior)
			}
			continue
		}
		pidRaw, name := value("person_id"), value("person_name")
		if pidRaw == "" && name == "" && value("person_hours") == "" && value("person_rate") == "" && rowID == 0 {
			continue
		}
		p := models.BookingPerson{ID: rowID, Name: name, Voided: state == "void"}
		defaultRate := decimal.Zero
		if pidRaw != "" {
			pid, err := strconv.ParseInt(pidRaw, 10, 64)
			if err != nil || pid <= 0 {
				return nil, "Bitte eine gültige Person wählen.", nil
			}
			person, err := s.store.GetPerson(r.Context(), pid)
			if errors.Is(err, store.ErrNotFound) {
				return nil, "Die gewählte Person ist nicht mehr vorhanden. Bitte neu wählen oder den Namen frei eingeben.", nil
			}
			if err != nil {
				return nil, "", err
			}
			p.PersonID, p.Name, defaultRate = &person.ID, person.Name, person.HourlyRate
			if prior.PersonID != nil && *prior.PersonID == pid {
				p.Name, defaultRate = prior.Name, prior.Rate
			}
		}
		if p.Name == "" || lenError("Person", p.Name, maxNameLen) != "" {
			return nil, "Bitte eine Person wählen oder einen Namen mit höchstens 100 Zeichen eingeben.", nil
		}
		hours := value("person_hours")
		if hours == "" && (kind == "equipment" || kind == "labor") {
			hours = trimmed(r, "hours")
		}
		p.Hours, err = bookingDecimal(hours)
		if err != nil {
			return nil, "Bitte für jede Person positive Mannstunden angeben (höchstens vier Nachkommastellen).", nil
		}
		rate := value("person_rate")
		if rate == "" {
			rate = defaultRate.String()
		}
		p.Rate, err = bookingDecimal(rate)
		if err != nil || !money.Amount(p.Hours, p.Rate).IsPositive() {
			return nil, "Bitte für jede Person einen positiven vereinbarten Stundensatz angeben.", nil
		}
		people = append(people, p)
	}
	if len(people) > maxBookingPeople {
		return nil, "Pro Buchung sind höchstens 20 Personen möglich.", nil
	}
	if kind == "labor" && (len(people) == 0 || people[0].Voided) {
		return nil, "Für Mannstunden ist mindestens eine aktive Person erforderlich.", nil
	}
	return people, "", nil
}

// bookingDecimal applies the same bounded decimal rules to each repeated row.
func bookingDecimal(raw string) (decimal.Decimal, error) {
	r := &http.Request{Form: url.Values{"value": {raw}}}
	v, valid := positiveBookingDecimal(r, "value")
	if !valid {
		return decimal.Zero, errors.New("invalid booking decimal")
	}
	return v, nil
}

// bookingEntryPerson snapshots a person's line without accepting a client total.
func bookingEntryPerson(p models.BookingPerson, main *models.Entry) *models.Entry {
	reason := ""
	if p.Removed {
		reason = store.RemovedFromGroupReason
	}
	return &models.Entry{
		ID: p.ID, NeighborID: main.NeighborID, BillingYearID: main.BillingYearID,
		Date: main.Date, TaskLabel: "Mannstunden " + p.Name, Unit: models.UnitMannstunde,
		Quantity: p.Hours, UnitPrice: p.Rate, Cost: money.Amount(p.Hours, p.Rate),
		PersonID: p.PersonID, PersonName: p.Name, Voided: p.Voided, VoidReason: reason,
		RequestFingerprint: main.RequestFingerprint, FieldID: main.FieldID, FieldLabel: main.FieldLabel,
	}
}

// entryBookingPerson converts a stored labor line into the common editor model.
func entryBookingPerson(e models.Entry) models.BookingPerson {
	name := e.PersonName
	if name == "" {
		name = strings.TrimPrefix(e.TaskLabel, "Mannstunden ")
	}
	if strings.TrimSpace(name) == "" {
		name = "Nicht zugeordnet"
	}
	return models.BookingPerson{ID: e.ID, PersonID: e.PersonID, Name: name,
		Hours: e.Quantity, Rate: e.UnitPrice, Voided: e.Voided}
}

// bookingDraft is the resolved application-layer command produced by the shared
// form. Exactly one of Entry and LedgerInput is set; persistence remains in the
// handler so replay checks and transaction boundaries do not move during this
// structural refactor.
type bookingDraft struct {
	PortalRequestID int64
	Entry           *models.Entry
	MachineIDs      []int64
	LedgerInput     *store.LedgerBookingInput
	BookedPeople    []models.BookingPerson
}

// parseBookingV2 resolves shared controls for all types without conflating own
// invoice-bearing entries with signed account counterclaims. creating marks a new
// booking, which may not pick a deactivated tractor or machine by hand.
func (s *Server) parseBookingV2(r *http.Request, previous []models.BookingPerson, creating bool) (bookingDraft, string, error) {
	kind, direction, msg := unifiedBookingSelection(r)
	if msg != "" {
		return bookingDraft{}, msg, nil
	}
	date, err := time.Parse("2006-01-02", trimmed(r, "entry_date"))
	if err != nil {
		return bookingDraft{}, "Bitte ein gültiges Datum angeben.", nil
	}
	task, note := trimmed(r, "task_label"), trimmed(r, "note")
	if msg := lenError("Tätigkeit", task, maxNameLen); msg != "" {
		return bookingDraft{}, msg, nil
	}
	if msg := lenError("Notiz", note, maxNoteLen); msg != "" {
		return bookingDraft{}, msg, nil
	}
	people, msg, err := s.bookingPeopleFromForm(r, kind, direction, previous)
	if msg != "" || err != nil {
		return bookingDraft{}, msg, err
	}
	year, err := s.store.GetBillingYear(r.Context(), formInt64(r, "year_id"))
	if errors.Is(err, store.ErrNotFound) {
		return bookingDraft{}, "Unbekanntes Abrechnungsjahr.", nil
	}
	if err != nil {
		return bookingDraft{}, "", err
	}
	main := &models.Entry{Date: date, TaskLabel: task, Note: note, NeighborID: formInt64(r, "neighbor_id"),
		BillingYearID: year.ID, IdempotencyKey: trimmed(r, "idempotency_key"), RequestFingerprint: unifiedRequestFingerprint(r)}
	if lenError("Buchungskennung", main.IdempotencyKey, maxNameLen) != "" {
		return bookingDraft{}, "Die Buchungskennung ist zu lang.", nil
	}
	b := models.LedgerBooking{Version: 1, Kind: kind, TaskLabel: task, Note: note, People: people}
	var machines []int64
	switch kind {
	case "labor":
		p := people[0]
		if main.TaskLabel == "" {
			main.TaskLabel = "Mannstunden " + p.Name
			b.TaskLabel = main.TaskLabel
		}
		main.Unit, main.Quantity, main.UnitPrice = models.UnitMannstunde, p.Hours, p.Rate
		main.PersonID, main.PersonName, main.Cost = p.PersonID, p.Name, p.Cost()
		b.Unit, b.Quantity, b.UnitPrice, b.PartnerPerson, b.PersonID = main.Unit, p.Hours, p.Rate, p.Name, p.PersonID
	case "quantity", "fixed":
		ledger, message := ledgerBookingFromForm(r, kind, direction)
		if message != "" {
			return bookingDraft{}, message, nil
		}
		b.Unit, b.Quantity, b.UnitPrice = ledger.Booking.Unit, ledger.Booking.Quantity, ledger.Booking.UnitPrice
		main.Unit, main.Quantity, main.UnitPrice = b.Unit, b.Quantity, b.UnitPrice
		main.Cost = money.Amount(b.Quantity, b.UnitPrice)
	case "equipment":
		mode := trimmed(r, "mode")
		if mode != "gespann" && mode != "manual" && mode != "free" {
			return bookingDraft{}, "Bitte eine gültige Zusammenstellung wählen.", nil
		}
		// An own booking stores three decimals of an hour; with more, its amount
		// would not match them. A posting keeps an agreed rate's hours as typed.
		hours, valid := positiveBookingDecimal(r, "hours")
		if !valid || ((mode != "free" || direction == "out") && !store.MachineHoursRepresentable(hours)) {
			return bookingDraft{}, "Bitte gültige Stunden angeben. Maschinenstunden erlauben höchstens drei Nachkommastellen.", nil
		}
		if mode != "free" {
			resolved, ids, message, err := s.resolveEntryFromForm(r)
			if message != "" || err != nil {
				return bookingDraft{}, message, err
			}
			requireActive := creating && resolved.GespannID == nil
			if message, err := s.checkBookingCatalog(r, resolved, ids, year.Base.ID, requireActive); message != "" || err != nil {
				return bookingDraft{}, message, err
			}
			if err := s.applyResolvedFuelAdjustment(r.Context(), year.Base.ID, resolved, ids); err != nil {
				return bookingDraft{}, "", err
			}
			// A standing price term is what I grant the neighbor; work they
			// bill me keeps the catalog rate.
			if direction == "out" {
				if err := s.applyNeighborPriceTerm(r.Context(), resolved, ids, main.NeighborID); err != nil {
					return bookingDraft{}, "", err
				}
			}
			resolved.NeighborID, resolved.BillingYearID = main.NeighborID, main.BillingYearID
			resolved.IdempotencyKey, resolved.RequestFingerprint = main.IdempotencyKey, main.RequestFingerprint
			main, machines = resolved, ids
			if direction == "out" && main.TractorID != nil {
				if main.MeterStart, main.MeterEnd, msg = meterFromForm(r); msg != "" {
					return bookingDraft{}, msg, nil
				}
			}
			b.GespannID, b.TractorID, b.LoadLevelID, b.MachineIDs = main.GespannID, main.TractorID, main.LoadLevelID, ids
			b.PartnerLabel = strings.Trim(strings.Join([]string{main.TractorLabel, main.LoadLabel, main.MachineLabels}, " · "), " ·")
			if main.GespannID != nil {
				g, err := s.store.GetGespann(r.Context(), *main.GespannID)
				if errors.Is(err, store.ErrNotFound) {
					return bookingDraft{}, "Die gewählte Auswahl ist nicht mehr vorhanden. Bitte neu wählen.", nil
				}
				if err != nil {
					return bookingDraft{}, "", err
				}
				b.PartnerLabel = g.Name
			}
		} else {
			b.PartnerLabel = trimmed(r, "partner_label")
			if b.PartnerLabel == "" || lenError("Fahrzeug", b.PartnerLabel, maxNameLen) != "" {
				return bookingDraft{}, "Bitte das Fahrzeug oder Gespann mit höchstens 100 Zeichen beschreiben.", nil
			}
			main.MachineLabels = b.PartnerLabel
		}
		if main.TaskLabel == "" {
			main.TaskLabel = b.PartnerLabel
		}
		b.TaskLabel = main.TaskLabel
		rate := main.HourlyRate
		if mode == "free" {
			var valid bool
			rate, valid = positiveBookingDecimal(r, "partner_rate")
			if !valid {
				return bookingDraft{}, "Bitte den vereinbarten Maschinensatz angeben.", nil
			}
		}
		if mode != "free" && year.Base != nil {
			// The basis' billing increment and minimum apply to catalog machine
			// hours only; agreed free-text rates are billed exactly as typed.
			hours = year.Base.BilledHours(hours)
		}
		main.Unit, main.Hours, main.Quantity, main.HourlyRate, main.UnitPrice = "h", hours, hours, rate, rate
		main.Cost = money.Amount(hours, rate)
		b.Mode, b.Unit, b.Quantity, b.UnitPrice = mode, "h", hours, rate
		b.FuelAdjustmentLabel = main.FuelAdjustmentLabel
		b.FuelAdjustmentPerH = main.FuelAdjustmentPerH
	}
	if !b.Total().IsPositive() || b.Total().GreaterThanOrEqual(decimal.NewFromInt(10_000_000_000)) {
		return bookingDraft{}, "Der Gesamtbetrag liegt außerhalb des zulässigen Bereichs.", nil
	}
	// New own flat rates use the existing quantity-one entry model. Old forms
	// (including offline retries) retain their original account-posting meaning.
	legacyFixed := kind == "fixed" && trimmed(r, "booking_form_version") != "3"
	if direction == "in" || legacyFixed {
		// Component IDs remain stable across edits; new rows get a monotonic local ID.
		maxID := int64(0)
		for _, p := range previous {
			maxID = max(maxID, p.ID)
		}
		for i := range b.People {
			if b.People[i].ID == 0 {
				maxID++
				b.People[i].ID = maxID
			}
		}
		in := &store.LedgerBookingInput{YearID: year.ID, NeighborID: main.NeighborID, Date: date,
			Incoming: direction == "in", Booking: b, IdempotencyKey: main.IdempotencyKey}
		return bookingDraft{LedgerInput: in, BookedPeople: people}, "", nil
	}
	// The field the work was done on (a listed field of the neighbor or free
	// text) is frozen on the own booking and its helper lines.
	if main.FieldID, main.FieldLabel, msg, err = s.bookingFieldFromForm(r, main.NeighborID, creating); msg != "" || err != nil {
		return bookingDraft{}, msg, err
	}
	// An on-site signature is captured only with a new own booking; it is
	// stored with the main entry in the booking's transaction (online or replayed).
	if creating {
		signature, message := signatureFromForm(r)
		if message != "" {
			return bookingDraft{}, message, nil
		}
		main.Signature = signature
	}
	return bookingDraft{Entry: main, MachineIDs: machines, BookedPeople: people}, "", nil
}

// checkBookingCatalog keeps every catalog reference of a booking on the year's
// price basis: an id from another Bemessungsgrundlage would price the booking
// with foreign rates, and year updates rely on booked references pointing at the
// year's basis. requireActive additionally refuses a deactivated tractor or
// machine picked by hand for a NEW booking — the new-booking form offers only
// active ones; edits keep whatever the booking already uses (as V2 edits do).
// A catalog item that no longer exists is a validation message, not an error.
func (s *Server) checkBookingCatalog(r *http.Request, entry *models.Entry, ids []int64, baseID int64, requireActive bool) (string, error) {
	invalid := "Die Auswahl gehört nicht zur Preisgrundlage dieses Jahres. Bitte neu wählen."
	gone := "Die gewählte Auswahl ist nicht mehr vorhanden. Bitte neu wählen."
	if entry.GespannID != nil {
		g, err := s.store.GetGespann(r.Context(), *entry.GespannID)
		if errors.Is(err, store.ErrNotFound) {
			return gone, nil
		}
		if err != nil {
			return "", err
		}
		if g.BaseID != baseID {
			return invalid, nil
		}
	}
	if entry.TractorID != nil {
		t, err := s.store.GetTractor(r.Context(), *entry.TractorID)
		if errors.Is(err, store.ErrNotFound) {
			return gone, nil
		}
		if err != nil {
			return "", err
		}
		if t.BaseID != baseID {
			return invalid, nil
		}
		if requireActive && !t.Active {
			return "Der Traktor „" + t.Label() + "“ ist inaktiv und kann nicht neu gebucht werden. Bitte einen aktiven Traktor wählen.", nil
		}
	}
	if entry.LoadLevelID != nil {
		l, err := s.store.GetLoadLevel(r.Context(), *entry.LoadLevelID)
		if errors.Is(err, store.ErrNotFound) {
			return gone, nil
		}
		if err != nil {
			return "", err
		}
		if l.BaseID != baseID {
			return invalid, nil
		}
	}
	machines, err := s.store.MachinesByIDs(r.Context(), ids)
	if err != nil {
		return "", err
	}
	if len(machines) != len(ids) {
		return gone, nil
	}
	for _, machine := range machines {
		if machine.BaseID != baseID {
			return invalid, nil
		}
		if requireActive && !machine.Active {
			return "Die Maschine „" + machine.Name + "“ ist inaktiv und kann nicht neu gebucht werden. Bitte eine aktive Maschine wählen.", nil
		}
	}
	return "", nil
}

// handleBookingCreateV2 stores the shared editor's complete group atomically.
func (s *Server) handleBookingCreateV2(w http.ResponseWriter, r *http.Request) {
	// A retry of a stored booking is answered before catalog, person and year
	// lookups: master data changed after a lost answer must not turn a saved
	// booking into a "rejected" one that the user then enters a second time.
	var ledgerStored bool
	requestID := formInt64(r, "portal_request")
	if trimmed(r, "portal_request") != "" && requestID <= 0 {
		s.rejectUnifiedBooking(w, r, newBookingURL(r), "Ungültige Portal-Anfrage. Bitte die Buchung erneut aus der Anfrage öffnen.")
		return
	}
	if key := trimmed(r, "idempotency_key"); key != "" {
		var done bool
		done, ledgerStored = s.probeBookingReplay(w, r, []store.ReplayProbe{{Key: key, Fingerprint: unifiedRequestFingerprint(r), PortalRequestID: requestID}})
		if done {
			return
		}
	}
	draft, msg, err := s.parseBookingV2(r, nil, true)
	if err != nil {
		s.unifiedBookingError(w, r, newBookingURL(r), err)
		return
	}
	if msg != "" {
		if ledgerStored {
			// Its content can no longer be compared; it is stored all the same.
			s.rejectStoredReplay(w, r, replayLedgerMsg, newBookingURL(r))
			return
		}
		s.rejectUnifiedBooking(w, r, newBookingURL(r), msg)
		return
	}
	if requestID != 0 && draft.Entry == nil {
		s.rejectUnifiedBooking(w, r, newBookingURL(r), "Zu dieser Anfrage kann nur eine eigene Leistung gebucht werden.")
		return
	}
	draft.PortalRequestID = requestID
	result, err := s.createBookingDraft(r.Context(), draft)
	if ledgerStored && errors.Is(err, store.ErrIdempotencyConflict) {
		s.rejectStoredReplay(w, r, replayDiffersMsg, newBookingURL(r))
		return
	}
	if err != nil {
		s.unifiedBookingError(w, r, newBookingURL(r), err)
		return
	}
	if r.Header.Get("X-Offline-Replay") == "1" {
		acknowledgeOfflineReplay(w)
		return
	}
	msg = "Buchung gespeichert."
	if !result.hasCreatedRows() {
		msg = "Buchung war bereits erfasst."
	} else if result.MainID == 0 {
		msg = "Personen zur bereits erfassten Buchung erg\u00e4nzt."
	}
	s.bookingSuccess(w, r, msg)
}

// maxMeterReading bounds an hour-meter reading (NUMERIC(10,2)).
var maxMeterReading = decimal.NewFromInt(100_000_000)

// meterFromForm reads the optional hour-meter readings of a tractor booking:
// both or neither, non-negative, end not below start, at most two decimals.
func meterFromForm(r *http.Request) (decimal.NullDecimal, decimal.NullDecimal, string) {
	rawStart, rawEnd := trimmed(r, "meter_start"), trimmed(r, "meter_end")
	if rawStart == "" && rawEnd == "" {
		return decimal.NullDecimal{}, decimal.NullDecimal{}, ""
	}
	const msg = "Bitte Anfangs- und Endstand des Betriebsstundenzählers angeben (Ende nicht kleiner als Anfang, höchstens zwei Nachkommastellen) oder beide leer lassen."
	start, okStart := parseGermanDecimalOK(rawStart)
	end, okEnd := parseGermanDecimalOK(rawEnd)
	if !okStart || !okEnd || start.IsNegative() || end.LessThan(start) || end.GreaterThanOrEqual(maxMeterReading) ||
		!start.Equal(start.Round(2)) || !end.Equal(end.Round(2)) {
		return decimal.NullDecimal{}, decimal.NullDecimal{}, msg
	}
	return decimal.NewNullDecimal(start), decimal.NewNullDecimal(end), ""
}
