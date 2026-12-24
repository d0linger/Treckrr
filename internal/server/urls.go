package server

import (
	"net/http"
	"strconv"
	"strings"
)

// trimmed returns the trimmed value of a form field, with a line break as one
// character: the browser counts it as one for maxlength, but sends two (CR LF).
func trimmed(r *http.Request, name string) string {
	return strings.TrimSpace(singleBreaks(r.FormValue(name)))
}

// singleBreaks makes texts comparable: those from earlier versions have CR LF.
func singleBreaks(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

func itoa(n int) string { return strconv.Itoa(n) }

// plural renders "<n> <singular|plural>" choosing the form by count.
func plural(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return strconv.Itoa(n) + " " + plural
}

// baseQuery renders "?base=<id>" or "" when id is zero.
func baseQuery(baseID int64) string {
	if baseID == 0 {
		return ""
	}
	return "?base=" + strconv.FormatInt(baseID, 10)
}

// yearQuery renders "?year=<id>" or "" when id is zero.
func yearQuery(yearID int64) string {
	if yearID == 0 {
		return ""
	}
	return "?year=" + strconv.FormatInt(yearID, 10)
}

func dashboardURL(yearID int64) string { return "/" + yearQuery(yearID) }

func neighborURL(id, yearID int64) string {
	return "/neighbors/" + strconv.FormatInt(id, 10) + yearQuery(yearID)
}

// neighborSectionURL opens one focused area of a neighbor's yearly account.
func neighborSectionURL(id, yearID int64, section string) string {
	separator := "?"
	if yearID != 0 {
		separator = "&"
	}
	return neighborURL(id, yearID) + separator + "view=" + section
}

// neighborBookingURL opens the single-booking capture view.
func neighborBookingURL(id, yearID int64) string {
	return neighborSectionURL(id, yearID, "booking")
}

// neighborBookingsURL opens the combined booking and ledger history.
func neighborBookingsURL(id, yearID int64) string {
	return neighborSectionURL(id, yearID, "bookings")
}

// neighborPaymentsURL opens payment history and settlement actions.
func neighborPaymentsURL(id, yearID int64) string {
	return neighborSectionURL(id, yearID, "payments")
}

// newBookingURL is the capture view of the account that a booking form names,
// and of the portal request it answers. Apart from the request, the work would
// be booked and the request would stay open.
func newBookingURL(r *http.Request) string {
	back := neighborBookingURL(formInt64(r, "neighbor_id"), formInt64(r, "year_id"))
	if id := formInt64(r, "portal_request"); id > 0 {
		back += "&anfrage=" + itoa64(id)
	}
	return back
}

// entryEditURL and ledgerEditURL open a stored booking or account posting.
func entryEditURL(id int64) string  { return "/entries/" + itoa64(id) + "/edit" }
func ledgerEditURL(id int64) string { return "/ledger/" + itoa64(id) + "/edit" }

func pricesURL(baseID int64) string   { return "/prices" + baseQuery(baseID) }
func gespanneURL(baseID int64) string { return "/gespanne" + baseQuery(baseID) }
