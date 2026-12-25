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

	"github.com/shopspring/decimal"
	"golang.org/x/net/html"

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

// saveLongest fills every form of the page that posts to the action, each text as
// long as the page allows, and saves it. set replaces the values of single fields.
func (e *itEnv) saveLongest(page, action string, set url.Values) {
	e.t.Helper()
	doc, err := html.Parse(strings.NewReader(e.get(page)))
	if err != nil {
		e.t.Fatal(err)
	}
	attr := func(n *html.Node, key string) (value string, ok bool) {
		for _, a := range n.Attr {
			if a.Key == key {
				return a.Val, true
			}
		}
		return "", false
	}
	call := time.Now().UnixMilli() % 1e6
	var forms []url.Values
	for target := range doc.Descendants() {
		if to, _ := attr(target, "action"); target.Data != "form" || to != action {
			continue
		}
		form := url.Values{}
		for n := range target.Descendants() {
			name, _ := attr(n, "name")
			value, _ := attr(n, "value")
			kind, _ := attr(n, "type")
			_, checked := attr(n, "checked")
			limit, _ := attr(n, "maxlength")
			longest, _ := strconv.Atoi(limit)
			switch {
			case name == "" || kind == "file" || (kind == "checkbox" || kind == "radio") && !checked:
			case set.Has(name):
				form[name] = set[name]
			case longest > 10: // a shorter one is a code
				// The number keeps names apart, and the browser sends two characters
				// for the one that it counts for a line break.
				value = fmt.Sprintf("%06d%02d", call, len(forms))
				value += strings.Repeat("ä", longest-len(value))
				if n.Data == "textarea" {
					value = value[:len(value)-len("ää")] + "\r\nä"
				}
				form.Set(name, value)
			case n.Data == "input":
				form.Set(name, value)
			case n.Data == "select":
				for o := range n.Descendants() {
					if _, selected := attr(o, "selected"); o.Data == "option" && (selected || !form.Has(name)) {
						value, _ = attr(o, "value")
						form.Set(name, value)
					}
				}
			}
		}
		forms = append(forms, form)
	}
	if len(forms) == 0 {
		e.t.Fatalf("%s has no form for %s", page, action)
	}
	message := regexp.MustCompile(`(?s)class="toast toast--(\w+)".*?toast__msg">(.*?)</span>`)
	for _, form := range forms {
		if m := message.FindStringSubmatch(e.post(action, form)); m == nil || m[1] != "success" {
			e.t.Errorf("%s on %s refuses what the page allows: %.200q", action, page, m)
		}
	}
}

// TestLongestTextOfEveryFormIsSavedIntegration: the forms of the operator allow
// exactly what the server takes.
func TestLongestTextOfEveryFormIsSavedIntegration(t *testing.T) {
	e := newItEnv(t)
	company, err := e.st.GetCompany(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, _, err := e.st.ChangeCompany(e.ctx, company); err != nil {
			t.Error(err)
		}
		// Under the names and the year that the purge looks for.
		if _, err := e.pool.ExecContext(e.ctx, `WITH base AS (UPDATE price_bases SET year=$2 WHERE id=$3)
			UPDATE neighbors SET name=id||$1 WHERE name ~ '^\d{8}ä'`, e.uname, e.year, e.baseID64); err != nil {
			t.Error(err)
		}
	})
	neighbor, base, year := itoa64(e.neighborID), itoa64(e.baseID64), itoa64(e.yearID64)
	account := "/neighbors/" + neighbor + "?year=" + year + "&view="
	today := fmt.Sprintf("%d-06-01", e.year)
	const iban = "AT61 1904 3002 3457 3201"
	e.saveLongest("/admin/company", "/admin/company", url.Values{"iban": {iban}, "mail_cc": {"copy@example.invalid"}, "travel_flat": {"10"}, "invoice_prefix": {""}})
	e.saveLongest("/neighbors", "/neighbors/"+neighbor+"/update", url.Values{"iban": {iban}, "email": {strings.Repeat("m", 64) + "@" + strings.Repeat("a.", 14) + "invalid"}})
	e.saveLongest("/neighbors", "/neighbors/create", nil)
	e.saveLongest(account+"payments", "/neighbors/"+neighbor+"/payments", url.Values{"amount": {"5"}, "paid_on": {today}})
	e.saveLongest(account+"payments", "/neighbors/"+neighbor+"/installments", url.Values{"amount": {"5"}, "due_on": {today}})
	e.saveLongest(account+"bookings", "/neighbors/"+neighbor+"/anfahrt", url.Values{"entry_date": {today}})
	payment := "/payments/" + itoa64(e.rowID(`SELECT id FROM payments WHERE neighbor_id=$1`, e.neighborID))
	e.saveLongest(payment+"/edit", payment+"/update", nil)
	posting, err := e.st.AddNeighborLedger(e.ctx, e.yearID64, e.neighborID, decimal.NewFromInt(5), "x", time.Date(e.year, 6, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	ledger := "/ledger/" + itoa64(posting)
	e.saveLongest(ledger+"/edit", ledger+"/update", nil)
	e.saveLongest("/bases", "/bases/"+base+"/update", url.Values{"year": {"2999"}})
	e.saveLongest("/years", "/years/"+year+"/update", nil)
	e.saveLongest("/gespanne?base="+base, "/gespanne", url.Values{"tractor_id": {itoa64(e.tractorID)}, "load_level_id": {itoa64(e.loadID)}})
	e.saveLongest("/personen", "/personen", url.Values{"hourly_rate": {"20"}})
	person := e.rowID(`SELECT max(id) FROM persons WHERE archived=$1`, false)
	t.Cleanup(func() { _, _ = e.pool.ExecContext(e.ctx, `DELETE FROM persons WHERE id=$1`, person) })
	e.saveLongest("/personen", "/personen/"+itoa64(person)+"/update", url.Values{"hourly_rate": {"20"}})
	for section, set := range map[string]url.Values{
		"loads": {"cost_per_ps": {"1"}}, "tractors": {"ps": {"100"}}, "machines": {"working_width": {"1"}, "cost_per_ab": {"1"}},
	} {
		action := map[string]string{"loads": "/prices/loadlevels", "tractors": "/prices/tractors", "machines": "/prices/machines"}[section]
		e.saveLongest("/prices?base="+base+"&mode=edit&section="+section, action, set)
	}
}

// TestSameLineBreaksAreNoChangeIntegration: a browser sends CR LF for a line
// break. Texts are stored with LF, those from earlier versions with CR LF, and
// saving a form again wrote a change of the address into the audit log.
func TestSameLineBreaksAreNoChangeIntegration(t *testing.T) {
	e := newItEnv(t)
	company, err := e.st.GetCompany(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, _, err := e.st.ChangeCompany(e.ctx, company); err != nil {
			t.Error(err)
		}
	})
	const sent = "Feldweg 1\r\n4710 Testdorf"
	for _, stored := range []string{"Feldweg 1\r\n4710 Testdorf", "Feldweg 1\n4710 Testdorf"} {
		if _, err := e.pool.ExecContext(e.ctx, `UPDATE neighbors SET address=$2 WHERE id=$1`, e.neighborID, stored); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.ExecContext(e.ctx, `UPDATE company SET address=$1, tax_note=$1, mail_signature=$1`, stored); err != nil {
			t.Fatal(err)
		}
		e.post("/neighbors/"+itoa64(e.neighborID)+"/update", url.Values{"name": {e.uname}, "address": {sent}})
		e.post("/admin/company", url.Values{"name": {company.Name}, "address": {sent}, "tax_note": {sent}, "mail_signature": {sent},
			"tax_mode": {company.TaxMode}, "invoice_prefix": {company.InvoicePrefix}})
		neighbor, err := e.st.GetNeighbor(e.ctx, e.neighborID)
		if err != nil || neighbor.Address != "Feldweg 1\n4710 Testdorf" {
			t.Errorf("stored address %q, %v", neighbor.Address, err)
		}
	}
	details := append(e.auditDetails("update", "neighbor", e.neighborID), e.auditDetails("update", "company", 1)...)
	if len(details) < 4 {
		t.Fatalf("audit = %q", details)
	}
	for _, detail := range details {
		for _, label := range []string{"Adresse:", "Steuerhinweis:", "Signatur:"} {
			if strings.Contains(detail, label) {
				t.Errorf("a line break counts as a change: %q", detail)
			}
		}
	}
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
