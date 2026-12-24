//go:build integration

package server

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

// longestText is the longest text a field of the page lets a person type. A
// browser counts a line break in a text area as one character and sends two.
func longestText(t *testing.T, page, element, name string) string {
	t.Helper()
	field := regexp.MustCompile(`<` + element + `\b[^>]* name="` + name + `"[^>]*>`).FindString(page)
	limit := regexp.MustCompile(` maxlength="(\d+)"`).FindStringSubmatch(field)
	if limit == nil {
		t.Fatalf("the page has no <%s name=%q> with a maxlength", element, name)
	}
	n, err := strconv.Atoi(limit[1])
	if err != nil {
		t.Fatal(err)
	}
	if element == "textarea" {
		return strings.Repeat("ä", n-6) + strings.Repeat("\r\nä", 3)
	}
	return strings.Repeat("ä", n)
}

// TestLongestFormTextIsAcceptedIntegration sends each free text as long as its
// form allows. The objection forms allowed 1000 characters and the booking note
// 2000, but the server refuses more than 500.
func TestLongestFormTextIsAcceptedIntegration(t *testing.T) {
	e := newItEnv(t)
	nid := e.neighborID
	e.book(nid, fmt.Sprintf("%d-05-04", e.year))
	e.postIssue(nid, url.Values{"year_id": {itoa64(e.yearID64)}})
	invoices, err := e.st.ListActiveInvoices(e.ctx, e.yearID64, nid)
	if err != nil || len(invoices) != 1 {
		t.Fatalf("%d invoices, err=%v", len(invoices), err)
	}
	base := "/s/nachbar/" + e.createPortalLink(nid, "allow_jobs", "allow_contact", "allow_usage")
	public := newPortalClient(t, e)
	page := func(path string) string {
		t.Helper()
		status, body := public.get(path)
		if status != http.StatusOK {
			t.Fatalf("GET %s: status %d", path, status)
		}
		return body
	}
	send := func(path string, form url.Values) {
		t.Helper()
		if status, _, _ := public.post(path, form); status != http.StatusSeeOther {
			t.Errorf("POST %s: status %d, want %d", path, status, http.StatusSeeOther)
		}
	}
	stored := func(what, query string) {
		t.Helper()
		var length int
		if err := e.pool.QueryRowContext(e.ctx, query, nid).Scan(&length); err != nil || length != maxNoteLen {
			t.Errorf("%s: %d characters stored, want %d (err=%v)", what, length, maxNoteLen, err)
		}
	}

	for _, path := range []string{base + "/jahr/" + itoa64(e.yearID64), base + "/rechnung/" + itoa64(invoices[0].ID)} {
		send(path+"/feedback", url.Values{"status": {"disputed"}, "message": {longestText(t, page(path), "textarea", "message")}})
	}
	stored("objection to the statement", `SELECT char_length(message) FROM statement_feedback WHERE neighbor_id=$1`)
	stored("objection to the invoice", `SELECT char_length(message) FROM beleg_feedback WHERE neighbor_id=$1`)

	today := time.Now().Format("2006-01-02")
	send(base+"/kontakt", url.Values{"address": {longestText(t, page(base+"/anfragen"), "textarea", "address")},
		"note": {longestText(t, page(base+"/anfragen"), "input", "note")}})
	send(base+"/meldung", url.Values{"item": {"g:" + itoa64(e.gespannID)}, "date": {today}, "hours": {"2"},
		"note": {longestText(t, page(base+"/meldung"), "textarea", "note")}})
	send(base+"/anfrage", url.Values{"item": {"other"}, "date_from": {today},
		"note": {longestText(t, page(base+"/anfrage"), "textarea", "note")}})
	const request = ` FROM neighbor_portal_requests WHERE neighbor_id=$1 AND kind=`
	stored("new address", `SELECT char_length(new_address)`+request+`'contact'`)
	stored("note on the new address", `SELECT char_length(note)`+request+`'contact'`)
	stored("note on the report", `SELECT char_length(note)`+request+`'usage'`)
	stored("note on the job", `SELECT char_length(note)`+request+`'job'`)

	var job int64
	if err := e.pool.QueryRowContext(e.ctx, `SELECT id`+request+`$2`, nid, store.PortalKindJob).Scan(&job); err != nil {
		t.Fatal(err)
	}
	e.post("/anfragen/"+itoa64(job)+"/rueckfrage", url.Values{"note": {longestText(t, e.get("/anfragen"), "textarea", "note")}})
	stored("question", `SELECT char_length(operator_note)`+request+`'job'`)
	send(base+"/anfragen/"+itoa64(job)+"/antwort", url.Values{"action": {"answer"}, "rev": {public.replyRevision(base)},
		"reply": {longestText(t, page(base+"/anfragen"), "textarea", "reply")}})
	stored("answer", `SELECT char_length(neighbor_reply)`+request+`'job'`)

	// An address typed again as it is stored, with its line breaks, is no change.
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE neighbors SET address=$2 WHERE id=$1`, nid, "Feldweg 1\r\n4710 Testdorf"); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := public.post(base+"/kontakt", url.Values{"address": {"Feldweg 1\r\n4710 Testdorf"}}); status != http.StatusBadRequest {
		t.Errorf("unchanged address: status %d, want %d", status, http.StatusBadRequest)
	}

	booking := e.sharedBooking(fmt.Sprintf("%d-06-01", e.year), 0)
	booking.Set("note", longestText(t, e.get(fmt.Sprintf("/neighbors/%d?view=booking&year=%d", nid, e.yearID64)), "input", "note"))
	e.post("/entries", booking)
	stored("booking note", `SELECT max(char_length(note)) FROM entries WHERE neighbor_id=$1`)
}
