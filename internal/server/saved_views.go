package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	savedViewNameMax = 60
	// maxSavedViewQueryLen exceeds the largest allowlisted canonical query while
	// keeping attacker-controlled parsing far below the general request-body cap.
	maxSavedViewQueryLen = 1 << 10
)

// validSavedViewName limits the user-visible character count, not UTF-8 bytes.
func validSavedViewName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= savedViewNameMax
}

// savedBookingQuery rebuilds the booking query from an explicit allowlist. The
// result can safely be stored and later appended only to /buchungen.
func savedBookingQuery(r *http.Request, yearID int64) string {
	in := r.URL.Query()
	out := url.Values{"year": {strconv.FormatInt(yearID, 10)}}
	copyValue := func(key string, valid func(string) bool) {
		value := strings.TrimSpace(in.Get(key))
		if value != "" && valid(value) {
			out.Set(key, value)
		}
	}
	if id, err := strconv.ParseInt(strings.TrimSpace(in.Get("neighbor_id")), 10, 64); err == nil && id > 0 {
		out.Set("neighbor_id", itoa64(id))
	}
	copyValue("task", func(v string) bool { return len(v) <= maxNameLen })
	copyValue("direction", func(v string) bool { return v == "in" || v == "out" })
	copyValue("kind", func(v string) bool {
		switch v {
		case "equipment", "labor", "quantity", "fixed", "manual", "transfer":
			return true
		}
		return false
	})
	copyValue("view", func(v string) bool { return v == "kalender" })
	copyValue("from", func(v string) bool { return !parseDay(v).IsZero() })
	copyValue("to", func(v string) bool { return !parseDay(v).IsZero() })
	copyValue("unit", func(v string) bool { return len(v) <= 30 })
	copyValue("voided", func(v string) bool { return v == "hide" || v == "only" })
	copyValue("sort", func(v string) bool { return v == "date" || v == "cost" || v == "neighbor" })
	copyValue("dir", func(v string) bool { return v == "desc" })
	return out.Encode()
}

// handleSavedViewCreate stores only the server-rebuilt booking filter for the
// authenticated user; paths and arbitrary query keys are never accepted.
func (s *Server) handleSavedViewCreate(w http.ResponseWriter, r *http.Request) {
	user := userFromCtx(r)
	if user == nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	name := trimmed(r, "name")
	if !validSavedViewName(name) {
		s.setFlash(w, r, "error", "Bitte einen Namen mit höchstens 60 Zeichen angeben.")
		redirect(w, r, "/buchungen")
		return
	}
	raw := r.FormValue("query")
	if s.tooLong(w, r, "Filter", raw, maxSavedViewQueryLen) {
		redirect(w, r, "/buchungen")
		return
	}
	yearID := formInt64(r, "year_id")
	if _, err := s.store.GetBillingYear(r.Context(), yearID); err != nil {
		s.setFlash(w, r, "error", "Das Abrechnungsjahr ist nicht verfügbar.")
		redirect(w, r, "/buchungen")
		return
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		s.badRequest(w, "Der Filter ist ungültig.")
		return
	}
	filterRequest := r.Clone(r.Context())
	filterRequest.URL = &url.URL{Path: "/buchungen", RawQuery: values.Encode()}
	query := savedBookingQuery(filterRequest, yearID)
	if err := s.store.SaveView(r.Context(), user.ID, "bookings", name, query); err != nil {
		s.serverError(w, "save view", err)
		return
	}
	s.setFlash(w, r, "success", "Ansicht „"+name+"“ gespeichert.")
	redirect(w, r, "/buchungen?"+query)
}

// handleSavedViewDelete removes a saved view only from its owner.
func (s *Server) handleSavedViewDelete(w http.ResponseWriter, r *http.Request) {
	user := userFromCtx(r)
	if user == nil {
		s.notFound(w, r)
		return
	}
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := s.store.DeleteSavedView(r.Context(), user.ID, id); err != nil {
		s.serverError(w, "delete view", err)
		return
	}
	s.setFlash(w, r, "success", "Gespeicherte Ansicht gelöscht.")
	redirect(w, r, "/buchungen")
}
