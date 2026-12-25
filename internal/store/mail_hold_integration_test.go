package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

// seedOutbox inserts one intent in the given state and returns its id.
func seedOutbox(t *testing.T, st *store.Store, recipient, status string) int64 {
	t.Helper()
	ctx := context.Background()
	m, _, err := st.CreateMailIntent(ctx, store.OutboxMail{
		Kind: "beleg", Recipient: recipient, Subject: "Rechnung " + status, Body: "b",
		DeliveryKey: "it:hold:" + recipient,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// TestRestoreHoldsRestoredOutboxMailIntegration verifies a restore parks every
// unfinished intent for operator release, and release/discard settle them with
// an audit line.
func TestRestoreHoldsRestoredOutboxMailIntegration(t *testing.T) {
	ctx := context.Background()
	st, pool, yearID, neighborID, _ := invoiceFixture(t, false)
	invoice := issueFixtureInvoice(t, st, yearID, neighborID)
	pending := seedOutbox(t, st, "pending@example.invalid", "pending")
	sending := seedOutbox(t, st, "sending@example.invalid", "sending")
	sent := seedOutbox(t, st, "sent@example.invalid", "sent")
	if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET attempts=6, created_at=now() - interval '1 year' WHERE id=$1`, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET status='sending', claimed_at=now() WHERE id=$1`, sending); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET status='sent', sent_at=now() WHERE id=$1`, sent); err != nil {
		t.Fatal(err)
	}
	// Already held in the backup: a reminder with an outdated amount. Without a
	// restore, sending it again would replace it.
	amount := dec("60")
	reminder := store.OutboxMail{
		Kind: "mahnung", BillingYearID: yearID, NeighborID: neighborID, InvoiceID: invoice.ID,
		Recipient: "outdated@example.invalid", Subject: "x", Body: "b",
		DeliveryKey: "it:hold:outdated@example.invalid", RetryFailed: true, ForceResend: true,
		Meta: store.OutboxMeta{OpenAmount: &amount},
	}
	outdated, _, err := st.CreateMailIntent(ctx, reminder)
	if err != nil {
		t.Fatal(err)
	}
	if status, _, err := st.AttemptMail(ctx, outdated, nil); err != nil || status != store.MailStatusHeld {
		t.Fatalf("outdated reminder: status=%q err=%v", status, err)
	}
	if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET held_at=now() - interval '91 days' WHERE id=$1`, outdated.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.ReconcileAfterRestore(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// The 90 days start with the restore, also for a mail that was held before.
	if err := st.PurgeSentMail(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	statusOf := func(id int64) string {
		var s string
		if err := pool.QueryRowContext(ctx, `SELECT status FROM mail_outbox WHERE id=$1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if statusOf(pending) != "held" || statusOf(sending) != "held" || statusOf(sent) != "sent" {
		t.Fatalf("statuses after restore: %s %s %s", statusOf(pending), statusOf(sending), statusOf(sent))
	}
	if n, err := st.HeldMailCount(ctx); err != nil || n != 3 {
		t.Fatalf("held count = %d, %v", n, err)
	}
	var audited bool
	if err := pool.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM audit_log WHERE action='mail_held_after_restore' AND detail LIKE '3 %')`).Scan(&audited); err != nil || !audited {
		t.Fatalf("no hold audit line (err=%v)", err)
	}

	// Held mail is never delivered automatically, even when due.
	if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET next_attempt_at=now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ProcessMailOutbox(ctx, func(context.Context, string, string, string, string, string, string, []byte) error {
		t.Fatal("held mail was delivered without release")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A new request for the same document reports the held state.
	reminder.Meta.OpenAmount = &invoice.Content.Gross
	for _, request := range []store.OutboxMail{{
		Kind: "beleg", Recipient: "pending@example.invalid", Subject: "x", Body: "b",
		DeliveryKey: "it:hold:pending@example.invalid", RetryFailed: true, ForceResend: true,
	}, reminder} {
		again, created, err := st.CreateMailIntent(ctx, request)
		if err != nil || created || again.Status != store.MailStatusHeld {
			t.Fatalf("held intent re-request for %s: status=%q created=%v err=%v", request.Recipient, again.Status, created, err)
		}
	}

	held, err := st.ListHeldMail(ctx, 10)
	if err != nil || len(held) != 3 || held[0].ID != pending {
		t.Fatalf("held list = %+v, %v", held, err)
	}
	released, err := st.ReleaseHeldMail(ctx, pending)
	if err != nil {
		t.Fatal(err)
	}
	if released.Attempts != 0 {
		t.Fatalf("released mail retained %d attempts, want 0", released.Attempts)
	}
	if _, err := st.DiscardHeldMail(ctx, sending); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReleaseHeldMail(ctx, sending); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("release of a discarded intent: %v", err)
	}
	delivered, _, err := st.ProcessMailOutbox(ctx, func(context.Context, string, string, string, string, string, string, []byte) error {
		return nil
	})
	if err != nil || delivered != 1 || statusOf(pending) != "sent" || statusOf(sending) != "failed" {
		t.Fatalf("after decisions: delivered=%d err=%v pending=%s sending=%s",
			delivered, err, statusOf(pending), statusOf(sending))
	}
	for _, action := range []string{"mail_held_released", "mail_held_discarded"} {
		if err := pool.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM audit_log WHERE action=$1)`, action).Scan(&audited); err != nil || !audited {
			t.Fatalf("no %s audit line (err=%v)", action, err)
		}
	}
}

// TestHeldMailExpiresIntegration: held mail is discarded unsent after 90 days,
// without its content, and younger mail keeps waiting.
func TestHeldMailExpiresIntegration(t *testing.T) {
	ctx := t.Context()
	st, pool := scratchStore(t)
	young, old := seedOutbox(t, st, "young@example.invalid", "young"), seedOutbox(t, st, "old@example.invalid", "old")
	for id, days := range map[int64]int{young: 89, old: 91} {
		if _, err := pool.ExecContext(ctx, `UPDATE mail_outbox SET status='held',
			held_at=now() - make_interval(days => $2), created_at=now() - interval '1 year' WHERE id=$1`, id, days); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // the second run finds nothing to do
		if err := st.PurgeSentMail(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[int64][2]string{young: {"held", "b"}, old: {"failed", ""}} {
		var got [2]string
		if err := pool.QueryRowContext(ctx, `SELECT status, body FROM mail_outbox WHERE id=$1`, id).Scan(&got[0], &got[1]); err != nil || got != want {
			t.Errorf("mail %d = %q, %v, want %q", id, got, err, want)
		}
	}
	var audited int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE action='mail_held_expired'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audit entries = %d, %v, want one", audited, err)
	}
}

// TestStaleClaimBeforeDataIsRetriedIntegration verifies a crashed claim that
// never reached SMTP DATA returns to the queue, while claims that did (or that
// an older binary made without a phase) stay terminal and ambiguous.
func TestStaleClaimBeforeDataIsRetriedIntegration(t *testing.T) {
	ctx := context.Background()
	st, pool := scratchStore(t)
	claimed := seedOutbox(t, st, "claimed@example.invalid", "claimed")
	data := seedOutbox(t, st, "data@example.invalid", "data")
	legacy := seedOutbox(t, st, "legacy@example.invalid", "legacy")
	exhausted := seedOutbox(t, st, "exhausted@example.invalid", "exhausted")
	for id, phase := range map[int64]any{claimed: "claimed", data: "data", legacy: nil} {
		if _, err := pool.ExecContext(ctx, `
			UPDATE mail_outbox
			   SET status='sending', attempts=1, delivery_phase=$2,
			       claimed_at=now() - interval '10 minutes'
			 WHERE id=$1`, id, phase); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.ExecContext(ctx, `
		UPDATE mail_outbox
		   SET status='sending', attempts=100, delivery_phase='claimed',
		       claimed_at=now() - interval '10 minutes'
		 WHERE id=$1`, exhausted); err != nil {
		t.Fatal(err)
	}
	var sentTo []string
	delivered, _, err := st.ProcessMailOutbox(ctx, func(_ context.Context, _, to, _, _, _, _ string, _ []byte) error {
		sentTo = append(sentTo, to)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if delivered != 1 || len(sentTo) != 1 || sentTo[0] != "claimed@example.invalid" {
		t.Fatalf("delivered=%d to=%v", delivered, sentTo)
	}
	for id, want := range map[int64]string{
		claimed: "sent", data: "ambiguous", legacy: "ambiguous", exhausted: "failed",
	} {
		var got string
		if err := pool.QueryRowContext(ctx, `SELECT status FROM mail_outbox WHERE id=$1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("intent %d status=%s, want %s", id, got, want)
		}
	}
	var failedAudits int
	if err := pool.QueryRowContext(ctx, `
		SELECT count(*) FROM audit_log
		 WHERE action='mail_retry_failed' AND entity_id='it:hold:exhausted@example.invalid'`).Scan(&failedAudits); err != nil {
		t.Fatal(err)
	}
	if failedAudits != 1 {
		t.Fatalf("stale exhausted mail audit count = %d, want 1", failedAudits)
	}
}

// TestOutboxClaimUsesDatabaseClockIntegration verifies the claim records its
// phase before the transport runs and the retry backoff is computed on the
// database clock that the due query compares against.
func TestOutboxClaimUsesDatabaseClockIntegration(t *testing.T) {
	ctx := context.Background()
	st, pool := scratchStore(t)
	intent, _, err := st.CreateMailIntent(ctx, store.OutboxMail{
		Kind: "beleg", Recipient: "clock@example.invalid", Subject: "x", Body: "b",
	})
	if err != nil {
		t.Fatal(err)
	}
	var phase string
	status, _, err := st.AttemptMail(ctx, intent, func(context.Context, string, string, string, string, string, string, []byte) error {
		if err := pool.QueryRowContext(ctx, `SELECT COALESCE(delivery_phase,'') FROM mail_outbox WHERE id=$1`, intent.ID).Scan(&phase); err != nil {
			t.Error(err)
		}
		return errors.New("smtp down")
	})
	if err != nil || status != store.MailStatusPending || phase != "claimed" {
		t.Fatalf("status=%q phase=%q err=%v", status, phase, err)
	}
	var backoffOK bool
	if err := pool.QueryRowContext(ctx, `
		SELECT next_attempt_at - now() BETWEEN interval '14 minutes' AND interval '16 minutes'
		  FROM mail_outbox WHERE id=$1`, intent.ID).Scan(&backoffOK); err != nil || !backoffOK {
		t.Fatalf("backoff not on the database clock (ok=%v err=%v)", backoffOK, err)
	}
}
