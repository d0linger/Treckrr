package server

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// baseView pairs a basis with whether a billing year references it.
type baseView struct {
	Base  models.PriceBase
	InUse bool
}

func (s *Server) handleBases(w http.ResponseWriter, r *http.Request) {
	bases, err := s.store.ListBases(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	views := make([]baseView, 0, len(bases))
	for _, b := range bases {
		inUse, err := s.store.BaseInUse(r.Context(), b.ID)
		if err != nil {
			s.serverError(w, r.URL.Path, err)
			return
		}
		views = append(views, baseView{Base: b, InUse: inUse})
	}

	data := s.newPage(w, r, "Bemessungsgrundlagen", "bases")
	data["Bases"] = bases
	data["BaseViews"] = views
	// Suggest the next year based on the latest existing basis.
	nextYear := 0
	if len(bases) > 0 {
		nextYear = bases[0].Year + 1
	}
	data["NextYear"] = nextYear
	s.render(w, r, "bases", data)
}

// handleBaseCreate creates a new pricing basis. If a source basis is selected,
// all its values are cloned; otherwise an empty basis is created.
func (s *Server) handleBaseCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	year := formInt(r, "year")
	name := trimmed(r, "name")
	if year < 1900 || year > 3000 {
		s.setFlash(w, r, "error", "Bitte ein gültiges Jahr angeben.")
		redirect(w, r, "/bases")
		return
	}
	if s.tooLong(w, r, "Name", name, maxNameLen) {
		redirect(w, r, "/bases")
		return
	}
	if name == "" {
		name = "Bemessungsgrundlage " + strconv.Itoa(year)
	}

	var (
		newID int64
		err   error
	)
	if srcID := formInt64(r, "source_base_id"); srcID != 0 {
		newID, err = s.store.CloneBase(r.Context(), srcID, year, name)
	} else {
		newID, err = s.store.CreateEmptyBase(r.Context(), year, name)
	}
	if err != nil {
		s.flashFailure(w, r, "Anlegen fehlgeschlagen (Jahr bereits vorhanden?).", err)
	} else {
		s.audit(r, "create", "base", newID, name)
		s.setFlash(w, r, "success", "Bemessungsgrundlage angelegt. Vorjahreswerte bleiben unverändert.")
	}
	redirect(w, r, "/bases")
}

// handleBaseUpdate renames a basis and updates its "valid from" year.
func (s *Server) handleBaseUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	name := trimmed(r, "name")
	year := formInt(r, "year")
	if name == "" || year < 1900 || year > 3000 {
		s.setFlash(w, r, "error", "Bitte Name und gültiges Jahr angeben.")
		redirect(w, r, "/bases")
		return
	}
	if s.tooLong(w, r, "Name", name, maxNameLen) {
		redirect(w, r, "/bases")
		return
	}
	// Snapshot before overwriting so the audit trail shows old → new (name AND year).
	// GetBase returns a non-nil zero-value pointer alongside a non-ErrNoRows error, so
	// gate the diff on the ERROR, not on before != nil — otherwise a transient read
	// failure would emit a bogus "— → …" diff. On error, fall back to the new name.
	before, beforeErr := s.store.GetBase(r.Context(), id)
	if err := s.store.UpdateBase(r.Context(), id, year, name); errors.Is(err, store.ErrBaseLocked) {
		s.setFlash(w, r, "error", "Diese Bemessungsgrundlage ist gesperrt: Nur der Name kann geändert werden, nicht das Jahr.")
	} else if errors.Is(err, store.ErrNotFound) {
		s.setFlash(w, r, "error", "Diese Bemessungsgrundlage gibt es nicht mehr.")
	} else if err != nil {
		slog.Error("update base failed", "base", id, "err", sanitizeLog(err.Error()))
		s.setFlash(w, r, "error", "Speichern fehlgeschlagen.")
	} else {
		detail := name
		if beforeErr == nil {
			if d := diffFields(
				fieldChange{"Name", before.Name, name},
				fieldChange{"Jahr", strconv.Itoa(before.Year), strconv.Itoa(year)},
			); d != "" {
				detail = d
			}
		}
		s.audit(r, "update", "base", id, detail)
		s.setFlash(w, r, "success", "Bemessungsgrundlage aktualisiert.")
	}
	redirect(w, r, "/bases")
}

// handleBaseDelete removes a basis, but only when no billing year uses it.
func (s *Server) handleBaseDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	inUse, err := s.store.BaseInUse(r.Context(), id)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	if inUse {
		s.setFlash(w, r, "error", "Grundlage wird von mindestens einem Abrechnungsjahr verwendet und kann nicht gelöscht werden.")
		redirect(w, r, "/bases")
		return
	}
	before, _ := s.store.GetBase(r.Context(), id)
	if err := s.store.DeleteBase(r.Context(), id); err != nil {
		s.flashFailure(w, r, "Löschen fehlgeschlagen.", err)
	} else {
		detail := ""
		if before != nil {
			detail = before.Name
		}
		s.audit(r, "delete", "base", id, detail)
		s.setFlash(w, r, "success", "Bemessungsgrundlage gelöscht.")
	}
	redirect(w, r, "/bases")
}

func (s *Server) handleBaseLock(w http.ResponseWriter, r *http.Request) {
	s.setBaseLock(w, r, true)
}

func (s *Server) handleBaseUnlock(w http.ResponseWriter, r *http.Request) {
	s.setBaseLock(w, r, false)
}

// setBaseLock serves both basis lock actions, recording the requested lock state
// in the audit log after a successful store update and returning to the basis list.
func (s *Server) setBaseLock(w http.ResponseWriter, r *http.Request, locked bool) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	name := ""
	if b, err := s.store.GetBase(r.Context(), id); err == nil {
		name = b.Name
	}
	if err := s.store.SetBaseLocked(r.Context(), id, locked); err != nil {
		s.flashFailure(w, r, "Aktion fehlgeschlagen.", err)
	} else if locked {
		s.audit(r, "lock", "base", id, name)
		s.setFlash(w, r, "success", "Bemessungsgrundlage gesperrt.")
	} else {
		s.audit(r, "unlock", "base", id, name)
		s.setFlash(w, r, "success", "Bemessungsgrundlage entsperrt.")
	}
	redirect(w, r, "/bases")
}
