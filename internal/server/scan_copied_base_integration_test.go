//go:build integration

package server

import (
	"fmt"
	"html"
	"strings"
	"testing"
	"time"
)

// copiedYear opens the year after the test year on a copy of its price basis,
// with the test neighbor in it.
func (e *itEnv) copiedYear(baseID int64) int64 {
	e.t.Helper()
	yearID, err := e.st.CreateBillingYear(e.ctx, e.year+1, baseID, "Folgejahr "+e.uname)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		for _, query := range []string{`DELETE FROM entries WHERE billing_year_id=$1`,
			`DELETE FROM billing_year_neighbors WHERE billing_year_id=$1`, `DELETE FROM billing_years WHERE id=$1`} {
			_, _ = e.pool.ExecContext(e.ctx, query, yearID)
		}
		_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE id=$1`, baseID)
	})
	if err := e.st.AddNeighborToYear(e.ctx, yearID, e.neighborID); err != nil {
		e.t.Fatal(err)
	}
	return yearID
}

func (e *itEnv) rowID(query string, args ...any) int64 {
	e.t.Helper()
	var id int64
	if err := e.pool.QueryRowContext(e.ctx, query, args...).Scan(&id); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
	return id
}

// TestScanAfterBaseCopyIntegration: a label names one item of one price basis.
// Once the next year ran on a copy of that basis, every printed label led to
// "kein offenes Abrechnungsjahr".
func TestScanAfterBaseCopyIntegration(t *testing.T) {
	e := newItEnv(t)
	name := "Kopie " + e.uname
	between, err := e.st.CloneBase(e.ctx, e.baseID64, e.year+1, "Zwischenkopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE id=$1`, between) })
	copied, err := e.st.CloneBase(e.ctx, between, e.year+1, name)
	if err != nil {
		t.Fatal(err)
	}
	yearID := e.copiedYear(copied)

	// A rename in the new basis does not matter: the copy is known.
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE machines SET name='IT-Maschine neu' WHERE base_id=$1`, copied); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ kind, path, table string }{
		{"machine", fmt.Sprintf("/machines/%d/book", e.machineID), "machines"},
		{"tractor", fmt.Sprintf("/tractors/%d/book", e.tractorID), "tractors"},
		{"gespann", fmt.Sprintf("/gespanne/%d/book", e.gespannID), "gespanne"},
	} {
		t.Run(item.kind, func(t *testing.T) {
			old := map[string]int64{"machine": e.machineID, "tractor": e.tractorID, "gespann": e.gespannID}[item.kind]
			counterpart := e.rowID(`SELECT id FROM `+item.table+` WHERE base_id=$1`, copied)
			draft := func(yearID, itemID int64) string {
				return fmt.Sprintf(`/neighbors/%d?year=%d&amp;view=booking&amp;%s=%d"`, e.neighborID, yearID, item.kind, itemID)
			}
			page := e.get(fmt.Sprintf("%s?year=%d", item.path, yearID))
			if !strings.Contains(page, draft(yearID, counterpart)) {
				t.Error("the old label does not open a booking in the new year")
			}
			if !strings.Contains(page, name) {
				t.Error("the page does not name the price basis that applies")
			}
			// The year of the label's own basis is still offered, with its own item.
			if page := e.get(fmt.Sprintf("%s?year=%d", item.path, e.yearID64)); !strings.Contains(page, draft(e.yearID64, old)) {
				t.Error("the old label no longer opens a booking in its own year")
			}
			// A label printed from the copy works in the old year as well.
			back := strings.Replace(item.path, itoa64(old), itoa64(counterpart), 1)
			if page := e.get(fmt.Sprintf("%s?year=%d", back, e.yearID64)); !strings.Contains(page, draft(e.yearID64, old)) {
				t.Error("a new label does not open a booking in the old year")
			}
		})
	}
}

// TestScanAfterOldCopyIntegration: a copy from before the origin was recorded is
// known by its name only. Its own copies carry that origin, so after a rename in
// one of them the oldest labels led nowhere, or to a new item of the old name.
func TestScanAfterOldCopyIntegration(t *testing.T) {
	e := newItEnv(t)
	old, err := e.st.CloneBase(e.ctx, e.baseID64, e.year+1, "Alte Kopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE id=$1`, old) })
	for _, forget := range []string{
		`UPDATE tractors SET lineage_id=NULL WHERE base_id=$1`,
		`UPDATE machines SET lineage_id=NULL WHERE base_id=$1`,
		`UPDATE gespanne SET lineage_id=NULL WHERE base_id=$1`,
	} {
		if _, err := e.pool.ExecContext(e.ctx, forget, old); err != nil {
			t.Fatal(err)
		}
	}
	copied, err := e.st.CloneBase(e.ctx, old, e.year+1, "Kopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	yearID := e.copiedYear(copied)
	for _, item := range e.scanItems() {
		t.Run(item.kind, func(t *testing.T) {
			copyID := e.rowID(item.rename, copied)
			if !e.labelOpens(item, item.id, yearID, copyID) {
				t.Error("the oldest label does not open a booking for the renamed copy")
			}
			e.rowID(item.namesake, copied, item.id)
			// Stored behind the other one, the copy no longer comes first by chance.
			e.rowID(`UPDATE `+item.table+` SET base_id=base_id WHERE id=$1 RETURNING id`, copyID)
			if !e.labelOpens(item, item.id, yearID, copyID) {
				t.Error("the oldest label opens a booking for another item that took over the name")
			}
		})
	}
}

// scanItem is an item of the test basis. rename gives another name to the only one
// of its kind in basis $1, and namesake adds one there with the name of item $2.
type scanItem struct {
	kind, table      string
	id               int64
	rename, namesake string
}

func (e *itEnv) scanItems() []scanItem {
	return []scanItem{
		{"machine", "machines", e.machineID, `UPDATE machines SET name='Umbenannt' WHERE base_id=$1 RETURNING id`,
			`INSERT INTO machines (base_id, name, working_width, cost_per_ab) SELECT $1, name, working_width, cost_per_ab FROM machines WHERE id=$2 RETURNING id`},
		{"tractor", "tractors", e.tractorID, `UPDATE tractors SET ident='Umbenannt' WHERE base_id=$1 RETURNING id`,
			`INSERT INTO tractors (base_id, ident, name, ps) SELECT $1, ident, name, ps FROM tractors WHERE id=$2 RETURNING id`},
		{"gespann", "gespanne", e.gespannID, `UPDATE gespanne SET name='Umbenannt' WHERE base_id=$1 RETURNING id`,
			`INSERT INTO gespanne (base_id, name, tractor_id, load_level_id) SELECT $1, g.name, c.tractor_id, c.load_level_id FROM gespanne g, gespanne c WHERE g.id=$2 AND c.base_id=$1 RETURNING id`},
	}
}

// labelOpens reports whether the label of an item leads to a booking of another
// one in that year.
func (e *itEnv) labelOpens(item scanItem, label, yearID, want int64) bool {
	e.t.Helper()
	return strings.Contains(e.get(fmt.Sprintf("/%s/%d/book?year=%d", item.table, label, yearID)),
		fmt.Sprintf(`/neighbors/%d?year=%d&amp;view=booking&amp;%s=%d"`, e.neighborID, yearID, item.kind, want))
}

// TestScanOfReplacementIntegration: an item was replaced when the next year's
// basis existed already, and in both the new one took over the name. Its label
// opened the old one in the other year, because that is a copy of an item which
// still has the name.
func TestScanOfReplacementIntegration(t *testing.T) {
	e := newItEnv(t)
	first, err := e.st.CloneBase(e.ctx, e.baseID64, e.year+1, "Kopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE id=$1`, first) })
	second, err := e.st.CloneBase(e.ctx, first, e.year+1, "Folgekopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	yearID := e.copiedYear(second)
	for _, item := range e.scanItems() {
		t.Run(item.kind, func(t *testing.T) {
			e.rowID(item.rename, first)
			replaced := e.rowID(item.rename, second)
			label := e.rowID(item.namesake, first, item.id)
			if e.labelOpens(item, label, yearID, replaced) {
				t.Error("the label opens a booking for the item that was replaced")
			}
			if !e.labelOpens(item, label, yearID, e.rowID(item.namesake, second, item.id)) {
				t.Error("the label does not open a booking for the new item")
			}
			if !e.labelOpens(item, item.id, yearID, replaced) {
				t.Error("the label of the item that was replaced no longer opens it")
			}
		})
	}
}

// TestScanNamesAnotherYearIntegration: a scan is for work that is being done now.
// When it opens another year than this one, the page says which and why.
func TestScanNamesAnotherYearIntegration(t *testing.T) {
	e := newItEnv(t)
	now := time.Now().Year()
	other := fmt.Sprintf("Gebucht wird hier deshalb für %d.", e.year)
	notice := func(state, reason string) {
		t.Helper()
		page := html.UnescapeString(e.get(fmt.Sprintf("/machines/%d/book", e.machineID)))
		if named := strings.Contains(page, "Gebucht wird hier deshalb"); named != (reason != "") || !strings.Contains(page, reason) || named && !strings.Contains(page, other) {
			t.Errorf("%s: the page does not say %q", state, reason)
		}
	}
	notice("no billing year", fmt.Sprintf("Für %d gibt es noch kein Abrechnungsjahr.", now))

	empty, err := e.st.CreateEmptyBase(e.ctx, now, "Leer "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	yearID, err := e.st.CreateBillingYear(e.ctx, now, empty, "Jetzt "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM billing_years WHERE id=$1`, yearID)
		_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM price_bases WHERE id=$1`, empty)
	})
	notice("basis without the machine", fmt.Sprintf("fehlt in der Kostengrundlage für %d.", now))
	if err := e.st.SetYearStatus(e.ctx, yearID, "completed"); err != nil {
		t.Fatal(err)
	}
	notice("completed", fmt.Sprintf("Das Abrechnungsjahr %d ist abgeschlossen.", now))
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE billing_years SET status='in_progress', base_id=$2 WHERE id=$1`, yearID, e.baseID64); err != nil {
		t.Fatal(err)
	}
	notice("this year", "")
}

// TestScanWithoutCounterpartIntegration: an item that the open years do not have
// says so, one that is switched off there cannot be booked, and copies from
// before the origin was recorded are found by name.
func TestScanWithoutCounterpartIntegration(t *testing.T) {
	e := newItEnv(t)
	copied, err := e.st.CloneBase(e.ctx, e.baseID64, e.year+1, "Kopie "+e.uname)
	if err != nil {
		t.Fatal(err)
	}
	yearID := e.copiedYear(copied)
	if err := e.st.SetYearStatus(e.ctx, e.yearID64, "completed"); err != nil {
		t.Fatal(err)
	}
	machine := e.rowID(`SELECT id FROM machines WHERE base_id=$1`, copied)
	draft := fmt.Sprintf(`year=%d&amp;view=booking&amp;machine=%d"`, yearID, machine)
	scan := func() string { return e.get(fmt.Sprintf("/machines/%d/book", e.machineID)) }

	if _, err := e.pool.ExecContext(e.ctx, `UPDATE machines SET lineage_id=NULL WHERE id=$1`, machine); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scan(), draft) {
		t.Error("an older copy is not found by its name")
	}
	if err := e.st.SetMachineActive(e.ctx, copied, machine, false); err != nil {
		t.Fatal(err)
	}
	if page := scan(); strings.Contains(page, draft) || !strings.Contains(page, "für neue Buchungen deaktiviert") {
		t.Error("an item switched off in the new basis can be booked")
	}
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE machines SET name='Andere' WHERE id=$1`, machine); err != nil {
		t.Fatal(err)
	}
	if page := scan(); !strings.Contains(page, "neues Etikett drucken") {
		t.Error("a missing item is not explained")
	}
}
