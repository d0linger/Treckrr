package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

const msgLinkedInvoiceLocked = "Eine der betroffenen Buchungen ist in einer Rechnung festgeschrieben. Nichts geändert — für Korrekturen bitte die zugehörige Rechnung stornieren."

const msgLinkedChanged = "Die verknüpften Buchungen haben sich inzwischen geändert. Nichts geändert — bitte prüfen und erneut bestätigen."

// entryLink names one linked booking on a booking card.
type entryLink struct {
	ID    int64
	Label string
}

// entryLinks are the connections of one booking card. Main names the machine
// booking a helper belongs to and Helpers lists the people of a machine booking.
// Void and Delete name the bookings that the confirm dialog's checkbox includes,
// empty when there are none; VoidIDs and DeleteIDs send exactly those back.
type entryLinks struct {
	Main               string
	Helpers            []entryLink
	Void, Delete       string
	VoidIDs, DeleteIDs string
}

// entryGroupLinks connects bookings with the people booked alongside them. Every
// label carries task and hours, so with several groups on one day the operator
// sees WHICH booking is meant. Computed from the rows already loaded: companions
// always live in the same neighbor+year.
func entryGroupLinks(entries []models.Entry) map[int64]entryLinks {
	groups := map[int64][]models.Entry{}
	for _, e := range entries {
		root := entryGroupRoot(e)
		groups[root] = append(groups[root], e)
	}
	links := map[int64]entryLinks{}
	for root, members := range groups {
		if len(members) < 2 {
			continue
		}
		main := ""
		var helpers []entryLink
		for _, e := range members {
			if e.ID == root {
				main = linkedEntryLabel(e)
			} else {
				helpers = append(helpers, entryLink{ID: e.ID, Label: linkedEntryLabel(e)})
			}
		}
		for _, e := range members {
			others := make([]models.Entry, 0, len(members)-1)
			for _, other := range members {
				if other.ID != e.ID {
					others = append(others, other)
				}
			}
			follow := store.VoidCascade(e, members, !e.Voided)
			link := entryLinks{
				Void: linkedEntriesLabel(follow), VoidIDs: joinEntryIDs(follow),
				Delete: linkedEntriesLabel(others), DeleteIDs: joinEntryIDs(others),
			}
			if e.ID == root {
				link.Helpers = helpers
			} else {
				link.Main = main
			}
			links[e.ID] = link
		}
	}
	return links
}

// entryGroupRoot is the ID of the machine booking a booking belongs to.
func entryGroupRoot(e models.Entry) int64 {
	if e.LinkedEntryID != nil {
		return *e.LinkedEntryID
	}
	return e.ID
}

func linkedEntryLabel(e models.Entry) string {
	// German decimal comma, matching every other number on the page.
	de := func(d decimal.Decimal) string { return strings.ReplaceAll(d.String(), ".", ",") }
	amount := de(e.Quantity) + " " + e.Unit
	switch e.Unit {
	case "", "h":
		amount = de(e.Hours) + " h"
	case models.UnitMannstunde:
		amount = de(e.Quantity) + " h"
	}
	label := orDefault(e.TaskLabel, "Sonstige") + " · " + amount
	if e.Voided {
		label += " (storniert)"
	}
	return label
}

// linkedEntriesLabel names bookings for a confirm checkbox. An invoiced member
// would refuse the whole change, so such a group is not offered at all.
func linkedEntriesLabel(entries []models.Entry) string {
	if len(entries) == 0 {
		return ""
	}
	labels := make([]string, len(entries))
	for i, e := range entries {
		if e.InvoiceLocked {
			return ""
		}
		labels[i] = linkedEntryLabel(e)
	}
	noun := "Verknüpfte Buchung"
	if len(labels) > 1 {
		noun = "Verknüpfte Buchungen"
	}
	return noun + " (" + strings.Join(labels, ", ") + ")"
}

func joinEntryIDs(entries []models.Entry) string {
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = strconv.FormatInt(e.ID, 10)
	}
	return strings.Join(ids, ",")
}

// confirmedLinks reads the linked bookings the confirm dialog named. Unreadable
// parts become 0, which matches no booking and so refuses the change.
func confirmedLinks(r *http.Request) []int64 {
	var ids []int64
	for part := range strings.SplitSeq(trimmed(r, "linked"), ",") {
		id, _ := strconv.ParseInt(part, 10, 64)
		ids = append(ids, id)
	}
	return ids
}

// linkedMessage picks the flash text for a booking changed with n linked ones.
func linkedMessage(n int, alone, one, several string) string {
	switch n {
	case 0:
		return alone
	case 1:
		return one
	default:
		return fmt.Sprintf(several, n)
	}
}
