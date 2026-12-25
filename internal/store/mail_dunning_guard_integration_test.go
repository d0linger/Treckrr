//go:build integration

package store_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/config"
	"github.com/d0linger/treckrr/internal/mail"
	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestMailSettlementGuardIntegration changes the account while a reminder or an
// invoice waits in the outbox. Reminders without a recorded amount are held;
// invoices from before it was recorded are sent as they always were.
func TestMailSettlementGuardIntegration(t *testing.T) {
	for _, name := range []string{
		"mahnung unchanged", "mahnung partial", "mahnung paid", "mahnung offset", "mahnung canceled",
		"mahnung unbooked fee", "mahnung legacy", "mahnung unbound legacy",
		"beleg unchanged", "beleg partial", "beleg canceled", "beleg legacy", "beleg unbound legacy",
	} {
		t.Run(name, func(t *testing.T) {
			kind, scenario, _ := strings.Cut(name, " ")
			st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
			invoice := issueFixtureInvoice(t, st, yearID, neighborID)
			open := invoice.Content.Gross
			message := store.OutboxMail{
				Kind: kind, BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
				Recipient: "synthetic@example.invalid", Subject: "Synthetic reminder", Body: "Original demand 100",
				AttData: []byte("synthetic retained attachment"), DeliveryKey: "synthetic-reminder",
				Meta: store.OutboxMeta{InvoiceNumber: invoice.Number, OpenAmount: &open},
			}
			intent, _, err := st.CreateMailIntent(t.Context(), message)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.AttemptMail(t.Context(), intent.ID, func(context.Context, string, string, string, string, string, string, []byte) error {
				return errors.New("synthetic SMTP unavailable")
			}); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "partial", "paid":
				amount := dec("40")
				if scenario == "paid" {
					amount = dec("100")
				}
				err = st.AddPayment(t.Context(), yearID, neighborID, amount, day(2026, 9, 11), "synthetic", "bank")
			case "offset":
				_, err = st.AddNeighborLedger(t.Context(), yearID, neighborID, dec("-10"), "synthetic offset", day(2026, 9, 11))
			case "canceled":
				_, err = st.StornoInvoiceByID(t.Context(), yearID, neighborID, invoice.ID, "synthetic cancellation")
			case "unbooked fee":
				_, err = pool.ExecContext(t.Context(), `UPDATE mail_outbox SET meta=meta || '{"fee":"5"}'::jsonb WHERE id=$1`, intent.ID)
			case "legacy":
				_, err = pool.ExecContext(t.Context(), `UPDATE mail_outbox SET meta=meta-'open_amount' WHERE id=$1`, intent.ID)
			case "unbound legacy":
				_, err = pool.ExecContext(t.Context(), `UPDATE mail_outbox SET invoice_id=NULL,meta=meta-'open_amount' WHERE id=$1`, intent.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.ExecContext(t.Context(), `UPDATE mail_outbox SET next_attempt_at=now() WHERE id=$1`, intent.ID); err != nil {
				t.Fatal(err)
			}
			calls := 0
			_, _, err = st.ProcessMailOutbox(t.Context(), func(context.Context, string, string, string, string, string, string, []byte) error {
				calls++
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantCalls := store.MailStatusHeld, 0
			if scenario == "unchanged" || kind == "beleg" && strings.HasSuffix(scenario, "legacy") {
				wantStatus, wantCalls = store.MailStatusSent, 1
			}
			var status, body, identity string
			var attachment []byte
			if err := pool.QueryRowContext(t.Context(), `SELECT status,body,message_id,att_data FROM mail_outbox WHERE id=$1`, intent.ID).
				Scan(&status, &body, &identity, &attachment); err != nil {
				t.Fatal(err)
			}
			if status != wantStatus || calls != wantCalls || body != message.Body || string(attachment) != string(message.AttData) || identity != intent.MessageID {
				t.Fatalf("stale delivery or rewritten payload: status=%s calls=%d", status, calls)
			}
			wantNotices := 0
			if kind == "mahnung" {
				wantNotices = wantCalls
			}
			var notices, sends int
			if err := pool.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM dunning_notices),(SELECT count(*) FROM beleg_sends)`).
				Scan(&notices, &sends); err != nil || notices != wantNotices || sends != wantCalls {
				t.Fatalf("notices=%d want=%d, sends=%d want=%d, err=%v", notices, wantNotices, sends, wantCalls, err)
			}
			if scenario == "partial" || kind == "mahnung" && scenario == "unbound legacy" {
				updated := dec("60")
				if scenario == "unbound legacy" {
					updated = dec("100")
				}
				message.Meta.OpenAmount, message.Body, message.RetryFailed = &updated, "Fresh demand 60", true
				fresh, created, err := st.CreateMailIntent(t.Context(), message)
				if err != nil || !created || fresh.ID != intent.ID {
					t.Fatalf("the held mail was not replaced: %v", err)
				}
				status, err = st.AttemptMail(t.Context(), fresh.ID, func(_ context.Context, _, _, _, body, _, _ string, _ []byte) error {
					if body != "Fresh demand 60" {
						t.Fatal("obsolete body sent")
					}
					return nil
				})
				if err != nil || status != store.MailStatusSent {
					t.Fatalf("fresh delivery=%s %v", status, err)
				}
				if repeated, created, err := st.CreateMailIntent(t.Context(), message); err != nil || created || repeated.ID != fresh.ID {
					t.Fatalf("a repeated request replaced the delivered mail: %v", err)
				}
			}
		})
	}
}

// TestResendReplacesOutdatedWaitingMailIntegration pays part of an invoice while
// its mail or reminder waits for the next attempt. Sending it again replaces the
// waiting mail at once. A request for the same amount leaves it alone, and so do
// a batch, a request that meets a sender at work and one with an older amount that
// comes late. The new mail is checked like any other, also if the old one was
// queued without a link to its invoice.
func TestResendReplacesOutdatedWaitingMailIntegration(t *testing.T) {
	for _, name := range []string{"beleg", "mahnung", "beleg unbound legacy", "mahnung unbound legacy"} {
		t.Run(name, func(t *testing.T) {
			kind, legacy, _ := strings.Cut(name, " ")
			st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
			invoice := issueFixtureInvoice(t, st, yearID, neighborID)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			type result struct {
				mail     store.OutboxMail
				replaced bool
				err      error
			}
			request := func(amount string, explicit bool) result {
				open := dec(amount)
				intent, created, err := st.CreateMailIntent(ctx, store.OutboxMail{
					Kind: kind, BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
					Recipient: "synthetic@example.invalid", Subject: "Synthetic", Body: "Demand " + amount,
					DeliveryKey: "synthetic-resend", RetryFailed: explicit,
					Meta: store.OutboxMeta{InvoiceNumber: invoice.Number, OpenAmount: &open},
				})
				return result{intent, created, err}
			}
			waiting := request("100", true)
			if waiting.err != nil {
				t.Fatal(waiting.err)
			}
			// Two requests can share a mail. Only its first attempt comes right away.
			for range 2 {
				if _, err := st.AttemptMail(ctx, waiting.mail.ID, func(context.Context, string, string, string, string, string, string, []byte) error {
					return errors.New("synthetic SMTP unavailable")
				}); err != nil {
					t.Fatal(err)
				}
			}
			if got := request("100", true); got.err != nil || got.replaced || got.mail.Attempts != 1 {
				t.Fatalf("the waiting mail was replaced or attempted before its time: %+v", got)
			}
			if legacy != "" {
				if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET invoice_id=NULL,meta=meta-'open_amount' WHERE id=$1`, waiting.mail.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.AddPayment(ctx, yearID, neighborID, dec("40"), day(2026, 9, 11), "synthetic", "bank"); err != nil {
				t.Fatal(err)
			}
			if got := request("60", false); got.err != nil || got.replaced {
				t.Fatalf("a batch replaced the waiting mail: %+v", got)
			}

			claim, err := pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = claim.Rollback() }()
			var claimPID int
			if err := claim.QueryRowContext(ctx, `UPDATE mail_outbox SET status='sending' WHERE id=$1
				RETURNING pg_backend_pid()`, waiting.mail.ID).Scan(&claimPID); err != nil {
				t.Fatal(err)
			}
			done := make(chan result, 1)
			go func() { done <- request("60", true) }()
			waitForDatabaseBlock(t, ctx, pool, claimPID)
			if err := claim.Commit(); err != nil {
				t.Fatal(err)
			}
			if got := <-done; got.err != nil || got.replaced || got.mail.Status != store.MailStatusSending {
				t.Fatalf("a mail was replaced while it was being sent: %+v", got)
			}

			if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET status='pending' WHERE id=$1`, waiting.mail.ID); err != nil {
				t.Fatal(err)
			}
			fresh := request("60", true)
			if fresh.err != nil || !fresh.replaced || fresh.mail.ID != waiting.mail.ID ||
				fresh.mail.Status != store.MailStatusPending || fresh.mail.Attempts != 0 {
				t.Fatalf("the waiting mail was not replaced: %+v", fresh)
			}
			if late := request("100", true); late.err != nil || late.replaced || late.mail.MessageID != fresh.mail.MessageID {
				t.Fatalf("a late request replaced the newer mail: %+v", late)
			}
			var body string
			send := func(_ context.Context, _, _, _, text, _, _ string, _ []byte) error {
				body = text
				return nil
			}
			if err := st.AddPayment(ctx, yearID, neighborID, dec("20"), day(2026, 9, 12), "synthetic", "bank"); err != nil {
				t.Fatal(err)
			}
			if status, err := st.AttemptMail(ctx, fresh.mail.ID, send); err != nil || status != store.MailStatusHeld || body != "" {
				t.Fatalf("the new mail was not checked: status=%s body=%q err=%v", status, body, err)
			}
			if got := request("40", false); got.err != nil || got.replaced {
				t.Fatalf("a batch replaced the held mail: %+v", got)
			}
			if got := request("40", true); got.err != nil || !got.replaced || got.mail.ID != waiting.mail.ID {
				t.Fatalf("the held mail was not replaced: %+v", got)
			}
			if status, err := st.AttemptMail(ctx, waiting.mail.ID, send); err != nil || status != store.MailStatusSent || body != "Demand 40" {
				t.Fatalf("replaced mail: status=%s body=%q err=%v", status, body, err)
			}
			if kind == "beleg" {
				if sent, err := st.LastInvoiceBelegSend(ctx, yearID, neighborID, invoice.ID); err != nil || sent == nil {
					t.Fatalf("the invoice does not count as sent: %v, %v", sent, err)
				}
			}
		})
	}
}

// TestUncheckableMailKeepsQueueMovingIntegration breaks the account of an invoice
// whose mail is due. That mail is not sent and waits for its next turn, and the
// one behind it goes out.
func TestUncheckableMailKeepsQueueMovingIntegration(t *testing.T) {
	const broken, behind = "broken@example.invalid", "behind@example.invalid"
	for _, tc := range []struct {
		name, reason, disturb, repair string
	}{
		// A reversal without the payment it reverses makes the balance unreadable.
		{
			"unreadable", "payment", `INSERT INTO payments (billing_year_id,neighbor_id,amount)
				SELECT billing_year_id,neighbor_id,-1 FROM invoices`,
			`UPDATE payments SET deleted_at=now() WHERE amount=-1`,
		},
		{"hanging", "deadline", `BEGIN; LOCK TABLE neighbor_ledger IN ACCESS EXCLUSIVE MODE`, `ROLLBACK`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
			invoice := issueFixtureInvoice(t, st, yearID, neighborID)
			open := invoice.Content.Gross
			for _, message := range []store.OutboxMail{
				{
					Kind: "beleg", BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
					Recipient: broken, Subject: "Synthetic", Body: "b", Meta: store.OutboxMeta{OpenAmount: &open},
				},
				{Kind: "beleg", Recipient: behind, Subject: "Synthetic", Body: "b"},
			} {
				if err := st.EnqueueMail(ctx, message); err != nil {
					t.Fatal(err)
				}
			}
			other, err := pool.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Close() }()
			deliver := func(account string) (sent []string) {
				t.Helper()
				if _, err := other.ExecContext(ctx, account); err != nil {
					t.Fatal(err)
				}
				if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET next_attempt_at=now() WHERE status='pending'`); err != nil {
					t.Fatal(err)
				}
				if _, _, err := st.ProcessMailOutbox(ctx, func(_ context.Context, _, to, _, _, _, _ string, _ []byte) error {
					sent = append(sent, to)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return sent
			}
			if sent := deliver(tc.disturb); len(sent) != 1 || sent[0] != behind {
				t.Fatalf("sent to %v; want only the mail behind the broken account", sent)
			}
			var waits bool
			var reason string
			if err := pool.QueryRowContext(ctx, `SELECT status='pending' AND attempts=1 AND next_attempt_at>now(), last_error
				FROM mail_outbox WHERE recipient=$1`, broken).Scan(&waits, &reason); err != nil || !waits || !strings.Contains(reason, tc.reason) {
				t.Fatalf("the unchecked mail does not wait for its next turn (%q, %v)", reason, err)
			}
			if sent := deliver(tc.repair); len(sent) != 1 || sent[0] != broken {
				t.Fatalf("sent to %v; want the waiting mail once its account is readable", sent)
			}
		})
	}
}

func TestMailPaymentBeforeSMTPDataIntegration(t *testing.T) {
	for _, kind := range []string{"mahnung", "beleg"} {
		t.Run(kind, func(t *testing.T) {
			st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
			invoice := issueFixtureInvoice(t, st, yearID, neighborID)
			open := invoice.Content.Gross
			intent, _, err := st.CreateMailIntent(t.Context(), store.OutboxMail{
				Kind: kind, BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
				Recipient: "synthetic@example.invalid", Subject: "Synthetic demand", Body: "Original demand",
				Meta: store.OutboxMeta{InvoiceNumber: invoice.Number, OpenAmount: &open},
			})
			if err != nil {
				t.Fatal(err)
			}
			send := smtpRevokeAtRecipient(t, func() error {
				return st.AddPayment(t.Context(), yearID, neighborID, open, day(2026, 9, 11), "synthetic", "bank")
			})
			status, err := st.AttemptMail(t.Context(), intent.ID, send)
			if err != nil || status != store.MailStatusHeld {
				t.Fatalf("stale demand: status=%s err=%v", status, err)
			}
			var attempts, history int
			if err := pool.QueryRowContext(t.Context(), `SELECT
				(SELECT count(*) FROM mail_outbox_attempts WHERE outbox_id=$1 AND outcome='failed' AND data_started_at IS NULL AND finished_at IS NOT NULL),
				(SELECT count(*) FROM dunning_notices)+(SELECT count(*) FROM beleg_sends)`, intent.ID).Scan(&attempts, &history); err != nil || attempts != 1 || history != 0 {
				t.Fatalf("incorrect pre-DATA bookkeeping: %d/%d, %v", attempts, history, err)
			}
		})
	}
}

func TestDigestOptOutBeforeSMTPDataIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	const email = "digest@example.invalid"
	user, err := st.CreateUser(ctx, "digest-editor", "digest-editor-password-1", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateUserAccount(ctx, user, "digest-editor", email); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateNotificationPreferences(ctx, user, true); err != nil {
		t.Fatal(err)
	}
	intent, _, err := st.CreateMailIntent(ctx, store.OutboxMail{
		Kind: "digest", Recipient: email, Subject: "Wochenübersicht", Body: "Bericht",
		DeliveryKey: fmt.Sprintf("notification-digest:%d:2026-11-02", user),
	})
	if err != nil {
		t.Fatal(err)
	}
	send := smtpRevokeAtRecipient(t, func() error { return st.UpdateNotificationPreferences(ctx, user, false) })
	status, err := st.AttemptMail(ctx, intent.ID, send)
	if err != nil || status != store.MailStatusHeld {
		t.Fatalf("digest after opt-out: status=%s err=%v", status, err)
	}
	var held, failedBeforeData bool
	if err := pool.QueryRowContext(ctx, `SELECT m.status='held' AND m.held_at IS NOT NULL AND m.attempt_seq=1,
		a.outcome='failed' AND a.finished_at IS NOT NULL AND a.data_started_at IS NULL
		FROM mail_outbox m JOIN mail_outbox_attempts a ON a.outbox_id=m.id AND a.attempt_no=m.attempt_seq
		WHERE m.id=$1`, intent.ID).Scan(&held, &failedBeforeData); err != nil || !held || !failedBeforeData {
		t.Fatalf("persisted digest: held=%t failed before DATA=%t err=%v", held, failedBeforeData, err)
	}
}

// smtpRevokeAtRecipient commits the change while the real SMTP client waits for
// its RCPT response. The intent has passed admission and owns a delivery attempt.
func smtpRevokeAtRecipient(t *testing.T, revoke func() error) store.MailSender {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var sawRecipient, sawData bool
	var revokeErr error
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = listener.Close()
		select {
		case <-done:
			if !sawRecipient || revokeErr != nil || sawData {
				t.Errorf("SMTP exchange: RCPT=%t revoke=%v DATA=%t", sawRecipient, revokeErr, sawData)
			}
		case <-time.After(10 * time.Second):
			t.Error("synthetic SMTP did not stop")
		}
	})
	go func() {
		defer close(done)
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = connection.Write([]byte("220 synthetic ESMTP\r\n"))
		reader := bufio.NewReader(connection)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(line, "RCPT TO:") {
				sawRecipient = true
				revokeErr = revoke()
				if revokeErr != nil {
					return
				}
			}
			if strings.TrimSpace(line) == "DATA" {
				sawData = true
				_, _ = connection.Write([]byte("550 unexpected DATA\r\n"))
				return
			}
			_, _ = connection.Write([]byte("250 synthetic\r\n"))
		}
	}()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{SMTPHost: host, SMTPPort: port, SMTPFrom: "synthetic@example.invalid"}
	return func(ctx context.Context, id, to, subject, body, _, _ string, _ []byte) error {
		return mail.SendWithMessageID(ctx, cfg, to, subject, body, nil, id)
	}
}
