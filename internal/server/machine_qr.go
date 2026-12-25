package server

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
	"github.com/d0linger/treckrr/internal/web"
)

// QR labels on machines, tractors and rigs open a read-only scan page. Choosing
// a neighbor opens the existing booking form as a prefilled draft; no scan
// route ever writes.

// scanTarget is one scannable piece of equipment.
type scanTarget struct {
	Kind      string // machine, tractor, gespann
	KindLabel string // Maschine, Traktor, Gespann
	ID        int64
	BaseID    int64
	Name      string
	Detail    string
	Active    bool
}

// BookPath is the scan landing URL encoded in the QR code.
func (t scanTarget) BookPath() string {
	switch t.Kind {
	case "tractor":
		return "/tractors/" + itoa64(t.ID) + "/book"
	case "gespann":
		return "/gespanne/" + itoa64(t.ID) + "/book"
	}
	return "/machines/" + itoa64(t.ID) + "/book"
}

// QRPath is the label image URL.
func (t scanTarget) QRPath() string {
	switch t.Kind {
	case "tractor":
		return "/prices/tractors/" + itoa64(t.ID) + "/qr.png"
	case "gespann":
		return "/gespanne/" + itoa64(t.ID) + "/qr.png"
	}
	return "/prices/machines/" + itoa64(t.ID) + "/qr.png"
}

// BackURL leads back to where the item is maintained.
func (t scanTarget) BackURL() string {
	if t.Kind == "gespann" {
		return "/gespanne?base=" + itoa64(t.BaseID)
	}
	return "/prices?base=" + itoa64(t.BaseID) + "#" + t.Kind + "-" + itoa64(t.ID)
}

func machineTarget(m models.Machine) scanTarget {
	detail := web.Num(m.WorkingWidth) + " m · " + web.Money(m.HourlyRate()) + "/h"
	if m.Category != "" {
		detail = m.Category + " · " + detail
	}
	return scanTarget{Kind: "machine", KindLabel: "Maschine", ID: m.ID, BaseID: m.BaseID, Name: m.Name, Detail: detail, Active: m.Active}
}

func tractorTarget(t models.Tractor) scanTarget {
	return scanTarget{Kind: "tractor", KindLabel: "Traktor", ID: t.ID, BaseID: t.BaseID, Name: t.Label(),
		Detail: web.Num(t.PS) + " PS", Active: t.Active}
}

// loadScanTarget resolves the kind and path id; ok=false means a 404 or 500
// was written.
func (s *Server) loadScanTarget(w http.ResponseWriter, r *http.Request, kind string) (scanTarget, bool) {
	id, err := pathID(r)
	if err != nil || id <= 0 {
		s.notFound(w, r)
		return scanTarget{}, false
	}
	return s.scanTargetByID(w, r, kind, id)
}

// scanTargetByID loads one item; ok=false means a 404 or 500 was written.
func (s *Server) scanTargetByID(w http.ResponseWriter, r *http.Request, kind string, id int64) (scanTarget, bool) {
	switch kind {
	case "machine":
		machines, err := s.store.MachinesByIDs(r.Context(), []int64{id})
		if err != nil {
			s.serverError(w, "scan: load machine", err)
			return scanTarget{}, false
		}
		if len(machines) != 1 {
			s.notFound(w, r)
			return scanTarget{}, false
		}
		return machineTarget(machines[0]), true
	case "tractor":
		tractor, err := s.store.GetTractor(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
			return scanTarget{}, false
		}
		if err != nil {
			s.serverError(w, "scan: load tractor", err)
			return scanTarget{}, false
		}
		return tractorTarget(*tractor), true
	default:
		g, err := s.store.GetGespann(r.Context(), id)
		if errors.Is(err, store.ErrNotFound) {
			s.notFound(w, r)
			return scanTarget{}, false
		}
		if err != nil {
			s.serverError(w, "scan: load rig", err)
			return scanTarget{}, false
		}
		target, err := s.gespannTarget(r, *g)
		if err != nil {
			s.serverError(w, "scan: rig parts", err)
			return scanTarget{}, false
		}
		return target, true
	}
}

// gespannTarget names the rig's parts; a missing part only shortens the detail.
func (s *Server) gespannTarget(r *http.Request, g models.Gespann) (scanTarget, error) {
	var parts []string
	if g.TractorID != nil {
		if t, err := s.store.GetTractor(r.Context(), *g.TractorID); err == nil {
			parts = append(parts, t.Label())
		} else if !errors.Is(err, store.ErrNotFound) {
			return scanTarget{}, err
		}
	}
	if len(g.MachineIDs) > 0 {
		if machines, err := s.store.MachinesByIDs(r.Context(), g.MachineIDs); err == nil {
			for _, m := range machines {
				parts = append(parts, m.Name)
			}
		} else {
			return scanTarget{}, err
		}
	}
	return scanTarget{Kind: "gespann", KindLabel: "Gespann", ID: g.ID, BaseID: g.BaseID, Name: g.Name,
		Detail: strings.Join(parts, " + "), Active: true}, nil
}

// scanYear picks the year that a scan opens: the one asked for, else the current
// calendar year, for which the work is being done, else the newest.
func scanYear(years []models.BillingYear, askedID int64, today time.Time) *models.BillingYear {
	var current *models.BillingYear
	for i := range years {
		if years[i].ID == askedID {
			return &years[i]
		}
		if years[i].Year == today.Year() {
			current = &years[i]
		}
	}
	if current == nil && len(years) > 0 {
		return &years[0]
	}
	return current
}

// Why a scan cannot open the current calendar year.
const (
	scanYearMissing   = "missing"    // no billing year for it
	scanYearCompleted = "completed"  // closed
	scanYearLacksItem = "lacks-item" // its price basis does not have the item
)

// scanYears returns the open years whose price basis has the item. If the current
// calendar year is not one of them, the scan opens another year, and why tells
// the reason.
func scanYears(years []models.BillingYear, items map[int64]int64, today time.Time) (eligible []models.BillingYear, why string) {
	why = scanYearMissing
	for _, year := range years {
		reason := ""
		switch {
		case year.Completed():
			reason = scanYearCompleted
		case items[year.BaseID] == 0:
			reason = scanYearLacksItem
		default:
			eligible = append(eligible, year)
		}
		if year.Year == today.Year() {
			why = reason
		}
	}
	return eligible, why
}

// renderScan shows the scan landing: the open years whose price basis has the
// item and their active neighbors, each linking to a prefilled booking draft. The
// label names the item of one basis; in a year on another basis its counterpart
// there is booked, at that basis' prices.
func (s *Server) renderScan(w http.ResponseWriter, r *http.Request, scanned scanTarget) {
	years, err := s.store.ListBillingYears(r.Context())
	if err != nil {
		s.serverError(w, "scan: years", err)
		return
	}
	items, err := s.store.Counterparts(r.Context(), scanned.Kind, scanned.ID)
	if err != nil {
		s.serverError(w, "scan: counterparts", err)
		return
	}
	today := time.Now()
	eligible, notThisYear := scanYears(years, items, today)
	askedID, _ := strconv.ParseInt(r.URL.Query().Get("year"), 10, 64)
	selected := scanYear(eligible, askedID, today)
	target := scanned
	if selected != nil && items[selected.BaseID] != scanned.ID {
		var ok bool
		if target, ok = s.scanTargetByID(w, r, scanned.Kind, items[selected.BaseID]); !ok {
			return
		}
	}
	var neighbors []models.Neighbor
	if selected != nil && target.Active {
		neighbors, err = s.store.ListYearNeighbors(r.Context(), selected.ID)
		if err != nil {
			s.serverError(w, "scan: neighbors", err)
			return
		}
		active := neighbors[:0]
		for _, neighbor := range neighbors {
			if !neighbor.Archived {
				active = append(active, neighbor)
			}
		}
		neighbors = active
	}
	data := s.newPage(w, r, target.KindLabel+" buchen", "prices")
	data["Scan"] = target
	data["ScanPath"] = scanned.BookPath()
	data["OtherBase"] = target.BaseID != scanned.BaseID
	data["OpenYears"] = slices.ContainsFunc(years, func(y models.BillingYear) bool { return !y.Completed() })
	data["MachineYears"] = eligible
	data["ThisYear"], data["NotThisYear"] = today.Year(), notThisYear
	data["SelectedYear"] = selected
	data["Neighbors"] = neighbors
	s.render(w, r, "machine_book", data)
}

func (s *Server) handleMachineBook(w http.ResponseWriter, r *http.Request) {
	if target, ok := s.loadScanTarget(w, r, "machine"); ok {
		s.renderScan(w, r, target)
	}
}

func (s *Server) handleTractorBook(w http.ResponseWriter, r *http.Request) {
	if target, ok := s.loadScanTarget(w, r, "tractor"); ok {
		s.renderScan(w, r, target)
	}
}

func (s *Server) handleGespannBook(w http.ResponseWriter, r *http.Request) {
	if target, ok := s.loadScanTarget(w, r, "gespann"); ok {
		s.renderScan(w, r, target)
	}
}

// writeScanQR renders the authenticated deep link of one item as a PNG.
func (s *Server) writeScanQR(w http.ResponseWriter, r *http.Request, kind string) {
	target, ok := s.loadScanTarget(w, r, kind)
	if !ok {
		return
	}
	png, err := qrPNG(s.absoluteURL(r, target.BookPath()))
	if err != nil {
		s.serverError(w, "scan qr", err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(png)
}

func (s *Server) handleMachineQR(w http.ResponseWriter, r *http.Request) {
	s.writeScanQR(w, r, "machine")
}

func (s *Server) handleTractorQR(w http.ResponseWriter, r *http.Request) {
	s.writeScanQR(w, r, "tractor")
}

func (s *Server) handleGespannQR(w http.ResponseWriter, r *http.Request) {
	s.writeScanQR(w, r, "gespann")
}

// handleMachineLabels renders a printable sheet of every rig, active tractor
// and active machine of a price basis. Existing inactive labels still resolve
// to a warning.
func (s *Server) handleMachineLabels(w http.ResponseWriter, r *http.Request) {
	base, ok := s.resolveBase(w, r)
	if !ok {
		return
	}
	machines, err := s.store.ListActiveMachines(r.Context(), base.ID)
	if err != nil {
		s.serverError(w, "labels: machines", err)
		return
	}
	tractors, err := s.store.ListActiveTractors(r.Context(), base.ID)
	if err != nil {
		s.serverError(w, "labels: tractors", err)
		return
	}
	gespanne, err := s.store.ListGespanne(r.Context(), base.ID)
	if err != nil {
		s.serverError(w, "labels: rigs", err)
		return
	}
	targets := make([]scanTarget, 0, len(machines)+len(tractors)+len(gespanne))
	for _, g := range gespanne {
		target, err := s.gespannTarget(r, g)
		if err != nil {
			s.serverError(w, "labels: rig parts", err)
			return
		}
		targets = append(targets, target)
	}
	for _, t := range tractors {
		targets = append(targets, tractorTarget(t))
	}
	for _, m := range machines {
		targets = append(targets, machineTarget(m))
	}
	data := s.newPage(w, r, "QR-Etiketten", "prices")
	data["Base"] = base
	data["Targets"] = targets
	s.render(w, r, "machine_labels", data)
}
