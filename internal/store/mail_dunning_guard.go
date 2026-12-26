package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/models"
)

var errStaleMail = errors.New("delivery intent is no longer current")

// staleMail returns the audit action and the reason for holding a mail of this
// kind. The reason also marks the mail as one that a new invoice or reminder may
// replace, see mailOutdated.
func staleMail(kind string) (action, reason string) {
	switch kind {
	case "digest":
		return "mail_held_stale_digest", "Empfang der Wochenübersicht für diese Adresse nicht mehr freigegeben."
	case "beleg":
		return "mail_held_stale_invoice", "Zahlungsstand der Rechnung veraltet oder Rechnung storniert; eine gültige Rechnung bitte erneut senden."
	default:
		return "mail_held_stale_reminder", "Zahlungsstand der Mahnung veraltet; bitte eine neue Mahnung erstellen."
	}
}

// mailIntentCurrent rechecks the digest recipient or the open amount and due date
// that a reminder or an invoice names, at claim time and just before SMTP DATA,
// including for manual retries.
func (s *Store) mailIntentCurrent(ctx context.Context, m OutboxMail) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, mailCheckBudget)
	defer cancel()
	if m.Kind == "digest" {
		// Weekly digest keys, including historical ones, bind an intent to
		// the original user and week. Never infer ownership from an address.
		key, ok := strings.CutPrefix(m.DeliveryKey, "notification-digest:")
		rawID, week, found := strings.Cut(key, ":")
		userID, idErr := strconv.ParseInt(rawID, 10, 64)
		_, dateErr := time.Parse(time.DateOnly, week)
		if !ok || !found || idErr != nil || userID <= 0 || dateErr != nil {
			return false, nil
		}
		var current bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM users u JOIN user_notification_preferences p ON p.user_id=u.id
			 WHERE u.id=$1 AND NOT u.disabled AND p.weekly_email AND u.email=$2 AND u.email<>'')`,
			userID, m.Recipient).Scan(&current)
		return current, err
	}
	switch m.Kind {
	case "mahnung":
		if m.InvoiceID <= 0 || m.NeighborID <= 0 || m.BillingYearID <= 0 ||
			m.Meta.OpenAmount == nil || !m.Meta.OpenAmount.IsPositive() || !m.Meta.Fee.IsZero() {
			return false, nil
		}
	case "beleg":
		// Queued before invoice mails recorded their invoice and its open amount:
		// nothing to compare.
		if m.InvoiceID <= 0 || m.Meta.OpenAmount == nil {
			return true, nil
		}
	default:
		return true, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return false, fmt.Errorf("offener Betrag nicht lesbar: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	current, err := asksForCurrentTx(ctx, tx, m)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("offener Betrag nicht lesbar: %w", err)
	}
	return current, nil
}

// asksForCurrentTx reports whether the mail names the open amount and the due date
// that its invoice has now. A mail without a date (invoice settled, or queued before
// dates were recorded) is judged by its amount. The caller holds a snapshot or the
// lock on the neighbor, see invoiceRemainingTx.
func asksForCurrentTx(ctx context.Context, tx *sql.Tx, m OutboxMail) (bool, error) {
	open, err := invoiceRemainingTx(ctx, tx, m.InvoiceID)
	if err != nil || !open.Equal(*m.Meta.OpenAmount) || m.Meta.DueOn == "" {
		return err == nil && open.Equal(*m.Meta.OpenAmount), err
	}
	var issued time.Time
	var term sql.NullInt64
	var company models.Company
	err = tx.QueryRowContext(ctx, `
		SELECT iv.issued_on, COALESCE(iv.payment_term_days, n.payment_term_days), c.payment_term_days
		  FROM invoices iv JOIN neighbors n ON n.id=iv.neighbor_id CROSS JOIN company c
		 WHERE iv.id=$1`, m.InvoiceID).Scan(&issued, &term, &company.PaymentTermDays)
	days := company.EffectiveTermDays()
	if term.Valid {
		days = int(term.Int64)
	}
	return err == nil && issued.AddDate(0, 0, days).Format(time.DateOnly) == m.Meta.DueOn, err
}

// mailOutdated is true for a waiting mail that names another amount or due date than a
// new request ($3, $5), and for one that is held for that reason ($4). One that records
// no date is judged by its amount. About a mail held after a restore only an operator
// decides.
const mailOutdated = `(status='pending' AND ((meta->>'open_amount')::numeric IS DISTINCT FROM $3
		                                 OR COALESCE(meta->>'due_on'<>$5, false))
		       OR status='held' AND last_error=$4)`

// replacesOutdatedTx reports whether a request may replace the mail of its delivery key
// if that is outdated: it must name what applies now, or a late one would replace a
// newer mail. A batch may do so too, as the outdated mail was never sent. The caller holds the lock on the neighbor, which keeps the
// balance still. It is read only if there is something to replace.
func replacesOutdatedTx(ctx context.Context, tx *sql.Tx, m OutboxMail) (bool, error) {
	if m.InvoiceID == 0 || m.Meta.OpenAmount == nil {
		return false, nil
	}
	_, staleReason := staleMail(m.Kind)
	var outdated bool
	err := tx.QueryRowContext(ctx, `
		SELECT `+mailOutdated+mailOfKey,
		m.DeliveryKey, m.InvoiceID, m.Meta.OpenAmount, staleReason, m.Meta.DueOn).Scan(&outdated)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !outdated {
		return false, err
	}
	return asksForCurrentTx(ctx, tx, m)
}

// holdStaleMail keeps the original payload and identity for inspection.
// Only the current owner may hold a sending attempt; a concurrent sender is
// never changed by a pre-claim check.
func (s *Store) holdStaleMail(ctx context.Context, m OutboxMail, expected string, attemptSeq int) (string, error) {
	action, reason := staleMail(m.Kind)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE mail_outbox
		SET status='held', held_at=now(), claimed_at=NULL, terminal_at=NULL,
		    delivery_phase=NULL, last_error=$4
		WHERE id=$1 AND status=$2 AND ($3=0 OR attempt_seq=$3)
		  AND (message_id IS NULL OR message_id='' OR message_id=$5)`,
		m.ID, expected, attemptSeq, reason, m.MessageID)
	if err != nil {
		return "", err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if changed == 0 {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM mail_outbox WHERE id=$1`, m.ID).Scan(&status)
		return status, err
	}
	if attemptSeq > 0 {
		if err := finishMailAttemptTx(ctx, tx, m.ID, attemptSeq, "failed", reason); err != nil {
			return "", err
		}
	}
	if err := addMailAuditTx(withSystemAuditActor(ctx), tx, action, m, reason); err != nil {
		return "", err
	}
	return MailStatusHeld, tx.Commit()
}
