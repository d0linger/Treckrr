package store_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

// TestUnreadableRecurringTemplateIntegration: a series whose stored template
// cannot be read books nothing and says why. Every other series still runs.
func TestUnreadableRecurringTemplateIntegration(t *testing.T) {
	ctx := t.Context()
	st, pool, _, neighborID := scratchBookingFixtureYear(t, time.Now().Year())
	today := time.Now().Format(time.DateOnly)
	rule := func(template string) (id int64) {
		t.Helper()
		if err := pool.QueryRowContext(ctx, `INSERT INTO recurring_entries (neighbor_id,template,interval_kind,next_run)
			VALUES ($1,$2::jsonb,'weekly',$3) RETURNING id`, neighborID, template, today).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	healthy := `{"unit":"Pauschale","quantity":"1","unit_price":"80","cost":"80","task_label":"Mähen"}`
	broken := rule(`{"unit":"h","hours":"two","task_label":"Pflügen"}`) // the first one to run
	rule(healthy)
	rule(healthy)

	if n, err := st.RunDueRecurring(ctx); err != nil || n != 2 {
		t.Fatalf("run = %d, %v, want the two readable series booked", n, err)
	}
	var next, reason string
	var active bool
	var since sql.NullTime
	if err := pool.QueryRowContext(ctx, `SELECT next_run::text, active, last_error, last_error_at FROM recurring_entries WHERE id=$1`,
		broken).Scan(&next, &active, &reason, &since); err != nil {
		t.Fatal(err)
	}
	if next != today || !active || reason != "Vorlage ist nicht lesbar – bitte Serie entfernen und neu einrichten." || !since.Valid {
		t.Errorf("unreadable series: next %s, active %v, reason %q since %v", next, active, reason, since)
	}
	if id, booked, err := st.RunRecurringNow(ctx, broken); id != 0 || booked || !errors.Is(err, store.ErrRecurringTemplate) {
		t.Errorf("run now = %d, %v, %v, want ErrRecurringTemplate", id, booked, err)
	}

	notDue := rule(`[]`)
	if _, err := pool.ExecContext(ctx, `UPDATE recurring_entries SET next_run=current_date+7, last_error='Kein offenes Jahr', last_error_at=now()
		WHERE id=$1`, notDue); err != nil {
		t.Fatal(err)
	}
	rules, err := st.ListRecurring(ctx)
	if err != nil || len(rules) != 4 {
		t.Fatalf("list = %d series, %v, want all 4", len(rules), err)
	}
	for _, r := range rules {
		unreadable := r.ID == broken || r.ID == notDue
		if r.Unreadable != unreadable || unreadable && r.LastError != reason || !unreadable && (r.LastError != "" || len(r.Upcoming) == 0) {
			t.Errorf("series %d is listed as %+v", r.ID, r)
		}
		if r.ID == notDue && r.LastErrorAt != nil {
			t.Error("the time of an older reason is shown for the unreadable template")
		}
	}
	exported, err := st.ListNeighborRecurringExport(ctx, neighborID)
	if err != nil || len(exported) != 4 {
		t.Fatalf("export = %d series, %v, want all 4", len(exported), err)
	}
	for _, r := range exported {
		if unreadable := r.ID == broken || r.ID == notDue; unreadable != (r.Template == nil) || unreadable != (r.RawTemplate != nil) {
			t.Errorf("series %d is exported as %+v", r.ID, r)
		}
	}
	if _, err := st.DeleteRecurring(ctx, broken); err != nil {
		t.Errorf("an unreadable series cannot be removed: %v", err)
	}
}
