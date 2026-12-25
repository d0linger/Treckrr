//go:build integration

package server

import (
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/web"
)

// sharedBooking is the shared editor's form for a rig booking with n people.
func (e *itEnv) sharedBooking(date string, people int) url.Values {
	v := url.Values{"booking_form_version": {"3"}, "booking_kind": {"equipment"}, "booking_direction": {"out"},
		"year_id": {itoa64(e.yearID64)}, "neighbor_id": {itoa64(e.neighborID)}, "entry_date": {date}, "mode": {"gespann"},
		"gespann_id": {itoa64(e.gespannID)}, "hours": {"2"}, "task_label": {"Mähen"}, "idempotency_key": {e.uname + date}}
	for i := range people {
		v.Add("person_row_id", "")
		v.Add("person_id", "")
		v.Add("person_name", fmt.Sprintf("Helfer %d", i+1))
		v.Add("person_hours", "2")
		v.Add("person_rate", "20")
		v.Add("person_state", "active")
	}
	return v
}

// auditDetails returns the details recorded for one entity since the test began.
func (e *itEnv) auditDetails(action, entity string, id int64) []string {
	e.t.Helper()
	rows, err := e.pool.QueryContext(e.ctx, `SELECT detail FROM audit_log
		WHERE action=$1 AND entity=$2 AND entity_id=$3 AND username=$4 ORDER BY id`, action, entity, itoa64(id), e.uname)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *itEnv) bookings() []models.Entry {
	e.t.Helper()
	entries, err := e.st.ListEntries(e.ctx, e.neighborID, e.yearID64)
	if err != nil {
		e.t.Fatal(err)
	}
	slices.SortFunc(entries, func(a, b models.Entry) int { return int(a.ID - b.ID) })
	return entries
}

// TestSharedFormAuditIntegration proves that the shared editor leaves a § 132
// BAO trail for every row it creates or changes, whatever the group size.
func TestSharedFormAuditIntegration(t *testing.T) {
	e := newItEnv(t)
	e.post("/entries", e.sharedBooking("2026-06-01", 0))
	e.post("/entries", e.sharedBooking("2026-06-02", 1))
	entries := e.bookings()
	if len(entries) != 3 {
		t.Fatalf("bookings = %d, want 3", len(entries))
	}
	for i, want := range []string{"2.00 h × 46.00 = 92.00 €", "2.00 h × 46.00 = 92.00 €", "Mannstunden (verknüpft), 2 h × 20.00 = 40.00 €"} {
		if got := e.auditDetails("create", "entry", entries[i].ID); len(got) != 1 || !strings.Contains(got[0], want) {
			t.Errorf("booking %d created with audit %q, want one row with %q", i, got, want)
		}
	}
	e.post("/entries", e.sharedBooking("2026-06-02", 1))
	if n := len(e.bookings()); n != 3 {
		t.Fatalf("a repeated form stored %d bookings, want 3", n)
	}

	helper := entries[2]
	e.post(fmt.Sprintf("/entries/%d/update", helper.ID), url.Values{
		"booking_form_version": {"3"}, "booking_kind": {"labor"}, "booking_direction": {"out"},
		"entry_date": {"2026-06-02"}, "hours": {"9"}, "task_label": {"Mannstunden Helfer 1"},
		"person_row_id": {itoa64(helper.ID)}, "person_id": {""}, "person_name": {"Helfer 1"},
		"person_hours": {"9"}, "person_rate": {"33"}, "person_state": {"active"},
	})
	if got := e.auditDetails("update", "entry", helper.ID); len(got) != 1 || !strings.Contains(got[0], "40.00 €") || !strings.Contains(got[0], "297.00 €") {
		t.Errorf("helper edit audit = %q, want one row with old and new cost", got)
	}

	claim := e.sharedBooking("2026-06-03", 0)
	claim.Set("booking_direction", "in")
	claim.Set("booking_kind", "quantity")
	claim.Set("unit", "ha")
	claim.Set("quantity", "2")
	claim.Set("unit_price", "10")
	e.post("/entries", claim)
	ledger, err := e.st.ListNeighborLedger(e.ctx, e.yearID64, e.neighborID)
	if err != nil || len(ledger) != 1 {
		t.Fatalf("ledger = %d rows, %v", len(ledger), err)
	}
	id := ledger[0].ID
	e.post(fmt.Sprintf("/ledger/%d/void", id), url.Values{"voided": {"true"}})
	claim.Set("quantity", "7")
	claim.Del("idempotency_key")
	e.post(fmt.Sprintf("/ledger/%d/update", id), claim)
	want := "structured; before{amount=-20.00; posting_date=2026-06-03; voided=true} after{amount=-70.00; posting_date=2026-06-03; voided=true}"
	if got := e.auditDetails("ledger_update", "ledger", id); !slices.Equal(got, []string{want}) {
		t.Errorf("ledger edit audit = %q, want %q", got, want)
	}
}

// TestSharedFormConcurrentSubmitIntegration sends one form several times at
// once, as a double tap or an offline retry does.
func TestSharedFormConcurrentSubmitIntegration(t *testing.T) {
	e := newItEnv(t)
	form := e.sharedBooking("2026-06-01", 1)
	form.Set("csrf_token", e.csrf("/"))
	done := make(chan string, 4)
	for range cap(done) {
		go func() {
			req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, e.srv.URL+"/entries", strings.NewReader(form.Encode()))
			if err != nil {
				done <- err.Error()
				return
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-Offline-Replay", "1")
			resp, err := e.client.Do(req)
			if err != nil {
				done <- err.Error()
				return
			}
			_ = resp.Body.Close()
			done <- resp.Status
		}()
	}
	for range cap(done) {
		if status := <-done; !strings.HasPrefix(status, "2") {
			t.Errorf("submit answered %s", status)
		}
	}
	if n := len(e.bookings()); n != 2 {
		t.Fatalf("one form stored %d bookings, want the machine and one helper", n)
	}
}

// confirmedLinks returns the linked bookings that the page's form for action
// sends along when the operator confirms.
func (e *itEnv) confirmedLinks(action string) string {
	e.t.Helper()
	_, form, ok := strings.Cut(e.get(neighborBookingsURL(e.neighborID, e.yearID64)), `action="`+action+`"`)
	if !ok {
		e.t.Fatalf("no form for %s", action)
	}
	form, _, _ = strings.Cut(form, "</form>")
	return extractValue(e.t, form, "linked")
}

// TestLinkedBookingsCascadeIntegration checks that the confirm dialog names
// every booking that the action then changes, and that each one is audited.
func TestLinkedBookingsCascadeIntegration(t *testing.T) {
	e := newItEnv(t)
	e.post("/entries", e.sharedBooking("2026-06-01", 2))
	entries := e.bookings()
	if len(entries) != 3 {
		t.Fatalf("bookings = %d, want 3", len(entries))
	}
	page := neighborBookingsURL(e.neighborID, e.yearID64)
	const people = "Verknüpfte Buchungen (Mannstunden Helfer 1 · 2 h, Mannstunden Helfer 2 · 2 h) ebenfalls "
	body := e.get(page)
	for _, want := range []string{people + "stornieren", people + "löschen",
		"Verknüpfte Buchungen (Mähen · 2 h, Mannstunden Helfer 2 · 2 h) ebenfalls stornieren",
		"＋ Mannstunden Helfer 1 · 2 h", "＋ Mannstunden Helfer 2 · 2 h"} {
		if !strings.Contains(body, want) {
			t.Errorf("booking page does not offer %q", want)
		}
	}
	active := func() (n int) {
		for _, b := range e.bookings() {
			if !b.Voided {
				n++
			}
		}
		return n
	}
	path := fmt.Sprintf("/entries/%d", entries[0].ID)
	// Between opening the page and confirming, someone takes a helper out.
	stale, staleDelete := e.confirmedLinks(path+"/void"), e.confirmedLinks(path+"/delete")
	helper := fmt.Sprintf("/entries/%d/void", entries[2].ID)
	e.post(helper, url.Values{"voided": {"true"}})
	body = e.post(path+"/void", url.Values{"voided": {"true"}, "cascade": {"1"}, "linked": {stale}})
	if active() != 2 || !strings.Contains(body, msgLinkedChanged) {
		t.Fatalf("a changed group was voided unseen: %d active", active())
	}
	e.post(helper, url.Values{"voided": {"false"}})
	if body = e.post(path+"/delete", url.Values{"cascade": {"1"}}); len(e.bookings()) != 3 || !strings.Contains(body, msgLinkedChanged) {
		t.Fatal("linked bookings were deleted without being named")
	}
	body = e.post(path+"/void", url.Values{"voided": {"true"}, "cascade": {"1"}, "reason": {"Regen"}, "linked": {e.confirmedLinks(path + "/void")}})
	if active() != 0 || !strings.Contains(body, "Buchung und 2 verknüpfte Buchungen storniert.") {
		t.Fatalf("%d bookings still active after voiding the group", active())
	}
	body = e.post(path+"/void", url.Values{"voided": {"true"}, "cascade": {"1"}, "reason": {"Sturm"}})
	if !strings.Contains(body, "Die Buchung ist bereits storniert.") {
		t.Error("a repeated void reports a change")
	}
	if body = e.get(page); !strings.Contains(body, "ebenfalls wiederherstellen") {
		t.Error("restoring the group is not offered")
	}
	e.post(path+"/void", url.Values{"voided": {"false"}, "cascade": {"1"}, "linked": {e.confirmedLinks(path + "/void")}})
	if active() != 3 {
		t.Fatalf("%d of 3 bookings active after restoring the group", active())
	}
	e.post(path+"/delete", url.Values{"cascade": {"1"}, "linked": {staleDelete}})
	if n := len(e.bookings()); n != 0 {
		t.Fatalf("%d bookings left after deleting the group", n)
	}
	for _, entry := range entries {
		for _, action := range []string{"void", "unvoid", "delete"} {
			want := 1
			if entry.ID == entries[2].ID && action != "delete" {
				want = 2 // once on its own, once with the group
			}
			if got := e.auditDetails(action, "entry", entry.ID); len(got) != want {
				t.Errorf("%s of booking %d audited %d times, want %d", action, entry.ID, len(got), want)
			}
		}
	}
}

// TestRestoreKeepsHelpersOutIntegration goes through the edit form, which always
// submits every person: a restored booking brings back exactly the people that
// were voided with it.
func TestRestoreKeepsHelpersOutIntegration(t *testing.T) {
	for name, tc := range map[string]struct {
		before string // void reason of helper 2 before the edit, "-" for none
		state  string // what the edit form says about helper 2
		reason string // reason for voiding the whole booking
		back   bool   // whether helper 2 is active after the restore
	}{
		"removed in the form":              {"-", "remove", "", false},
		"canceled in the form":             {"-", "void", "Regen", false},
		"voided alone, then an edit":       {"krank", "void", "", false},
		"voided alone without a reason":    {"", "void", "", false},
		"voided alone for the same reason": {"Regen", "void", "Regen", false},
		"voided alone, removed afterwards": {"Regen", "remove", "Regen", false},
		"restored in the form":             {"krank", "active", "", true},
		"voided together":                  {"-", "active", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newItEnv(t)
			e.post("/entries", e.sharedBooking("2026-06-01", 2))
			entries := e.bookings()
			void := func(id int64, form url.Values) { e.post(fmt.Sprintf("/entries/%d/void", id), form) }
			edit := func(states ...string) {
				t.Helper()
				form := e.sharedBooking("2026-06-01", 2)
				form.Del("idempotency_key")
				form["person_row_id"] = []string{itoa64(entries[1].ID), itoa64(entries[2].ID)}
				form["person_state"] = states
				if body := e.post(fmt.Sprintf("/entries/%d/update", entries[0].ID), form); !strings.Contains(body, "Buchung und Personen aktualisiert.") {
					t.Fatal("the edit was refused")
				}
			}
			if tc.before != "-" {
				void(entries[2].ID, url.Values{"voided": {"true"}, "reason": {tc.before}})
			}
			edit("active", tc.state)
			path := fmt.Sprintf("/entries/%d/void", entries[0].ID)
			void(entries[0].ID, url.Values{"voided": {"true"}, "cascade": {"1"}, "reason": {tc.reason}, "linked": {e.confirmedLinks(path)}})
			edit("void", "void") // editing the voided booking keeps who belongs together
			restore := url.Values{"voided": {"false"}, "cascade": {"1"}, "linked": {e.confirmedLinks(path)}}
			void(entries[0].ID, restore)
			void(entries[0].ID, restore) // a double click reaches nobody else
			for i, b := range e.bookings() {
				if want := i < 2 || tc.back; b.Voided == want {
					t.Errorf("%s: voided = %v, reason %q", b.TaskLabel, b.Voided, b.VoidReason)
				}
			}
		})
	}
}

// TestEditKeepsOrphanedRigPriceIntegration: with tractor and load level deleted,
// saving the booking again must not price it as machines only.
func TestEditKeepsOrphanedRigPriceIntegration(t *testing.T) {
	e := newItEnv(t)
	e.post("/entries", e.sharedBooking("2026-06-01", 0))
	booked := e.bookings()[0]
	for part, id := range map[string]int64{"tractors": e.tractorID, "loadlevels": e.loadID, "machines": e.machineID} {
		page := e.post(fmt.Sprintf("/prices/%s/%d/delete", part, id), url.Values{"base_id": {itoa64(e.baseID64)}})
		if !strings.Contains(page, "Bitte zuerst dort ersetzen oder das Gespann löschen: IT-Gespann") {
			t.Errorf("%s: no message that a rig still uses it", part)
		}
	}
	// Rigs from before that check may still miss their tractor.
	if _, err := e.pool.ExecContext(e.ctx, `WITH gone AS (DELETE FROM load_levels WHERE id=$1)
		DELETE FROM tractors WHERE id=$2`, e.loadID, e.tractorID); err != nil {
		t.Fatal(err)
	}
	form := e.sharedBooking("2026-06-01", 0)
	form.Del("idempotency_key")
	refused := func(rig string) {
		t.Helper()
		for _, version := range []string{"3", ""} {
			form.Set("booking_form_version", version)
			body := html.UnescapeString(e.post(fmt.Sprintf("/entries/%d/update", booked.ID), form))
			for _, part := range []string{"Der Traktor oder die Belastungsstufe dieser Buchung wurde gelöscht.", "den bisherigen Satz (" + web.Money(booked.HourlyRate) + "/h)"} {
				if !strings.Contains(body, part) {
					t.Errorf("%s, form version %q: no message with %q", rig, version, part)
				}
			}
			if got := e.bookings()[0]; !got.Cost.Equal(booked.Cost) || got.TractorLabel != booked.TractorLabel {
				t.Fatalf("%s, form version %q: cost %s, tractor %q, want %s, %q", rig, version, got.Cost, got.TractorLabel, booked.Cost, booked.TractorLabel)
			}
		}
	}
	refused("rig without a tractor")
	// Who sells a tractor replaces it in the rig before deleting it.
	tractor, err := e.st.CreateTractor(e.ctx, e.baseID64, "IT-Neu", "Großtraktor", decimal.NewFromInt(200), 9)
	if err != nil {
		t.Fatal(err)
	}
	load, err := e.st.CreateLoadLevel(e.ctx, e.baseID64, "it-schwer", decimal.RequireFromString("0.5"), 9)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.UpdateGespann(e.ctx, e.baseID64, e.gespannID, "IT-Gespann", &tractor, &load, []int64{e.machineID}, 1); err != nil {
		t.Fatal(err)
	}
	refused("rig with another tractor")
	form.Set("booking_form_version", "3")
	form.Set("mode", "manual")
	form.Del("gespann_id")
	form.Set("tractor_id", itoa64(tractor))
	form.Set("load_level_id", itoa64(load))
	form.Set("machine_ids", itoa64(e.machineID))
	e.post(fmt.Sprintf("/entries/%d/update", booked.ID), form)
	if got := e.bookings()[0]; !strings.Contains(got.TractorLabel, "IT-Neu") {
		t.Errorf("the new tractor cannot be chosen for the booking: tractor %q", got.TractorLabel)
	}
}

// TestEditKeepsLostMachinePriceIntegration: a series whose machine was deleted
// books the price of its template without machine references. The form of such a
// booking has none selected, or its rig without the deleted one, and saving it
// dropped the share without a word.
func TestEditKeepsLostMachinePriceIntegration(t *testing.T) {
	e := newItEnv(t)
	two, rate := decimal.NewFromInt(2), decimal.NewFromInt(56)
	id, err := e.st.CreateEntry(e.ctx, &models.Entry{NeighborID: e.neighborID, BillingYearID: e.yearID64, GespannID: &e.gespannID,
		Date: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), TaskLabel: "Serie", Unit: "h", Hours: two, Quantity: two, HourlyRate: rate, UnitPrice: rate,
		Cost: two.Mul(rate), TractorID: &e.tractorID, LoadLevelID: &e.loadID, TractorLabel: "IT-T1", LoadLabel: "it-mittel", MachineLabels: "Schwader, Wender"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	form := e.sharedBooking("2026-06-01", 0)
	form.Del("idempotency_key")
	rig := maps.Clone(form)
	form.Del("gespann_id")
	form.Set("mode", "manual")
	form.Set("tractor_id", itoa64(e.tractorID))
	form.Set("load_level_id", itoa64(e.loadID))
	update := fmt.Sprintf("/entries/%d/update", id)
	for _, version := range []string{"3", ""} {
		for name, form := range map[string]url.Values{"same rig": rig, "no machine": form} {
			form.Set("booking_form_version", version)
			if body := html.UnescapeString(e.post(update, form)); !strings.Contains(body, "Schwader, Wender") || !strings.Contains(body, "fiele ihr Anteil weg") {
				t.Errorf("%s, form version %q: no message about the deleted machine", name, version)
			}
			if got := e.bookings()[0]; got.Cost.StringFixed(2) != "112.00" {
				t.Fatalf("%s, form version %q: the booking costs %s now", name, version, got.Cost)
			}
		}
	}
	form.Set("booking_form_version", "3")
	form.Set("machine_ids", itoa64(e.machineID))
	e.post(update, form)
	if got := e.bookings()[0]; got.Cost.StringFixed(2) != "92.00" {
		t.Errorf("with a machine selected again the booking costs %s, want 92.00", got.Cost)
	}
	// An agreed rate for somebody else's equipment is not a lost machine.
	free := e.sharedBooking("2026-06-02", 1)
	free.Del("gespann_id")
	free.Set("mode", "free")
	free.Set("partner_label", "Leihgerät")
	free.Set("partner_rate", "30")
	e.post("/entries", free)
	id = e.rowID(`SELECT id FROM entries WHERE billing_year_id=$1 AND machine_labels='Leihgerät'`, e.yearID64)
	form.Set("entry_date", "2026-06-02")
	form.Del("machine_ids")
	e.post(fmt.Sprintf("/entries/%d/update", id), form)
	if n := e.rowID(`SELECT count(*) FROM entries WHERE id=$1 AND tractor_id IS NOT NULL AND machine_labels=''`, id); n != 1 {
		t.Error("the tractor cannot replace the free text")
	}
}

// TestPostingKeepsLostEquipmentPriceIntegration: a service of the neighbor names
// its equipment by ID only. Deleted equipment is missing in the reopened form, and
// saving it dropped the share without a word.
func TestPostingKeepsLostEquipmentPriceIntegration(t *testing.T) {
	e := newItEnv(t)
	tractor, err := e.st.CreateTractor(e.ctx, e.baseID64, "IT-T9", "Leihtraktor", decimal.NewFromInt(100), 9)
	if err != nil {
		t.Fatal(err)
	}
	load, err := e.st.CreateLoadLevel(e.ctx, e.baseID64, "it-schwer", decimal.RequireFromString("0.5"), 9)
	if err != nil {
		t.Fatal(err)
	}
	var machines []string
	for _, name := range []string{"IT-Wender", "IT-Presse"} {
		id, err := e.st.CreateMachine(e.ctx, e.baseID64, name, decimal.NewFromInt(2), decimal.NewFromInt(5), "IT", 9, decimal.Zero)
		if err != nil {
			t.Fatal(err)
		}
		machines = append(machines, itoa64(id))
	}
	form := e.sharedBooking("2026-06-01", 0)
	form.Set("booking_direction", "in")
	form.Set("mode", "manual")
	form.Del("gespann_id")
	form.Set("tractor_id", itoa64(tractor))
	form.Set("load_level_id", itoa64(load))
	form["machine_ids"] = machines
	e.post("/entries", form)
	id := e.rowID(`SELECT id FROM neighbor_ledger WHERE billing_year_id=$1 AND booking IS NOT NULL`, e.yearID64)
	cents := func() int64 { return e.rowID(`SELECT (amount*100)::bigint FROM neighbor_ledger WHERE id=$1`, id) }
	full := cents()
	update := fmt.Sprintf("/ledger/%d/update", id)
	refused := func(what, message string) {
		t.Helper()
		if body := html.UnescapeString(e.post(update, form)); !strings.Contains(body, message) {
			t.Errorf("%s: no message with %q", what, message)
		}
		if got := cents(); got != full {
			t.Fatalf("%s: the posting has %d cents now, want %d", what, got, full)
		}
	}
	presse, _ := strconv.ParseInt(machines[1], 10, 64)
	if err := e.st.DeleteMachine(e.ctx, e.baseID64, presse); err != nil {
		t.Fatal(err)
	}
	form["machine_ids"] = machines[:1]
	refused("one machine deleted", "fiele ihr Anteil weg")
	refused("one machine deleted", "den bisherigen Satz ("+web.Money(decimal.New(-full/2, -2))+"/h)")
	if err := e.st.DeleteTractor(e.ctx, e.baseID64, tractor); err != nil {
		t.Fatal(err)
	}
	if err := e.st.DeleteLoadLevel(e.ctx, e.baseID64, load); err != nil {
		t.Fatal(err)
	}
	form.Set("tractor_id", "")
	form.Set("load_level_id", "")
	refused("tractor and load level deleted, too", "Der Traktor oder die Belastungsstufe dieser Buchung wurde gelöscht.")
	// The agreed rate keeps the price, and equipment chosen again has its own.
	form.Set("mode", "free")
	form.Set("partner_label", "Leihtraktor mit Wender und Presse")
	form.Set("partner_rate", "70")
	form.Set("note", "vereinbart")
	e.post(update, form)
	if got := cents(); got != -14000 {
		t.Errorf("with an agreed rate the posting has %d cents, want -14000", got)
	}
}

// TestPostingKeepsRigOfLostMachineIntegration: the rig of a neighbor's service got
// another machine for the deleted one. Nobody has chosen that one for the service.
func TestPostingKeepsRigOfLostMachineIntegration(t *testing.T) {
	e := newItEnv(t)
	machine := func(name string, cost int64) int64 {
		t.Helper()
		id, err := e.st.CreateMachine(e.ctx, e.baseID64, name, decimal.NewFromInt(2), decimal.NewFromInt(cost), "IT", 9, decimal.Zero)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	old, dear := machine("IT-Presse", 5), machine("IT-Großpresse", 50)
	form := e.sharedBooking("2026-06-01", 0)
	form.Set("booking_direction", "in")
	if err := e.st.UpdateGespann(e.ctx, e.baseID64, e.gespannID, "IT-Gespann", &e.tractorID, &e.loadID, []int64{e.machineID, old}, 1); err != nil {
		t.Fatal(err)
	}
	e.post("/entries", form)
	id := e.rowID(`SELECT id FROM neighbor_ledger WHERE billing_year_id=$1 AND booking IS NOT NULL`, e.yearID64)
	cents := func() int64 { return e.rowID(`SELECT (amount*100)::bigint FROM neighbor_ledger WHERE id=$1`, id) }
	full := cents()
	if err := e.st.UpdateGespann(e.ctx, e.baseID64, e.gespannID, "IT-Gespann", &e.tractorID, &e.loadID, []int64{e.machineID, dear}, 1); err != nil {
		t.Fatal(err)
	}
	if err := e.st.DeleteMachine(e.ctx, e.baseID64, old); err != nil {
		t.Fatal(err)
	}
	form.Set("note", "nur eine Notiz")
	if body := html.UnescapeString(e.post(fmt.Sprintf("/ledger/%d/update", id), form)); !strings.Contains(body, "fiele ihr Anteil weg") {
		t.Error("no message about the deleted machine")
	}
	if got := cents(); got != full {
		t.Errorf("a note changed the amount from %d to %d cents", full, got)
	}
}

// TestLongDerivedLabelIntegration: without a typed one, the task is named after
// the equipment. A booking whose name got longer than the form takes could be
// neither changed nor copied.
func TestLongDerivedLabelIntegration(t *testing.T) {
	e := newItEnv(t)
	long := func(prefix string) string { return prefix + strings.Repeat("ü", 48-len(prefix)) }
	form := e.sharedBooking("2026-06-01", 0)
	form.Del("gespann_id")
	form.Del("task_label")
	form.Set("mode", "manual")
	form.Set("tractor_id", itoa64(e.tractorID))
	form.Set("load_level_id", itoa64(e.loadID))
	for _, name := range []string{long("Schwader "), long("Ladewagen ")} {
		id, err := e.st.CreateMachine(e.ctx, e.baseID64, name, decimal.NewFromInt(2), decimal.NewFromInt(5), "IT", 9, decimal.Zero)
		if err != nil {
			t.Fatal(err)
		}
		form.Add("machine_ids", itoa64(id))
	}
	e.post("/entries", form)
	id := e.rowID(`SELECT id FROM entries WHERE billing_year_id=$1 AND char_length(task_label) > 100`, e.yearID64)
	for _, action := range []string{"edit", "copy"} {
		page := e.get(fmt.Sprintf("/entries/%d/%s", id, action))
		m := regexp.MustCompile(`name="task_label"[^>]* value="([^"]*)"`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("%s: no task field", action)
		}
		if task := html.UnescapeString(m[1]); utf8.RuneCountInString(task) != 100 || !strings.HasSuffix(task, "…") {
			t.Errorf("%s: the task is %d characters long: %q", action, utf8.RuneCountInString(task), task)
		} else {
			form.Set("task_label", task)
		}
	}
	form.Set("note", "geändert")
	e.post(fmt.Sprintf("/entries/%d/update", id), form)
	if n := e.rowID(`SELECT count(*) FROM entries WHERE id=$1 AND note='geändert'`, id); n != 1 {
		t.Error("the booking cannot be changed")
	}
}

// TestFreeEquipmentHoursIntegration: an own booking stores three decimals of an
// hour. With four, the amount did not match the stored hours any more.
func TestFreeEquipmentHoursIntegration(t *testing.T) {
	e := newItEnv(t)
	form := e.sharedBooking("2026-06-01", 0)
	form.Del("gespann_id")
	form.Set("mode", "free")
	form.Set("partner_label", "Leihgerät")
	form.Set("partner_rate", "55")
	form.Set("hours", "1.2345")
	if body := e.post("/entries", form); !strings.Contains(body, "höchstens drei Nachkommastellen") {
		t.Error("no message about the decimals")
	}
	if n := len(e.bookings()); n != 0 {
		t.Fatalf("%d own bookings", n)
	}
	form.Set("hours", "1.235")
	e.post("/entries", form)
	if got := e.bookings(); len(got) != 1 || got[0].Cost.StringFixed(2) != "67.93" {
		t.Errorf("own booking: %+v", got)
	}
	// Work of the neighbor keeps all four.
	form.Set("booking_direction", "in")
	form.Set("hours", "1.2345")
	form.Set("idempotency_key", "in-"+e.uname)
	e.post("/entries", form)
	if n := e.rowID(`SELECT count(*) FROM neighbor_ledger WHERE billing_year_id=$1 AND booking->>'quantity'='1.2345' AND amount=-67.90`, e.yearID64); n != 1 {
		t.Errorf("%d postings of the neighbor", n)
	}
}
