//go:build integration

package server

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

func TestDunningBatchContinuesAfterInvalidSnapshotIntegration(t *testing.T) {
	e := newItEnv(t)
	var ids []int64
	for _, label := range []string{"A", "B", "C"} {
		id, err := e.st.CreateNeighbor(e.ctx, label+" "+e.uname, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if err := e.st.AddNeighborToYear(e.ctx, e.yearID64, id); err != nil {
			t.Fatal(err)
		}
		e.post(fmt.Sprintf("/neighbors/%d/update", id), url.Values{
			"name": {label + " " + e.uname}, "email": {"batch@example.invalid"}, "payment_term_days": {"0"},
			"address": {"Synthetic batch lane 1"},
		})
		// A and C are complete source-bound invoices. Corrupt only B's JSON
		// shape afterward: listing its amount must not abort the other sends.
		issuedOn := time.Now().AddDate(0, 0, -1)
		_, err = e.st.CreateEntry(e.ctx, &models.Entry{
			NeighborID: id, BillingYearID: e.yearID64, Date: issuedOn,
			TaskLabel: "Batch dunning", Unit: "h", Hours: decimal.NewFromInt(1),
			HourlyRate: decimal.NewFromInt(100), Cost: decimal.NewFromInt(100),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		invoice, err := e.st.IssueInvoice(e.ctx, e.yearID64, id, e.year, issuedOn)
		if err != nil {
			t.Fatal(err)
		}
		if label == "B" {
			if _, err := e.pool.ExecContext(e.ctx, `UPDATE invoices SET lines='{}'::jsonb WHERE id=$1`, invoice.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	body := e.post("/mahnwesen/batch-email", url.Values{"year": {itoa64(e.yearID64)}, "stufe": {"1"}})
	for _, want := range []string{"2 zur Wiederholung eingeplant", "1 fehlgeschlagen", "nur betroffene Nachbarn"} {
		if !strings.Contains(body, want) {
			t.Errorf("batch summary missing %q", want)
		}
	}
	for i, id := range ids {
		var count int
		if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM mail_outbox WHERE neighbor_id=$1`, id).Scan(&count); err != nil {
			t.Fatal(err)
		}
		want := 1
		if i == 1 {
			want = 0
		}
		if count != want {
			t.Errorf("neighbor %d queued %d times, want %d", id, count, want)
		}
	}
}

// TestDunningBatchRechecksEachAccountIntegration changes two accounts while a batch
// runs: queueing the first reminder gives the second neighbor a longer payment term and
// settles the invoice of the third. Neither gets a reminder.
func TestDunningBatchRechecksEachAccountIntegration(t *testing.T) {
	e := newItEnv(t)
	issuedOn := time.Now().AddDate(0, 0, -1)
	var ids []int64
	var gross decimal.Decimal
	for _, label := range []string{"A", "B", "C"} {
		id, err := e.st.CreateNeighbor(e.ctx, label+" "+e.uname, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		if err := e.st.AddNeighborToYear(e.ctx, e.yearID64, id); err != nil {
			t.Fatal(err)
		}
		e.post(fmt.Sprintf("/neighbors/%d/update", id), url.Values{
			"name": {label + " " + e.uname}, "email": {"batch@example.invalid"}, "payment_term_days": {"0"},
			"address": {"Synthetic batch lane 1"},
		})
		if _, err := e.st.CreateEntry(e.ctx, &models.Entry{
			NeighborID: id, BillingYearID: e.yearID64, Date: issuedOn,
			TaskLabel: "Batch dunning", Unit: "h", Hours: decimal.NewFromInt(1),
			HourlyRate: decimal.NewFromInt(100), Cost: decimal.NewFromInt(100),
		}, nil); err != nil {
			t.Fatal(err)
		}
		invoice, err := e.st.IssueInvoice(e.ctx, e.yearID64, id, e.year, issuedOn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.ExecContext(e.ctx, `UPDATE invoices SET payment_term_days=NULL WHERE id=$1`, invoice.ID); err != nil {
			t.Fatal(err)
		}
		gross = invoice.Content.Gross
	}
	t.Cleanup(func() {
		if _, err := e.pool.Exec(`DROP TRIGGER IF EXISTS it_batch_change ON mail_outbox; DROP FUNCTION IF EXISTS it_batch_change()`); err != nil {
			t.Error(err)
		}
	})
	if _, err := e.pool.ExecContext(e.ctx, fmt.Sprintf(`
		CREATE FUNCTION it_batch_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			UPDATE neighbors SET payment_term_days=30 WHERE id=%d;
			INSERT INTO payments (billing_year_id,neighbor_id,amount,paid_on) VALUES (%d,%d,%s,current_date);
			RETURN NULL;
		END $$;
		CREATE TRIGGER it_batch_change AFTER INSERT ON mail_outbox
			FOR EACH ROW WHEN (NEW.neighbor_id=%d) EXECUTE FUNCTION it_batch_change()`,
		ids[1], e.yearID64, ids[2], gross, ids[0])); err != nil {
		t.Fatal(err)
	}
	body := e.post("/mahnwesen/batch-email", url.Values{"year": {itoa64(e.yearID64)}, "stufe": {"1"}})
	for _, want := range []string{"1 zur Wiederholung eingeplant", "2 inzwischen ausgeglichen oder nicht mehr überfällig"} {
		if !strings.Contains(body, want) {
			t.Errorf("batch summary missing %q", want)
		}
	}
	var queued int
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM mail_outbox WHERE neighbor_id IN ($1,$2)`, ids[1], ids[2]).Scan(&queued); err != nil || queued != 0 {
		t.Errorf("queued %d reminders for accounts that are not overdue any more, err=%v", queued, err)
	}
}
