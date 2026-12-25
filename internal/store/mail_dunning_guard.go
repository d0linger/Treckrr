package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

var errStaleMail = errors.New("delivery intent is no longer current")

// staleMail returns the audit action and the reason for holding a mail of this
// kind. The reason also marks the mail as one that a new invoice or reminder may
// replace, see CreateMailIntent.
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

// mailIntentCurrent rechecks the digest recipient or the open amount that a
// reminder or an invoice asks for, at claim time and just before SMTP DATA,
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
	open, err := s.InvoiceDocumentRemaining(ctx, m.InvoiceID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && open.Equal(*m.Meta.OpenAmount), err
}

// waitingMailOutdatedTx reports whether a waiting mail no longer asks for what is
// open on its invoice. That is also assumed if an older version did not record the
// invoice or the amount. The caller holds the lock on the neighbor, so no payment
// comes in between.
func waitingMailOutdatedTx(ctx context.Context, tx *sql.Tx, invoiceID int64, asked decimal.NullDecimal) (bool, error) {
	if invoiceID == 0 || !asked.Valid {
		return true, nil
	}
	open, err := invoiceRemainingTx(ctx, tx, invoiceID)
	return err == nil && !open.Equal(asked.Decimal), err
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
