//go:build integration

package server

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

// TestPhotoDeleteTwiceIntegration: a second click neither reports a removal nor
// records one.
func TestPhotoDeleteTwiceIntegration(t *testing.T) {
	e := newItEnv(t)
	e.book(e.neighborID, "2026-05-01")
	id := e.bookings()[0].ID
	e.postFiles(fmt.Sprintf("/entries/%d/photos", id), "photo", map[string][]byte{"a.png": pngBytes(t)})
	photos, err := e.st.ListEntryPhotos(e.ctx, id)
	if err != nil || len(photos) != 1 {
		t.Fatalf("photos = %v, %v", photos, err)
	}
	for _, want := range []string{"Foto entfernt.", "nicht mehr vorhanden"} {
		if page := e.post(fmt.Sprintf("/entries/%d/photos/%d/delete", id, photos[0].ID), url.Values{}); !strings.Contains(page, want) {
			t.Errorf("the page does not say %q", want)
		}
	}
	if got := e.auditDetails("photo_delete", "entry", id); len(got) != 1 {
		t.Errorf("audit entries = %q, want one", got)
	}
}

// TestMeterReadingInsideAnotherIntegration: a reading inside an earlier one is
// one overlap, and the next booking that continues the meter is no gap. A new
// meter that starts at 0 is reported once, not with every later booking.
func TestMeterReadingInsideAnotherIntegration(t *testing.T) {
	e := newItEnv(t)
	for day, reading := range [][2]string{{"100", "110"}, {"102", "103"}, {"110", "111"}, {"105", "106"},
		{"0", "1"}, {"1", "2"}, {"2", "3"}} {
		form := e.sharedBooking(fmt.Sprintf("2026-07-%02d", day+1), 0)
		form.Set("meter_start", reading[0])
		form.Set("meter_end", reading[1])
		e.post("/entries", form)
	}
	report, err := e.st.YearDataQuality(e.ctx, e.yearID64, e.baseID64)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, issue := range report.Issues {
		found[issue.Code]++
	}
	if found["meter_overlap"] != 3 || found["meter_gaps"] != 0 {
		t.Errorf("findings = %v, want three overlaps and no gap", found)
	}
}

// TestArchivedPersonInBookingFormIntegration: an archived helper is offered only
// where the booking already names them.
func TestArchivedPersonInBookingFormIntegration(t *testing.T) {
	e := newItEnv(t)
	person, err := e.st.CreatePerson(e.ctx, "Archivhelfer "+e.uname, decimal.NewFromInt(20), "")
	if err != nil {
		t.Fatal(err)
	}
	e.post("/entries", e.sharedBooking("2026-06-01", 0))
	form := e.sharedBooking("2026-06-02", 1)
	form.Set("person_id", itoa64(person))
	form.Set("person_name", "")
	e.post("/entries", form)
	incoming := e.sharedBooking("2026-06-03", 0)
	incoming.Set("booking_direction", "in")
	incoming.Set("mode", "free")
	incoming.Set("partner_label", "Nachbartraktor")
	incoming.Set("partner_rate", "45")
	e.post("/entries", incoming)
	if err := e.st.SetPersonArchived(e.ctx, person, true); err != nil {
		t.Fatal(err)
	}
	var ledgerID int64
	if err := e.pool.QueryRowContext(e.ctx, `SELECT id FROM neighbor_ledger WHERE neighbor_id=$1`, e.neighborID).Scan(&ledgerID); err != nil {
		t.Fatal(err)
	}
	named := map[bool]int64{}
	for _, b := range e.bookings() {
		if b.LinkedEntryID == nil {
			named[b.Date.Day() == 2] = b.ID
		}
	}
	for path, want := range map[string]bool{
		fmt.Sprintf("/entries/%d/edit", named[true]): true, fmt.Sprintf("/entries/%d/copy", named[true]): true,
		fmt.Sprintf("/entries/%d/edit", named[false]): false, fmt.Sprintf("/entries/%d/copy", named[false]): false,
		fmt.Sprintf("/ledger/%d/edit", ledgerID): false,
	} {
		page := e.get(path)
		if !strings.Contains(page, `name="person_id"`) {
			t.Fatalf("%s shows no booking form", path)
		}
		if got := strings.Contains(page, "Archivhelfer "+e.uname+" (archiviert)"); got != want {
			t.Errorf("%s offers the archived helper = %v, want %v", path, got, want)
		}
	}
}

// TestPriceCompareOrderIntegration: rigs are listed by name, not at random.
func TestPriceCompareOrderIntegration(t *testing.T) {
	e := newItEnv(t)
	names := []string{"Rig A", "Rig B", "Rig C", "Rig D", "Rig E", "Rig F"}
	for i := len(names) - 1; i >= 0; i-- {
		if _, err := e.st.CreateGespann(e.ctx, e.baseID64, names[i], nil, nil, []int64{e.machineID}, 1); err != nil {
			t.Fatal(err)
		}
	}
	other, err := e.st.CreateEmptyBase(e.ctx, e.year+300_000, "Vergleich "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(`DELETE FROM price_bases WHERE id=$1`, other) })
	page := e.get(fmt.Sprintf("/prices/compare?base=%d&against=%d", e.baseID64, other))
	positions := make([]int, 0, len(names))
	for _, name := range names {
		positions = append(positions, strings.Index(page, name))
	}
	if positions[0] < 0 || !slices.IsSorted(positions) {
		t.Errorf("positions of the rigs = %v, want ascending", positions)
	}
}

// TestJournalPDFNamesMissingInvoicesIntegration: the operator learns which
// invoices the collected PDF does not contain.
func TestJournalPDFNamesMissingInvoicesIntegration(t *testing.T) {
	e := newItEnv(t)
	second := e.secondNeighbor("Ohne Inhalt")
	for _, neighbor := range []int64{e.neighborID, second} {
		e.book(neighbor, "2026-03-03")
		e.postIssue(neighbor, url.Values{"year_id": {itoa64(e.yearID64)}})
	}
	missing, err := e.st.GetInvoice(e.ctx, e.yearID64, second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE invoices SET net=NULL WHERE id=$1`, missing.ID); err != nil {
		t.Fatal(err)
	}
	if pdf := e.get(fmt.Sprintf("/rechnungsjournal/rechnungen.pdf?year=%d", e.yearID64)); !strings.HasPrefix(pdf, "%PDF") {
		t.Fatalf("no PDF: %.80s", pdf)
	}
	if page := e.get(fmt.Sprintf("/rechnungsjournal?year=%d", e.yearID64)); !strings.Contains(page, "ohne gespeicherten Inhalt: "+missing.Number+".") {
		t.Error("the missing invoice is not named")
	}
}
