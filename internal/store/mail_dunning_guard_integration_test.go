//go:build integration

package store_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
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
			if _, _, err := st.AttemptMail(t.Context(), intent, func(context.Context, string, string, string, string, string, string, []byte) error {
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
				status, _, err = st.AttemptMail(t.Context(), fresh, func(_ context.Context, _, _, _, body, _, _ string, _ []byte) error {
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
// waiting mail at once, also if that was queued without a link to its invoice. The
// new mail is checked like any other, and the older request leaves it alone. A mail
// stays as it is if it is up to date, being sent or held for another reason, and if the
// request is part of a batch or comes late, with an older amount.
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
			refused := func(why, amount string, explicit bool) {
				t.Helper()
				if got := request(amount, explicit); got.err != nil || got.replaced {
					t.Fatalf("%s replaced the mail: %+v", why, got)
				}
			}
			attempt := func(mail store.OutboxMail, smtp error, wantStatus string, wantOwn bool, wantSent string) {
				t.Helper()
				var sent string
				status, own, err := st.AttemptMail(ctx, mail, func(_ context.Context, _, _, _, body, _, _ string, _ []byte) error {
					sent = body
					return smtp
				})
				if err != nil || status != wantStatus || own != wantOwn || sent != wantSent {
					t.Fatalf("attempt: status=%s own=%t sent=%q err=%v; want %s, %t, %q", status, own, sent, err, wantStatus, wantOwn, wantSent)
				}
			}
			pay := func(amount string) {
				t.Helper()
				if err := st.AddPayment(ctx, yearID, neighborID, dec(amount), day(2026, 9, 11), "synthetic", "bank"); err != nil {
					t.Fatal(err)
				}
			}

			older := request("100", true)
			if older.err != nil {
				t.Fatal(older.err)
			}
			attempt(older.mail, errors.New("synthetic SMTP unavailable"), store.MailStatusPending, true, "Demand 100")
			refused("a request for the same amount", "100", true)
			if legacy != "" {
				if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET invoice_id=NULL,meta=meta-'open_amount' WHERE id=$1`, older.mail.ID); err != nil {
					t.Fatal(err)
				}
			}
			pay("40")
			refused("a batch", "60", false)
			refused("a late request", "100", true)

			// The request decides by what it finds when it gets hold of the mail.
			for _, status := range []string{store.MailStatusSending, store.MailStatusHeld} {
				other, err := pool.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = other.Rollback() }()
				var otherPID int
				if err := other.QueryRowContext(ctx, `UPDATE mail_outbox SET status=$2, last_error='Synthetic decision'
					WHERE id=$1 RETURNING pg_backend_pid()`, older.mail.ID, status).Scan(&otherPID); err != nil {
					t.Fatal(err)
				}
				done := make(chan result, 1)
				go func() { done <- request("60", true) }()
				waitForDatabaseBlock(t, ctx, pool, otherPID)
				if err := other.Commit(); err != nil {
					t.Fatal(err)
				}
				if got := <-done; got.err != nil || got.replaced || got.mail.Status != status {
					t.Fatalf("a mail was replaced although it was %s in the meantime: %+v", status, got)
				}
				if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET status='pending', last_error='' WHERE id=$1`, older.mail.ID); err != nil {
					t.Fatal(err)
				}
			}

			newer := request("60", true)
			if newer.err != nil || !newer.replaced || newer.mail.ID != older.mail.ID ||
				newer.mail.Status != store.MailStatusPending || newer.mail.Attempts != 0 {
				t.Fatalf("the waiting mail was not replaced: %+v", newer)
			}
			attempt(older.mail, nil, store.MailStatusPending, false, "")
			refused("a late request", "100", true)

			pay("20")
			attempt(newer.mail, nil, store.MailStatusHeld, true, "")
			refused("a batch", "40", false)
			refused("a late request", "60", true)
			latest := request("40", true)
			if latest.err != nil || !latest.replaced || latest.mail.ID != older.mail.ID {
				t.Fatalf("the held mail was not replaced: %+v", latest)
			}
			attempt(latest.mail, nil, store.MailStatusSent, true, "Demand 40")
			attempt(newer.mail, nil, store.MailStatusSent, false, "")
			if kind == "beleg" {
				if sent, err := st.LastInvoiceBelegSend(ctx, yearID, neighborID, invoice.ID); err != nil || sent == nil {
					t.Fatalf("the invoice does not count as sent: %v, %v", sent, err)
				}
			}
		})
	}
}

// TestMailReplacedDuringAttemptIntegration lets a newer request replace and deliver
// a mail right before the request for it claims it. The older request leaves the
// newer mail alone and reports that it is already sent.
func TestMailReplacedDuringAttemptIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	older, _, err := st.CreateMailIntent(ctx, store.OutboxMail{
		Kind: "beleg", Recipient: "synthetic@example.invalid", Subject: "Synthetic", Body: "b",
	})
	if err != nil {
		t.Fatal(err)
	}
	newer, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = newer.Rollback() }()
	var newerPID int
	if err := newer.QueryRowContext(ctx, `UPDATE mail_outbox SET status='sent',message_id='<newer@example.invalid>' WHERE id=$1
		RETURNING pg_backend_pid()`, older.ID).Scan(&newerPID); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		status string
		own    bool
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		status, own, err := st.AttemptMail(ctx, older, func(context.Context, string, string, string, string, string, string, []byte) error {
			t.Error("the older request sent a mail")
			return nil
		})
		done <- outcome{status, own, err}
	}()
	waitForDatabaseBlock(t, ctx, pool, newerPID)
	if err := newer.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got != (outcome{status: store.MailStatusSent}) {
		t.Fatalf("the older request reports %+v; want that the newer mail is sent", got)
	}
}

// TestReminderQueuedAgainByEarlierVersionIntegration starts with two mails of an
// earlier version: a reminder without a link to its invoice and the one that was
// queued for it under a longer key. Only the later one counts, whatever became of the
// first. Once it is sent, the same reminder does not go out again.
func TestReminderQueuedAgainByEarlierVersionIntegration(t *testing.T) {
	for _, first := range []string{store.MailStatusHeld, store.MailStatusPending, store.MailStatusFailed} {
		t.Run(first, func(t *testing.T) {
			st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
			invoice := issueFixtureInvoice(t, st, yearID, neighborID)
			ctx := t.Context()
			request := func(key, amount string) (store.OutboxMail, bool) {
				t.Helper()
				open := dec(amount)
				mail, created, err := st.CreateMailIntent(ctx, store.OutboxMail{
					Kind: "mahnung", BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
					Recipient: "synthetic@example.invalid", Subject: "Synthetic", Body: "Demand " + amount,
					DeliveryKey: key, RetryFailed: true, ForceResend: true,
					Meta: store.OutboxMeta{InvoiceNumber: invoice.Number, OpenAmount: &open},
				})
				if err != nil {
					t.Fatal(err)
				}
				return mail, created
			}
			unlinked, _ := request("reminder", "100")
			later, _ := request(fmt.Sprintf("reminder:verified:%d:100.00", unlinked.ID), "100")
			if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET status=$2, invoice_id=NULL, meta=meta-'open_amount',
				last_error='Zahlungsstand der Mahnung veraltet; bitte eine neue Mahnung erstellen.' WHERE id=$1`, unlinked.ID, first); err != nil {
				t.Fatal(err)
			}

			if got, created := request("reminder", "100"); created || got.ID != later.ID || got.Status != store.MailStatusPending {
				t.Fatalf("while the later mail waits: %+v, created=%t; want that mail", got, created)
			}
			if err := st.AddPayment(ctx, yearID, neighborID, dec("40"), day(2026, 9, 11), "synthetic", "bank"); err != nil {
				t.Fatal(err)
			}
			replaced, created := request("reminder", "60")
			if !created || replaced.ID != later.ID {
				t.Fatalf("after a payment: %+v, created=%t; want the later mail replaced", replaced, created)
			}
			if status, _, err := st.AttemptMail(ctx, replaced, func(context.Context, string, string, string, string, string, string, []byte) error {
				return nil
			}); err != nil || status != store.MailStatusSent {
				t.Fatalf("the later mail: status=%s err=%v", status, err)
			}
			if got, created := request("reminder", "60"); created || got.Status != store.MailStatusSent {
				t.Fatalf("after the delivery: %+v, created=%t; want no second reminder", got, created)
			}
		})
	}
}

// TestSlowBalanceKeepsOutboxOpenIntegration queues invoice mails while the account
// cannot be read. Only a request that may replace an outdated mail needs the balance.
// It waits, and other mails can be queued in the meantime.
func TestSlowBalanceKeepsOutboxOpenIntegration(t *testing.T) {
	st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
	invoice := issueFixtureInvoice(t, st, yearID, neighborID)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	queue := func(key, amount string, explicit bool) (string, error) {
		open := dec(amount)
		mail, _, err := st.CreateMailIntent(ctx, store.OutboxMail{
			Kind: "beleg", BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
			Recipient: "synthetic@example.invalid", Subject: "Synthetic", Body: "b", DeliveryKey: key,
			RetryFailed: explicit, Meta: store.OutboxMeta{OpenAmount: &open},
		})
		return mail.Status, err
	}
	for _, key := range []string{"waiting", "delivered", "restored"} {
		if _, err := queue(key, "60", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET last_error='Nach Wiederherstellung angehalten',
		status=CASE delivery_key WHEN 'delivered' THEN 'sent' ELSE 'held' END WHERE delivery_key<>'waiting'`); err != nil {
		t.Fatal(err)
	}
	blocker, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	var blockerPID int
	if _, err := blocker.ExecContext(ctx, `LOCK TABLE neighbor_ledger IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	if err := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, key, amount string
		explicit          bool
		want              string
	}{
		{"a batch", "waiting", "100", false, store.MailStatusPending},
		{"a request for the amount that waits", "waiting", "60", true, store.MailStatusPending},
		{"the first mail", "first", "100", true, store.MailStatusPending},
		{"sending a delivered invoice again", "delivered", "100", true, store.MailStatusSent},
		{"a mail held after a restore", "restored", "100", true, store.MailStatusHeld},
	} {
		if status, err := queue(tc.key, tc.amount, tc.explicit); err != nil || status != tc.want {
			t.Fatalf("%s needs the balance: status=%q err=%v, want %s", tc.name, status, err, tc.want)
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := queue("waiting", "100", true)
		done <- err
	}()
	waitForDatabaseBlock(t, ctx, pool, blockerPID)
	if err := st.EnqueueMail(ctx, store.OutboxMail{Kind: "beleg", Recipient: "other@example.invalid", Subject: "Synthetic", Body: "b"}); err != nil {
		t.Fatalf("another mail cannot be queued: %v", err)
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestUncheckableMailKeepsQueueMovingIntegration breaks the account of an invoice
// whose mail is due. That mail is not sent and waits for its next turn, and the
// one behind it goes out. After the last turn the mail is given up like any other: the
// outbox names the reason, and once the account is repaired an admin can retry it.
func TestUncheckableMailKeepsQueueMovingIntegration(t *testing.T) {
	const broken, behind = "broken@example.invalid", "behind@example.invalid"
	for _, tc := range []struct {
		name, reason, disturb, repair string
		turns                         int
		status                        string
	}{
		// A reversal without the payment it reverses makes the balance unreadable.
		{
			"unreadable", "payment", `INSERT INTO payments (billing_year_id,neighbor_id,amount)
				SELECT billing_year_id,neighbor_id,-1 FROM invoices`,
			`UPDATE payments SET deleted_at=now() WHERE amount=-1`, 6, store.MailStatusFailed,
		},
		{"hanging", "deadline", `BEGIN; LOCK TABLE neighbor_ledger IN ACCESS EXCLUSIVE MODE`, `ROLLBACK`, 1, store.MailStatusPending},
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
			for range tc.turns - 1 {
				if sent := deliver(`SELECT 1`); len(sent) != 0 {
					t.Fatalf("sent to %v; want nothing while the account is broken", sent)
				}
			}
			var id int64
			var attempts int
			var waits bool
			var status, reason string
			if err := pool.QueryRowContext(ctx, `SELECT id, attempts, next_attempt_at>now(), status, last_error
				FROM mail_outbox WHERE recipient=$1`, broken).Scan(&id, &attempts, &waits, &status, &reason); err != nil {
				t.Fatal(err)
			}
			if status != tc.status || attempts != tc.turns || !waits ||
				!strings.HasPrefix(reason, "offener Betrag nicht lesbar: ") || !strings.Contains(reason, tc.reason) {
				t.Fatalf("after %d turn(s): status=%s attempts=%d waits=%t reason=%q", tc.turns, status, attempts, waits, reason)
			}
			if status == store.MailStatusFailed {
				if _, err := st.RequeueMail(ctx, id, false); err != nil {
					t.Fatal(err)
				}
			}
			if sent := deliver(tc.repair); len(sent) != 1 || sent[0] != broken {
				t.Fatalf("sent to %v; want the mail once its account is readable", sent)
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
			status, _, err := st.AttemptMail(t.Context(), intent, send)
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
	status, _, err := st.AttemptMail(ctx, intent, send)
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

// TestMailDueDateGuardIntegration changes the payment term while a mail waits. The due
// date of an invoice without a stored term moves with it: the mail with the old date is
// not sent, a late request with that date changes nothing, and a new one replaces it. A
// stored term does not move, and a mail that records no date is judged by its amount.
func TestMailDueDateGuardIntegration(t *testing.T) {
	for _, kind := range []string{"beleg", "mahnung"} {
		for _, tc := range []struct {
			name, change, moved string
		}{
			{"stored term", `UPDATE neighbors SET payment_term_days=30`, ""},
			{"invalid company term", `UPDATE invoices SET payment_term_days=NULL; UPDATE company SET payment_term_days=-1`, ""},
			{"neighbor", `UPDATE neighbors SET payment_term_days=30`, "2026-10-10"},
			{"company", `UPDATE company SET payment_term_days=20`, "2026-09-30"},
		} {
			t.Run(kind+" "+tc.name, func(t *testing.T) {
				st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
				ctx := t.Context()
				exec := func(query string) {
					t.Helper()
					if _, err := pool.ExecContext(ctx, query); err != nil {
						t.Fatal(err)
					}
				}
				exec(`UPDATE company SET payment_term_days=14`)
				invoice := issueFixtureInvoice(t, st, yearID, neighborID)
				if tc.moved != "" {
					exec(`UPDATE invoices SET payment_term_days=NULL`)
				}
				open := invoice.Content.Gross
				request := func(key, due string) (store.OutboxMail, bool) {
					t.Helper()
					mail, created, err := st.CreateMailIntent(ctx, store.OutboxMail{
						Kind: kind, BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
						Recipient: "synthetic@example.invalid", Subject: "Synthetic", Body: "due " + due, DeliveryKey: key, RetryFailed: true,
						Meta: store.OutboxMeta{InvoiceNumber: invoice.Number, OpenAmount: &open, DueOn: due},
					})
					if err != nil {
						t.Fatal(err)
					}
					return mail, created
				}
				deliver := func() (bodies []string) {
					t.Helper()
					exec(`UPDATE mail_outbox SET next_attempt_at=now()`)
					if _, _, err := st.ProcessMailOutbox(ctx, func(_ context.Context, _, _, _, body, _, _ string, _ []byte) error {
						bodies = append(bodies, body)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					return bodies
				}
				const first = "2026-09-24"
				waiting, _ := request("waiting", first)
				replaced, _ := request("replaced", first)
				request("undated", "")
				exec(tc.change)
				if tc.moved == "" {
					if sent := deliver(); len(sent) != 3 {
						t.Fatalf("sent %q, want all three", sent)
					}
					return
				}
				if mail, created := request("replaced", tc.moved); !created || mail.ID != replaced.ID {
					t.Fatalf("the waiting mail with the old date was not replaced: %+v", mail)
				}
				if _, created := request("replaced", first); created {
					t.Fatal("a late request with the old date replaced the waiting mail")
				}
				if sent := deliver(); len(sent) != 2 || !slices.Contains(sent, "due "+tc.moved) || !slices.Contains(sent, "due ") {
					t.Fatalf("sent %q, want the replaced and the undated mail", sent)
				}
				if mail, created := request("waiting", tc.moved); !created || mail.ID != waiting.ID {
					t.Fatalf("the held mail was not replaced: %+v", mail)
				}
				if sent := deliver(); len(sent) != 1 || sent[0] != "due "+tc.moved {
					t.Fatalf("sent %q, want the mail with the new date", sent)
				}
			})
		}
	}
}
