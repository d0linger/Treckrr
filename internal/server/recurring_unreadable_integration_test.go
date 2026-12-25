//go:build integration

package server

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestUnreadableSeriesPagesIntegration: a series with an unreadable template is
// marked and can be removed. The pages that list series and the data export of
// its neighbor still work.
func TestUnreadableSeriesPagesIntegration(t *testing.T) {
	e := newItEnv(t)
	rule := func(template string) (id int64) {
		t.Helper()
		if err := e.pool.QueryRowContext(e.ctx, `INSERT INTO recurring_entries (neighbor_id,template,interval_kind,next_run)
			VALUES ($1,$2::jsonb,'weekly',$3) RETURNING id`, e.neighborID, template,
			time.Now().AddDate(0, 0, 3).Format(time.DateOnly)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := e.pool.ExecContext(e.ctx, `DELETE FROM recurring_entries WHERE id=$1`, id); err != nil {
				t.Error(err)
			}
		})
		return id
	}
	broken := rule(`{"unit":"h","hours":"two","task_label":"Pflügen im Herbst"}`)
	readable := rule(`{"unit":"Pauschale","quantity":"3","unit_price":"80","cost":"240","task_label":"Mähen im Sommer"}`)
	const reason = "Vorlage ist nicht lesbar – bitte Serie entfernen und neu einrichten."

	action := func(id int64, name string) string { return fmt.Sprintf(`action="/recurring/%d/%s"`, id, name) }
	page := e.get("/recurring")
	for _, want := range []string{"Mähen im Sommer · 3 Pauschale", "Pflügen im Herbst", reason,
		action(readable, "run-now"), action(readable, "update"), action(broken, "toggle"), action(broken, "delete")} {
		if !strings.Contains(page, want) {
			t.Errorf("the list of series lacks %q", want)
		}
	}
	for _, absent := range []string{action(broken, "run-now"), action(broken, "skip-next"), action(broken, "update")} {
		if strings.Contains(page, absent) {
			t.Errorf("the unreadable series offers %q", absent)
		}
	}
	if page := e.post(fmt.Sprintf("/recurring/%d/run-now", broken), url.Values{}); !strings.Contains(page, "Nichts gebucht: "+reason) {
		t.Error("running the unreadable series now does not say why nothing was booked")
	}
	if page := e.get(rolloverURL(e.yearID64)); !strings.Contains(page, "Serien prüfen") {
		t.Error("the year rollover does not open")
	}
	if export := e.get(fmt.Sprintf("/neighbors/%d/dsgvo-export.json", e.neighborID)); !strings.Contains(export, `"hours": "two"`) || !strings.Contains(export, "Mähen im Sommer") {
		t.Error("the data export lacks a series")
	}
	e.post(fmt.Sprintf("/recurring/%d/delete", broken), url.Values{})
	if page := e.get("/recurring"); strings.Contains(page, "Pflügen im Herbst") || !strings.Contains(page, "Mähen im Sommer") {
		t.Error("the unreadable series could not be removed on its own")
	}
}
