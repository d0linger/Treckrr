package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Portal request kinds and states. A request waits for the operator while it
// is open or agreed, and for the neighbor while it is proposed or a question.
const (
	PortalKindJob     = "job"
	PortalKindContact = "contact"
	PortalKindUsage   = "usage"

	PortalOpen     = "open"
	PortalProposed = "proposed"
	PortalQuestion = "question"
	PortalAgreed   = "agreed"
	PortalDone     = "done"
	PortalDeclined = "declined"
)

// Operator decisions on a request.
const (
	PortalActionPropose = "propose"
	PortalActionAsk     = "ask"
	PortalActionDecline = "decline"
	PortalActionDone    = "done"
)

// Neighbor answers to a proposal or a question.
const (
	PortalReplyAccept  = "accept"
	PortalReplyCounter = "counter"
	PortalReplyAnswer  = "answer"
)

// ErrPortalRequestLimit refuses further requests or replies once a portal
// link has used its daily allowance or the neighbor has too many undecided
// requests, so a leaked link cannot flood the operator's inbox.
var ErrPortalRequestLimit = errors.New("portal request limit reached")

// ErrPortalRequestState is returned when a request is already decided or not
// in the state an action needs.
var ErrPortalRequestState = errors.New("portal request state does not allow this action")

const (
	// portalRequestsPerDay bounds the requests one link may file in 24 hours.
	portalRequestsPerDay = 10
	// portalRepliesPerDay bounds the answers one link may send in 24 hours.
	portalRepliesPerDay = 20
	// portalUndecidedMax bounds a neighbor's requests that still await a decision.
	portalUndecidedMax = 30
)

// PortalRequest is one request a neighbor filed through the portal. It is
// communication only: no booking and no master data changes until an operator
// acts on it.
type PortalRequest struct {
	ID            int64
	NeighborID    int64
	NeighborName  string // inbox lists only
	YearID        *int64
	Kind          string
	Status        string
	GespannID     *int64
	TractorID     *int64
	MachineID     *int64
	ItemLabel     string
	Rate          decimal.NullDecimal
	DateFrom      *time.Time
	DateTo        *time.Time
	FieldID       *int64
	FieldLabel    string
	Hours         decimal.NullDecimal
	MeterStart    decimal.NullDecimal
	MeterEnd      decimal.NullDecimal
	NewEmail      string
	NewAddress    string
	Note          string
	OperatorNote  string
	NeighborReply string
	ProposedAt    *time.Time
	AppliedFields string
	EntryID       *int64
	DecidedBy     string
	DecidedAt     *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
	// Revision counts the actions of either side, starting at 1. A reply
	// names the revision it was written against, so an answer sent from a
	// page that is no longer current is recognized; zero matches nothing.
	Revision int64
}

// Closed reports whether the request is decided for good.
func (r PortalRequest) Closed() bool { return r.Status == PortalDone || r.Status == PortalDeclined }

// AwaitsNeighbor reports whether the neighbor has to answer next.
func (r PortalRequest) AwaitsNeighbor() bool {
	return r.Status == PortalProposed || r.Status == PortalQuestion
}

// Applied reports whether a proposed contact field ("email", "address") was
// taken over into the neighbor's master data.
func (r PortalRequest) Applied(field string) bool {
	for part := range strings.SplitSeq(r.AppliedFields, ",") {
		if part == field {
			return true
		}
	}
	return false
}

// PartlyApplied reports whether a contact request was closed with only some
// of its proposed fields taken over.
func (r PortalRequest) PartlyApplied() bool {
	if r.Kind != PortalKindContact || r.Status != PortalDone {
		return false
	}
	return (r.NewEmail != "" && !r.Applied("email")) || (r.NewAddress != "" && !r.Applied("address"))
}

// HasMeter reports whether the request carries hour-meter readings.
func (r PortalRequest) HasMeter() bool { return r.MeterStart.Valid && r.MeterEnd.Valid }

// Estimate is hours times the frozen catalog rate, when both are known. It is
// a guide value only; the booking prices the actual work.
func (r PortalRequest) Estimate() decimal.NullDecimal {
	if !r.Hours.Valid || !r.Rate.Valid || !r.Rate.Decimal.IsPositive() {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(r.Hours.Decimal.Mul(r.Rate.Decimal).Round(2))
}

// MeterHours is the difference of the readings (zero without readings).
func (r PortalRequest) MeterHours() decimal.Decimal {
	if !r.HasMeter() {
		return decimal.Zero
	}
	return r.MeterEnd.Decimal.Sub(r.MeterStart.Decimal)
}

// PortalDecision is an operator's action on a request.
type PortalDecision struct {
	Action     string
	Note       string // message to the neighbor: appointment remark, question or reason
	ProposedAt string // "2006-01-02 15:04" wall clock, for PortalActionPropose
	EntryID    *int64 // booking created from the request, for PortalActionDone
	By         string
}

// PortalContactChange reports what ApplyPortalContact wrote, with the values
// it replaced for the audit trail.
type PortalContactChange struct {
	NeighborID   int64
	NeighborName string
	Email        bool
	Address      bool
	OldAddress   string
	NewAddress   string
}

// PortalRequestFilter narrows the operator's inbox.
type PortalRequestFilter struct {
	Closed     bool   // decided requests instead of undecided ones
	Kind       string // empty for all kinds
	NeighborID int64  // 0 for all neighbors
	Limit      int
}

// PortalRequestCounts are the undecided requests per kind for the inbox tabs.
type PortalRequestCounts struct {
	Undecided int
	Job       int
	Contact   int
	Usage     int
}

// portalRequestTouched is what every write to a request sets besides its own
// columns: the next revision, and the time of the write rather than of the
// transaction's start, so a writer that waited for the row lock does not sort
// before the change it waited for.
const portalRequestTouched = ` revision = revision + 1, updated_at = clock_timestamp()`

const portalRequestCols = `r.id, r.neighbor_id, r.billing_year_id, r.kind, r.status,
	r.gespann_id, r.tractor_id, r.machine_id, r.item_label, r.rate, r.date_from, r.date_to,
	r.field_id, r.field_label, r.hours, r.meter_start, r.meter_end, r.new_email, r.new_address,
	r.note, r.operator_note, r.neighbor_reply, r.proposed_at, r.applied_fields, r.entry_id,
	r.decided_by, r.decided_at, r.created_at, r.updated_at, r.revision`

func scanPortalRequest(row rowScanner, extra ...any) (PortalRequest, error) {
	var r PortalRequest
	dest := []any{&r.ID, &r.NeighborID, &r.YearID, &r.Kind, &r.Status,
		&r.GespannID, &r.TractorID, &r.MachineID, &r.ItemLabel, &r.Rate, &r.DateFrom, &r.DateTo,
		&r.FieldID, &r.FieldLabel, &r.Hours, &r.MeterStart, &r.MeterEnd, &r.NewEmail, &r.NewAddress,
		&r.Note, &r.OperatorNote, &r.NeighborReply, &r.ProposedAt, &r.AppliedFields, &r.EntryID,
		&r.DecidedBy, &r.DecidedAt, &r.CreatedAt, &r.UpdatedAt, &r.Revision}
	// Scan first: the order in which a return statement reads r and calls
	// Scan is not specified.
	err := row.Scan(append(dest, extra...)...)
	return r, err
}

// CreatePortalRequest files a request through a still-active portal link that
// allows its kind. A revoked, expired or insufficient link yields ErrNotFound,
// an exhausted allowance ErrPortalRequestLimit. A field that is not the
// neighbor's own is dropped rather than trusted.
func (s *Store) CreatePortalRequest(ctx context.Context, shareID, neighborID int64, req PortalRequest) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	switch req.Kind {
	case PortalKindJob, PortalKindContact, PortalKindUsage:
	default:
		return 0, fmt.Errorf("create portal request: unsupported kind %q", req.Kind)
	}
	perms, err := lockPortalShare(ctx, tx, shareID, neighborID)
	if err != nil {
		return 0, err
	}
	if !perms.Allows(req.Kind) {
		return 0, ErrNotFound
	}
	// The link lock covers the daily allowance of this link. The undecided
	// limit counts across all links of the neighbor, so writers through
	// different links queue on the neighbor as well; always after the link
	// lock, which keeps the order the same everywhere.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 2))`,
		fmt.Sprintf("portal-requests:%d", neighborID)); err != nil {
		return 0, err
	}
	// Count after acquiring both locks, with a fresh READ COMMITTED snapshot.
	var today, undecided int
	if err := tx.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM neighbor_portal_requests
		         WHERE share_id = $1 AND created_at > now() - interval '1 day'),
		       (SELECT count(*) FROM neighbor_portal_requests
		         WHERE neighbor_id = $2 AND status NOT IN ('done', 'declined'))`,
		shareID, neighborID).Scan(&today, &undecided); err != nil {
		return 0, err
	}
	if today >= portalRequestsPerDay || undecided >= portalUndecidedMax {
		return 0, ErrPortalRequestLimit
	}
	var id int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO neighbor_portal_requests
			(share_id, neighbor_id, billing_year_id, kind, gespann_id, tractor_id, machine_id, item_label, rate,
			 date_from, date_to, field_id, field_label, hours, meter_start, meter_end, new_email, new_address, note)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
		        (SELECT id FROM neighbor_fields WHERE id = $12 AND neighbor_id = $2),
		        $13, $14, $15, $16, $17, $18, $19)
		RETURNING id`,
		shareID, neighborID, req.YearID, req.Kind, req.GespannID, req.TractorID, req.MachineID, req.ItemLabel, req.Rate,
		req.DateFrom, req.DateTo, req.FieldID, req.FieldLabel, req.Hours, req.MeterStart, req.MeterEnd,
		req.NewEmail, req.NewAddress, req.Note).Scan(&id)
	if err != nil {
		return 0, err
	}
	if err := insertPortalEvent(ctx, tx, shareID, neighborID, "request"); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// ReplyPortalRequest records the neighbor's answer through a still-active
// link that allows the request's kind: accepting a proposed appointment,
// asking for another one, or answering a question. revision is the
// PortalRequest.Revision the answer was written against: when the operator
// has changed the request since (another appointment, another question), or
// the request is in any other state, the reply is refused with
// ErrPortalRequestState and nothing changes.
func (s *Store) ReplyPortalRequest(ctx context.Context, shareID, neighborID, requestID, revision int64, action, reply string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	perms, err := lockPortalShare(ctx, tx, shareID, neighborID)
	if err != nil {
		return err
	}
	var status, kind string
	var current int64
	err = tx.QueryRowContext(ctx, `
		SELECT status, kind, revision
		  FROM neighbor_portal_requests WHERE id = $1 AND neighbor_id = $2 FOR UPDATE`,
		requestID, neighborID).Scan(&status, &kind, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !perms.Allows(kind) {
		return ErrNotFound
	}
	if current != revision {
		return ErrPortalRequestState
	}
	var next string
	switch {
	case action == PortalReplyAccept && status == PortalProposed:
		next, reply = PortalAgreed, ""
	case action == PortalReplyCounter && status == PortalProposed && reply != "":
		next = PortalOpen
	case action == PortalReplyAnswer && status == PortalQuestion && reply != "":
		next = PortalOpen
	default:
		return ErrPortalRequestState
	}
	var replies int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM neighbor_portal_events
		WHERE share_id = $1 AND event = 'reply' AND created_at > now() - interval '1 day'`,
		shareID).Scan(&replies); err != nil {
		return err
	}
	if replies >= portalRepliesPerDay {
		return ErrPortalRequestLimit
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE neighbor_portal_requests SET status = $2, neighbor_reply = $3,`+portalRequestTouched+` WHERE id = $1`,
		requestID, next, reply); err != nil {
		return err
	}
	if err := insertPortalEvent(ctx, tx, shareID, neighborID, "reply"); err != nil {
		return err
	}
	return tx.Commit()
}

// fulfillPortalRequest links exactly one new booking to an open job or usage
// request. Rejecting that transition rolls the financial entries back with it.
func fulfillPortalRequest(ctx context.Context, tx *sql.Tx, id, yearID, neighborID, entryID int64) error {
	actor, _ := ctx.Value(auditActorKey{}).(AuditActor)
	var requestID int64
	err := tx.QueryRowContext(ctx, `UPDATE neighbor_portal_requests
		SET status='done', billing_year_id=$2, entry_id=$4, decided_by=$5, decided_at=now(), operator_note='',`+portalRequestTouched+`
		WHERE id=$1 AND (billing_year_id=$2 OR billing_year_id IS NULL) AND neighbor_id=$3 AND kind IN ('job','usage')
		  AND status NOT IN ('done','declined') AND entry_id IS NULL RETURNING id`,
		id, yearID, neighborID, entryID, actor.Username).Scan(&requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPortalRequestState
	}
	if err != nil {
		return err
	}
	return addAuditTx(ctx, tx, "portal_request_done", "neighbor", fmt.Sprint(neighborID),
		fmt.Sprintf("Anfrage %d · gebucht als Buchung %d", requestID, entryID))
}

// DecidePortalRequest applies an operator's action to an undecided request
// and returns the updated row. A decided request yields ErrPortalRequestState;
// an appointment can only be proposed for a job request.
func (s *Store) DecidePortalRequest(ctx context.Context, id int64, d PortalDecision) (PortalRequest, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PortalRequest{}, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var kind, status string
	err = tx.QueryRowContext(ctx, `SELECT kind, status FROM neighbor_portal_requests WHERE id = $1 FOR UPDATE`, id).
		Scan(&kind, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return PortalRequest{}, ErrNotFound
	}
	if err != nil {
		return PortalRequest{}, err
	}
	if status == PortalDone || status == PortalDeclined {
		return PortalRequest{}, ErrPortalRequestState
	}
	var query string
	args := []any{id, d.Note}
	switch d.Action {
	case PortalActionPropose:
		if kind != PortalKindJob || d.ProposedAt == "" {
			return PortalRequest{}, ErrPortalRequestState
		}
		query = `UPDATE neighbor_portal_requests SET status = 'proposed', operator_note = $2,
			proposed_at = $3::timestamp, neighbor_reply = '',` + portalRequestTouched + ` WHERE id = $1`
		args = append(args, d.ProposedAt)
	case PortalActionAsk:
		if d.Note == "" {
			return PortalRequest{}, ErrPortalRequestState
		}
		// A question withdraws an appointment that was on the table: the
		// neighbor can no longer accept it, and it must not reappear as the
		// operator's answer once the question is answered.
		query = `UPDATE neighbor_portal_requests SET status = 'question', operator_note = $2,
			proposed_at = NULL, neighbor_reply = '',` + portalRequestTouched + ` WHERE id = $1`
	case PortalActionDecline:
		if d.Note == "" {
			return PortalRequest{}, ErrPortalRequestState
		}
		query = `UPDATE neighbor_portal_requests SET status = 'declined', operator_note = $2,
			decided_by = $3, decided_at = now(),` + portalRequestTouched + ` WHERE id = $1`
		args = append(args, d.By)
	case PortalActionDone:
		query = `UPDATE neighbor_portal_requests SET status = 'done', operator_note = $2,
			decided_by = $3, decided_at = now(),` + portalRequestTouched + `,
			entry_id = (SELECT e.id FROM entries e WHERE e.id = $4 AND e.neighbor_id = neighbor_portal_requests.neighbor_id)
			WHERE id = $1`
		args = append(args, d.By, d.EntryID)
	default:
		return PortalRequest{}, fmt.Errorf("decide portal request: unsupported action %q", d.Action)
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return PortalRequest{}, err
	}
	var name string
	req, err := scanPortalRequest(tx.QueryRowContext(ctx, `SELECT `+portalRequestCols+`, n.name
		FROM neighbor_portal_requests r JOIN neighbors n ON n.id = r.neighbor_id WHERE r.id = $1`, id), &name)
	if err != nil {
		return PortalRequest{}, err
	}
	req.NeighborName = name
	return req, tx.Commit()
}

// ApplyPortalContact writes the ticked fields of a contact request to the
// neighbor and closes the request. With no field ticked it only closes it.
// The neighbor's personal-data lock is taken before the request row, the
// order the erasure path uses.
func (s *Store) ApplyPortalContact(ctx context.Context, id int64, email, address bool, by string) (PortalContactChange, error) {
	var change PortalContactChange
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return change, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	err = tx.QueryRowContext(ctx, `SELECT neighbor_id FROM neighbor_portal_requests WHERE id = $1`, id).
		Scan(&change.NeighborID)
	if errors.Is(err, sql.ErrNoRows) {
		return change, ErrNotFound
	}
	if err != nil {
		return change, err
	}
	if err := lockPersonalDataNeighbor(ctx, tx, change.NeighborID); err != nil {
		return change, err
	}
	var kind, status, newEmail, newAddress, oldAddress string
	err = tx.QueryRowContext(ctx, `
		SELECT r.kind, r.status, r.new_email, r.new_address, n.name, n.address
		  FROM neighbor_portal_requests r JOIN neighbors n ON n.id = r.neighbor_id
		 WHERE r.id = $1 AND r.neighbor_id = $2 FOR UPDATE OF r`, id, change.NeighborID).
		Scan(&kind, &status, &newEmail, &newAddress, &change.NeighborName, &oldAddress)
	if errors.Is(err, sql.ErrNoRows) {
		return change, ErrNotFound
	}
	if err != nil {
		return change, err
	}
	if kind != PortalKindContact || status == PortalDone || status == PortalDeclined {
		return change, ErrPortalRequestState
	}
	var applied []string
	if email && newEmail != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE neighbors SET email = $2 WHERE id = $1`, change.NeighborID, newEmail); err != nil {
			return change, err
		}
		change.Email = true
		applied = append(applied, "email")
	}
	if address && newAddress != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE neighbors SET address = $2 WHERE id = $1`, change.NeighborID, newAddress); err != nil {
			return change, err
		}
		change.Address, change.OldAddress, change.NewAddress = true, oldAddress, newAddress
		applied = append(applied, "address")
	}
	if len(applied) == 0 {
		// Nothing chosen that the request proposes: declining is its own action.
		return change, ErrPortalRequestState
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE neighbor_portal_requests SET status = 'done', applied_fields = $2,
		       decided_by = $3, decided_at = now(),`+portalRequestTouched+` WHERE id = $1`,
		id, strings.Join(applied, ","), by); err != nil {
		return change, err
	}
	return change, tx.Commit()
}

// GetPortalRequest returns one request with its neighbor's name.
func (s *Store) GetPortalRequest(ctx context.Context, id int64) (PortalRequest, error) {
	var name string
	req, err := scanPortalRequest(s.db.QueryRowContext(ctx, `SELECT `+portalRequestCols+`, n.name
		FROM neighbor_portal_requests r JOIN neighbors n ON n.id = r.neighbor_id WHERE r.id = $1`, id), &name)
	if errors.Is(err, sql.ErrNoRows) {
		return PortalRequest{}, ErrNotFound
	}
	req.NeighborName = name
	return req, err
}

// ListPortalRequests returns the operator's inbox: undecided requests oldest
// change last, or decided ones newest first.
func (s *Store) ListPortalRequests(ctx context.Context, f PortalRequestFilter) ([]PortalRequest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+portalRequestCols+`, n.name
		  FROM neighbor_portal_requests r JOIN neighbors n ON n.id = r.neighbor_id
		 WHERE (r.status IN ('done', 'declined')) = $1
		   AND ($2 = '' OR r.kind = $2) AND ($3 = 0 OR r.neighbor_id = $3)
		 ORDER BY r.updated_at DESC, r.id DESC
		 LIMIT NULLIF($4, 0)`, f.Closed, f.Kind, f.NeighborID, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PortalRequest{}
	for rows.Next() {
		var name string
		req, err := scanPortalRequest(rows, &name)
		if err != nil {
			return nil, err
		}
		req.NeighborName = name
		out = append(out, req)
	}
	return out, rows.Err()
}

// ListNeighborPortalRequests returns one neighbor's requests, newest first;
// limit 0 returns all of them for the data-subject export.
func (s *Store) ListNeighborPortalRequests(ctx context.Context, neighborID int64, limit int) ([]PortalRequest, error) {
	return s.NeighborPortalRequestsBefore(ctx, neighborID, 0, limit)
}

// NeighborPortalRequestsBefore continues the same chronological history after a displayed row.
func (s *Store) NeighborPortalRequestsBefore(ctx context.Context, neighborID, beforeID int64, limit int) ([]PortalRequest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+portalRequestCols+`
		  FROM neighbor_portal_requests r
		 WHERE r.neighbor_id = $1
		   AND ($3::bigint = 0 OR (r.created_at, r.id) < (
		       SELECT created_at, id FROM neighbor_portal_requests WHERE id = $3 AND neighbor_id = $1))
		 ORDER BY r.created_at DESC, r.id DESC
		 LIMIT NULLIF($2, 0)`, neighborID, limit, beforeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PortalRequest{}
	for rows.Next() {
		req, err := scanPortalRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

// NeighborPortalRequestCounts summarizes the full history with the rights of this link.
func (s *Store) NeighborPortalRequestCounts(ctx context.Context, neighborID int64, perms PortalPermissions) (pending, awaiting, total int, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, status, count(*) FROM neighbor_portal_requests
		WHERE neighbor_id=$1 GROUP BY kind, status`, neighborID)
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var req PortalRequest
		var n int
		if err := rows.Scan(&req.Kind, &req.Status, &n); err != nil {
			return 0, 0, 0, err
		}
		total += n
		if req.AwaitsNeighbor() && perms.Allows(req.Kind) {
			awaiting += n
		} else if !req.Closed() {
			pending += n
		}
	}
	return pending, awaiting, total, rows.Err()
}

// CountPortalRequests returns the undecided requests per kind.
func (s *Store) CountPortalRequests(ctx context.Context) (PortalRequestCounts, error) {
	var c PortalRequestCounts
	err := s.db.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE kind = 'job'),
		       count(*) FILTER (WHERE kind = 'contact'), count(*) FILTER (WHERE kind = 'usage')
		  FROM neighbor_portal_requests WHERE status NOT IN ('done', 'declined')`).
		Scan(&c.Undecided, &c.Job, &c.Contact, &c.Usage)
	return c, err
}

// OpenPortalRequestCount returns the requests that wait for the operator's
// first answer or for an answer to the neighbor's reply.
func (s *Store) OpenPortalRequestCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM neighbor_portal_requests WHERE status = 'open'`).Scan(&n)
	return n, err
}

// portalRequestSources offers every request that waits for the operator as a
// notification for writers: new ones, answered ones and accepted
// appointments. The key carries the last change, so a neighbor's reply to a
// proposal or question notifies again.
func (s *Store) portalRequestSources(ctx context.Context) ([]NotificationSource, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.neighbor_id, r.kind, n.name, r.item_label, r.neighbor_reply <> '', r.status = 'agreed', r.revision
		  FROM neighbor_portal_requests r JOIN neighbors n ON n.id = r.neighbor_id
		 WHERE r.status IN ('open', 'agreed') AND r.updated_at > now() - interval '60 days' AND NOT n.anonymized
		 ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []NotificationSource
	for rows.Next() {
		var id, neighborID, changed int64
		var kind, name, item string
		var replied, agreed bool
		if err := rows.Scan(&id, &neighborID, &kind, &name, &item, &replied, &agreed, &changed); err != nil {
			return nil, err
		}
		source := NotificationSource{
			DedupeKey: "request:" + strconv.FormatInt(id, 10) + ":" + strconv.FormatInt(changed, 10),
			Kind:      "request", Tone: "info", Title: "Arbeit angefragt", Detail: name,
			// The stored link allows no fragment; the inbox turns the
			// parameter into the request's anchor.
			Href: "/anfragen?anfrage=" + strconv.FormatInt(id, 10), WriterOnly: true, NeighborID: neighborID,
		}
		switch {
		case agreed:
			source.Title = "Termin zugesagt"
		case replied:
			source.Title = "Antwort aus dem Nachbarportal"
		case kind == PortalKindContact:
			source.Title = "Neue Kontaktdaten vorgeschlagen"
		case kind == PortalKindUsage:
			source.Title = "Maschinennutzung gemeldet"
		}
		if item != "" {
			source.Detail = name + " · " + item
		}
		sources = append(sources, source)
	}
	return sources, rows.Err()
}
