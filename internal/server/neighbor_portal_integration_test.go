//go:build integration

package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

var (
	portalLinkRe = regexp.MustCompile(`/s/nachbar/([A-Za-z0-9_-]+)`)
	portalRevRe  = regexp.MustCompile(`name="rev" value="(\d+)"`)
)

func TestPortalOlderRequestRemainsActionable(t *testing.T) {
	e := newItEnv(t)
	base := "/s/nachbar/" + e.createPortalLink(e.neighborID, "allow_jobs")
	public := newPortalClient(t, e)
	if _, err := e.pool.ExecContext(e.ctx, `INSERT INTO neighbor_portal_requests (neighbor_id, kind, status, operator_note, created_at)
		VALUES ($1, 'job', 'question', 'Older fixture question', now()-interval '1 day')`, e.neighborID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.ExecContext(e.ctx, `INSERT INTO neighbor_portal_requests (neighbor_id, kind, status)
		SELECT $1, 'job', 'done' FROM generate_series(1, $2::integer)`, e.neighborID, portalRequestLimit); err != nil {
		t.Fatal(err)
	}
	if status, home := public.get(base); status != http.StatusOK || !strings.Contains(home, "eine Antwort") {
		t.Fatalf("older pending reply missing from overview (HTTP %d)", status)
	}
	status, first := public.get(base + "/anfragen")
	next := regexp.MustCompile(`/anfragen\?before=[0-9]+`).FindString(first)
	if status != http.StatusOK || next == "" || strings.Contains(first, "Older fixture question") {
		t.Fatalf("unexpected first request page (HTTP %d)", status)
	}
	status, older := public.get(base + next)
	if status != http.StatusOK || !strings.Contains(older, "Older fixture question") || !strings.Contains(older, "Antwort senden") {
		t.Fatalf("older request cannot be answered (HTTP %d)", status)
	}
}

// portalClient is an anonymous browser: no session, no followed redirects.
type portalClient struct {
	t      *testing.T
	base   string
	client *http.Client
}

func newPortalClient(t *testing.T, e *itEnv) portalClient {
	return portalClient{t: t, base: e.srv.URL, client: &http.Client{Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// do returns the status, the response headers and the body.
func (c portalClient) do(method, path string, form url.Values) (int, http.Header, string) {
	c.t.Helper()
	var resp *http.Response
	var err error
	if method == http.MethodGet {
		resp, err = c.client.Get(c.base + path)
	} else {
		resp, err = c.client.PostForm(c.base+path, form)
	}
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("%s %s: reading the body: %v", method, path, err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

func (c portalClient) get(path string) (int, string) {
	c.t.Helper()
	status, _, body := c.do(http.MethodGet, path, nil)
	return status, body
}

func (c portalClient) post(path string, form url.Values) (int, string, string) {
	c.t.Helper()
	status, header, body := c.do(http.MethodPost, path, form)
	return status, header.Get("Location"), body
}

// createPortalLink creates a link through the operator's form and returns the
// raw token revealed once on the account page.
func (e *itEnv) createPortalLink(nid int64, rights ...string) string {
	e.t.Helper()
	form := url.Values{"days": {"90"}}
	for _, right := range rights {
		form.Set(right, "1")
	}
	page := e.post(fmt.Sprintf("/neighbors/%d/portal/share?year=%d", nid, e.yearID64), form)
	match := portalLinkRe.FindStringSubmatch(page)
	if match == nil || !strings.Contains(page, "nur einmal sichtbar") {
		e.t.Fatal("created portal link was not revealed on the account page")
	}
	return match[1]
}

// replyRevision reads, from the neighbor's request list, the state the reply
// forms were rendered for. Only one request may await an answer at a time.
func (c portalClient) replyRevision(base string) string {
	c.t.Helper()
	status, page := c.get(base + "/anfragen")
	matches := portalRevRe.FindAllStringSubmatch(page, -1)
	if status != http.StatusOK || len(matches) == 0 {
		c.t.Fatalf("request list: status %d, %d reply forms", status, len(matches))
	}
	for _, match := range matches[1:] {
		if match[1] != matches[0][1] {
			c.t.Fatalf("reply forms of more than one request: %v", matches)
		}
	}
	return matches[0][1]
}

// otherBillingYear creates a billing year the fixture neighbor is not part of.
func (e *itEnv) otherBillingYear() int64 {
	e.t.Helper()
	baseID, err := e.st.CreateEmptyBase(e.ctx, e.year+1, "Portal-Fremdjahr "+e.uname)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		if _, err := e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE id=$1`, baseID); err != nil {
			e.t.Error(err)
		}
	})
	yearID, err := e.st.CreateBillingYear(e.ctx, e.year+1, baseID, "Portal-Fremdjahr "+e.uname)
	if err != nil {
		e.t.Fatal(err)
	}
	// Registered last, so the year goes before the basis it refers to.
	e.t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM billing_year_neighbors WHERE billing_year_id=$1`,
			`DELETE FROM billing_years WHERE id=$1`,
		} {
			if _, err := e.pool.ExecContext(e.ctx, query, yearID); err != nil {
				e.t.Error(err)
			}
		}
	})
	return yearID
}

// TestNeighborPortalReadIntegration follows a portal link through everything
// it can read: the overview across years, a year's running statement, an
// issued invoice with its PDF, and feedback on both. It pins that the link
// shows nothing of the operator's side, that foreign years and invoices are
// 404s, that rights the link lacks are 404s, and that revocation is immediate.
func TestNeighborPortalReadIntegration(t *testing.T) {
	e := newItEnv(t)
	yid, nid := e.yearID64, e.neighborID
	e.book(nid, "2026-03-01")
	e.postIssue(nid, url.Values{"year_id": {itoa64(yid)}})
	invoices, err := e.st.ListActiveInvoices(e.ctx, yid, nid)
	if err != nil || len(invoices) != 1 {
		t.Fatalf("fixture invoice: %v / %d", err, len(invoices))
	}
	invoice := invoices[0]
	e.post("/entries", url.Values{
		"year_id": {itoa64(yid)}, "neighbor_id": {itoa64(nid)}, "entry_date": {"2026-05-12"},
		"unit": {"Pauschale"}, "quantity": {"1"}, "unit_price": {"120"},
		"task_label": {"OFFENE LEISTUNG"}, "note": {"PRIVATE NOTIZ"},
	})
	e.post(fmt.Sprintf("/neighbors/%d/payments", nid), url.Values{
		"year_id": {itoa64(yid)}, "amount": {"5"}, "paid_on": {"2026-05-13"}, "note": {"PRIVATE ZAHLUNGSNOTIZ"},
	})
	foreign := e.secondNeighbor("Portal-Fremd")
	e.book(foreign, "2026-03-02")
	e.postIssue(foreign, url.Values{"year_id": {itoa64(yid)}})
	foreignInvoices, err := e.st.ListActiveInvoices(e.ctx, yid, foreign)
	if err != nil || len(foreignInvoices) != 1 {
		t.Fatalf("foreign invoice: %v / %d", err, len(foreignInvoices))
	}

	account := fmt.Sprintf("/neighbors/%d?year=%d", nid, yid)
	token := e.createPortalLink(nid)
	base := "/s/nachbar/" + token
	if again := e.get(account); strings.Contains(again, token) || !strings.Contains(again, "Lesen und Rückmelden") {
		t.Fatal("raw link must be shown once while the active link stays listed with its rights")
	}
	// Looking at the fresh link is not the neighbor opening it.
	if links, err := e.st.ListPortalShares(e.ctx, nid); err != nil || len(links) != 1 || links[0].LastUsedAt != nil {
		t.Fatalf("links after creation: %+v err=%v", links, err)
	}
	// The QR image belongs to the link the page displays: it is drawn only
	// for the request that names this link.
	qr := "/portal/share-qr.png?link=" + store.HashToken(token)[:16]
	if status, _ := e.status(http.MethodGet, qr, nil); status != http.StatusOK {
		t.Fatalf("QR of the fresh link: status %d", status)
	}
	for _, other := range []string{"/portal/share-qr.png", "/portal/share-qr.png?link=0000000000000000"} {
		if status, _ := e.status(http.MethodGet, other, nil); status != http.StatusNotFound {
			t.Fatalf("QR without the displayed link's key (%s): status %d, want 404", other, status)
		}
	}

	// Exists before the overview is read, so its absence there means something.
	otherYear := e.otherBillingYear()
	public := newPortalClient(t, e)
	status, header, home := public.do(http.MethodGet, base, nil)
	if status != http.StatusOK || header.Get("Cache-Control") != "no-store" || header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("portal home: status %d, headers %v", status, header)
	}
	for _, want := range []string{"Nachbarportal", "IT-Nachbar", "Offener Stand", "Rechnung " + invoice.Number,
		base + "/jahr/" + itoa64(yid), base + "/rechnung/" + itoa64(invoice.ID), base + "/rechnung/" + itoa64(invoice.ID) + "/invoice.pdf",
		"Noch nicht abgerechnet", base + "/jahr/" + itoa64(yid) + "/preisblatt.pdf", "gültig bis"} {
		if !strings.Contains(home, want) {
			t.Errorf("portal home lacks %q", want)
		}
	}
	for _, forbidden := range []string{"PRIVATE NOTIZ", "PRIVATE ZAHLUNGSNOTIZ", "Abmelden", "/neighbors/", "/entries/", "Portal-Fremd", "Arbeit anfragen",
		"Maschinennutzung melden", "Kontaktdaten ändern", "csrf_token", foreignInvoices[0].Number + "<"} {
		if strings.Contains(home, forbidden) {
			t.Errorf("read-only portal home shows %q", forbidden)
		}
	}
	if links, err := e.st.ListPortalShares(e.ctx, nid); err != nil || links[0].LastUsedAt == nil {
		t.Fatalf("opening the portal did not stamp the link: %+v err=%v", links, err)
	}

	// The year page is the running statement with portal routes.
	status, statement := public.get(base + "/jahr/" + itoa64(yid))
	if status != http.StatusOK {
		t.Fatalf("portal statement: status %d", status)
	}
	for _, want := range []string{"Zwischenstand", "OFFENE LEISTUNG", "‹ Nachbarportal", `action="` + base + "/jahr/" + itoa64(yid) + `/feedback"`} {
		if !strings.Contains(statement, want) {
			t.Errorf("portal statement lacks %q", want)
		}
	}
	if !strings.Contains(statement, `<span class="beleg__t">Zahlung</span>`) {
		t.Error("portal statement does not show the payment without its note")
	}
	if strings.Contains(statement, "PRIVATE ZAHLUNGSNOTIZ") || strings.Contains(statement, "PRIVATE NOTIZ") || strings.Contains(statement, "/s/konto/") {
		t.Error("portal statement leaks a note or links to the single-purpose route")
	}
	// A year that exists, but without this neighbor, is as absent as an unknown one.
	for _, path := range []string{"/jahr/" + itoa64(otherYear), "/jahr/" + itoa64(otherYear) + "/preisblatt.pdf", "/jahr/" + itoa64(yid+1_000_000)} {
		if status, _ := public.get(base + path); status != http.StatusNotFound {
			t.Fatalf("year without the neighbor %s: status %d, want 404", path, status)
		}
	}
	if status, _, _ := public.post(base+"/jahr/"+itoa64(otherYear)+"/feedback", url.Values{"status": {"confirmed"}}); status != http.StatusNotFound {
		t.Fatalf("feedback on a year without the neighbor: status %d, want 404", status)
	}
	if strings.Contains(home, "/jahr/"+itoa64(otherYear)) {
		t.Error("portal home links a year the neighbor is not part of")
	}
	if status, header, _ := public.do(http.MethodGet, base+"/jahr/"+itoa64(yid)+"/preisblatt.pdf", nil); status != http.StatusOK || header.Get("Content-Type") != "application/pdf" {
		t.Fatalf("price sheet: status %d type %q", status, header.Get("Content-Type"))
	}
	if status, location, _ := public.post(base+"/jahr/"+itoa64(yid)+"/feedback", url.Values{"status": {"disputed"}, "message": {"Nur eine Stunde"}}); status != http.StatusSeeOther || location != base+"/jahr/"+itoa64(yid)+"?feedback=disputed" {
		t.Fatalf("statement objection: status %d location %q", status, location)
	}
	if overview := e.get(account); !strings.Contains(overview, "Nur eine Stunde") || !strings.Contains(overview, "Einwand gemeldet") {
		t.Fatal("operator sees neither the objection nor the portal activity")
	}

	// The invoice page is the frozen document with portal routes.
	invoicePath := base + "/rechnung/" + itoa64(invoice.ID)
	status, document := public.get(invoicePath)
	if status != http.StatusOK {
		t.Fatalf("portal invoice: status %d", status)
	}
	for _, want := range []string{invoice.Number, invoicePath + "/invoice.pdf", "‹ Nachbarportal", `action="` + invoicePath + `/feedback"`} {
		if !strings.Contains(document, want) {
			t.Errorf("portal invoice lacks %q", want)
		}
	}
	if status, header, _ := public.do(http.MethodGet, invoicePath+"/invoice.pdf", nil); status != http.StatusOK || header.Get("Content-Type") != "application/pdf" {
		t.Fatalf("invoice PDF: status %d type %q", status, header.Get("Content-Type"))
	}
	for _, path := range []string{"", "/invoice.pdf", "/epc-qr.png"} {
		if status, _ := public.get(base + "/rechnung/" + itoa64(foreignInvoices[0].ID) + path); status != http.StatusNotFound {
			t.Fatalf("another neighbor's invoice%s: status %d, want 404", path, status)
		}
	}
	if status, _, _ := public.post(base+"/rechnung/"+itoa64(foreignInvoices[0].ID)+"/feedback", url.Values{"status": {"confirmed"}}); status != http.StatusNotFound {
		t.Fatalf("feedback on another neighbor's invoice: status %d, want 404", status)
	}
	if status, location, _ := public.post(invoicePath+"/feedback", url.Values{"status": {"confirmed"}}); status != http.StatusSeeOther || !strings.HasPrefix(location, invoicePath) {
		t.Fatalf("invoice confirmation: status %d location %q", status, location)
	}
	if feedback, err := e.st.ListBelegFeedback(e.ctx, nid, yid); err != nil || len(feedback) != 1 || feedback[0].Status != "confirmed" {
		t.Fatalf("invoice feedback: %+v err=%v", feedback, err)
	}

	// A read-only link files nothing.
	for _, path := range []string{"/anfrage", "/meldung"} {
		if status, _ := public.get(base + path); status != http.StatusNotFound {
			t.Errorf("GET %s without the right: status %d, want 404", path, status)
		}
		if status, _, _ := public.post(base+path, url.Values{"item": {"other"}, "note": {"x"}}); status != http.StatusNotFound {
			t.Errorf("POST %s without the right: status %d, want 404", path, status)
		}
	}
	if status, _, _ := public.post(base+"/kontakt", url.Values{"email": {"neu@example.invalid"}}); status != http.StatusNotFound {
		t.Errorf("contact change without the right: status %d, want 404", status)
	}
	if requests, err := e.st.ListNeighborPortalRequests(e.ctx, nid, 0); err != nil || len(requests) != 0 {
		t.Fatalf("a read-only link stored requests: %d err=%v", len(requests), err)
	}

	// Nothing anonymous reaches the operator's side.
	for _, path := range []string{fmt.Sprintf("/neighbors/%d/portal/share", nid), fmt.Sprintf("/neighbors/%d/portal/revoke", nid), "/anfragen/1/erledigt"} {
		if status, location, _ := public.post(path, url.Values{}); status != http.StatusSeeOther || !strings.HasPrefix(location, "/login") {
			t.Errorf("anonymous POST %s: status %d location %q", path, status, location)
		}
	}
	if status, _ := public.get("/anfragen"); status != http.StatusSeeOther {
		t.Errorf("anonymous inbox: status %d", status)
	}

	// The export names the link but neither the token nor its hash.
	export := e.get(fmt.Sprintf("/neighbors/%d/dsgvo-export.json", nid))
	if !strings.Contains(export, `"neighbor_portal"`) || !strings.Contains(export, `"allow_jobs": false`) ||
		strings.Contains(export, token) || strings.Contains(export, store.HashToken(token)) {
		t.Error("data export lacks the portal link or exposes its token")
	}
	// It holds what the neighbor answered through the link, about the
	// statement and about the invoice.
	var exported struct {
		Years []struct {
			InvoiceFeedback []struct {
				InvoiceID int64  `json:"invoice_id"`
				Status    string `json:"status"`
			} `json:"invoice_feedback"`
		} `json:"billing_years"`
	}
	if err := json.Unmarshal([]byte(export), &exported); err != nil {
		t.Fatal(err)
	}
	answered := false
	for _, year := range exported.Years {
		for _, f := range year.InvoiceFeedback {
			answered = answered || (f.InvoiceID == invoice.ID && f.Status == "confirmed")
		}
	}
	if !answered || !strings.Contains(export, "Nur eine Stunde") {
		t.Errorf("data export: invoice confirmation present=%v, statement objection present=%v", answered, strings.Contains(export, "Nur eine Stunde"))
	}

	links, err := e.st.ListPortalShares(e.ctx, nid)
	if err != nil || len(links) != 1 {
		t.Fatalf("links=%v err=%v", links, err)
	}
	// Another neighbor's page cannot revoke this link.
	e.post(fmt.Sprintf("/neighbors/%d/portal/revoke?year=%d", foreign, yid), url.Values{"share_id": {itoa64(links[0].ID)}})
	if status, _ := public.get(base); status != http.StatusOK {
		t.Fatalf("link revoked through another neighbor: status %d", status)
	}
	e.post(fmt.Sprintf("/neighbors/%d/portal/revoke?year=%d", nid, yid), url.Values{"share_id": {itoa64(links[0].ID)}})
	for _, path := range []string{"", "/jahr/" + itoa64(yid), "/rechnung/" + itoa64(invoice.ID), "/anfragen"} {
		if status, _ := public.get(base + path); status != http.StatusNotFound {
			t.Fatalf("revoked link %s: status %d, want 404", path, status)
		}
	}
}

// TestNeighborPortalRequestsIntegration follows the three kinds of request
// from the neighbor's form to the operator's decision. It pins that nothing
// is booked or changed until the operator acts, that the booking form is only
// pre-filled, that saving it closes the request, and that another neighbor's
// link can neither see nor answer a request.
func TestNeighborPortalRequestsIntegration(t *testing.T) {
	e := newItEnv(t)
	yid, nid := e.yearID64, e.neighborID
	token := e.createPortalLink(nid, "allow_jobs", "allow_contact", "allow_usage")
	base := "/s/nachbar/" + token
	public := newPortalClient(t, e)
	foreign := e.secondNeighbor("Portal-Fremd")
	foreignBase := "/s/nachbar/" + e.createPortalLink(foreign, "allow_jobs", "allow_contact", "allow_usage")
	// The other neighbor's link now sits in the QR cookie. The page of the
	// first link must not get that code beside its own URL.
	if status, _ := e.status(http.MethodGet, "/portal/share-qr.png?link="+store.HashToken(token)[:16], nil); status != http.StatusNotFound {
		t.Fatalf("QR for the first link after another link was created: status %d, want 404", status)
	}
	entriesBefore := e.countEntries("neighbor_id=$1", nid)

	for name, parts := range map[string][2]*int64{"Halb ohne Belastung": {&e.tractorID, nil}, "Halb ohne Traktor": {nil, &e.loadID}} {
		if _, err := e.st.CreateGespann(e.ctx, e.baseID64, name, parts[0], parts[1], []int64{e.machineID}, 9); err != nil {
			t.Fatal(err)
		}
	}
	status, form := public.get(base + "/anfrage")
	if strings.Contains(form, "Halb ohne") {
		t.Error("a rig without tractor or load level is offered at the price of its machines")
	}
	if status != http.StatusOK || !strings.Contains(form, "IT-Gespann") || !strings.Contains(form, `value="g:`+itoa64(e.gespannID)+`"`) || !strings.Contains(form, "Sonstige Arbeit") {
		t.Fatalf("job form: status %d", status)
	}
	day := time.Now().AddDate(0, 0, 2).Format("2006-01-02")
	if status, _, page := public.post(base+"/anfrage", url.Values{"item": {"other"}, "date_from": {day}}); status != http.StatusBadRequest || !strings.Contains(page, "im Hinweis beschreiben") {
		t.Fatalf("other work without a description: status %d", status)
	}
	if status, _, page := public.post(base+"/anfrage", url.Values{"item": {"g:999999999"}, "date_from": {day}, "note": {"BLEIBT STEHEN"}}); status != http.StatusBadRequest || !strings.Contains(page, "BLEIBT STEHEN") {
		t.Fatalf("unknown item: status %d, typed note kept=%v", status, strings.Contains(page, "BLEIBT STEHEN"))
	}
	if status, _, _ := public.post(base+"/anfrage", url.Values{"item": {"g:" + itoa64(e.gespannID)}, "date_from": {"2020-01-01"}}); status != http.StatusBadRequest {
		t.Fatalf("date in the past: status %d", status)
	}
	if status, _, _ := public.post(base+"/anfrage", url.Values{"item": {"g:" + itoa64(e.gespannID)}, "date_from": {day}, "hours": {"viel"}}); status != http.StatusBadRequest {
		t.Fatalf("hours that are no number: status %d", status)
	}
	status, location, _ := public.post(base+"/anfrage", url.Values{"item": {"g:" + itoa64(e.gespannID)}, "date_from": {day},
		"place": {"Hofacker"}, "hours": {"3,5"}, "note": {"Tor ist offen"}})
	if status != http.StatusSeeOther || location != base+"/anfragen?gesendet=job" {
		t.Fatalf("job request: status %d location %q", status, location)
	}
	requests, err := e.st.ListNeighborPortalRequests(e.ctx, nid, 0)
	if err != nil || len(requests) != 1 || requests[0].Status != store.PortalOpen || requests[0].GespannID == nil ||
		*requests[0].GespannID != e.gespannID || requests[0].TractorID == nil || !requests[0].Rate.Valid || requests[0].FieldLabel != "Hofacker" {
		t.Fatalf("stored job request: %+v err=%v", requests, err)
	}
	job := requests[0]
	if got := e.countEntries("neighbor_id=$1", nid); got != entriesBefore {
		t.Fatalf("a request booked something: %d entries, want %d", got, entriesBefore)
	}
	status, mine := public.get(location)
	if status != http.StatusOK || !strings.Contains(mine, "Anfrage gesendet") || !strings.Contains(mine, "in Prüfung") || !strings.Contains(mine, "Tor ist offen") || !strings.Contains(mine, "Richtwert") {
		t.Fatalf("my requests after filing: status %d", status)
	}
	if status, others := public.get(foreignBase + "/anfragen"); status != http.StatusOK || strings.Contains(others, "Tor ist offen") {
		t.Fatalf("another neighbor's request list: status %d, lists the request=%v", status, strings.Contains(others, "Tor ist offen"))
	}

	// The operator sees it in the inbox, in the menu and as a notification.
	inbox := e.get("/anfragen")
	bookURL := fmt.Sprintf("/neighbors/%d?view=booking&amp;anfrage=%d&amp;year=%d", nid, job.ID, yid)
	for _, want := range []string{"Arbeit angefragt", "IT-Nachbar", "Tor ist offen", "wartet auf dich", bookURL, "Offen · 1", "drawer__count"} {
		if !strings.Contains(inbox, want) {
			t.Errorf("inbox lacks %q", want)
		}
	}
	if overview := e.get(fmt.Sprintf("/neighbors/%d?year=%d", nid, yid)); !strings.Contains(overview, "1 offene Anfrage") {
		t.Error("account page does not announce the open request")
	}
	if err := e.st.RefreshNotifications(e.ctx); err != nil {
		t.Fatal(err)
	}
	var notices int
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM notifications n JOIN users u ON u.id=n.user_id
		WHERE u.username=$1 AND n.kind='request' AND n.href=$2`, e.uname, "/anfragen?anfrage="+itoa64(job.ID)).Scan(&notices); err != nil || notices != 1 {
		t.Fatalf("request notifications = %d err=%v, want 1", notices, err)
	}
	// The notification opens that one request, whatever the lists hold by then.
	if single := e.get("/anfragen?anfrage=" + itoa64(job.ID)); !strings.Contains(single, "Nur die Anfrage aus dem Hinweis") || !strings.Contains(single, "Tor ist offen") {
		t.Fatal("notification target does not show its request on its own")
	}
	// A request that is gone by then falls back to the whole list.
	if status, list := e.status(http.MethodGet, "/anfragen?anfrage=999999999", nil); status != http.StatusOK ||
		strings.Contains(list, "Nur die Anfrage aus dem Hinweis") || !strings.Contains(list, "Tor ist offen") {
		t.Fatalf("notification for a deleted request: status %d", status)
	}

	// Appointment: proposed by the operator, answered only by the same neighbor.
	if page := e.post("/anfragen/"+itoa64(job.ID)+"/termin", url.Values{"proposed_at": {"2020-01-01T08:00"}}); !strings.Contains(page, "Termin ab heute") {
		t.Error("an appointment in the past was not refused")
	}
	when := time.Now().AddDate(0, 0, 3).Format("2006-01-02") + "T08:00"
	if page := e.post("/anfragen/"+itoa64(job.ID)+"/termin", url.Values{"proposed_at": {when}, "note": {"Passt das?"}}); !strings.Contains(page, "Termin vorgeschlagen") {
		t.Fatal("proposal was not stored")
	}
	if _, mine = public.get(base + "/anfragen"); !strings.Contains(mine, "Termin passt") || !strings.Contains(mine, "Passt das?") {
		t.Fatal("neighbor does not see the proposed appointment")
	}
	reply := "/anfragen/" + itoa64(job.ID) + "/antwort"
	changed := base + "/anfragen?gesendet=geaendert#anfrage-" + itoa64(job.ID)
	stale := public.replyRevision(base)
	if status, _, _ := public.post(foreignBase+reply, url.Values{"action": {"accept"}, "rev": {stale}}); status != http.StatusNotFound {
		t.Fatalf("answer through another neighbor's link: status %d, want 404", status)
	}
	if status, _, _ := public.post(base+reply, url.Values{"action": {"counter"}, "rev": {stale}}); status != http.StatusBadRequest {
		t.Fatalf("empty counter-proposal: status %d, want 400", status)
	}
	if status, _, _ := public.post(base+reply, url.Values{"action": {"delete"}, "rev": {stale}}); status != http.StatusBadRequest {
		t.Fatalf("unknown reply action: status %d, want 400", status)
	}
	// A link for the same neighbor without the right to ask for work reads
	// the request but cannot answer it.
	readOnlyBase := "/s/nachbar/" + e.createPortalLink(nid)
	if status, page := public.get(readOnlyBase + "/anfragen"); status != http.StatusOK || !strings.Contains(page, "Passt das?") ||
		!strings.Contains(page, "Antworten ist über diesen Link nicht möglich.") || strings.Contains(page, `name="rev"`) {
		t.Fatalf("read-only link on a proposed appointment: status %d", status)
	}
	if status, _, _ := public.post(readOnlyBase+reply, url.Values{"action": {"accept"}, "rev": {stale}}); status != http.StatusNotFound {
		t.Fatalf("answer through a link without the right: status %d, want 404", status)
	}
	// A question asked now withdraws the proposal: neither side is shown the
	// earlier appointment as the answer that stands.
	e.post("/anfragen/"+itoa64(job.ID)+"/rueckfrage", url.Values{"note": {"Vormittag oder Nachmittag?"}})
	// The appointment stays gone when the question is answered.
	withdrawn := func(who, page string) {
		t.Helper()
		if !strings.Contains(page, "Vormittag oder Nachmittag?") || strings.Contains(page, "Termin: ") {
			t.Fatalf("%s still shows the withdrawn appointment next to the question", who)
		}
	}
	_, mine = public.get(base + "/anfragen")
	withdrawn("neighbor", mine)
	withdrawn("inbox", e.get("/anfragen?anfrage="+itoa64(job.ID)))
	if status, location, _ := public.post(base+reply, url.Values{"action": {"answer"}, "reply": {"Vormittag"}, "rev": {public.replyRevision(base)}}); status != http.StatusSeeOther || location != base+"/anfragen?gesendet=antwort" {
		t.Fatalf("answer to the question: status %d location %q", status, location)
	}
	_, mine = public.get(base + "/anfragen")
	withdrawn("neighbor after answering", mine)
	withdrawn("inbox after the answer", e.get("/anfragen?anfrage="+itoa64(job.ID)))
	// The operator moves the appointment while the neighbor still has the old
	// one on screen: agreeing to it must not agree to the new one unseen.
	later := time.Now().AddDate(0, 0, 4).Format("2006-01-02") + "T09:30"
	if page := e.post("/anfragen/"+itoa64(job.ID)+"/termin", url.Values{"proposed_at": {later}, "note": {"Doch einen Tag später"}}); !strings.Contains(page, "Termin vorgeschlagen") {
		t.Fatal("second proposal was not stored")
	}
	for name, rev := range map[string]url.Values{"an outdated": {"rev": {stale}}, "no": {}, "a malformed": {"rev": {"x"}}} {
		rev.Set("action", "accept")
		if status, location, _ := public.post(base+reply, rev); status != http.StatusSeeOther || location != changed {
			t.Fatalf("acceptance with %s revision: status %d location %q, want %q", name, status, location, changed)
		}
	}
	if req, err := e.st.GetPortalRequest(e.ctx, job.ID); err != nil || req.Status != store.PortalProposed {
		t.Fatalf("an outdated acceptance changed the request: %+v err=%v", req, err)
	}
	if _, mine = public.get(base + "/anfragen?gesendet=geaendert"); !strings.Contains(mine, "hat sich inzwischen geändert") || !strings.Contains(mine, "Doch einen Tag später") {
		t.Fatal("neighbor is not told that the request changed")
	}
	current := public.replyRevision(base)
	if current == stale {
		t.Fatal("a new proposal kept the revision of the old one")
	}
	if status, location, _ := public.post(base+reply, url.Values{"action": {"accept"}, "rev": {current}}); status != http.StatusSeeOther || location != base+"/anfragen?gesendet=antwort" {
		t.Fatalf("acceptance: status %d location %q", status, location)
	}
	if status, location, _ := public.post(base+reply, url.Values{"action": {"accept"}, "rev": {current}}); status != http.StatusSeeOther || location != changed {
		t.Fatalf("second acceptance: status %d location %q, want %q", status, location, changed)
	}
	if req, err := e.st.GetPortalRequest(e.ctx, job.ID); err != nil || req.Status != store.PortalAgreed {
		t.Fatalf("request after the acceptance: %+v err=%v", req, err)
	}

	// The booking form is pre-filled; nothing is booked by opening it.
	// Deleting the original billing year leaves an open request with a NULL year.
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE neighbor_portal_requests SET billing_year_id=NULL WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	prefilled := e.get(fmt.Sprintf("/neighbors/%d?view=booking&anfrage=%d&year=%d", nid, job.ID, yid))
	if !strings.Contains(prefilled, `name="portal_request" value="`+itoa64(job.ID)+`"`) || !strings.Contains(prefilled, "Vorausgefüllt aus der Anfrage") || !strings.Contains(prefilled, "Tor ist offen") {
		t.Fatal("booking form is not pre-filled from the request")
	}
	if other := e.get(fmt.Sprintf("/neighbors/%d?view=booking&anfrage=%d&year=%d", foreign, job.ID, yid)); strings.Contains(other, "portal_request") {
		t.Fatal("another neighbor's booking form took over the request")
	}
	if got := e.countEntries("neighbor_id=$1", nid); got != entriesBefore {
		t.Fatalf("opening the pre-filled form booked something: %d entries", got)
	}
	// A booking for another neighbor does not close this neighbor's request.
	booking := func(neighbor int64) url.Values {
		return url.Values{"booking_form_version": {"3"}, "booking_kind": {"equipment"}, "booking_direction": {"out"},
			"year_id": {itoa64(yid)}, "neighbor_id": {itoa64(neighbor)}, "entry_date": {"2026-04-03"}, "mode": {"gespann"},
			"gespann_id": {itoa64(e.gespannID)}, "hours": {"3.5"}, "portal_request": {itoa64(job.ID)}}
	}
	e.post("/entries", booking(foreign))
	if req, err := e.st.GetPortalRequest(e.ctx, job.ID); err != nil || req.Closed() {
		t.Fatalf("a foreign booking closed the request: %+v err=%v", req, err)
	}
	owned := booking(nid)
	// A refused booking returns to the form of the request. Entered again on the
	// plain form, the work would be booked and the request would stay open.
	owned.Set("hours", "0")
	refused := e.bookingResponse("/entries", owned, false, true).header.Get("Location")
	if form := e.get(refused); !strings.Contains(form, `name="portal_request" value="`+itoa64(job.ID)+`"`) || !strings.Contains(form, "gültige Stunden") {
		t.Errorf("a refused booking leads to %q, away from the request", refused)
	}
	owned.Set("hours", "3.5")
	owned.Set("idempotency_key", "portal-fulfillment")
	if got := e.replay("/entries", owned, true); got.status != http.StatusNoContent {
		t.Fatalf("portal booking = %d, %s", got.status, got.body)
	}
	if got := e.replay("/entries", owned, true); got.status != http.StatusNoContent {
		t.Fatalf("portal booking retry = %d, %s", got.status, got.body)
	}
	owned.Set("portal_request", itoa64(job.ID+100000))
	if got := e.replay("/entries", owned, true); got.status != http.StatusUnprocessableEntity || got.header.Get(replayStatusHeader) != "stored" {
		t.Fatalf("same key, different portal request = %d, marker %q", got.status, got.header.Get(replayStatusHeader))
	}
	owned.Del("portal_request")
	if got := e.replay("/entries", owned, true); got.status != http.StatusUnprocessableEntity || got.header.Get(replayStatusHeader) != "stored" {
		t.Fatalf("same key without portal request = %d, marker %q", got.status, got.header.Get(replayStatusHeader))
	}
	owned.Set("portal_request", itoa64(job.ID))
	owned.Set("idempotency_key", "other-portal-booking")
	if got := e.replay("/entries", owned, true); got.status != http.StatusUnprocessableEntity {
		t.Fatalf("second booking for the fulfilled request = %d", got.status)
	}
	if got := e.countEntries("neighbor_id=$1", nid); got != entriesBefore+1 {
		t.Fatalf("portal request created %d entries, want 1", got-entriesBefore)
	}
	// Older releases stored the plain form fingerprint and attached the request
	// separately. The existing relation still proves the original booking.
	owned.Set("idempotency_key", "portal-fulfillment")
	legacyRequest := &http.Request{Form: owned}
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE entries SET request_fingerprint=$1 WHERE idempotency_key=$2`,
		unifiedRequestFingerprint(legacyRequest), owned.Get("idempotency_key")); err != nil {
		t.Fatal(err)
	}
	if got := e.replay("/entries", owned, true); got.status != http.StatusNoContent {
		t.Fatalf("legacy linked booking retry = %d, %s", got.status, got.body)
	}
	req, err := e.st.GetPortalRequest(e.ctx, job.ID)
	if err != nil || req.Status != store.PortalDone || req.YearID == nil || *req.YearID != yid || req.EntryID == nil || req.DecidedBy != e.uname {
		t.Fatalf("request after its booking: %+v err=%v", req, err)
	}
	if got := e.countEntries("neighbor_id=$1 AND id=$2", nid, *req.EntryID); got != 1 {
		t.Fatalf("linked booking belongs to the neighbor: %d", got)
	}
	if _, mine = public.get(base + "/anfragen"); !strings.Contains(mine, "gebucht") {
		t.Fatal("neighbor does not see that the work was booked")
	}
	// The browser names the request after every answer. A booked one changes nothing.
	if account := e.get(neighborBookingsURL(nid, yid) + "&anfrage=" + itoa64(job.ID)); strings.Contains(account, "data-unified-booking") {
		t.Error("the account opens the booking form of a request that is done")
	}
	if done := e.get("/anfragen?ansicht=erledigt"); !strings.Contains(done, "Buchung ansehen") || strings.Contains(e.get("/anfragen"), "Tor ist offen") {
		t.Fatal("booked request is not filed under Erledigt")
	}

	// Machine use: readings or hours, checked against the last booked reading.
	status, form = public.get(base + "/meldung")
	if status != http.StatusOK || !strings.Contains(form, `value="t:`+itoa64(e.tractorID)+`"`) || !strings.Contains(form, `value="m:`+itoa64(e.machineID)+`"`) {
		t.Fatalf("usage form: status %d", status)
	}
	today := time.Now().Format("2006-01-02")
	usage := func(extra url.Values) url.Values {
		v := url.Values{"item": {"t:" + itoa64(e.tractorID)}, "date": {today}}
		for k, vals := range extra {
			v[k] = vals
		}
		return v
	}
	for name, bad := range map[string]url.Values{
		"no extent":       usage(nil),
		"one reading":     usage(url.Values{"meter_start": {"100"}}),
		"end below start": usage(url.Values{"meter_start": {"100"}, "meter_end": {"90"}}),
		"hours not the difference of the readings": usage(url.Values{"meter_start": {"100"}, "meter_end": {"103"}, "hours": {"2"}}),
		"day in the future":                        usage(url.Values{"date": {time.Now().AddDate(0, 0, 2).Format("2006-01-02")}, "hours": {"2"}}),
		"unknown machine":                          usage(url.Values{"item": {"m:999999999"}, "hours": {"2"}}),
	} {
		if status, _, _ := public.post(base+"/meldung", bad); status != http.StatusBadRequest {
			t.Errorf("usage report with %s: status %d, want 400", name, status)
		}
	}
	// Hours that repeat the difference of the readings are the same report.
	if status, location, _ := public.post(base+"/meldung", usage(url.Values{"meter_start": {"1284,5"}, "meter_end": {"1288"}, "hours": {"3,5"}})); status != http.StatusSeeOther || location != base+"/anfragen?gesendet=usage" {
		t.Fatalf("usage report: status %d location %q", status, location)
	}
	requests, err = e.st.ListPortalRequests(e.ctx, store.PortalRequestFilter{Kind: store.PortalKindUsage, NeighborID: nid})
	if err != nil || len(requests) != 1 || !requests[0].Hours.Valid || requests[0].Hours.Decimal.String() != "3.5" || !requests[0].HasMeter() {
		t.Fatalf("stored usage report: %+v err=%v", requests, err)
	}
	report := requests[0]
	if inbox = e.get("/anfragen?art=usage"); !strings.Contains(inbox, "Nutzung gemeldet") || !strings.Contains(inbox, "1.284,5") || !strings.Contains(inbox, "Prüfen und als Buchung vorbereiten") {
		t.Error("inbox does not show the usage report with its readings")
	}
	if prefilled = e.get(fmt.Sprintf("/neighbors/%d?view=booking&anfrage=%d&year=%d", nid, report.ID, yid)); !strings.Contains(prefilled, "gemeldeten Nutzung") || !strings.Contains(prefilled, `value="1284.5"`) {
		t.Error("booking form is not pre-filled with the reported readings")
	}
	if page := e.post("/anfragen/"+itoa64(report.ID)+"/rueckfrage", url.Values{}); !strings.Contains(page, "Rückfrage eintragen") {
		t.Error("an empty question was not refused")
	}
	e.post("/anfragen/"+itoa64(report.ID)+"/rueckfrage", url.Values{"note": {"Welcher Acker?"}})
	if _, mine = public.get(base + "/anfragen"); !strings.Contains(mine, "Welcher Acker?") || !strings.Contains(mine, `value="answer"`) {
		t.Fatal("neighbor does not see the question")
	}
	if status, location, _ := public.post(base+"/anfragen/"+itoa64(report.ID)+"/antwort",
		url.Values{"action": {"answer"}, "reply": {"Hofacker"}, "rev": {public.replyRevision(base)}}); status != http.StatusSeeOther || location != base+"/anfragen?gesendet=antwort" {
		t.Fatalf("answer: status %d location %q", status, location)
	}
	if inbox = e.get("/anfragen"); !strings.Contains(inbox, "Antwort vom Nachbarn") || !strings.Contains(inbox, "Hofacker") {
		t.Error("inbox does not show the neighbor's answer")
	}
	if page := e.post("/anfragen/"+itoa64(report.ID)+"/ablehnen", url.Values{}); !strings.Contains(page, "Grund eintragen") {
		t.Error("declining without a reason was not refused")
	}
	e.post("/anfragen/"+itoa64(report.ID)+"/ablehnen", url.Values{"note": {"Zähler passt nicht"}})
	if _, mine = public.get(base + "/anfragen"); !strings.Contains(mine, "abgelehnt") || !strings.Contains(mine, "Zähler passt nicht") {
		t.Fatal("neighbor does not see the reason for declining")
	}
	if page := e.post("/anfragen/"+itoa64(report.ID)+"/erledigt", url.Values{}); !strings.Contains(page, "bereits entschieden") {
		t.Error("a declined request could be decided again")
	}
	if status, _ := e.status(http.MethodPost, "/anfragen/999999999/erledigt", nil); status != http.StatusNotFound {
		t.Errorf("unknown request: status %d, want 404", status)
	}

	// Contact data: proposed by the neighbor, applied per field by the operator.
	if status, _, page := public.post(base+"/kontakt", url.Values{"email": {"kein-at-zeichen"}, "address": {"Neuer Weg 5"}}); status != http.StatusBadRequest || !strings.Contains(page, "gültige E-Mail") || !strings.Contains(page, "Neuer Weg 5") {
		t.Fatalf("invalid e-mail: status %d", status)
	}
	if status, _, _ := public.post(base+"/kontakt", url.Values{"address": {"Feldweg 1, 4710 Testdorf"}}); status != http.StatusBadRequest {
		t.Fatalf("unchanged address: status %d, want 400", status)
	}
	if status, location, _ := public.post(base+"/kontakt", url.Values{"email": {"neu@example.invalid"}, "address": {"Neuer Weg 5"}}); status != http.StatusSeeOther || location != base+"/anfragen?gesendet=contact" {
		t.Fatalf("contact change: status %d location %q", status, location)
	}
	requests, err = e.st.ListPortalRequests(e.ctx, store.PortalRequestFilter{Kind: store.PortalKindContact, NeighborID: nid})
	if err != nil || len(requests) != 1 {
		t.Fatalf("stored contact request: %d err=%v", len(requests), err)
	}
	contact := requests[0]
	neighbor, err := e.st.GetNeighbor(e.ctx, nid)
	if err != nil || neighbor.Email != "" || neighbor.Address != "Feldweg 1, 4710 Testdorf" {
		t.Fatalf("filing the proposal changed master data: %+v err=%v", neighbor, err)
	}
	if inbox = e.get("/anfragen?art=contact"); !strings.Contains(inbox, "neu@example.invalid") || !strings.Contains(inbox, "bisher: Feldweg 1, 4710 Testdorf") || !strings.Contains(inbox, "Ausgewählte übernehmen") {
		t.Error("inbox does not compare old and new contact data")
	}
	if page := e.post("/anfragen/"+itoa64(contact.ID)+"/kontakt", url.Values{}); !strings.Contains(page, "mindestens eine Angabe") {
		t.Error("applying nothing was not refused")
	}
	e.post("/anfragen/"+itoa64(contact.ID)+"/kontakt", url.Values{"apply_email": {"1"}})
	if neighbor, err = e.st.GetNeighbor(e.ctx, nid); err != nil || neighbor.Email != "neu@example.invalid" || neighbor.Address != "Feldweg 1, 4710 Testdorf" {
		t.Fatalf("after applying the e-mail only: %+v err=%v", neighbor, err)
	}
	var audited int
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM audit_log WHERE action='portal_contact_apply' AND entity='neighbor'
		AND entity_id=$1 AND detail LIKE '%E-Mail geändert%' AND detail NOT LIKE '%neu@example.invalid%'`, itoa64(nid)).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("contact apply audit rows = %d err=%v, want 1 without the address", audited, err)
	}
	if _, mine = public.get(base + "/anfragen"); !strings.Contains(mine, "übernommen") {
		t.Fatal("neighbor does not see that the contact data was applied")
	}

	// The export carries what the neighbor sent and what was answered.
	export := e.get(fmt.Sprintf("/neighbors/%d/dsgvo-export.json", nid))
	for _, want := range []string{`"neighbor_portal"`, "Tor ist offen", "Zähler passt nicht", "neu@example.invalid", `"applied_fields": "email"`} {
		if !strings.Contains(export, want) {
			t.Errorf("data export lacks %q", want)
		}
	}
	if strings.Contains(export, token) {
		t.Error("data export exposes the portal token")
	}
}

// TestShareLinkRequestBudgetIntegration pins the per-link budget for VALID
// public links: once a link has used its budget it answers 429 with
// Retry-After, while another link of the same neighbor keeps working. Valid
// hits must never count toward the per-IP miss counter either.
func TestShareLinkRequestBudgetIntegration(t *testing.T) {
	e := newItEnv(t)
	c := newPortalClient(t, e)
	token := e.createPortalLink(e.neighborID)
	other := e.createPortalLink(e.neighborID)
	misses := func() int {
		t.Helper()
		var n int
		if err := e.pool.QueryRowContext(e.ctx, `SELECT COALESCE(sum(fails),0) FROM login_attempts WHERE key LIKE 'share:%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	missesBefore := misses()
	if status, _ := c.get("/s/nachbar/" + token); status != http.StatusOK {
		t.Fatalf("fresh link: %d", status)
	}
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE login_attempts SET fails=$2 WHERE key=$1`, shareHitKey("portal", store.HashToken(token)), shareHitMax); err != nil {
		t.Fatal(err)
	}
	status, header, _ := c.do(http.MethodGet, "/s/nachbar/"+token, nil)
	if status != http.StatusTooManyRequests || header.Get("Retry-After") == "" {
		t.Fatalf("exhausted link: status %d, Retry-After %q; want 429 with Retry-After", status, header.Get("Retry-After"))
	}
	if status, _ := c.get("/s/nachbar/" + other); status != http.StatusOK {
		t.Fatalf("a second link of the same neighbor shares the budget: %d", status)
	}
	if got := misses(); got != missesBefore {
		t.Fatalf("valid hits recorded as share misses: %d -> %d", missesBefore, got)
	}
}
