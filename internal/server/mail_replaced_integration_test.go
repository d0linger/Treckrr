//go:build integration

package server

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// TestReplacedMailCountsAsAlreadySentIntegration lets a newer request replace and
// deliver each mail before the request for it makes its attempt. That request says
// that the mail had already been sent, and so makes no copy for the company.
func TestReplacedMailCountsAsAlreadySentIntegration(t *testing.T) {
	e := newItEnv(t)
	invoice := issuePaymentDeliveryInvoice(t, e, "100", "1")
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE neighbors SET email='replaced@example.invalid' WHERE id=$1`, e.neighborID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := e.pool.ExecContext(e.ctx, `DROP FUNCTION IF EXISTS replace_test_mail CASCADE`); err != nil {
			t.Error(err)
		}
	})
	if _, err := e.pool.ExecContext(e.ctx, `
		CREATE OR REPLACE FUNCTION replace_test_mail() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN NEW.status := 'sent'; NEW.message_id := '<newer@example.invalid>'; RETURN NEW; END $$;
		CREATE OR REPLACE TRIGGER replace_test_mail BEFORE INSERT ON mail_outbox FOR EACH ROW
		WHEN (NEW.recipient='replaced@example.invalid') EXECUTE FUNCTION replace_test_mail()`); err != nil {
		t.Fatal(err)
	}
	query := fmt.Sprintf("?year=%d&invoice_id=%d", e.yearID64, invoice.ID)
	for _, tc := range []struct{ button, want string }{
		{"beleg/email" + query, "Rechnung wurde bereits per E-Mail versendet."},
		{"mahnung/email" + query + "&stufe=1", "wurde bereits per E-Mail versendet."},
		{"overview/email", "Der Kontoauszug wurde heute bereits an diese Adresse gesendet."},
	} {
		if page := e.post(fmt.Sprintf("/neighbors/%d/%s", e.neighborID, tc.button), url.Values{}); !strings.Contains(page, tc.want) {
			t.Errorf("%s does not say %q", tc.button, tc.want)
		}
	}
}
