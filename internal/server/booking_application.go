package server

import (
	"context"
	"fmt"
	"slices"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// bookingCreateResult reports which parts of a booking were newly stored.
type bookingCreateResult struct {
	MainID    int64
	HelperIDs []int64
}

// hasCreatedRows reports whether the command stored a main or helper row. A
// zero helper ID stands for a row that an earlier attempt already stored.
func (r bookingCreateResult) hasCreatedRows() bool {
	return r.MainID != 0 || slices.ContainsFunc(r.HelperIDs, func(id int64) bool { return id != 0 })
}

// createBookingDraft is the application-layer create boundary for the shared
// booking workflow. It selects the existing atomic store adapter without
// merging the intentionally separate own-work and counterclaim models.
func (s *Server) createBookingDraft(ctx context.Context, draft bookingDraft) (bookingCreateResult, error) {
	command := store.BookingCommand{Ledger: draft.LedgerInput, PortalRequestID: draft.PortalRequestID}
	if draft.Entry != nil {
		command.Entry = draft.Entry
		command.MachineIDs = draft.MachineIDs
		command.Helpers = bookingHelpers(draft.Entry, draft.BookedPeople)
		// The group path (several helpers, portal requests) writes its own row.
		if draft.LedgerInput == nil && draft.PortalRequestID == 0 && len(command.Helpers) <= 1 {
			var helper *models.Entry
			if len(command.Helpers) == 1 {
				helper = command.Helpers[0]
			}
			command.Audit = entryCreateAudit(s.neighborLabel(ctx, draft.Entry.NeighborID), draft.Entry, helper)
		}
	}
	result, err := s.store.CreateBooking(ctx, command)
	return bookingCreateResult{MainID: result.MainID, HelperIDs: result.HelperIDs}, err
}

// entryCreateAudit describes a new booking and its optional helper for the
// § 132 BAO trail, which the store writes in the creating transaction: a crash
// after commit can no longer leave a stored booking without it, because the
// retry deduplicates and would never audit.
func entryCreateAudit(neighbor string, entry, helper *models.Entry) *store.EntryAudit {
	audit := &store.EntryAudit{}
	if entry.Unit != "" && entry.Unit != "h" {
		audit.Detail = fmt.Sprintf("%s · %s, %s %s × %s = %s €",
			neighbor, entry.TaskLabel,
			entry.Quantity.String(), entry.Unit, entry.UnitPrice.StringFixed(2), entry.Cost.StringFixed(2))
	} else {
		audit.Detail = fmt.Sprintf("%s · %s, %s h × %s = %s €",
			neighbor, entry.TaskLabel,
			entry.Hours.StringFixed(2), entry.HourlyRate.StringFixed(2), entry.Cost.StringFixed(2))
	}
	if helper != nil {
		audit.CompanionDetail = fmt.Sprintf("%s · Mannstunden (verknüpft), %s h × %s = %s €",
			neighbor, helper.Quantity.String(), helper.UnitPrice.StringFixed(2), helper.Cost.StringFixed(2))
	}
	return audit
}

// bookingHelpers separates a labor booking's primary person from its companions.
func bookingHelpers(entry *models.Entry, people []models.BookingPerson) []*models.Entry {
	if entry.Unit == models.UnitMannstunde && len(people) > 0 {
		people = people[1:]
	}
	helpers := make([]*models.Entry, 0, len(people))
	for _, person := range people {
		helpers = append(helpers, bookingEntryPerson(person, entry))
	}
	return helpers
}
