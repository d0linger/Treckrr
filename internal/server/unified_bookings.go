package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/money"
	"github.com/d0linger/treckrr/internal/store"
)

// sharedBookingForm recognizes both the old account-posting contract and the
// current invoice-bearing flat-rate contract. Queued V2 requests stay V2.
func sharedBookingForm(r *http.Request) bool {
	switch trimmed(r, "booking_form_version") {
	case "2", "3":
		return true
	default:
		return false
	}
}

// unifiedBookingSelection accepts only declared form variants. Empty fields are
// the historical equipment/quantity form, so old offline queues remain valid.
func unifiedBookingSelection(r *http.Request) (kind, direction, msg string) {
	kind, direction = trimmed(r, "booking_kind"), trimmed(r, "booking_direction")
	if kind == "" {
		kind = "equipment"
		if unit := trimmed(r, "unit"); unit != "" && unit != "h" {
			kind = "quantity"
		}
	}
	if direction == "" {
		direction = "out"
	}
	validKind := kind == "equipment" || kind == "labor" || kind == "quantity" || kind == "fixed"
	if !validKind || (direction != "out" && direction != "in") {
		return "", "", "Bitte eine gültige Buchungsart und Richtung wählen."
	}
	if trimmed(r, "booking_kind") == "quantity" && trimmed(r, "unit") == "h" {
		return "", "", "Maschinenstunden bitte als Traktor / Gespann / Gefährt erfassen."
	}
	return kind, direction, groupedPriceMessage(r)
}

// positiveBookingDecimal rejects malformed, excessively precise or overflowing
// numeric input before decimal multiplication and the numeric database boundary.
func positiveBookingDecimal(r *http.Request, field string) (decimal.Decimal, bool) {
	raw := strings.ReplaceAll(trimmed(r, field), ",", ".")
	if len(raw) == 0 || len(raw) > 24 || strings.ContainsAny(raw, "eE") {
		return decimal.Zero, false
	}
	v, err := decimal.NewFromString(raw)
	if err != nil || !v.IsPositive() || v.Exponent() < -4 || v.GreaterThanOrEqual(decimal.NewFromInt(1_000_000_000)) {
		return decimal.Zero, false
	}
	return v, true
}

// ledgerBookingFromForm preserves the legacy flat counterclaim contract and is
// also reused by V2 quantity/fixed branches. V2 catalog equipment is resolved by
// parseBookingV2 so both directions use the maintained price basis.
func ledgerBookingFromForm(r *http.Request, kind, direction string) (store.LedgerBookingInput, string) {
	b := models.LedgerBooking{Version: 1, Kind: kind, TaskLabel: trimmed(r, "task_label"), Note: trimmed(r, "note")}
	in := store.LedgerBookingInput{YearID: formInt64(r, "year_id"), NeighborID: formInt64(r, "neighbor_id"), Incoming: direction == "in", IdempotencyKey: trimmed(r, "idempotency_key")}
	var err error
	in.Date, err = time.Parse("2006-01-02", trimmed(r, "entry_date"))
	if err != nil {
		return in, "Bitte ein gültiges Datum angeben."
	}
	if b.TaskLabel == "" {
		return in, "Bitte eine Tätigkeit oder Beschreibung angeben."
	}
	for _, field := range []struct {
		name, value string
		limit       int
	}{{"Tätigkeit", b.TaskLabel, maxNameLen}, {"Notiz", b.Note, maxNoteLen}, {"Idempotency-Key", in.IdempotencyKey, maxNameLen}} {
		if msg := lenError(field.name, field.value, field.limit); msg != "" {
			return in, msg
		}
	}
	var ok bool
	switch kind {
	case "fixed":
		b.Unit, b.Quantity = models.UnitPauschale, decimal.NewFromInt(1)
		b.UnitPrice, ok = positiveBookingDecimal(r, "amount")
	case "quantity":
		b.Unit = trimmed(r, "unit")
		if b.Unit == "__custom" {
			b.Unit = trimmed(r, "unit_custom")
		}
		if b.Unit == "" || b.Unit == "h" || lenError("Einheit", b.Unit, 16) != "" {
			return in, "Bitte eine gültige Mengeneinheit angeben."
		}
		b.Quantity, ok = positiveBookingDecimal(r, "quantity")
		if !ok {
			return in, "Menge muss größer als 0 sein (höchstens vier Nachkommastellen)."
		}
		b.UnitPrice, ok = positiveBookingDecimal(r, "unit_price")
	case "equipment", "labor":
		b.Unit = "h"
		b.Quantity, ok = positiveBookingDecimal(r, "hours")
		if !ok {
			return in, "Stunden müssen größer als 0 sein (höchstens vier Nachkommastellen)."
		}
		if kind == "labor" {
			b.Unit = models.UnitMannstunde
			b.PartnerPerson = trimmed(r, "partner_person")
			b.UnitPrice, ok = positiveBookingDecimal(r, "partner_person_rate")
			if b.PartnerPerson == "" {
				return in, "Bitte die ausführende Person angeben."
			}
		} else {
			b.PartnerLabel = trimmed(r, "partner_label")
			b.UnitPrice, ok = positiveBookingDecimal(r, "partner_rate")
			if b.PartnerLabel == "" {
				return in, "Bitte Traktor, Gespann oder Gefährt des Nachbarn beschreiben."
			}
			b.PartnerPerson = trimmed(r, "partner_person")
			if b.PartnerPerson == "" && (trimmed(r, "partner_person_rate") != "" || trimmed(r, "partner_person_hours") != "") {
				return in, "Bitte die zusätzliche Person angeben oder ihre Stunden und ihren Satz leeren."
			}
			if b.PartnerPerson != "" {
				b.PersonHours = b.Quantity
				if trimmed(r, "partner_person_hours") != "" {
					var valid bool
					b.PersonHours, valid = positiveBookingDecimal(r, "partner_person_hours")
					if !valid {
						return in, "Bitte gültige zusätzliche Mannstunden angeben."
					}
				}
				var valid bool
				b.PersonRate, valid = positiveBookingDecimal(r, "partner_person_rate")
				if !valid {
					return in, "Bitte den vereinbarten Stundensatz der zusätzlichen Person angeben."
				}
			}
		}
	default:
		return in, "Diese Buchungsart kann nicht als Verrechnung gespeichert werden."
	}
	if !ok {
		return in, "Bitte einen positiven Betrag oder Preis angeben (höchstens vier Nachkommastellen)."
	}
	if lenError("Fahrzeug", b.PartnerLabel, maxNameLen) != "" || lenError("Person", b.PartnerPerson, maxNameLen) != "" {
		return in, "Fahrzeug und Person dürfen höchstens 100 Zeichen lang sein."
	}
	if !b.Total().IsPositive() || b.Total().GreaterThanOrEqual(decimal.NewFromInt(10_000_000_000)) {
		return in, "Der Gesamtbetrag liegt außerhalb des zulässigen Bereichs."
	}
	in.Booking = b
	return in, ""
}

// unifiedRequestFingerprint binds new outgoing retry keys to the active form
// inputs, excluding CSRF and derived pricing. Identical retries remain valid
// after catalog changes, while changing direction/type/helper cannot double-book.
func unifiedRequestFingerprint(r *http.Request) string {
	if trimmed(r, "booking_kind") == "" {
		return ""
	}
	kind, direction, _ := unifiedBookingSelection(r)
	fields := []string{"booking_kind", "booking_direction", "neighbor_id", "year_id", "entry_date", "task_label", "note"}
	if sharedBookingForm(r) {
		fields = append(fields, "booking_form_version", "person_row_id", "person_id", "person_name", "person_hours", "person_rate", "person_state", "copy_mode", "copy_people",
			"field_id", "field_label", "meter_start", "meter_end")
		if kind == "fixed" {
			fields = append(fields, "amount")
		}
		if kind == "equipment" && trimmed(r, "mode") == "free" {
			fields = append(fields, "partner_label", "partner_rate")
		}
	}
	switch kind {
	case "equipment":
		fields = append(fields, "hours", "mode", "person_id")
		if formInt64(r, "person_id") != 0 {
			fields = append(fields, "person_hours", "person_rate")
		}
		if trimmed(r, "mode") == "manual" {
			fields = append(fields, "tractor_id", "load_level_id", "machine_ids")
		} else {
			fields = append(fields, "gespann_id")
		}
	case "labor":
		fields = append(fields, "hours", "person_id", "person_rate")
	case "quantity":
		fields = append(fields, "unit", "quantity", "unit_price")
		if trimmed(r, "unit") == "__custom" {
			fields = append(fields, "unit_custom")
		}
	}
	values := url.Values{}
	for _, field := range fields {
		for _, value := range r.Form[field] {
			values.Add(field, strings.TrimSpace(value))
		}
	}
	values.Set("booking_kind", kind)
	values.Set("booking_direction", direction)
	sort.Strings(values["machine_ids"])
	sum := sha256.Sum256([]byte(values.Encode()))
	return hex.EncodeToString(sum[:])
}

// legacyRequestFingerprint binds a retry key of the historical single-booking
// form (no booking_kind) to its inputs, so a corrected replay of a booking that
// was already stored is reported instead of silently acknowledged. Rows stored
// before it existed carry no fingerprint and still match (see store).
func legacyRequestFingerprint(r *http.Request) string {
	values := url.Values{}
	for _, field := range []string{"neighbor_id", "year_id", "entry_date", "task_label", "note", "unit", "unit_custom",
		"quantity", "unit_price", "hours", "mode", "gespann_id", "tractor_id", "load_level_id", "machine_ids",
		"person_id", "person_hours", "person_rate"} {
		for _, value := range r.Form[field] {
			values.Add(field, strings.TrimSpace(value))
		}
	}
	sort.Strings(values["machine_ids"])
	sum := sha256.Sum256([]byte("legacy:v1\n" + values.Encode()))
	return hex.EncodeToString(sum[:])
}

// entryRequestFingerprint is the retry identity of a POST /entries booking.
func entryRequestFingerprint(r *http.Request) string {
	if fp := unifiedRequestFingerprint(r); fp != "" {
		return fp
	}
	return legacyRequestFingerprint(r)
}

// quickRowFingerprint binds one Schnellerfassung row's key to what the row
// books. The machine half deliberately leaves the person out, so adding a
// helper to an already stored row books just the companion; the companion's
// fingerprint includes the person.
func quickRowFingerprint(neighborID, yearID int64, date, gespann, hours, person string) string {
	values := url.Values{
		"neighbor_id": {strconv.FormatInt(neighborID, 10)}, "year_id": {strconv.FormatInt(yearID, 10)},
		"date": {date}, "gespann": {gespann}, "hours": {hours}, "person": {person},
	}
	sum := sha256.Sum256([]byte("quick:v1\n" + values.Encode()))
	return hex.EncodeToString(sum[:])
}

// replayStatusHeader marks a replay rejection whose booking is already stored,
// so the offline queue shows it as saved-but-different instead of inviting a
// correction (which can never be sent) or a re-entry (which would bill twice).
const replayStatusHeader = "X-Treckrr-Replay"

// acknowledgeOfflineReplay confirms that a booking or its idempotent retry was stored.
func acknowledgeOfflineReplay(w http.ResponseWriter) {
	w.Header().Set(replayStatusHeader, "accepted")
	w.WriteHeader(http.StatusNoContent)
}

const (
	replayDiffersMsg = "Bereits gespeichert (abweichend): Unter diesem Buchungsschlüssel ist schon eine Buchung mit anderen Daten gespeichert."
	replayLedgerMsg  = "Bereits gespeichert: Unter diesem Buchungsschlüssel liegt schon eine Verrechnung im Konto; die Stammdaten haben sich seither geändert."
	// replayConflictMsg is the per-row reason of a quick row stored with other data.
	replayConflictMsg = "Bereits gespeichert (abweichend)."
)

// rejectStoredReplay answers a retry whose key already holds a stored booking.
// It stays a 422 (with a marker header) so an older client still surfaces it.
func (s *Server) rejectStoredReplay(w http.ResponseWriter, r *http.Request, msg, redirectTo string) {
	if r.Header.Get("X-Offline-Replay") == "1" {
		w.Header().Set(replayStatusHeader, "stored")
		http.Error(w, msg, http.StatusUnprocessableEntity)
		return
	}
	s.setFlash(w, r, "error", msg+" Bitte die gespeicherte Buchung im Konto prüfen.")
	redirect(w, r, redirectTo)
}

// acceptRecordedReplay answers a retry of a booking that is already stored.
func (s *Server) acceptRecordedReplay(w http.ResponseWriter, r *http.Request, redirectTo string) {
	if r.Header.Get("X-Offline-Replay") == "1" {
		acknowledgeOfflineReplay(w)
		return
	}
	if r.Header.Get("X-Booking-Response") == "json" && sharedBookingForm(r) {
		s.bookingSuccess(w, r, "Buchung war bereits erfasst.")
		return
	}
	s.setFlash(w, r, "success", "Buchung war bereits erfasst.")
	redirect(w, r, redirectTo)
}

// probeBookingReplay deduplicates a keyed single booking before any master
// data, year, membership or invoice check can reject it. done reports that the
// request has been answered; ledger reports that a counterclaim holds the key
// (its content is compared by the store once the form parses).
func (s *Server) probeBookingReplay(w http.ResponseWriter, r *http.Request, probes []store.ReplayProbe) (done, ledger bool) {
	neighborID, yearID := formInt64(r, "neighbor_id"), formInt64(r, "year_id")
	for _, p := range probes {
		if p.Key == "" || len(p.Key) > maxNameLen {
			return false, false // validated (and rejected) by the normal path
		}
	}
	states, err := s.store.ProbeReplay(r.Context(), yearID, neighborID, probes)
	if err != nil {
		s.unifiedBookingError(w, r, newBookingURL(r), err)
		return true, false
	}
	recorded := true
	for _, state := range states {
		switch state {
		case store.ReplayForeign:
			s.unifiedBookingError(w, r, newBookingURL(r), store.ErrIdempotencyConflict)
			return true, false
		case store.ReplayDiffers:
			s.rejectStoredReplay(w, r, replayDiffersMsg, neighborBookingURL(neighborID, yearID))
			return true, false
		case store.ReplayLedger:
			ledger = true
		}
		recorded = recorded && state == store.ReplayRecorded
	}
	if recorded {
		s.acceptRecordedReplay(w, r, neighborBookingsURL(neighborID, yearID))
		return true, false
	}
	return false, ledger
}

// rejectUnifiedBooking gives offline capture a recoverable status instead of a
// misleading success redirect, while preserving the interactive flash workflow.
// back is the page the form came from. A refused change must not end on the
// empty form for a new booking: typed again there, the work is booked twice.
func (s *Server) rejectUnifiedBooking(w http.ResponseWriter, r *http.Request, back, msg string) {
	if r.Header.Get("X-Offline-Replay") == "1" {
		http.Error(w, msg, http.StatusUnprocessableEntity)
		return
	}
	s.setFlash(w, r, "error", msg)
	redirect(w, r, back)
}

// unifiedBookingError translates account/replay guards without treating a real
// database outage as a permanently invalid offline booking.
func (s *Server) unifiedBookingError(w http.ResponseWriter, r *http.Request, back string, err error) {
	switch {
	case errors.Is(err, store.ErrPortalRequestState):
		s.rejectUnifiedBooking(w, r, back, "Diese Anfrage ist nicht mehr für diese Buchung offen. Bitte den Stand im Anfrageeingang prüfen.")
	case errors.Is(err, store.ErrBookingKindLocked):
		s.rejectUnifiedBooking(w, r, back, "Buchungsart und Verrechnungsrichtung bleiben beim Bearbeiten erhalten. Bitte bei Bedarf stornieren und neu erfassen.")
	case errors.Is(err, store.ErrIdempotencyConflict):
		s.rejectUnifiedBooking(w, r, back, "Diese Buchungskennung wurde bereits für eine andere Buchung verwendet. Bitte als neue Buchung erfassen.")
	case errors.Is(err, store.ErrInvoiceLocked):
		s.rejectUnifiedBooking(w, r, back, "Diese Position gehört zu einer festgeschriebenen Rechnung und kann nicht geändert werden. Neue Leistungen bleiben im offenen Jahr möglich.")
	case errors.Is(err, store.ErrYearCompleted):
		s.rejectUnifiedBooking(w, r, back, "Das Abrechnungsjahr ist abgeschlossen.")
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrNeighborAnonymized):
		s.rejectUnifiedBooking(w, r, back, "Dieser Nachbar ist für das Abrechnungsjahr nicht verfügbar.")
	default:
		s.serverError(w, r.URL.Path, err)
	}
}

// bookingEditError answers a change of a stored booking that was not saved. If
// somebody deleted it meanwhile, its own page is gone too; the account is not.
func (s *Server) bookingEditError(w http.ResponseWriter, r *http.Request, back string, neighborID, yearID int64, err error) {
	if errors.Is(err, store.ErrNotFound) {
		s.rejectUnifiedBooking(w, r, neighborBookingsURL(neighborID, yearID),
			"Diese Buchung wurde inzwischen geändert oder gelöscht. Bitte den aktuellen Stand prüfen.")
		return
	}
	s.unifiedBookingError(w, r, back, err)
}

// missingBooking answers a change of a booking that cannot be loaded. Its page
// was still open, so the form names the account of a booking deleted meanwhile.
func (s *Server) missingBooking(w http.ResponseWriter, r *http.Request, err error) {
	neighborID, yearID := formInt64(r, "neighbor_id"), formInt64(r, "year_id")
	switch {
	case !errors.Is(err, store.ErrNotFound):
		s.serverError(w, r.URL.Path, err)
	case neighborID == 0 || yearID == 0:
		s.notFound(w, r)
	default:
		s.bookingEditError(w, r, "", neighborID, yearID, err)
	}
}

// handleUnifiedLedgerCreate dispatches only counterclaims and fixed positions.
// It returns false for ordinary outgoing services, keeping their established path.
func (s *Server) handleUnifiedLedgerCreate(w http.ResponseWriter, r *http.Request) bool {
	kind, direction, msg := unifiedBookingSelection(r)
	if msg != "" {
		s.rejectUnifiedBooking(w, r, newBookingURL(r), msg)
		return true
	}
	if direction == "out" && kind != "fixed" {
		return false
	}
	in, msg := ledgerBookingFromForm(r, kind, direction)
	if msg != "" {
		s.rejectUnifiedBooking(w, r, newBookingURL(r), msg)
		return true
	}
	result, err := s.store.CreateBooking(r.Context(), store.BookingCommand{Ledger: &in})
	if err != nil {
		s.unifiedBookingError(w, r, newBookingURL(r), err)
		return true
	}
	if r.Header.Get("X-Offline-Replay") == "1" {
		acknowledgeOfflineReplay(w)
		return true
	}
	msg = "Verrechnung gespeichert."
	if result.MainID == 0 {
		msg = "Verrechnung war bereits erfasst."
	}
	s.setFlash(w, r, "success", msg)
	redirect(w, r, neighborBookingsURL(in.NeighborID, in.YearID))
	return true
}

// resolveLaborFromForm prices own labor from the selected person, with an
// explicit agreed-rate override. It retains attribution for edits and copies.
func (s *Server) resolveLaborFromForm(r *http.Request) (*models.Entry, string, error) {
	person, err := s.store.GetPerson(r.Context(), formInt64(r, "person_id"))
	if errors.Is(err, store.ErrNotFound) {
		return nil, "Bitte eine verfügbare Person wählen.", nil
	}
	if err != nil {
		return nil, "", err
	}
	hours, ok := positiveBookingDecimal(r, "hours")
	if !ok {
		return nil, "Bitte gültige Mannstunden größer 0 angeben.", nil
	}
	rate := person.HourlyRate
	if trimmed(r, "person_rate") != "" {
		rate, ok = positiveBookingDecimal(r, "person_rate")
		if !ok {
			return nil, "Bitte einen gültigen Stundensatz angeben.", nil
		}
	}
	if !rate.IsPositive() {
		return nil, "Für diese Person ist kein Stundensatz hinterlegt — bitte einen Satz angeben.", nil
	}
	date, err := time.Parse("2006-01-02", trimmed(r, "entry_date"))
	if err != nil {
		return nil, "Bitte ein gültiges Datum angeben.", nil
	}
	task, note := trimmed(r, "task_label"), trimmed(r, "note")
	if task == "" {
		task = "Mannstunden " + person.Name
	}
	if msg := lenError("Tätigkeit", task, maxNameLen); msg != "" {
		return nil, msg, nil
	}
	if msg := lenError("Notiz", note, maxNoteLen); msg != "" {
		return nil, msg, nil
	}
	cost := money.Amount(hours, rate)
	if !cost.IsPositive() || cost.GreaterThanOrEqual(decimal.NewFromInt(10_000_000_000)) {
		return nil, "Der Gesamtbetrag liegt außerhalb des zulässigen Bereichs.", nil
	}
	return &models.Entry{Date: date, TaskLabel: task, Note: note, Unit: models.UnitMannstunde, Quantity: hours,
		UnitPrice: rate, Cost: cost, PersonID: &person.ID}, "", nil
}

// resolveUnifiedEntryFromForm retains transient lookup failures for offline retry:
// only a validation problem is a message, a store failure is an error (500).
func (s *Server) resolveUnifiedEntryFromForm(r *http.Request) (*models.Entry, []int64, string, error) {
	if trimmed(r, "booking_kind") == "labor" {
		entry, msg, err := s.resolveLaborFromForm(r)
		return entry, nil, msg, err
	}
	if trimmed(r, "booking_kind") != "" {
		// The unified form reports the date before anything else.
		if _, err := time.Parse("2006-01-02", trimmed(r, "entry_date")); err != nil {
			return nil, nil, "Bitte ein gültiges Datum angeben.", nil
		}
	}
	return s.resolveEntryFromForm(r)
}
