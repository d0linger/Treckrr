package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/calc"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
	"github.com/d0linger/treckrr/internal/web"
)

// equipmentSelection is the catalog identity submitted by a booking adapter.
// A fixed rig replaces its component fields with the stored rig definition.
type equipmentSelection struct {
	GespannID   *int64
	TractorID   *int64
	LoadLevelID *int64
	MachineIDs  []int64
	TaskLabel   string
}

// equipmentResolutionFailure identifies a business-level catalog failure. The
// calling adapter translates it into its established user-facing wording.
type equipmentResolutionFailure uint8

const (
	equipmentResolutionOK equipmentResolutionFailure = iota
	equipmentResolutionIncompletePair
	equipmentResolutionEmpty
	equipmentResolutionGespannMissing
	equipmentResolutionTractorMissing
	equipmentResolutionLoadMissing
	equipmentResolutionMachineMissing
)

// resolvedEquipment contains the catalog records needed to create an immutable
// booking snapshot. It deliberately carries no neighbor, date or transaction
// choice; those remain responsibilities of the calling workflow.
type resolvedEquipment struct {
	GespannID *int64
	TaskLabel string
	Tractor   *models.Tractor
	Load      *models.LoadLevel
	Machines  []models.Machine
}

// resolveEquipment resolves a manual selection or a fixed rig without choosing
// whether it will be persisted as an Entry or a LedgerBooking. Missing catalog
// records are returned as validation failures; operational store errors remain
// errors so offline callers can retry them.
func (s *Server) resolveEquipment(ctx context.Context, selection equipmentSelection) (resolvedEquipment, equipmentResolutionFailure, error) {
	resolved := resolvedEquipment{
		GespannID: selection.GespannID,
		TaskLabel: selection.TaskLabel,
	}
	tractorID := selection.TractorID
	loadLevelID := selection.LoadLevelID
	machineIDs := append([]int64(nil), selection.MachineIDs...)

	if selection.GespannID != nil {
		gespann, err := s.store.GetGespann(ctx, *selection.GespannID)
		if errors.Is(err, store.ErrNotFound) {
			return resolved, equipmentResolutionGespannMissing, nil
		}
		if err != nil {
			return resolved, equipmentResolutionOK, err
		}
		gespannID := gespann.ID
		resolved.GespannID = &gespannID
		tractorID = gespann.TractorID
		loadLevelID = gespann.LoadLevelID
		machineIDs = append(machineIDs[:0], gespann.MachineIDs...)
		if resolved.TaskLabel == "" {
			resolved.TaskLabel = gespann.Name
		}
	}

	if (tractorID == nil) != (loadLevelID == nil) {
		return resolved, equipmentResolutionIncompletePair, nil
	}
	if tractorID == nil && len(machineIDs) == 0 {
		return resolved, equipmentResolutionEmpty, nil
	}
	if tractorID != nil {
		tractor, err := s.store.GetTractor(ctx, *tractorID)
		if errors.Is(err, store.ErrNotFound) {
			return resolved, equipmentResolutionTractorMissing, nil
		}
		if err != nil {
			return resolved, equipmentResolutionOK, err
		}
		load, err := s.store.GetLoadLevel(ctx, *loadLevelID)
		if errors.Is(err, store.ErrNotFound) {
			return resolved, equipmentResolutionLoadMissing, nil
		}
		if err != nil {
			return resolved, equipmentResolutionOK, err
		}
		resolved.Tractor = tractor
		resolved.Load = load
	}

	machines, err := s.store.MachinesByIDs(ctx, machineIDs)
	if err != nil {
		return resolved, equipmentResolutionOK, err
	}
	if len(machines) != len(machineIDs) {
		return resolved, equipmentResolutionMachineMissing, nil
	}
	resolved.Machines = machines
	return resolved, equipmentResolutionOK, nil
}

// lostEquipment is what a stored booking was made with and the catalog no longer
// has. The reopened form has only the rest selected.
type lostEquipment struct {
	Rig, Machines bool
	Label         string
	Rate          decimal.Decimal // per hour, as booked
	GespannID     *int64          // the rig of the booking, if it still names one
	Booked        []int64         // the machines the booking still refers to
}

// message refuses an edit that would silently drop the share of the deleted
// equipment. An agreed rate has neither tractor nor machines and drops nothing.
// The rig of the booking may consist of something else today, at another price:
// nobody has chosen that for this booking.
func (l lostEquipment) message(gespannID, tractorID *int64, machineIDs []int64) string {
	sameRig := gespannID != nil && l.GespannID != nil && *gespannID == *l.GespannID
	chosen := !sameRig && slices.ContainsFunc(machineIDs, func(id int64) bool { return !slices.Contains(l.Booked, id) })
	switch {
	case l.Rig && (sameRig || tractorID == nil && len(machineIDs) > 0):
		return fmt.Sprintf("Der Traktor oder die Belastungsstufe dieser Buchung wurde gelöscht. Ohne neue Auswahl stimmt der Preis nicht mehr — bitte Traktor und Belastungsstufe neu wählen oder den bisherigen Satz (%s/h) unter „Anderes Gefährt / Freitext“ eintragen.", web.Money(l.Rate))
	case l.Machines && !chosen && (tractorID != nil || len(machineIDs) > 0):
		return fmt.Sprintf("Eine Maschine dieser Buchung (%s) wurde gelöscht. Ohne neue Auswahl fiele ihr Anteil weg — bitte die Maschinen neu wählen oder den bisherigen Satz (%s/h) unter „Anderes Gefährt / Freitext“ eintragen.", l.Label, web.Money(l.Rate))
	}
	return ""
}

// lostEntryEquipment: deleting a tractor and its load level clears the booking's
// references but keeps the labels. A machine with bookings cannot be deleted, but
// a series books the labels of a deleted one without any reference. Without a
// tractor, too, such a booking opens with its rate as an agreed one.
func (s *Server) lostEntryEquipment(ctx context.Context, e *models.Entry) (lostEquipment, error) {
	booked, err := s.store.EntryMachineIDs(ctx, e.ID)
	return lostEquipment{
		Rig:      (e.TractorID == nil && e.TractorLabel != "") || (e.LoadLevelID == nil && e.LoadLabel != ""),
		Machines: e.TractorID != nil && e.MachineLabels != "" && len(booked) == 0,
		Label:    e.MachineLabels, Rate: e.HourlyRate, GespannID: e.GespannID, Booked: booked,
	}, err
}

// lostPostingEquipment: an account posting keeps the IDs of deleted equipment.
func (s *Server) lostPostingEquipment(ctx context.Context, b *models.LedgerBooking) (lostEquipment, error) {
	lost := lostEquipment{Label: b.PartnerLabel, Rate: b.UnitPrice, GespannID: b.GespannID, Booked: b.MachineIDs}
	if b.TractorID != nil && b.LoadLevelID != nil {
		_, tractorErr := s.store.GetTractor(ctx, *b.TractorID)
		_, loadErr := s.store.GetLoadLevel(ctx, *b.LoadLevelID)
		for _, err := range []error{tractorErr, loadErr} {
			if errors.Is(err, store.ErrNotFound) {
				lost.Rig = true
			} else if err != nil {
				return lost, err
			}
		}
	}
	machines, err := s.store.MachinesByIDs(ctx, b.MachineIDs)
	lost.Machines = len(machines) < len(b.MachineIDs)
	return lost, err
}

// entrySnapshot converts resolved catalog records into the immutable labels,
// identities and rate stored on a booking. The returned machine IDs follow the
// store's canonical order and are independent of the submitted slice.
func (r resolvedEquipment) entrySnapshot() (models.Entry, []int64) {
	names := make([]string, 0, len(r.Machines))
	ids := make([]int64, 0, len(r.Machines))
	for _, machine := range r.Machines {
		names = append(names, machine.Name)
		ids = append(ids, machine.ID)
	}
	entry := models.Entry{
		TaskLabel:     r.TaskLabel,
		GespannID:     r.GespannID,
		MachineLabels: strings.Join(names, ", "),
		HourlyRate:    calc.NewRateBreakdown(r.Tractor, r.Load, r.Machines).HourlyRate,
	}
	if r.Tractor != nil && r.Load != nil {
		entry.TractorID = &r.Tractor.ID
		entry.LoadLevelID = &r.Load.ID
		entry.TractorLabel = r.Tractor.Label()
		entry.LoadLabel = r.Load.Name
	}
	return entry, ids
}
