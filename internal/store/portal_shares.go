package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
)

// PortalPermissions are the request kinds one portal link allows. Reading the
// account and answering it (confirm or object) is always possible.
type PortalPermissions struct {
	Jobs    bool // ask for work
	Contact bool // propose new contact data
	Usage   bool // report hours on a machine the neighbor drove
}

// Any reports whether the link allows at least one kind of request.
func (p PortalPermissions) Any() bool { return p.Jobs || p.Contact || p.Usage }

// Allows reports whether the link may file and answer requests of a kind.
func (p PortalPermissions) Allows(kind string) bool {
	switch kind {
	case PortalKindJob:
		return p.Jobs
	case PortalKindContact:
		return p.Contact
	case PortalKindUsage:
		return p.Usage
	default:
		return false
	}
}

// PortalShare is one revocable public link to a neighbor's portal across all
// billing years. Only the hash of its bearer token is stored.
type PortalShare struct {
	ID         int64
	NeighborID int64
	ExpiresAt  time.Time
	PortalPermissions
	CreatedBy  string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// PortalEvent is one data-minimal entry of a neighbor's portal access log.
type PortalEvent struct {
	Event     string
	CreatedAt time.Time
}

// CreatePortalShare stores the hash of a new portal link. It refuses an
// unknown neighbor (ErrNotFound) and an anonymized one (ErrNeighborAnonymized)
// and prunes links that expired more than 30 days ago in the same statement.
func (s *Store) CreatePortalShare(ctx context.Context, tokenHash string, neighborID int64, expires time.Time, perms PortalPermissions, createdBy string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if err := lockPersonalDataNeighbor(ctx, tx, neighborID); err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `
		WITH pruned AS (DELETE FROM neighbor_portal_shares WHERE expires_at < now() - interval '30 days')
		INSERT INTO neighbor_portal_shares
			(token_hash, neighbor_id, expires_at, allow_jobs, allow_contact, allow_usage, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id`,
		tokenHash, neighborID, expires, perms.Jobs, perms.Contact, perms.Usage, createdBy).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// ResolvePortalShare validates a token hash and returns the link it belongs
// to. Missing, expired and revoked links and links of an anonymized neighbor
// yield ok=false. last_used_at is stamped at most once per calendar day,
// decided by the database clock.
func (s *Store) ResolvePortalShare(ctx context.Context, tokenHash string) (PortalShare, bool, error) {
	var share PortalShare
	var usedToday bool
	err := s.db.QueryRowContext(ctx, `
		SELECT sh.id, sh.neighbor_id, sh.expires_at, sh.allow_jobs, sh.allow_contact, sh.allow_usage,
		       sh.created_by, sh.created_at, sh.last_used_at,
		       (sh.last_used_at IS NOT NULL AND sh.last_used_at::date = CURRENT_DATE)
		  FROM neighbor_portal_shares sh JOIN neighbors n ON n.id = sh.neighbor_id
		 WHERE sh.token_hash = $1 AND sh.expires_at > now() AND NOT n.anonymized`,
		tokenHash).Scan(&share.ID, &share.NeighborID, &share.ExpiresAt, &share.Jobs, &share.Contact, &share.Usage,
		&share.CreatedBy, &share.CreatedAt, &share.LastUsedAt, &usedToday)
	if errors.Is(err, sql.ErrNoRows) {
		return PortalShare{}, false, nil
	}
	if err != nil {
		return PortalShare{}, false, err
	}
	if !usedToday {
		// The date test is repeated in the write, so page loads arriving
		// together stamp the day once.
		_, _ = s.db.ExecContext(ctx, `UPDATE neighbor_portal_shares SET last_used_at = now()
			WHERE id = $1 AND (last_used_at IS NULL OR last_used_at::date < CURRENT_DATE)`, share.ID) // best-effort
	}
	return share, true, nil
}

// PortalShareNeighbor returns the neighbor a still-active link belongs to
// without counting as a use of the link. It serves the operator's one-time
// display of a new link.
func (s *Store) PortalShareNeighbor(ctx context.Context, tokenHash string) (neighborID int64, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT sh.neighbor_id FROM neighbor_portal_shares sh JOIN neighbors n ON n.id = sh.neighbor_id
		 WHERE sh.token_hash = $1 AND sh.expires_at > now() AND NOT n.anonymized`, tokenHash).Scan(&neighborID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return neighborID, err == nil, err
}

// ListPortalShares returns a neighbor's unexpired portal links, newest first.
func (s *Store) ListPortalShares(ctx context.Context, neighborID int64) ([]PortalShare, error) {
	return s.listPortalShares(ctx, neighborID, true)
}

// ListAllPortalShares returns every stored portal link of a neighbor, expired
// ones included, for the data-subject export.
func (s *Store) ListAllPortalShares(ctx context.Context, neighborID int64) ([]PortalShare, error) {
	return s.listPortalShares(ctx, neighborID, false)
}

func (s *Store) listPortalShares(ctx context.Context, neighborID int64, activeOnly bool) ([]PortalShare, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, neighbor_id, expires_at, allow_jobs, allow_contact, allow_usage, created_by, created_at, last_used_at
		  FROM neighbor_portal_shares
		 WHERE neighbor_id = $1 AND (NOT $2 OR expires_at > now())
		 ORDER BY created_at DESC, id DESC`, neighborID, activeOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PortalShare{}
	for rows.Next() {
		var sh PortalShare
		if err := rows.Scan(&sh.ID, &sh.NeighborID, &sh.ExpiresAt, &sh.Jobs, &sh.Contact, &sh.Usage,
			&sh.CreatedBy, &sh.CreatedAt, &sh.LastUsedAt); err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// RevokePortalShare deletes one link scoped to the neighbor the caller acts
// on, so a forged id cannot touch another neighbor's link. Requests already
// sent through it stay with the neighbor.
func (s *Store) RevokePortalShare(ctx context.Context, shareID, neighborID int64) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM neighbor_portal_shares WHERE id = $1 AND neighbor_id = $2`, shareID, neighborID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RecordPortalEvent appends an access or download event, at most one per link
// and hour: a valid link is anonymous, and page views must not grow the table
// without bound. Requests, replies and feedback write their event in their
// own transaction.
func (s *Store) RecordPortalEvent(ctx context.Context, shareID, neighborID int64, event string) error {
	if event != "access" && event != "download" {
		return fmt.Errorf("record portal event: unsupported event %q", event)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	// Lock the link first so concurrent views cannot each pass the hourly
	// check; the check then runs with a fresh READ COMMITTED snapshot.
	if _, err := lockPortalShare(ctx, tx, shareID, neighborID); err != nil {
		return err
	}
	var recent bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM neighbor_portal_events
		WHERE share_id = $1 AND event = $2 AND created_at > now() - interval '1 hour')`,
		shareID, event).Scan(&recent); err != nil {
		return err
	}
	if recent {
		return nil
	}
	if err := insertPortalEvent(ctx, tx, shareID, neighborID, event); err != nil {
		return err
	}
	return tx.Commit()
}

// ListPortalEvents returns a neighbor's newest portal events.
func (s *Store) ListPortalEvents(ctx context.Context, neighborID int64, limit int) ([]PortalEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT event, created_at FROM neighbor_portal_events
		 WHERE neighbor_id = $1 ORDER BY created_at DESC, id DESC LIMIT NULLIF($2, 0)`, neighborID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PortalEvent{}
	for rows.Next() {
		var e PortalEvent
		if err := rows.Scan(&e.Event, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// lockPortalShare locks a still-active link of the given neighbor for the
// rest of the transaction and returns what it allows. A revoked or expired
// link and one of an anonymized neighbor yield ErrNotFound. Expiry is judged
// at the start of the transaction, that is when the request arrived.
func lockPortalShare(ctx context.Context, tx *sql.Tx, shareID, neighborID int64) (PortalPermissions, error) {
	var perms PortalPermissions
	err := tx.QueryRowContext(ctx, `
		SELECT sh.allow_jobs, sh.allow_contact, sh.allow_usage
		  FROM neighbor_portal_shares sh JOIN neighbors n ON n.id = sh.neighbor_id
		 WHERE sh.id = $1 AND sh.neighbor_id = $2 AND sh.expires_at > now() AND NOT n.anonymized
		 FOR UPDATE OF sh`, shareID, neighborID).Scan(&perms.Jobs, &perms.Contact, &perms.Usage)
	if errors.Is(err, sql.ErrNoRows) {
		return perms, ErrNotFound
	}
	return perms, err
}

func insertPortalEvent(ctx context.Context, tx *sql.Tx, shareID, neighborID int64, event string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO neighbor_portal_events (share_id, neighbor_id, event) VALUES ($1, $2, $3)`,
		shareID, neighborID, event)
	return err
}

// portalFeedbackAllowance refuses further feedback once a portal link has sent
// its daily allowance across statements and invoices. The link must be locked.
func portalFeedbackAllowance(ctx context.Context, tx *sql.Tx, shareID int64) error {
	var recent int
	if err := tx.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM statement_feedback
		         WHERE portal_share_id = $1 AND created_at > now() - interval '1 day')
		     + (SELECT count(*) FROM beleg_feedback
		         WHERE portal_share_id = $1 AND created_at > now() - interval '1 day')`,
		shareID).Scan(&recent); err != nil {
		return err
	}
	if recent >= feedbackPerDay {
		return ErrFeedbackLimit
	}
	return nil
}

func portalFeedbackEvent(status string) string {
	if status == "disputed" {
		return "dispute"
	}
	return "confirm"
}

// CreatePortalStatementFeedback records a confirmation or an objection to a
// year's running statement through a still-active portal link. The neighbor
// must belong to the year. It never changes bookings or balances. A revoked or
// expired link yields ErrNotFound, an exhausted daily allowance ErrFeedbackLimit.
func (s *Store) CreatePortalStatementFeedback(ctx context.Context, shareID, neighborID, yearID int64, status, lineLabel string, lineAmount decimal.NullDecimal, message string) error {
	if status != "confirmed" && status != "disputed" {
		return fmt.Errorf("create portal statement feedback: unsupported status %q", status)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := lockPortalShare(ctx, tx, shareID, neighborID); err != nil {
		return err
	}
	if err := portalFeedbackAllowance(ctx, tx, shareID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO statement_feedback (portal_share_id, neighbor_id, billing_year_id, status, line_label, line_amount, message)
		SELECT $1, $2, $3, $4, $5, $6, $7
		 WHERE EXISTS (SELECT 1 FROM billing_year_neighbors WHERE billing_year_id = $3 AND neighbor_id = $2)`,
		shareID, neighborID, yearID, status, lineLabel, lineAmount, message)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if err := insertPortalEvent(ctx, tx, shareID, neighborID, portalFeedbackEvent(status)); err != nil {
		return err
	}
	return tx.Commit()
}

// CreatePortalInvoiceFeedback records a confirmation or an objection to one
// issued invoice through a still-active portal link, after revalidating the
// invoice's owner, state and immutable content hash in the same statement.
func (s *Store) CreatePortalInvoiceFeedback(ctx context.Context, shareID, invoiceID, neighborID int64, contentHash, status string, linePosition *int, message string) error {
	if status != "confirmed" && status != "disputed" {
		return fmt.Errorf("create portal invoice feedback: unsupported status %q", status)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := lockPortalShare(ctx, tx, shareID, neighborID); err != nil {
		return err
	}
	if err := portalFeedbackAllowance(ctx, tx, shareID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO beleg_feedback
			(portal_share_id, invoice_id, neighbor_id, billing_year_id, content_hash, status, line_position, message)
		SELECT $1, i.id, i.neighbor_id, i.billing_year_id, i.content_hash, $5, $6, $7
		  FROM invoices i
		 WHERE i.id = $2 AND i.neighbor_id = $3 AND i.kind = 'invoice' AND i.status = 'issued'
		   AND i.content_hash <> '' AND i.content_hash = $4`,
		shareID, invoiceID, neighborID, contentHash, status, linePosition, message)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if err := insertPortalEvent(ctx, tx, shareID, neighborID, portalFeedbackEvent(status)); err != nil {
		return err
	}
	return tx.Commit()
}
