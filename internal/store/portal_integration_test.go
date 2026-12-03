//go:build integration

package store_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

var portalAll = store.PortalPermissions{Jobs: true, Contact: true, Usage: true}

// TestReadPortalAccountIntegration pins the figures of the portal overview:
// the paid total, the year's balance and the open rest of every invoice
// belong to one account state, payments settle the oldest invoice first, work
// booked after the last invoice is part of the balance but of no invoice, and
// the read changes nothing.
func TestReadPortalAccountIntegration(t *testing.T) {
	f := newMultiAllocationFixture(t) // invoices over 100 and 200
	yearOf := func(neighborID int64) store.PortalAccountYear {
		t.Helper()
		years, err := f.store.ReadPortalAccount(t.Context(), neighborID)
		if err != nil {
			t.Fatal(err)
		}
		for _, year := range years {
			if year.YearID == f.yearID {
				return year
			}
		}
		t.Fatalf("portal account lacks year %d: %+v", f.yearID, years)
		return store.PortalAccountYear{}
	}
	open := yearOf(f.neighborID)
	if !open.PaidAmount.IsZero() || !open.Remaining.Equal(dec("300")) || open.Paid || open.Credit ||
		len(open.Invoices) != 2 || !open.Invoices[0].Remaining.Equal(dec("100")) || !open.Invoices[1].Remaining.Equal(dec("200")) {
		t.Fatalf("unpaid account = %+v", open)
	}

	addMultiAllocationWork(t, f.store, f.yearID, f.neighborID, "50")
	if err := f.store.AddPayment(t.Context(), f.yearID, f.neighborID, dec("150"), day(2026, 9, 11), "", "bank"); err != nil {
		t.Fatal(err)
	}
	before := invoiceSourceState(t, f.pool)
	part := yearOf(f.neighborID)
	if !part.PaidAmount.Equal(dec("150")) || !part.Remaining.Equal(dec("200")) || part.Paid || part.Credit {
		t.Fatalf("partly paid year: paid=%s remaining=%s paid flag=%v credit=%v", part.PaidAmount, part.Remaining, part.Paid, part.Credit)
	}
	if len(part.Invoices) != 2 || part.Invoices[0].ID != f.first.ID || !part.Invoices[0].Remaining.IsZero() ||
		part.Invoices[1].ID != f.second.ID || !part.Invoices[1].Remaining.Equal(dec("150")) {
		t.Fatalf("partly paid invoices = %+v", part.Invoices)
	}
	if remaining, err := f.store.AccountRemaining(t.Context(), f.yearID, f.neighborID); err != nil || !remaining.Equal(part.Remaining) {
		t.Fatalf("portal balance %s differs from the settling balance %s (err=%v)", part.Remaining, remaining, err)
	}
	if after := invoiceSourceState(t, f.pool); !reflect.DeepEqual(before, after) {
		t.Fatal("reading the portal account changed financial rows")
	}

	if err := f.store.AddPayment(t.Context(), f.yearID, f.neighborID, dec("250"), day(2026, 9, 12), "", "bank"); err != nil {
		t.Fatal(err)
	}
	credit := yearOf(f.neighborID)
	if !credit.Remaining.Equal(dec("-50")) || credit.Paid || !credit.Credit ||
		!credit.Invoices[0].Remaining.IsZero() || !credit.Invoices[1].Remaining.IsZero() {
		t.Fatalf("overpaid account = %+v", credit)
	}

	if years, err := f.store.ReadPortalAccount(t.Context(), -1); err != nil || len(years) != 0 {
		t.Fatalf("account of an unknown neighbor = %+v, %v", years, err)
	}
}

// TestPortalShareGuardsIntegration pins the store-side guards of the portal
// link: an expired link resolves to nothing, the operator's own look at a new
// link is not a use, page views are logged once per hour, feedback needs a
// live link of the same neighbor and a year or invoice of theirs, and
// revocation is scoped to the neighbor.
func TestPortalShareGuardsIntegration(t *testing.T) {
	f := newMultiAllocationFixture(t)
	ctx := t.Context()
	future := time.Now().Add(24 * time.Hour)

	if _, err := f.store.CreatePortalShare(ctx, "nobody", f.neighborID+1_000_000, future, portalAll, "test"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("link for an unknown neighbor: err=%v, want ErrNotFound", err)
	}
	if _, err := f.store.CreatePortalShare(ctx, "expired", f.neighborID, time.Now().Add(-time.Minute), portalAll, "test"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := f.store.ResolvePortalShare(ctx, "expired"); err != nil || ok {
		t.Fatalf("expired link resolved: ok=%v err=%v", ok, err)
	}
	id, err := f.store.CreatePortalShare(ctx, "live", f.neighborID, future, store.PortalPermissions{Jobs: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if owner, ok, err := f.store.PortalShareNeighbor(ctx, "live"); err != nil || !ok || owner != f.neighborID {
		t.Fatalf("owner lookup: owner=%d ok=%v err=%v", owner, ok, err)
	}
	if links, err := f.store.ListPortalShares(ctx, f.neighborID); err != nil || len(links) != 1 || links[0].LastUsedAt != nil {
		t.Fatalf("the operator's lookup counted as a use: %+v err=%v", links, err)
	}
	share, ok, err := f.store.ResolvePortalShare(ctx, "live")
	if err != nil || !ok || share.ID != id || share.NeighborID != f.neighborID || !share.Jobs || share.Contact || share.Usage {
		t.Fatalf("live link: %+v ok=%v err=%v", share, ok, err)
	}
	if links, err := f.store.ListPortalShares(ctx, f.neighborID); err != nil || len(links) != 1 || links[0].LastUsedAt == nil {
		t.Fatalf("resolve did not stamp the use: %+v err=%v", links, err)
	}
	if all, err := f.store.ListAllPortalShares(ctx, f.neighborID); err != nil || len(all) != 2 {
		t.Fatalf("export list = %d links, err=%v; want the expired one too", len(all), err)
	}

	for range 3 {
		if err := f.store.RecordPortalEvent(ctx, id, f.neighborID, "access"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.RecordPortalEvent(ctx, id, f.neighborID, "download"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RecordPortalEvent(ctx, id, f.neighborID, "request"); err == nil {
		t.Fatal("a request event was accepted without a request")
	}
	if err := f.store.RecordPortalEvent(ctx, id, f.neighborID+1, "access"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("event for another neighbor: err=%v, want ErrNotFound", err)
	}
	if events, err := f.store.ListPortalEvents(ctx, f.neighborID, 0); err != nil || len(events) != 2 {
		t.Fatalf("events = %+v err=%v; want one access and one download", events, err)
	}

	if err := f.store.CreatePortalStatementFeedback(ctx, id, f.neighborID, f.yearID+1_000_000, "confirmed", "", decimal.NullDecimal{}, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("statement feedback for a foreign year: err=%v, want ErrNotFound", err)
	}
	if err := f.store.CreatePortalStatementFeedback(ctx, id, f.neighborID, f.yearID, "disputed", "Zeile", decimal.NullDecimal{}, "Einwand"); err != nil {
		t.Fatal(err)
	}
	if feedback, err := f.store.ListStatementFeedback(ctx, f.neighborID, f.yearID); err != nil || len(feedback) != 1 || feedback[0].Message != "Einwand" {
		t.Fatalf("portal feedback missing from the account: %+v err=%v", feedback, err)
	}
	if err := f.store.CreatePortalInvoiceFeedback(ctx, id, f.first.ID, f.neighborID, "stale-hash", "confirmed", nil, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("invoice feedback against a stale snapshot: err=%v, want ErrNotFound", err)
	}
	if err := f.store.CreatePortalInvoiceFeedback(ctx, id, f.first.ID, f.neighborID, f.first.Content.Hash, "confirmed", nil, ""); err != nil {
		t.Fatal(err)
	}
	if feedback, err := f.store.ListBelegFeedback(ctx, f.neighborID, f.yearID); err != nil || len(feedback) != 1 || feedback[0].InvoiceID != f.first.ID {
		t.Fatalf("portal invoice feedback missing: %+v err=%v", feedback, err)
	}
	// One allowance covers statements and invoices of the link together.
	for i := 2; i < 20; i++ {
		if err := f.store.CreatePortalStatementFeedback(ctx, id, f.neighborID, f.yearID, "confirmed", "", decimal.NullDecimal{}, ""); err != nil {
			t.Fatalf("feedback %d: %v", i, err)
		}
	}
	if err := f.store.CreatePortalInvoiceFeedback(ctx, id, f.first.ID, f.neighborID, f.first.Content.Hash, "confirmed", nil, ""); !errors.Is(err, store.ErrFeedbackLimit) {
		t.Fatalf("21st feedback: err=%v, want ErrFeedbackLimit", err)
	}

	if revoked, err := f.store.RevokePortalShare(ctx, id, f.neighborID+1); err != nil || revoked {
		t.Fatalf("revoke through another neighbor: revoked=%v err=%v", revoked, err)
	}
	if revoked, err := f.store.RevokePortalShare(ctx, id, f.neighborID); err != nil || !revoked {
		t.Fatalf("revoke: revoked=%v err=%v", revoked, err)
	}
	if _, ok, err := f.store.ResolvePortalShare(ctx, "live"); err != nil || ok {
		t.Fatalf("revoked link resolved: ok=%v err=%v", ok, err)
	}
	if err := f.store.RecordPortalEvent(ctx, id, f.neighborID, "access"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("event on a revoked link: err=%v, want ErrNotFound", err)
	}
	// What the neighbor said stays with the account after the link is gone.
	if feedback, err := f.store.ListStatementFeedback(ctx, f.neighborID, f.yearID); err != nil || len(feedback) != 19 {
		t.Fatalf("feedback after revoke = %d err=%v, want 19", len(feedback), err)
	}
}

// TestPortalRequestLifecycleIntegration walks a job request through the
// states the operator and the neighbor can move it to, and pins that only the
// link's own neighbor and permissions can file or answer.
func TestPortalRequestLifecycleIntegration(t *testing.T) {
	st, pool, yearID, neighborID, entryID := invoiceFixture(t, false)
	ctx := t.Context()
	future := time.Now().Add(24 * time.Hour)
	readOnly, err := st.CreatePortalShare(ctx, "read-only", neighborID, future, store.PortalPermissions{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	share, err := st.CreatePortalShare(ctx, "full", neighborID, future, portalAll, "test")
	if err != nil {
		t.Fatal(err)
	}
	from := time.Now().AddDate(0, 0, 3).Truncate(24 * time.Hour)
	job := store.PortalRequest{
		Kind: store.PortalKindJob, YearID: &yearID, ItemLabel: "Kreiselegge", DateFrom: &from,
		Rate:  decimal.NewNullDecimal(decimal.RequireFromString("90.30")),
		Hours: decimal.NewNullDecimal(decimal.RequireFromString("4.5")), FieldLabel: "Hofacker", Note: "Tor ist offen",
	}
	for _, kind := range []string{store.PortalKindJob, store.PortalKindContact, store.PortalKindUsage} {
		req := job
		req.Kind = kind
		if _, err := st.CreatePortalRequest(ctx, readOnly, neighborID, req); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s request through a link without the right: err=%v, want ErrNotFound", kind, err)
		}
	}
	if _, err := st.CreatePortalRequest(ctx, share, neighborID+1, job); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("request for another neighbor: err=%v, want ErrNotFound", err)
	}
	foreignField := int64(1 << 40)
	job.FieldID = &foreignField
	id, err := st.CreatePortalRequest(ctx, share, neighborID, job)
	if err != nil {
		t.Fatal(err)
	}
	req, err := st.GetPortalRequest(ctx, id)
	if err != nil || req.Status != store.PortalOpen || req.FieldID != nil || req.FieldLabel != "Hofacker" ||
		req.NeighborName == "" || !req.Estimate().Valid || !req.Estimate().Decimal.Equal(decimal.RequireFromString("406.35")) {
		t.Fatalf("stored request = %+v err=%v", req, err)
	}
	if open, err := st.OpenPortalRequestCount(ctx); err != nil || open != 1 {
		t.Fatalf("open count = %d err=%v", open, err)
	}

	// Requests that wait for the operator are offered as notifications.
	editorID, err := st.CreateUser(ctx, "portal-editor", "portal-editor-password-1", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RefreshNotifications(ctx); err != nil {
		t.Fatal(err)
	}
	notes, err := st.ListNotifications(ctx, editorID, 100)
	if err != nil || len(notes) != 1 || notes[0].Kind != "request" || !strings.HasPrefix(notes[0].Href, "/anfragen?anfrage=") {
		t.Fatalf("request notification: %+v err=%v", notes, err)
	}

	if _, err := st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionPropose}); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("proposal without a time: err=%v", err)
	}
	if _, err := st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionAsk}); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("empty question: err=%v", err)
	}
	if _, err := st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionDecline}); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("decline without a reason: err=%v", err)
	}
	req, err = st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionPropose, ProposedAt: "2027-03-10 08:00", Note: "Passt das?", By: "op"})
	if err != nil || req.Status != store.PortalProposed || req.ProposedAt == nil || req.ProposedAt.Format("2006-01-02 15:04") != "2027-03-10 08:00" || !req.AwaitsNeighbor() {
		t.Fatalf("proposal = %+v err=%v", req, err)
	}

	// rev is the state a reply form would carry right now.
	rev := func() int64 {
		t.Helper()
		current, err := st.GetPortalRequest(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return current.Revision
	}
	// The operator replaces the appointment while the neighbor still has the
	// first one on screen: accepting from that page must not agree to the new one.
	stale := req.Revision
	if req, err = st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionPropose, ProposedAt: "2027-03-12 08:00", By: "op"}); err != nil || req.Revision != stale+1 {
		t.Fatalf("replaced proposal = %+v err=%v", req, err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, stale, store.PortalReplyAccept, ""); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("acceptance of a replaced appointment: err=%v, want ErrPortalRequestState", err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, 0, store.PortalReplyAccept, ""); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("acceptance without a revision: err=%v, want ErrPortalRequestState", err)
	}
	if req, err = st.GetPortalRequest(ctx, id); err != nil || req.Status != store.PortalProposed || req.ProposedAt.Format("2006-01-02") != "2027-03-12" {
		t.Fatalf("after the refused acceptance: %+v err=%v", req, err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID+1, id, rev(), store.PortalReplyAccept, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reply as another neighbor: err=%v, want ErrNotFound", err)
	}
	// A link that may not ask for work may not agree to an appointment either.
	if err := st.ReplyPortalRequest(ctx, readOnly, neighborID, id, rev(), store.PortalReplyAccept, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("reply through a link without the right: err=%v, want ErrNotFound", err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, rev(), store.PortalReplyAnswer, "Ja"); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("answer to a proposal: err=%v", err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, rev(), store.PortalReplyCounter, ""); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("empty counter-proposal: err=%v", err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, rev(), store.PortalReplyCounter, "Lieber Donnerstag"); err != nil {
		t.Fatal(err)
	}
	if req, err = st.GetPortalRequest(ctx, id); err != nil || req.Status != store.PortalOpen || req.NeighborReply != "Lieber Donnerstag" {
		t.Fatalf("after the counter-proposal: %+v err=%v", req, err)
	}
	// The reply changes the request, so it notifies again.
	if err := st.RefreshNotifications(ctx); err != nil {
		t.Fatal(err)
	}
	if notes, err := st.ListNotifications(ctx, editorID, 100); err != nil || len(notes) != 2 {
		t.Fatalf("notifications after the reply = %d err=%v, want 2", len(notes), err)
	}
	// A question withdraws the appointment that was on the table.
	if req, err = st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionAsk, Note: "Vormittag oder Nachmittag?"}); err != nil || req.ProposedAt != nil {
		t.Fatalf("question after a proposal: %+v err=%v, want no appointment left", req, err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, rev(), store.PortalReplyAccept, ""); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("accepting a question: err=%v", err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, rev(), store.PortalReplyAnswer, "Vormittag"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionPropose, ProposedAt: "2027-03-11 08:00"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, rev(), store.PortalReplyAccept, "ignored"); err != nil {
		t.Fatal(err)
	}
	if req, err = st.GetPortalRequest(ctx, id); err != nil || req.Status != store.PortalAgreed || req.NeighborReply != "" || req.Closed() {
		t.Fatalf("after the acceptance: %+v err=%v", req, err)
	}
	// An accepted appointment is the operator's turn again and says so.
	if err := st.RefreshNotifications(ctx); err != nil {
		t.Fatal(err)
	}
	notes, err = st.ListNotifications(ctx, editorID, 100)
	if err != nil || len(notes) != 3 || !slices.ContainsFunc(notes, func(n store.Notification) bool { return n.Title == "Termin zugesagt" }) {
		t.Fatalf("notifications after the acceptance: %+v err=%v, want 3 with the acceptance", notes, err)
	}

	// A booking of another neighbor is never linked to the request.
	foreignEntry := int64(1 << 40)
	other, err := st.CreatePortalRequest(ctx, share, neighborID, store.PortalRequest{Kind: store.PortalKindUsage, ItemLabel: "Grubber",
		MeterStart: decimal.NewNullDecimal(decimal.RequireFromString("1284.5")), MeterEnd: decimal.NewNullDecimal(decimal.RequireFromString("1288")),
		Hours: decimal.NewNullDecimal(decimal.RequireFromString("3.5"))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DecidePortalRequest(ctx, other, store.PortalDecision{Action: store.PortalActionPropose, ProposedAt: "2027-03-11 08:00"}); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("appointment for a usage report: err=%v", err)
	}
	if req, err = st.DecidePortalRequest(ctx, other, store.PortalDecision{Action: store.PortalActionDone, EntryID: &foreignEntry, By: "op"}); err != nil || req.EntryID != nil || !req.Closed() || !req.MeterHours().Equal(decimal.RequireFromString("3.5")) {
		t.Fatalf("usage report closed with a foreign booking: %+v err=%v", req, err)
	}
	if req, err = st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionDone, EntryID: &entryID, By: "op"}); err != nil || req.Status != store.PortalDone || req.EntryID == nil || *req.EntryID != entryID || req.DecidedBy != "op" || req.DecidedAt == nil {
		t.Fatalf("closed with its booking: %+v err=%v", req, err)
	}
	if _, err := st.DecidePortalRequest(ctx, id, store.PortalDecision{Action: store.PortalActionDecline, Note: "zu spät"}); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("deciding a closed request: err=%v", err)
	}
	if err := st.ReplyPortalRequest(ctx, share, neighborID, id, rev(), store.PortalReplyAccept, ""); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("reply to a closed request: err=%v", err)
	}
	if _, err := st.DecidePortalRequest(ctx, 1<<40, store.PortalDecision{Action: store.PortalActionDone}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown request: err=%v", err)
	}
	// Deleting the booking keeps the request and only drops the link to it.
	if _, err := pool.ExecContext(ctx, `DELETE FROM entries WHERE id = $1`, entryID); err != nil {
		t.Fatal(err)
	}
	if req, err = st.GetPortalRequest(ctx, id); err != nil || req.EntryID != nil || req.Status != store.PortalDone {
		t.Fatalf("after deleting the booking: %+v err=%v", req, err)
	}

	counts, err := st.CountPortalRequests(ctx)
	if err != nil || counts.Undecided != 0 {
		t.Fatalf("counts = %+v err=%v", counts, err)
	}
	closed, err := st.ListPortalRequests(ctx, store.PortalRequestFilter{Closed: true, Kind: store.PortalKindJob, NeighborID: neighborID})
	if err != nil || len(closed) != 1 || closed[0].ID != id {
		t.Fatalf("closed job requests = %+v err=%v", closed, err)
	}
	if mine, err := st.ListNeighborPortalRequests(ctx, neighborID, 0); err != nil || len(mine) != 2 {
		t.Fatalf("neighbor's requests = %d err=%v", len(mine), err)
	}
	// The access log holds one entry per request and reply.
	events, err := st.ListPortalEvents(ctx, neighborID, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, e := range events {
		seen[e.Event]++
	}
	if seen["request"] != 2 || seen["reply"] != 3 {
		t.Fatalf("events = %v, want 2 requests and 3 replies", seen)
	}
}

// TestPortalContactAndLimitsIntegration pins that proposed contact data
// reaches the master data only by the operator's choice per field, that the
// daily allowance of a link holds, and that anonymizing the neighbor removes
// everything the portal stored.
func TestPortalContactAndLimitsIntegration(t *testing.T) {
	st, pool, _, neighborID := scratchBookingFixtureYear(t, 2026)
	ctx := t.Context()
	future := time.Now().Add(24 * time.Hour)
	if _, err := pool.ExecContext(ctx, `UPDATE neighbors SET email = 'alt@example.invalid', address = 'Alte Gasse 1' WHERE id = $1`, neighborID); err != nil {
		t.Fatal(err)
	}
	share, err := st.CreatePortalShare(ctx, "contact", neighborID, future, portalAll, "test")
	if err != nil {
		t.Fatal(err)
	}
	contact := store.PortalRequest{Kind: store.PortalKindContact, ItemLabel: "Kontaktdaten", NewEmail: "neu@example.invalid", NewAddress: "Neue Gasse 2"}
	id, err := st.CreatePortalRequest(ctx, share, neighborID, contact)
	if err != nil {
		t.Fatal(err)
	}
	read := func() (email, address string) {
		t.Helper()
		if err := pool.QueryRowContext(ctx, `SELECT email, address FROM neighbors WHERE id = $1`, neighborID).Scan(&email, &address); err != nil {
			t.Fatal(err)
		}
		return email, address
	}
	if email, address := read(); email != "alt@example.invalid" || address != "Alte Gasse 1" {
		t.Fatalf("filing the request changed master data: %q / %q", email, address)
	}
	if _, err := st.ApplyPortalContact(ctx, id, false, false, "op"); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("apply with nothing chosen: err=%v", err)
	}
	if req, err := st.GetPortalRequest(ctx, id); err != nil || req.Closed() {
		t.Fatalf("an empty apply closed the request: %+v err=%v", req, err)
	}
	change, err := st.ApplyPortalContact(ctx, id, false, true, "op")
	if err != nil || change.Email || !change.Address || change.OldAddress != "Alte Gasse 1" || change.NewAddress != "Neue Gasse 2" || change.NeighborID != neighborID {
		t.Fatalf("apply = %+v err=%v", change, err)
	}
	if email, address := read(); email != "alt@example.invalid" || address != "Neue Gasse 2" {
		t.Fatalf("after applying the address only: %q / %q", email, address)
	}
	if req, err := st.GetPortalRequest(ctx, id); err != nil || req.Status != store.PortalDone || req.AppliedFields != "address" || req.DecidedBy != "op" {
		t.Fatalf("applied request = %+v err=%v", req, err)
	}
	if _, err := st.ApplyPortalContact(ctx, id, true, false, "op"); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("second apply: err=%v", err)
	}
	job, err := st.CreatePortalRequest(ctx, share, neighborID, store.PortalRequest{Kind: store.PortalKindJob, ItemLabel: "Sonstige Arbeit", Note: "Hecke"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPortalContact(ctx, job, true, true, "op"); !errors.Is(err, store.ErrPortalRequestState) {
		t.Fatalf("contact apply on a job request: err=%v", err)
	}
	if _, err := st.ApplyPortalContact(ctx, 1<<40, true, true, "op"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("contact apply on an unknown request: err=%v", err)
	}

	// Ten requests per link and day; the two above count.
	for i := 2; i < 10; i++ {
		if _, err := st.CreatePortalRequest(ctx, share, neighborID, contact); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, err := st.CreatePortalRequest(ctx, share, neighborID, contact); !errors.Is(err, store.ErrPortalRequestLimit) {
		t.Fatalf("11th request of the day: err=%v, want ErrPortalRequestLimit", err)
	}
	// A second link does not lift the cap on undecided requests per neighbor.
	if _, err := pool.ExecContext(ctx, `
		INSERT INTO neighbor_portal_requests (neighbor_id, kind, item_label)
		SELECT $1, 'job', 'Füllung' FROM generate_series(1, 21)`, neighborID); err != nil {
		t.Fatal(err)
	}
	second, err := st.CreatePortalShare(ctx, "second", neighborID, future, portalAll, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePortalRequest(ctx, second, neighborID, contact); !errors.Is(err, store.ErrPortalRequestLimit) {
		t.Fatalf("31st undecided request: err=%v, want ErrPortalRequestLimit", err)
	}

	if err := st.AnonymizeNeighbor(ctx, neighborID); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"neighbor_portal_shares", "neighbor_portal_events", "neighbor_portal_requests"} {
		var left int
		if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE neighbor_id = $1`, neighborID).Scan(&left); err != nil || left != 0 {
			t.Fatalf("%s survived anonymization: %d rows, err=%v", table, left, err)
		}
	}
	if _, err := st.CreatePortalShare(ctx, "after", neighborID, future, portalAll, "test"); !errors.Is(err, store.ErrNeighborAnonymized) {
		t.Fatalf("link for an anonymized neighbor: err=%v, want ErrNeighborAnonymized", err)
	}
}
