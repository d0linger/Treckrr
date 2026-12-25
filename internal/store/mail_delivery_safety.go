package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/mail"
)

// rowScanner accepts both database rows and single-row query results.
type rowScanner interface {
	Scan(dest ...any) error
}

const outboxSelectColumns = `id, kind, COALESCE(neighbor_id,0), COALESCE(billing_year_id,0),
	recipient, subject, body, att_name, att_type, COALESCE(att_data,''::bytea), attempts,
	attempt_seq, status, COALESCE(delivery_key,''), COALESCE(message_id,''), claimed_at, terminal_at,
	COALESCE(meta,'{}'::jsonb), COALESCE(invoice_id,0)`

// MailSender performs one SMTP attempt using the durable Message-ID stored with
// the intent.
type MailSender func(context.Context, string, string, string, string, string, string, []byte) error

// scanOutboxMail decodes one durable delivery intent and its nullable clocks.
func scanOutboxMail(row rowScanner) (OutboxMail, error) {
	var (
		m                   OutboxMail
		meta                []byte
		claimedAt, terminal sql.NullTime
	)
	err := row.Scan(&m.ID, &m.Kind, &m.NeighborID, &m.BillingYearID, &m.Recipient,
		&m.Subject, &m.Body, &m.AttName, &m.AttType, &m.AttData, &m.Attempts,
		&m.AttemptSeq, &m.Status, &m.DeliveryKey, &m.MessageID, &claimedAt, &terminal, &meta, &m.InvoiceID)
	if err != nil {
		return OutboxMail{}, err
	}
	if claimedAt.Valid {
		m.ClaimedAt = claimedAt.Time
	}
	if terminal.Valid {
		m.TerminalAt = terminal.Time
	}
	if err := json.Unmarshal(meta, &m.Meta); err != nil {
		return OutboxMail{}, fmt.Errorf("decode outbox metadata for %d: %w", m.ID, err)
	}
	// Rows created before migration 0059 have no stored Message-ID. Derive the
	// same content identity on every read; the claim below persists it before
	// SMTP so legacy pending deliveries remain sendable and retry-stable.
	if strings.TrimSpace(m.MessageID) == "" {
		m.MessageID = defaultMessageID(m)
	}
	return m, nil
}

// AttemptMail immediately attempts a newly created durable intent. Callers must
// use CreateMailIntent's created result as the gate so duplicate requests cannot
// bypass retry backoff. The Message-ID tells whether the mail still has the content
// of this request. If a later one has replaced it, the attempt is left to that
// request: own is false, and status is that of the newer mail.
func (s *Store) AttemptMail(ctx context.Context, intent OutboxMail,
	send MailSender,
) (status string, own bool, err error) {
	m, err := s.outboxMail(ctx, intent.ID)
	if err != nil {
		return "", false, err
	}
	if m.MessageID == intent.MessageID {
		mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), perMailBudget)
		defer cancel()
		status, attempted, err := s.processOneOutboxMail(mctx, m, false, send)
		if err != nil || attempted {
			return status, attempted, err
		}
		// It is held, or another sender or request was faster.
		if m, err = s.outboxMail(mctx, intent.ID); err != nil {
			return "", false, err
		}
	}
	return m.Status, m.MessageID == intent.MessageID, nil
}

func (s *Store) outboxMail(ctx context.Context, id int64) (OutboxMail, error) {
	m, err := scanOutboxMail(s.db.QueryRowContext(ctx,
		`SELECT `+outboxSelectColumns+` FROM mail_outbox WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return OutboxMail{}, ErrNotFound
	}
	return m, err
}

// ProcessMailOutbox delivers due pending intents. Ambiguous deliveries are
// terminal and deliberately never selected for retry.
func (s *Store) ProcessMailOutbox(ctx context.Context,
	send MailSender,
) (delivered, exhausted int, err error) {
	// A process can die while it holds a claim. Once two per-message budgets
	// have elapsed the claim is stale. Every clock comparison uses the database
	// clock, which also stamped claimed_at, so app/DB clock skew cannot sweep a
	// live claim. A claim that provably never reached SMTP DATA cannot have
	// delivered anything and returns to the queue (or fails once its attempts
	// are exhausted). Anything else, including claims taken by older binaries
	// without a phase marker, may have been delivered and is never retried.
	staleAfter := (2 * perMailBudget).Seconds()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
		UPDATE mail_outbox
		   SET status=CASE WHEN attempts >= $2 THEN 'failed' ELSE 'pending' END,
		       terminal_at=CASE WHEN attempts >= $2 THEN now() END,
		       claimed_at=NULL, delivery_phase=NULL, next_attempt_at=now(),
		       last_error='worker stopped before SMTP DATA'
		 WHERE status='sending' AND delivery_phase='claimed'
		   AND claimed_at < now() - make_interval(secs => $1)
		 RETURNING `+outboxSelectColumns, staleAfter, outboxMaxAttempts)
	if err != nil {
		return 0, 0, err
	}
	var staleRecovered []OutboxMail
	for rows.Next() {
		m, scanErr := scanOutboxMail(rows)
		if scanErr != nil {
			_ = rows.Close()
			return 0, 0, scanErr
		}
		staleRecovered = append(staleRecovered, m)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	for _, m := range staleRecovered {
		outcome := "retry"
		if m.Status == MailStatusFailed {
			outcome = "failed"
		}
		if err := finishMailAttemptTx(ctx, tx, m.ID, m.AttemptSeq, outcome,
			"worker stopped before SMTP DATA"); err != nil {
			return 0, 0, err
		}
		if m.Status != MailStatusFailed {
			continue
		}
		if err := addMailAuditTx(ctx, tx, "mail_retry_failed", m, fmt.Sprintf(
			"%s endgültig NICHT zugestellt an %s (%d Versuche): worker stopped before SMTP DATA",
			m.Subject, m.Recipient, m.Attempts)); err != nil {
			return 0, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err = tx.QueryContext(ctx, `
		UPDATE mail_outbox
		   SET status='ambiguous', terminal_at=now(),
		       last_error=CASE WHEN last_error='' THEN 'worker stopped during delivery' ELSE last_error END
		 WHERE status='sending' AND claimed_at < now() - make_interval(secs => $1)
		 RETURNING `+outboxSelectColumns, staleAfter)
	if err != nil {
		return 0, 0, err
	}
	var staleAmbiguous []OutboxMail
	for rows.Next() {
		m, scanErr := scanOutboxMail(rows)
		if scanErr != nil {
			_ = rows.Close()
			return 0, 0, scanErr
		}
		staleAmbiguous = append(staleAmbiguous, m)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	// pgx does not permit another statement on this transaction while RETURNING
	// rows are open, so settle the attempt history only after fully buffering and
	// closing the result set above.
	for _, m := range staleAmbiguous {
		if err := finishMailAttemptTx(ctx, tx, m.ID, m.AttemptSeq, "ambiguous",
			"worker stopped during delivery"); err != nil {
			return 0, 0, err
		}
		if err := addMailAuditTx(ctx, tx, "mail_delivery_ambiguous", m,
			m.Subject+" · Zustellung nach Worker-Abbruch unklar; keine automatische Wiederholung"); err != nil {
			return 0, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	rows, err = s.db.QueryContext(ctx, `
		SELECT `+outboxSelectColumns+`
		  FROM mail_outbox
		 WHERE status='pending' AND next_attempt_at <= now()
		 ORDER BY id
		 LIMIT 10`)
	if err != nil {
		return 0, 0, err
	}
	var due []OutboxMail
	for rows.Next() {
		m, scanErr := scanOutboxMail(rows)
		if scanErr != nil {
			_ = rows.Close()
			return 0, 0, scanErr
		}
		due = append(due, m)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	for _, m := range due {
		if ctx.Err() != nil {
			return delivered, exhausted, nil
		}
		mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), perMailBudget)
		status, attempted, oneErr := s.processOneOutboxMail(mctx, m, true, send)
		cancel()
		if oneErr != nil {
			return delivered, exhausted, oneErr
		}
		if !attempted {
			continue
		}
		switch status {
		case MailStatusSent:
			delivered++
		case MailStatusFailed, MailStatusAmbiguous:
			exhausted++
		}
	}
	return delivered, exhausted, nil
}

// processOneOutboxMail atomically claims one intent, invokes its transport once,
// and settles the durable outcome without automatically retrying ambiguity.
func (s *Store) processOneOutboxMail(ctx context.Context, m OutboxMail, dueOnly bool,
	send MailSender,
) (status string, attempted bool, err error) {
	current, checkErr := s.mailIntentCurrent(ctx, m)
	if checkErr == nil && !current {
		status, err := s.holdStaleMail(ctx, m, MailStatusPending, 0)
		return status, false, err
	}
	var attempts, attemptSeq int
	// The backoff is added to the database clock, the same clock the due query
	// compares against, so app/DB skew cannot shorten or stretch it.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()
	if m.Kind == "digest" {
		if err := redactLegacyDigestBodies(ctx, tx, m.ID); err != nil {
			return "", false, err
		}
	}
	err = tx.QueryRowContext(ctx, `
		UPDATE mail_outbox
		   SET status='sending', claimed_at=now(), attempts=attempts+1,
		       attempt_seq=attempt_seq+1,
		       next_attempt_at=now() + make_interval(secs => $2),
		       delivery_phase='claimed',
		       message_id=COALESCE(NULLIF(message_id,''),$4)
		 WHERE id=$1 AND status='pending' AND ($3 = false OR next_attempt_at <= now())
		   AND (message_id IS NULL OR message_id='' OR message_id=$4)
		 RETURNING attempts, attempt_seq, body`, m.ID, outboxBackoff(m.Attempts+1).Seconds(), dueOnly, m.MessageID).
		Scan(&attempts, &attemptSeq, &m.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return m.Status, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mail_outbox_attempts (outbox_id, attempt_no)
		VALUES ($1,$2)`, m.ID, attemptSeq); err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	if checkErr != nil {
		// A mail that cannot be checked is not sent. As a failed attempt it waits for
		// its next turn, instead of stopping the mails behind it on every run.
		return s.settleRejected(ctx, m, attempts, attemptSeq, checkErr)
	}

	// Mark the claim as "DATA started" right before the SMTP DATA command. If
	// that write fails the transport aborts before DATA, so the mail is
	// definitely not delivered and the ordinary retry path applies.
	sendCtx := mail.WithDataStartHook(ctx, func(hookCtx context.Context) error {
		current, err := s.mailIntentCurrent(hookCtx, m)
		if err != nil {
			return err
		}
		if !current {
			return errStaleMail
		}
		tx, err := s.db.BeginTx(hookCtx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		res, err := tx.ExecContext(hookCtx, `
			UPDATE mail_outbox SET delivery_phase='data'
			 WHERE id=$1 AND status='sending' AND attempt_seq=$2 AND message_id=$3`, m.ID, attemptSeq, m.MessageID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return fmt.Errorf("delivery intent %d is no longer claimed", m.ID)
		}
		if _, err := tx.ExecContext(hookCtx, `
			UPDATE mail_outbox_attempts SET data_started_at=now()
			 WHERE outbox_id=$1 AND attempt_no=$2 AND outcome='sending'`, m.ID, attemptSeq); err != nil {
			return err
		}
		return tx.Commit()
	})
	sendErr := send(sendCtx, m.MessageID, m.Recipient, m.Subject, m.Body, m.AttName, m.AttType, m.AttData)
	if errors.Is(sendErr, errStaleMail) {
		status, err := s.holdStaleMail(ctx, m, MailStatusSending, attemptSeq)
		return status, true, err
	}
	if sendErr == nil {
		if err := s.settleDelivered(ctx, m, attempts, attemptSeq); err != nil {
			detail := "delivery confirmed but bookkeeping failed: " + safeMailError(err)
			markedStatus, markErr := s.markMailAmbiguous(ctx, m, attemptSeq, detail)
			if markErr != nil {
				return MailStatusSending, true, fmt.Errorf("settle delivered mail: %w", errors.Join(err, markErr))
			}
			return markedStatus, true, nil
		}
		return MailStatusSent, true, nil
	}
	if mail.IsAmbiguous(sendErr) {
		markedStatus, err := s.markMailAmbiguous(ctx, m, attemptSeq, safeMailError(sendErr))
		if err != nil {
			return MailStatusSending, true, err
		}
		return markedStatus, true, nil
	}
	return s.settleRejected(ctx, m, attempts, attemptSeq, sendErr)
}

// settleDelivered commits the sent state, business history, and audit atomically.
func (s *Store) settleDelivered(ctx context.Context, m OutboxMail, attempts, attemptSeq int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE mail_outbox
		   SET status='sent', sent_at=now(), terminal_at=now(), claimed_at=NULL, last_error=''
		 WHERE id=$1 AND status='sending'`, m.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return fmt.Errorf("delivery intent %d was not in sending state", m.ID)
	}
	if err := finishMailAttemptTx(ctx, tx, m.ID, attemptSeq, "sent", ""); err != nil {
		return err
	}

	channel := "e-mail"
	if attempts > 1 {
		channel = "e-mail (Wiederholung)"
	}
	if m.Kind == "mahnung" && m.NeighborID != 0 && m.BillingYearID != 0 && m.Meta.InvoiceNumber != "" {
		var grace any
		if !m.Meta.GraceUntil.IsZero() {
			grace = m.Meta.GraceUntil
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO dunning_notices
			       (billing_year_id, neighbor_id, invoice_number, stage, channel, grace_until, fee)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			m.BillingYearID, m.NeighborID, m.Meta.InvoiceNumber, m.Meta.Stage, channel, grace, m.Meta.Fee); err != nil {
			return err
		}
	}
	if m.NeighborID != 0 && m.BillingYearID != 0 && (m.Kind == "beleg" || m.Kind == "mahnung") {
		sendChannel := "e-mail"
		if m.Kind == "mahnung" {
			sendChannel = "mahnung"
		} else if attempts > 1 {
			sendChannel = "e-mail (Wiederholung)"
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO beleg_sends (billing_year_id, neighbor_id, channel, invoice_id) VALUES ($1,$2,$3,$4)`,
			m.BillingYearID, m.NeighborID, sendChannel, nullable(m.InvoiceID)); err != nil {
			return err
		}
	}
	action := m.Kind + "_email"
	if attempts > 1 {
		action = "mail_retry_sent"
	}
	if err := addMailAuditTx(ctx, tx, action, m, fmt.Sprintf(
		"%s nach %d Versuch(en) zugestellt an %s", m.Subject, attempts, m.Recipient)); err != nil {
		return err
	}
	return tx.Commit()
}

// settleRejected either schedules a bounded retry or records terminal failure.
func (s *Store) settleRejected(ctx context.Context, m OutboxMail, attempts, attemptSeq int, sendErr error) (string, bool, error) {
	status := MailStatusPending
	terminal := false
	if attempts >= outboxMaxAttempts {
		status = MailStatusFailed
		terminal = true
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", true, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		UPDATE mail_outbox
		   SET status=$2, claimed_at=NULL, terminal_at=CASE WHEN $3 THEN now() END, last_error=$4
		 WHERE id=$1 AND status='sending'`, m.ID, status, terminal, safeMailError(sendErr)); err != nil {
		return "", true, err
	}
	outcome := "retry"
	if status == MailStatusFailed {
		outcome = "failed"
	}
	if err := finishMailAttemptTx(ctx, tx, m.ID, attemptSeq, outcome, safeMailError(sendErr)); err != nil {
		return "", true, err
	}
	if status == MailStatusFailed {
		if err := addMailAuditTx(ctx, tx, "mail_retry_failed", m, fmt.Sprintf(
			"%s endgültig NICHT zugestellt an %s (%d Versuche): %s",
			m.Subject, m.Recipient, attempts, safeMailError(sendErr))); err != nil {
			return "", true, err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", true, err
	}
	return status, true, nil
}

// markMailAmbiguous parks an uncertain SMTP outcome for manual reconciliation.
func (s *Store) markMailAmbiguous(ctx context.Context, m OutboxMail, attemptSeq int, detail string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	if err := finishMailAttemptTx(ctx, tx, m.ID, attemptSeq, "ambiguous", detail); err != nil {
		return "", err
	}
	var status string
	err = tx.QueryRowContext(ctx, `
		UPDATE mail_outbox
		   SET status='ambiguous', terminal_at=now(), claimed_at=NULL, last_error=$2
		 WHERE id=$1 AND status='sending'
		 RETURNING status`, m.ID, detail).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.QueryRowContext(ctx, `SELECT status FROM mail_outbox WHERE id=$1`, m.ID).Scan(&status); err != nil {
			return "", err
		}
		return status, nil
	}
	if err != nil {
		return "", err
	}
	if err := addMailAuditTx(ctx, tx, "mail_delivery_ambiguous", m,
		m.Subject+" · Zustellung unklar; keine automatische Wiederholung · "+detail); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return MailStatusAmbiguous, nil
}

// finishMailAttemptTx closes the attempt row created with the delivery claim.
// Legacy claims may have no row, so a zero-row update is intentionally allowed.
func finishMailAttemptTx(ctx context.Context, tx *sql.Tx, outboxID int64, attemptNo int, outcome, detail string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE mail_outbox_attempts
		   SET outcome=$3, detail=$4, finished_at=now()
		 WHERE outbox_id=$1 AND attempt_no=$2 AND outcome='sending'`,
		outboxID, attemptNo, outcome, detail)
	return err
}

// addMailAuditTx appends delivery evidence within the settlement transaction.
func addMailAuditTx(ctx context.Context, tx *sql.Tx, action string, m OutboxMail, detail string) error {
	actor, _ := ctx.Value(auditActorKey{}).(AuditActor)
	if actor.Username == "" {
		ctx = WithAuditActor(ctx, AuditActor{Username: "system"})
	}
	return addAuditTx(ctx, tx, action, m.Kind, m.DeliveryKey, detail)
}

// safeMailError flattens control characters and bounds persisted error detail.
func safeMailError(err error) string {
	if err == nil {
		return ""
	}
	value := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(err.Error())
	value = strings.ToValidUTF8(value, "�")
	runes := []rune(value)
	if len(runes) > 1000 {
		value = string(runes[:1000])
	}
	return value
}

// PurgeSentMail removes delivered rows, discards held ones that nobody released
// in time, and redacts message bodies and attachment bytes from terminal
// failed/ambiguous rows older than the same approved retention cutoff.
// Recipient, subject, timestamps, error, delivery identity, and structured
// document metadata remain as the minimal failure ledger.
func (s *Store) PurgeSentMail(ctx context.Context, olderThan time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM mail_outbox WHERE status='sent' AND sent_at < $1`, olderThan); err != nil {
		return err
	}
	if err := expireHeldMailTx(ctx, tx, time.Now()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE mail_outbox
		   SET body='', att_name='', att_type='', att_data=NULL, redacted_at=now()
		 WHERE status IN ('failed','ambiguous')
		   AND redacted_at IS NULL
		   AND COALESCE(terminal_at, created_at) < $1`, olderThan); err != nil {
		return err
	}
	return tx.Commit()
}
