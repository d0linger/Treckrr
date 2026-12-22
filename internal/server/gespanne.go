package server

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/calc"
	"github.com/d0linger/treckrr/internal/models"
)

// --- audit label resolvers (human names for audit detail) ----------------

func (s *Server) tractorLabel(r *http.Request, id *int64) string {
	if id == nil {
		return "—"
	}
	if t, err := s.store.GetTractor(r.Context(), *id); err == nil {
		return t.Label()
	}
	return "#" + strconv.FormatInt(*id, 10)
}

func (s *Server) loadName(r *http.Request, id *int64) string {
	if id == nil {
		return "—"
	}
	if l, err := s.store.GetLoadLevel(r.Context(), *id); err == nil {
		return l.Name
	}
	return "#" + strconv.FormatInt(*id, 10)
}

func (s *Server) machineNames(r *http.Request, ids []int64) string {
	if len(ids) == 0 {
		return "—"
	}
	ms, err := s.store.MachinesByIDs(r.Context(), ids)
	if err != nil || len(ms) == 0 {
		return "—"
	}
	names := make([]string, 0, len(ms))
	for _, m := range ms {
		names = append(names, m.Name)
	}
	return strings.Join(names, ", ")
}

// partRate is one line of a gespann's cost breakdown.
type partRate struct {
	Label string
	Rate  decimal.Decimal
}

// gespannView pairs a gespann with its resolved parts and hourly rate.
type gespannView struct {
	Gespann   models.Gespann
	Tractor   *models.Tractor
	Load      *models.LoadLevel
	Machines  []models.Machine
	Rate      decimal.Decimal
	Breakdown []partRate // tractor + each machine, for the full cost breakdown
}

func (s *Server) handleGespanne(w http.ResponseWriter, r *http.Request) {
	base, ok := s.resolveBase(w, r)
	if !ok {
		return
	}
	catalog, err := s.loadPriceCatalog(r.Context(), base.ID, false)
	if err != nil {
		s.serverError(w, "gespanne: catalog", err)
		return
	}
	gespanne, tractors, loads, machines := catalog.Gespanne, catalog.Tractors, catalog.Loads, catalog.Machines

	tractorByID := map[int64]models.Tractor{}
	for _, t := range tractors {
		tractorByID[t.ID] = t
	}
	loadByID := map[int64]models.LoadLevel{}
	for _, l := range loads {
		loadByID[l.ID] = l
	}
	machineByID := map[int64]models.Machine{}
	for _, m := range machines {
		machineByID[m.ID] = m
	}

	var views []gespannView
	for _, g := range gespanne {
		v := gespannView{Gespann: g}
		if g.TractorID != nil {
			if t, ok := tractorByID[*g.TractorID]; ok {
				v.Tractor = &t
			}
		}
		if g.LoadLevelID != nil {
			if l, ok := loadByID[*g.LoadLevelID]; ok {
				v.Load = &l
			}
		}
		for _, mid := range g.MachineIDs {
			if m, ok := machineByID[mid]; ok {
				v.Machines = append(v.Machines, m)
			}
		}
		// Priced even without a tractor: a machines-only rig is the "customer brings
		// the tractor" case, and leaving it at 0,00 €/h made it look broken while
		// still being selectable in the booking form.
		//
		// A HALF-SET pair is different and must stay unpriced. TractorRate needs both
		// halves, so pricing it would quietly drop the tractor and advertise the
		// machine sum — observed at 41,00 €/h on a rig the booking path refuses with
		// "Traktor und Belastungsstufe gehören zusammen". The save path no longer
		// creates these, but rigs stored before that validation still can be. The
		// same applies when a referenced tractor or load level has since been
		// deleted: the rig is incomplete, not machines-only.
		halfPair := (g.TractorID == nil) != (g.LoadLevelID == nil)
		missing := (g.TractorID != nil && v.Tractor == nil) || (g.LoadLevelID != nil && v.Load == nil)
		if !halfPair && !missing {
			v.Rate = calc.GespannRate(v.Tractor, v.Load, v.Machines)
			if v.Tractor != nil && v.Load != nil {
				v.Breakdown = append(v.Breakdown, partRate{
					Label: v.Tractor.Label() + " · " + v.Load.Name,
					Rate:  calc.TractorRate(*v.Tractor, *v.Load),
				})
			}
			for _, m := range v.Machines {
				v.Breakdown = append(v.Breakdown, partRate{Label: m.Name, Rate: calc.MachineRate(m)})
			}
		}
		views = append(views, v)
	}

	data := s.newPage(w, r, "Gespanne", "gespanne")
	data["Base"] = base
	data["Views"] = views
	data["Tractors"] = tractors
	data["Loads"] = loads
	data["Machines"] = machines
	data["Locked"] = base.Locked
	s.render(w, r, "gespanne", data)
}

func (s *Server) handleGespannSave(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.badRequest(w, "Die Anfrage konnte nicht verarbeitet werden — bitte die Seite neu laden und erneut versuchen.")
		return
	}
	baseID := s.baseIDFromForm(r)
	if s.lockedRedirect(w, r, baseID, gespanneURL(baseID)) {
		return
	}
	id := formInt64(r, "id")
	name := trimmed(r, "name")
	tractorID := formInt64Ptr(r, "tractor_id")
	loadID := formInt64Ptr(r, "load_level_id")
	machineIDs, ok := formMachineIDs(r)
	if !ok {
		s.setFlash(w, r, "error", "Zu viele Maschinen auf einmal.")
		redirect(w, r, gespanneURL(baseID))
		return
	}
	sortOrder := formInt(r, "sort_order")
	if name == "" {
		s.setFlash(w, r, "error", "Name darf nicht leer sein.")
		redirect(w, r, gespanneURL(baseID))
		return
	}
	if s.tooLong(w, r, "Name", name, maxNameLen) {
		redirect(w, r, gespanneURL(baseID))
		return
	}
	// Tractor and load level price each other (PS × €/PS), so one without the
	// other has no rate at all — accepting it would silently bill the machines
	// only. A rig with neither is fine as long as it carries a machine.
	if (tractorID == nil) != (loadID == nil) {
		s.setFlash(w, r, "error", "Traktor und Belastungsstufe gehören zusammen — bitte beides wählen oder beides leer lassen.")
		redirect(w, r, gespanneURL(baseID))
		return
	}
	if tractorID == nil && len(machineIDs) == 0 {
		s.setFlash(w, r, "error", "Ein Gespann braucht einen Traktor mit Belastungsstufe oder mindestens eine Maschine.")
		redirect(w, r, gespanneURL(baseID))
		return
	}
	var err error
	if id == 0 {
		var newID int64
		newID, err = s.store.CreateGespann(r.Context(), baseID, name, tractorID, loadID, machineIDs, sortOrder)
		if err == nil {
			s.audit(r, "create", "gespann", newID, name)
		}
	} else {
		before, _ := s.store.GetGespann(r.Context(), id)
		err = s.store.UpdateGespann(r.Context(), baseID, id, name, tractorID, loadID, machineIDs, sortOrder)
		if err == nil {
			detail := name
			if before != nil {
				if d := diffFields(
					fieldChange{"Name", before.Name, name},
					fieldChange{"Traktor", s.tractorLabel(r, before.TractorID), s.tractorLabel(r, tractorID)},
					fieldChange{"Last", s.loadName(r, before.LoadLevelID), s.loadName(r, loadID)},
					fieldChange{"Maschinen", s.machineNames(r, before.MachineIDs), s.machineNames(r, machineIDs)},
				); d != "" {
					// Prefix the Gespann name so the entry says WHICH gespann changed,
					// even when the name itself wasn't one of the changed fields.
					detail = name + " · " + d
				}
			}
			s.audit(r, "update", "gespann", id, detail)
		}
	}
	s.flashSaved(w, r, err)
	redirect(w, r, gespanneURL(baseID))
}

// handleGespannDelete removes a saved equipment combination after checking the
// selected basis lock, then audits success and returns to that basis's combinations.
func (s *Server) handleGespannDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		s.notFound(w, r)
		return
	}
	baseID := s.baseIDFromForm(r)
	if s.lockedRedirect(w, r, baseID, gespanneURL(baseID)) {
		return
	}
	before, _ := s.store.GetGespann(r.Context(), id)
	err = s.store.DeleteGespann(r.Context(), baseID, id)
	if err == nil {
		detail := ""
		if before != nil {
			detail = before.Name
		}
		s.audit(r, "delete", "gespann", id, detail)
	}
	s.flashDeleted(w, r, err)
	redirect(w, r, gespanneURL(baseID))
}
