package store

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// ---- Neighbors ----------------------------------------------------------

// ListNeighbors returns all neighbors (active first, then archived).
func (s *Store) ListNeighbors(ctx context.Context) ([]models.Neighbor, error) {
	rows, err := s.db.QueryContext(ctx,
		// email and payment_term_days included: the manage page's edit form renders
		// both, and a SELECT without them meant the form showed empty values — a
		// save would then have ERASED the stored e-mail address.
		`SELECT id, name, note, address, tax_id, email, iban, payment_term_days,
		        archived, anonymized, created_at FROM neighbors ORDER BY archived, name`)
	if err != nil {
		return nil, err
	}
	var out []models.Neighbor
	for rows.Next() {
		var n models.Neighbor
		if err := rows.Scan(&n.ID, &n.Name, &n.Note, &n.Address, &n.TaxID, &n.Email, &n.IBAN, &n.PaymentTermDays,
			&n.Archived, &n.Anonymized, &n.Created); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	return out, rows.Close()
}

// GetNeighbor returns a neighbor by id.
func (s *Store) GetNeighbor(ctx context.Context, id int64) (*models.Neighbor, error) {
	var n models.Neighbor
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, note, address, tax_id, email, iban, payment_term_days,
		        archived, anonymized, created_at FROM neighbors WHERE id=$1`, id).
		Scan(&n.ID, &n.Name, &n.Note, &n.Address, &n.TaxID, &n.Email, &n.IBAN, &n.PaymentTermDays,
			&n.Archived, &n.Anonymized, &n.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &n, err
}

// AnonymizeNeighbor erases the live personal data of a neighbor (DSGVO Art. 17)
// while keeping the row and its bookings/invoices for the legal retention period.
// The name is replaced with a stable non-identifying placeholder (kept unique for
// the UNIQUE(name) constraint), and the neighbor is archived. Repeated requests
// recheck the live scrub surfaces, including rows created by older versions.
//
// Since Ausbaukarte 87 it reaches beyond the master record, because the operator
// types free text all over the app and any of it can name a person: booking notes
// and task labels, ledger descriptions, payment notes, and the receipt photos —
// a Wiegeschein shows names and plates. All of that is live working data with no
// retention claim of its own once the person is erased. TestErasureReachesEveryText
// fails for a new text that nobody decided about.
//
// What stays, deliberately: the FROZEN invoice snapshots and the amounts. They
// are the tax record (§ 132 BAO, seven years), and scrubbing the live row while
// the snapshot keeps the same text would be theater rather than erasure.
//
// Everything runs in ONE transaction: a half-anonymised person is worse than
// none, because the operator would believe the erasure happened.
func (s *Store) AnonymizeNeighbor(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	// Serialize the final eligibility check and insertion of a notification
	// with erasure, before taking any row lock.
	if err := lockNeighborNotifications(ctx, tx); err != nil {
		return err
	}
	// The lock that creating a link takes (lockPersonalDataNeighbor): from
	// here on no new link appears. It does not block what a submission through
	// an existing link inserts.
	var iban string
	err = tx.QueryRowContext(ctx, `SELECT upper(replace(iban, ' ', '')) FROM neighbors WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&iban)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	// The public links go before the neighbor is renamed. A submission holds
	// its link's row lock until it commits, and what it inserts references
	// the neighbor. Deleting the links here waits for a submission in flight
	// while it can still finish, and refuses every later one; the deletes
	// below then see everything that was written. Renaming first locks the
	// neighbor's key, and the erasure and the submission would wait for each
	// other until the database aborts one of them.
	for _, q := range []string{
		`DELETE FROM beleg_shares WHERE neighbor_id = $1`,
		`DELETE FROM statement_shares WHERE neighbor_id = $1`,
		`DELETE FROM neighbor_portal_shares WHERE neighbor_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE neighbors
		    SET name = 'anonymisiert #' || id,
		        note = '', address = '', tax_id = '', email = '', iban = '',
		        einvoice_street = '', einvoice_zip = '', einvoice_town = '',
		        einvoice_country_code = 'AT', einvoice_order_id = '',
		        archived = TRUE, anonymized = TRUE
		  WHERE id = $1`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		for _, q := range []string{
			`DELETE FROM neighbor_equipment WHERE neighbor_id = $1`,
			`DELETE FROM entry_photos WHERE entry_id IN (SELECT id FROM entries WHERE neighbor_id = $1)`,
			`DELETE FROM entry_signatures WHERE entry_id IN (SELECT id FROM entries WHERE neighbor_id = $1)`,
			`DELETE FROM ledger_photos WHERE ledger_id IN (SELECT id FROM neighbor_ledger WHERE neighbor_id = $1)`,
			`UPDATE entries SET note = '', task_label = '', person_name = '', void_reason = '', request_fingerprint = NULL,
			        price_term_label = CASE WHEN price_term_pct > 0 THEN 'Preisvereinbarung' ELSE '' END,
			        field_label = '', field_id = NULL
			 WHERE neighbor_id = $1 AND (note <> '' OR task_label <> '' OR person_name <> '' OR void_reason <> '' OR request_fingerprint IS NOT NULL
			        OR (price_term_label <> '' AND price_term_label <> 'Preisvereinbarung') OR field_label <> '' OR field_id IS NOT NULL)`,
			// A vehicle that the operator typed. Names of the price basis stay,
			// the statistics count by them.
			`UPDATE entries e SET machine_labels = '' WHERE neighbor_id = $1 AND tractor_id IS NULL
			    AND NOT EXISTS (SELECT 1 FROM entry_machines m WHERE m.entry_id = e.id)
			    AND EXISTS (SELECT 1 FROM unnest(string_to_array(machine_labels, ', ')) AS label
			                 WHERE label NOT IN (SELECT name FROM machines))`,
			`DELETE FROM neighbor_fields WHERE neighbor_id = $1`,
			`DELETE FROM neighbor_price_terms WHERE neighbor_id = $1`,
			// Helpers on the neighbor's side could tell who the neighbor was, so
			// their IDs go in both formats. entries.person_id stays: it names the
			// operator's own helper, whose hours still count.
			`UPDATE neighbor_ledger SET description = '', void_reason = '',
			 booking = (booking - ARRAY[
				'task_label', 'note', 'partner_label', 'partner_person', 'person_id', 'unit',
				'equipment_capacity_unit', 'equipment_billing_unit'
			 ]) || CASE
				WHEN jsonb_typeof(booking->'people') = 'array' THEN
					jsonb_build_object('people', COALESCE((
						SELECT jsonb_agg(person - ARRAY['name', 'person_id'])
						FROM jsonb_array_elements(booking->'people') AS person
					), '[]'::jsonb))
				ELSE '{}'::jsonb
			 END
			 WHERE neighbor_id = $1 AND (description <> '' OR void_reason <> '' OR booking IS NOT NULL)`,
			`UPDATE payments SET note = '' WHERE neighbor_id = $1 AND note <> ''`,
			`DELETE FROM mail_outbox WHERE neighbor_id = $1`,
			// What came in through the links deleted above. Portal requests
			// hold the person's own words and proposed contact data.
			`DELETE FROM beleg_share_events WHERE neighbor_id = $1`,
			`DELETE FROM beleg_feedback WHERE neighbor_id = $1`,
			`DELETE FROM statement_feedback WHERE neighbor_id = $1`,
			`DELETE FROM neighbor_portal_requests WHERE neighbor_id = $1`,
			`DELETE FROM neighbor_portal_events WHERE neighbor_id = $1`,
			// Notifications repeat the name next to an overdue payment, a
			// blocked series, an objection or a portal request.
			`DELETE FROM notifications WHERE neighbor_id = $1`,
			// A saved view of one neighbor's bookings usually has their name. It
			// keeps the ID as the address had it, maybe +22 or 0022.
			`DELETE FROM saved_views WHERE '&' || query || '&' ~ ('&neighbor_id=(%2B)?0*' || $1::bigint || '&')`,
			// Ratenplan notes are operator-typed free text about the person
			// ("zahlt monatlich, Sohn holt das Geld") — the same class as the
			// booking notes above.
			`UPDATE payment_plans SET note = '' WHERE neighbor_id = $1 AND note <> ''`,
			// Recurring rules carry the person's task/note frozen in their
			// template AND would keep materializing new bookings for an erased
			// person — delete them outright, not just their text.
			`DELETE FROM recurring_entries WHERE neighbor_id = $1`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE entries SET unit = 'Einheit'
			WHERE neighbor_id = $1 AND unit NOT IN ('', 'Einheit') AND unit <> ALL($2)`, id, models.KnownUnits); err != nil {
			return err
		}
		if err := eraseImportedCredits(ctx, tx, id, iban); err != nil {
			return err
		}
		// Notifications from before they were linked to a neighbor that the
		// upgrade could not link, because the series, request or neighbor
		// they named was gone by then. Nothing tells whom such a text names,
		// so every erasure removes them: repeating an earlier erasure reaches
		// its leftovers this way. They pointed at something that no longer
		// exists, and a new one always carries the link.
		if _, err := tx.ExecContext(ctx, `DELETE FROM notifications
			WHERE neighbor_id IS NULL AND kind = ANY($1)`, neighborNotificationKinds); err != nil {
			return err
		}
		if err := redactLegacyDigestBodies(ctx, tx, 0); err != nil {
			return err
		}
		return tx.Commit()
	}
	return ErrNotFound
}

// eraseImportedCredits clears text and payer of a neighbor's bank credits: those
// assigned to them, and unless they are booked for somebody else, other rows of
// the same credits and what came from their bank account. That is the stored one
// (iban) or one that has paid for nobody else, but not one that is stored for
// another neighbor. A payment that was booked back repeats the text in its note.
// Uploaded statements may name anybody and can be uploaded again.
func eraseImportedCredits(ctx context.Context, tx *sql.Tx, neighborID int64, iban string) error {
	_, err := tx.ExecContext(ctx, `
		WITH own_accounts AS (
			(SELECT $2::text AS iban WHERE $2::text <> ''
			UNION
			SELECT payer_iban FROM payment_import_rows WHERE status = 'booked' AND payer_iban <> ''
			 GROUP BY payer_iban HAVING bool_and(neighbor_id IS NOT DISTINCT FROM $1))
			EXCEPT
			SELECT upper(replace(iban, ' ', '')) FROM neighbors WHERE id <> $1
		), cleared AS (
			UPDATE payment_import_rows SET reference = '', payer_name = '', payer_iban = ''
			 WHERE (reference <> '' OR payer_name <> '' OR payer_iban <> '') AND (neighbor_id = $1
			    OR status <> 'booked' AND (payer_iban IN (SELECT iban FROM own_accounts)
			        OR transaction_hash IN (SELECT transaction_hash FROM payment_import_rows WHERE neighbor_id = $1)))
			RETURNING status, payment_id
		)
		UPDATE payments SET note = '' WHERE note <> '' AND id IN (SELECT payment_id FROM cleared WHERE status = 'reversed')`,
		neighborID, iban)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM import_uploads`)
	return err
}

// SetNeighborArchived archives or reactivates a neighbor.
func (s *Store) SetNeighborArchived(ctx context.Context, id int64, archived bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if !archived {
		if err := lockPersonalDataNeighbor(ctx, tx, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE neighbors SET archived=$1 WHERE id=$2`, archived, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SimilarEntryExists reports whether a non-voided booking with the same named
// task already exists for this neighbor+year on the given date — a strong
// duplicate signal used to warn (not block) before a second identical entry. An
// empty task never matches (too weak a signal to warn on). changedID is the
// booking that is being changed, 0 for a new one: neither it nor its helpers
// count.
func (s *Store) SimilarEntryExists(ctx context.Context, neighborID, yearID, changedID int64, date time.Time, task string) (bool, error) {
	if strings.TrimSpace(task) == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM entries
		   WHERE neighbor_id=$1 AND billing_year_id=$2 AND NOT voided
		     AND entry_date=$3 AND task_label=$4
		     AND id<>$5 AND linked_entry_id IS DISTINCT FROM $5)`,
		neighborID, yearID, date, task, changedID).Scan(&exists)
	return exists, err
}

// CreateNeighbor inserts a neighbor.
func (s *Store) CreateNeighbor(ctx context.Context, name, note string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO neighbors (name, note) VALUES ($1,$2) RETURNING id`, name, note).Scan(&id)
	return id, err
}

// UpdateNeighbor updates a neighbor.
func (s *Store) UpdateNeighbor(ctx context.Context, id int64, name, note, address, taxID, email, iban string, paymentTermDays *int, einvoiceData ...models.InvoiceParty) error {
	// Never re-populate personal fields on an anonymized neighbor (DSGVO Art. 17):
	// the UI hides the edit form, and this WHERE clause is the server-side backstop
	// against a crafted POST reviving erased data. A refused update is reported
	// (ErrNeighborAnonymized, or ErrNotFound for an unknown id) so the caller
	// does not claim success or audit a change that never happened.
	var res sql.Result
	var err error
	if len(einvoiceData) == 0 {
		res, err = s.db.ExecContext(ctx,
			`UPDATE neighbors SET name=$1, note=$2, address=$3, tax_id=$4, email=$5, iban=$8, payment_term_days=$7
			 WHERE id=$6 AND NOT anonymized`, name, note, address, taxID, email, id, paymentTermDays, iban)
	} else {
		einvoice := einvoiceData[0]
		res, err = s.db.ExecContext(ctx,
			`UPDATE neighbors SET name=$1, note=$2, address=$3, tax_id=$4, email=$5, iban=$8, payment_term_days=$7,
			 einvoice_street=$9, einvoice_zip=$10, einvoice_town=$11, einvoice_country_code=$12, einvoice_order_id=$13
			 WHERE id=$6 AND NOT anonymized`, name, note, address, taxID, email, id, paymentTermDays, iban,
			einvoice.Street, einvoice.ZIP, einvoice.Town, einvoice.CountryCode, einvoice.OrderID)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		return nil
	}
	var anonymized bool
	err = s.db.QueryRowContext(ctx, `SELECT anonymized FROM neighbors WHERE id=$1`, id).Scan(&anonymized)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case anonymized:
		return ErrNeighborAnonymized
	}
	// Not reachable in practice (Postgres counts matched rows, and anonymization
	// is one-way); nothing was written, so never report it as a success.
	return ErrNotFound
}

// DeleteNeighbor removes a neighbor without retained financial or delivery history.
func (s *Store) DeleteNeighbor(ctx context.Context, id int64) error {
	return s.deleteWithDeliveryGuard(
		ctx,
		id,
		`SELECT id FROM neighbors WHERE id=$1 FOR UPDATE`,
		`SELECT EXISTS(SELECT 1 FROM dunning_notices WHERE neighbor_id=$1)
		     OR EXISTS(SELECT 1 FROM mail_outbox WHERE neighbor_id=$1)`,
		`DELETE FROM neighbors WHERE id=$1`,
	)
}

// CountYearsForNeighbor returns how many billing years a neighbor is part of.
func (s *Store) CountYearsForNeighbor(ctx context.Context, neighborID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM billing_year_neighbors WHERE neighbor_id=$1`, neighborID).Scan(&n)
	return n, err
}

// AnyNeighbors reports whether at least one neighbor exists (onboarding state).
func (s *Store) AnyNeighbors(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM neighbors)`).Scan(&exists)
	return exists, err
}

// CountEntriesForNeighbor returns the total entries a neighbor has (all years).
func (s *Store) CountEntriesForNeighbor(ctx context.Context, neighborID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM entries WHERE neighbor_id=$1`, neighborID).Scan(&n)
	return n, err
}

// AnyEntries reports whether any booking exists at all (across every year), so
// the first-run onboarding checklist doesn't reappear in a fresh, empty year.
func (s *Store) AnyEntries(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM entries)`).Scan(&exists)
	return exists, err
}

// ---- Entries -------------------------------------------------------------

// CreateEntry inserts a booked work entry and links its machines.
// ensureUnit fills the unit fields for an hour booking, so a caller that only
// set Hours/HourlyRate still stores a consistent unit='h' row (quantity = hours,
// unit price = hourly rate) rather than an empty unit / zero quantity.
func ensureUnit(e *models.Entry) {
	if e.Unit == "" {
		e.Unit = "h"
		e.Quantity = e.Hours
		e.UnitPrice = e.HourlyRate
	}
}

// insertEntryTx writes one entry inside the caller's transaction. Returns 0
// (and no error) when the entry's idempotency key already exists — a replayed
// offline booking is a safe no-op, not a failure.
func insertEntryTx(ctx context.Context, tx *sql.Tx, e *models.Entry, machineIDs []int64) (int64, error) {
	ensureUnit(e)
	if e.LinkedEntryID != nil {
		// All writers own this account boundary before inserting. A parent
		// from another account would escape that serialization boundary.
		var ownParent bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entries
			WHERE id=$1 AND billing_year_id=$2 AND neighbor_id=$3)`,
			*e.LinkedEntryID, e.BillingYearID, e.NeighborID).Scan(&ownParent); err != nil {
			return 0, err
		}
		if !ownParent {
			return 0, ErrNotFound
		}
		if err := lockUninvoicedEntry(ctx, tx, *e.LinkedEntryID); err != nil {
			return 0, err
		}
	}
	// A series books at the price of its template, whenever that was. Until it is
	// compared (materializeRecurring), it counts as older than any price basis.
	_, series := ctx.Value(recurringRunKey{}).(recurringRun)
	var id int64
	err := tx.QueryRowContext(ctx,
		`INSERT INTO entries
		   (neighbor_id, billing_year_id, entry_date, task_label, gespann_id, tractor_id, load_level_id,
		    tractor_label, load_label, machine_labels, hours, hourly_rate,
		    fuel_adjustment_label, fuel_adjustment_per_h, cost, note,
		    unit, quantity, unit_price, idempotency_key, person_id, linked_entry_id, request_fingerprint, person_name,
		    price_term_label, price_term_pct, price_term_per_h, field_id, field_label, meter_start, meter_end, priced_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,
		         COALESCE(NULLIF($24,''),(SELECT name FROM persons WHERE id=$21),''), $25, $26, $27, $28, $29, $30, $31,
		         CASE WHEN $32::boolean THEN 'epoch' ELSE now() END)
		 ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
		 RETURNING id`,
		e.NeighborID, e.BillingYearID, e.Date, e.TaskLabel, nullInt(e.GespannID), nullInt(e.TractorID),
		nullInt(e.LoadLevelID), e.TractorLabel, e.LoadLabel, e.MachineLabels, e.Hours,
		e.HourlyRate, e.FuelAdjustmentLabel, e.FuelAdjustmentPerH, e.Cost, e.Note,
		e.Unit, e.Quantity, e.UnitPrice, nullStr(e.IdempotencyKey), nullInt(e.PersonID),
		nullInt(e.LinkedEntryID), nullStr(e.RequestFingerprint), e.PersonName,
		e.PriceTermLabel, e.PriceTermPct, e.PriceTermPerH, nullInt(e.FieldID), e.FieldLabel, e.MeterStart, e.MeterEnd, series).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		var neighborID, yearID int64
		if err := tx.QueryRowContext(ctx,
			`SELECT neighbor_id, billing_year_id FROM entries WHERE idempotency_key=$1`,
			e.IdempotencyKey,
		).Scan(&neighborID, &yearID); err != nil {
			return 0, err
		}
		if neighborID != e.NeighborID || yearID != e.BillingYearID {
			return 0, ErrIdempotencyConflict
		}
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, mid := range machineIDs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO entry_machines (entry_id,machine_id) VALUES ($1,$2)`, id, mid); err != nil {
			return 0, err
		}
	}
	if err := replaceEntryMachineSnapshotsTx(ctx, tx, id, machineIDs); err != nil {
		return 0, err
	}
	if e.Signature != nil {
		if err := insertSignatureTx(ctx, tx, id, e); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// replaceEntryMachineSnapshotsTx freezes the selected machines' contribution
// and self-cost rates in the same transaction as the booking. A later catalog
// edit therefore cannot rewrite historical margins. Empty machine selections
// deliberately produce no rows so legacy and non-machine bookings stay distinct.
func replaceEntryMachineSnapshotsTx(ctx context.Context, tx *sql.Tx, entryID int64, machineIDs []int64) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM entry_machine_snapshots WHERE entry_id=$1`, entryID); err != nil {
		return err
	}
	if len(machineIDs) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO entry_machine_snapshots
		       (entry_id, machine_id, machine_label, hourly_rate, self_cost_per_h)
		SELECT $1, m.id, m.name, round(m.working_width * m.cost_per_ab, 2), m.self_cost_per_h
		  FROM machines m
		 WHERE m.id = ANY($2)`, entryID, machineIDs)
	return err
}

func existingEntryForReplay(
	ctx context.Context,
	tx *sql.Tx,
	key, fingerprint string,
	yearID, neighborID int64,
) (id int64, linkedID *int64, exists bool, err error) {
	if key == "" {
		return 0, nil, false, nil
	}
	if err := rejectLedgerReplay(ctx, tx, key); err != nil {
		return 0, nil, false, err
	}
	var linked sql.NullInt64
	var storedFingerprint sql.NullString
	var storedYearID, storedNeighborID int64
	err = tx.QueryRowContext(ctx, `
		SELECT id, billing_year_id, neighbor_id, linked_entry_id, request_fingerprint
		  FROM entries WHERE idempotency_key=$1`, key).
		Scan(&id, &storedYearID, &storedNeighborID, &linked, &storedFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, false, nil
	}
	if err != nil {
		return 0, nil, false, err
	}
	if storedYearID != yearID || storedNeighborID != neighborID {
		return 0, nil, false, ErrIdempotencyConflict
	}
	// The key of a recurring booking names its rule and day. The rig or a helper
	// it was booked with may be deleted since, so the content does not decide.
	_, recurring := ctx.Value(recurringRunKey{}).(recurringRun)
	if !recurring && !replayFingerprintMatches(storedFingerprint.String, fingerprint) {
		return 0, nil, false, ErrIdempotencyConflict
	}
	if linked.Valid {
		linkedID = &linked.Int64
	}
	return id, linkedID, true, nil
}

// replayFingerprintMatches compares a retry with the stored row. A row stored
// without a fingerprint (legacy offline format, quick rows before per-row
// fingerprints) cannot be compared and keeps its historical "same key, same
// booking" meaning; a stored fingerprint must match exactly.
func replayFingerprintMatches(stored, incoming string) bool {
	return stored == "" || stored == incoming
}

// ReplayProbe names one keyed row of an offline retry and the fingerprint of the
// request that would create it.
type ReplayProbe struct {
	Key, Fingerprint string
	PortalRequestID  int64
}

// ReplayState classifies a retry key before any master data is consulted.
type ReplayState int

const (
	// ReplayNew means the key is unused: the request is processed normally.
	ReplayNew ReplayState = iota
	// ReplayRecorded means this account already holds the same request.
	ReplayRecorded
	// ReplayDiffers means this account holds a different booking under the key.
	ReplayDiffers
	// ReplayLedger means a counterclaim of this account holds the key; its
	// content can only be compared by CreateLedgerBooking.
	ReplayLedger
	// ReplayForeign means the key belongs to another account or year.
	ReplayForeign
)

// ProbeReplay classifies retry keys under the same advisory key locks as the
// creating transactions, so a concurrent first attempt is seen once committed.
// It lets a replay deduplicate BEFORE catalog, person, year, membership and
// invoice checks: a booking stored before its answer was lost must not be
// reported as rejected because master data changed in the meantime.
func (s *Store) ProbeReplay(ctx context.Context, yearID, neighborID int64, probes []ReplayProbe) ([]ReplayState, error) {
	states := make([]ReplayState, len(probes))
	keys := make([]string, 0, len(probes))
	for _, p := range probes {
		if p.Key != "" {
			keys = append(keys, p.Key)
		}
	}
	if len(keys) == 0 {
		return states, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockBookingKeys(ctx, tx, keys...); err != nil {
		return nil, err
	}
	for i, p := range probes {
		if p.Key == "" {
			continue
		}
		var storedYearID, storedNeighborID int64
		var linkedPortalRequestID int64
		var fingerprint sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT e.billing_year_id, e.neighbor_id, e.request_fingerprint,
			COALESCE((SELECT pr.id FROM neighbor_portal_requests pr WHERE pr.entry_id=e.id ORDER BY pr.id LIMIT 1),0)
			FROM entries e WHERE e.idempotency_key=$1`, p.Key).Scan(&storedYearID, &storedNeighborID, &fingerprint, &linkedPortalRequestID)
		switch {
		case err == nil:
			switch {
			case storedYearID != yearID || storedNeighborID != neighborID:
				states[i] = ReplayForeign
			case linkedPortalRequestID != p.PortalRequestID:
				states[i] = ReplayDiffers
			case replayFingerprintMatches(fingerprint.String, p.Fingerprint) ||
				(p.PortalRequestID != 0 && fingerprint.String == portalBookingFingerprint(p.Fingerprint, p.PortalRequestID)):
				states[i] = ReplayRecorded
			default:
				states[i] = ReplayDiffers
			}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
		err = tx.QueryRowContext(ctx, `SELECT billing_year_id, neighbor_id
			FROM neighbor_ledger WHERE idempotency_key=$1`, p.Key).Scan(&storedYearID, &storedNeighborID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			states[i] = ReplayNew
		case err != nil:
			return nil, err
		case storedYearID != yearID || storedNeighborID != neighborID:
			states[i] = ReplayForeign
		default:
			states[i] = ReplayLedger
		}
	}
	return states, tx.Commit()
}

// EntryAudit is the § 132 BAO trail of a created booking. It is written in the
// creating transaction: an audit written after commit is lost for good when the
// process dies in between, because the client's retry then deduplicates.
type EntryAudit struct {
	// Action defaults to "create".
	Action string
	// Detail describes the main entry, CompanionDetail a pair's companion.
	Detail, CompanionDetail string
}

func (a *EntryAudit) write(ctx context.Context, tx *sql.Tx, id int64, detail string) error {
	if a == nil || id == 0 {
		return nil
	}
	action := a.Action
	if action == "" {
		action = "create"
	}
	return addAuditTx(ctx, tx, action, "entry", strconv.FormatInt(id, 10), detail)
}

// CreateEntry inserts one booking without an audit row (import, recurrence and
// tests audit on their own).
func (s *Store) CreateEntry(ctx context.Context, e *models.Entry, machineIDs []int64) (int64, error) {
	return s.CreateEntryAudited(ctx, e, machineIDs, nil)
}

// CreateEntryAudited is CreateEntry with its audit row written in the same
// transaction. A replay that deduplicates writes nothing.
func (s *Store) CreateEntryAudited(ctx context.Context, e *models.Entry, machineIDs []int64, audit *EntryAudit) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockBookingKeys(ctx, tx, e.IdempotencyKey); err != nil {
		return 0, err
	}
	if _, _, exists, err := existingEntryForReplay(
		ctx,
		tx,
		e.IdempotencyKey,
		e.RequestFingerprint,
		e.BillingYearID,
		e.NeighborID,
	); err != nil {
		return 0, err
	} else if exists {
		return 0, tx.Commit()
	}
	if err := lockMutableBookingAccount(ctx, tx, e.BillingYearID, e.NeighborID); err != nil {
		return 0, err
	}
	id, err := insertEntryTx(ctx, tx, e, machineIDs)
	if err != nil {
		return 0, err
	}
	if audit != nil {
		if err := audit.write(ctx, tx, id, audit.Detail); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// CreateEntryPair books a machine entry and its companion (the helper's
// Mannstunden booked alongside the Gespann) in ONE transaction, linking the
// companion to the machine entry. One transaction, because a pair where only
// one half exists misreports the work either as unmanned or as hours without a
// machine — and the operator was told "gespeichert" for both.
//
// Idempotent per half via each entry's own key: on a replay the machine entry's
// insert no-ops, its id is looked up by key so the companion still links to the
// right row, and the companion's own key makes its insert a no-op too. Returns
// (0, 0, nil) when both halves were already recorded.
// If only the machine was deleted, its FK was set to NULL on the surviving
// companion; restoring the machine also restores that link, not its pricing.
func (s *Store) CreateEntryPair(ctx context.Context, e *models.Entry, machineIDs []int64, companion *models.Entry) (mainID, companionID int64, err error) {
	return s.CreateEntryPairAudited(ctx, e, machineIDs, companion, nil)
}

// CreateEntryPairAudited is CreateEntryPair with an audit row for each half it
// actually inserts, written in the same transaction.
func (s *Store) CreateEntryPairAudited(ctx context.Context, e *models.Entry, machineIDs []int64, companion *models.Entry, audit *EntryAudit) (mainID, companionID int64, err error) {
	if companion == nil || companion.NeighborID != e.NeighborID || companion.BillingYearID != e.BillingYearID {
		return 0, 0, ErrNotFound
	}
	// A keyed booking needs a keyed helper: without one, a repeated request
	// recognizes the main row but books the helper a second time.
	if companion.IdempotencyKey == "" {
		companion.IdempotencyKey = models.CompanionKey(e.IdempotencyKey)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockBookingKeys(ctx, tx, e.IdempotencyKey, companion.IdempotencyKey); err != nil {
		return 0, 0, err
	}
	storedMainID, _, mainExists, err := existingEntryForReplay(
		ctx,
		tx,
		e.IdempotencyKey,
		e.RequestFingerprint,
		e.BillingYearID,
		e.NeighborID,
	)
	if err != nil {
		return 0, 0, err
	}
	storedCompanionID, storedCompanionLink, companionExists, err := existingEntryForReplay(
		ctx,
		tx,
		companion.IdempotencyKey,
		companion.RequestFingerprint,
		companion.BillingYearID,
		companion.NeighborID,
	)
	if err != nil {
		return 0, 0, err
	}
	if mainExists && companionExists && storedCompanionLink != nil && *storedCompanionLink == storedMainID {
		return 0, 0, tx.Commit()
	}
	if mainExists && !companionExists {
		// Helpers stored before they had a key of their own are recognized by
		// the request fingerprint they share with the booking.
		var unkeyed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entries
			WHERE linked_entry_id=$1 AND idempotency_key IS NULL
			  AND request_fingerprint IS NOT DISTINCT FROM $2::text)`,
			storedMainID, nullStr(companion.RequestFingerprint)).Scan(&unkeyed); err != nil {
			return 0, 0, err
		}
		if unkeyed {
			return 0, 0, tx.Commit()
		}
	}
	if err := lockMutableBookingAccount(ctx, tx, e.BillingYearID, e.NeighborID); err != nil {
		return 0, 0, err
	}
	// A complete replay above remains a no-op. Repairing a partial pair must
	// not relink or extend a group already represented in a frozen invoice.
	for _, storedID := range []int64{storedMainID, storedCompanionID} {
		if storedID != 0 {
			if err := lockUninvoicedEntry(ctx, tx, storedID); err != nil {
				return 0, 0, err
			}
		}
	}
	mainID, err = insertEntryTx(ctx, tx, e, machineIDs)
	if err != nil {
		return 0, 0, err
	}
	linkID := mainID
	if linkID == 0 && e.IdempotencyKey != "" {
		// Replay: the machine entry already exists — link against the stored row.
		if err := tx.QueryRowContext(ctx, `
			SELECT id FROM entries
			 WHERE idempotency_key=$1 AND neighbor_id=$2 AND billing_year_id=$3`,
			e.IdempotencyKey, e.NeighborID, e.BillingYearID).Scan(&linkID); err != nil {
			return 0, 0, err
		}
	}
	if linkID != 0 {
		companion.LinkedEntryID = &linkID
	}
	companionID, err = insertEntryTx(ctx, tx, companion, nil)
	if err != nil {
		return 0, 0, err
	}
	if linkID != 0 && companionID == 0 && companion.IdempotencyKey != "" {
		// Repair a surviving helper whose machine was recreated, and historical
		// pairs that lost only their link. The account/year predicates prevent a
		// replay key from reconnecting another account. A correctly linked replay
		// returned before the mutable-account guard above and remains a true no-op.
		if _, err := tx.ExecContext(ctx, `
			UPDATE entries SET linked_entry_id=$1
			WHERE idempotency_key=$2 AND linked_entry_id IS NULL
			  AND neighbor_id=$3 AND billing_year_id=$4 AND unit='Mannstunde'`,
			linkID, companion.IdempotencyKey, e.NeighborID, e.BillingYearID); err != nil {
			return 0, 0, err
		}
	}
	if audit != nil {
		if err := audit.write(ctx, tx, mainID, audit.Detail); err != nil {
			return 0, 0, err
		}
		if err := audit.write(ctx, tx, companionID, audit.CompanionDetail); err != nil {
			return 0, 0, err
		}
	}
	return mainID, companionID, tx.Commit()
}

// LinkedPartnerID returns the id of the entry paired with this one — the
// machine entry a companion points at, or the companion pointing at this
// machine entry. 0 when the entry is unpaired.
func (s *Store) LinkedPartnerID(ctx context.Context, id int64) (int64, error) {
	var partner sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(
		  (SELECT linked_entry_id FROM entries WHERE id = $1),
		  (SELECT id FROM entries WHERE linked_entry_id = $1 ORDER BY id LIMIT 1))`, id).Scan(&partner)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !partner.Valid {
		return 0, nil
	}
	return partner.Int64, nil
}

// ErrPairHoursPrecision rejects values that the machine-hours column cannot
// represent exactly, rather than rounding hours independently of cost/quantity.
var ErrPairHoursPrecision = errors.New("linked machine hours exceed supported precision or range")

// MachineHoursRepresentable reports whether hours fit the numeric(10,3)
// machine-hours column exactly. Trailing zeros beyond three places are harmless.
func MachineHoursRepresentable(hours decimal.Decimal) bool {
	return hours.IsPositive() && hours.LessThan(decimal.NewFromInt(10_000_000)) && hours.Equal(hours.Round(3))
}

// SyncPairHours mirrors an edited booking's hours onto its linked partner: the
// machine entry (unit 'h') gets hours/quantity + cost at its frozen hourly
// rate, the Mannstunden companion gets quantity + cost at its person rate. One
// statement handles both directions via the unit.
func (s *Store) SyncPairHours(ctx context.Context, partnerID int64, hours decimal.Decimal) (decimal.Decimal, error) {
	yearID, neighborID, err := s.entryAccount(ctx, partnerID)
	if err != nil {
		return decimal.Zero, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return decimal.Zero, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMutableBookingAccount(ctx, tx, yearID, neighborID); err != nil {
		return decimal.Zero, err
	}
	cost, err := syncPairHoursTx(ctx, tx, partnerID, hours)
	if err != nil {
		return decimal.Zero, err
	}
	return cost, tx.Commit()
}

// syncPairHoursTx is SyncPairHours inside a transaction that already holds the
// partner's account lock.
func syncPairHoursTx(ctx context.Context, tx *sql.Tx, partnerID int64, hours decimal.Decimal) (decimal.Decimal, error) {
	if err := lockUninvoicedEntry(ctx, tx, partnerID); err != nil {
		return decimal.Zero, err
	}
	var unit string
	if err := tx.QueryRowContext(ctx, `SELECT unit FROM entries WHERE id=$1 FOR UPDATE`, partnerID).Scan(&unit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return decimal.Zero, ErrNotFound
		}
		return decimal.Zero, err
	}
	if unit == "h" && !MachineHoursRepresentable(hours) {
		return decimal.Zero, ErrPairHoursPrecision
	}
	var cost decimal.Decimal
	err := tx.QueryRowContext(ctx, `
		UPDATE entries SET
		  hours    = CASE WHEN unit = 'h' THEN $2::numeric ELSE hours END,
		  quantity = $2::numeric,
		  cost     = round($2::numeric * CASE WHEN unit = 'h' THEN hourly_rate ELSE unit_price END, 2)
		WHERE id = $1
		RETURNING cost`, partnerID, hours).Scan(&cost)
	if errors.Is(err, sql.ErrNoRows) {
		return decimal.Zero, ErrNotFound
	}
	return cost, err
}

// PairSync reports the partner half UpdateEntryWithPartner adjusted.
type PairSync struct {
	PartnerID int64           // 0 when there was nothing to mirror
	Hours     decimal.Decimal // the hours mirrored onto the partner
	Cost      decimal.Decimal // the partner's recomputed cost
}

// UpdateEntryWithPartner saves an edited booking and, when syncPair is set,
// mirrors its hours onto the linked partner — in ONE transaction under the
// account lock. As two separate transactions an invoice issued between them
// froze a pair whose machine and Mannstunden hours disagreed; now either both
// halves change or neither does (ErrPairHoursPrecision leaves both untouched).
// The partner is re-resolved under the lock, and one on another account is
// never touched.
func (s *Store) UpdateEntryWithPartner(ctx context.Context, e *models.Entry, machineIDs []int64, syncPair bool) (PairSync, error) {
	ensureUnit(e)
	yearID, neighborID, err := s.entryAccount(ctx, e.ID)
	if err != nil {
		return PairSync{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PairSync{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMutableBookingAccount(ctx, tx, yearID, neighborID); err != nil {
		return PairSync{}, err
	}
	if err := updateEntryTx(ctx, tx, e, machineIDs); err != nil {
		return PairSync{}, err
	}
	var sync PairSync
	if syncPair {
		hours := e.Hours
		if e.Unit != "" && e.Unit != "h" {
			hours = e.Quantity
		}
		var partner sql.NullInt64
		// Same preference as LinkedPartnerID (the forward link first), limited
		// to this account.
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(
			  (SELECT p.id FROM entries src JOIN entries p ON p.id = src.linked_entry_id
			    WHERE src.id=$1 AND p.billing_year_id=$2 AND p.neighbor_id=$3),
			  (SELECT id FROM entries
			    WHERE linked_entry_id=$1 AND billing_year_id=$2 AND neighbor_id=$3
			    ORDER BY id LIMIT 1))`, e.ID, yearID, neighborID).Scan(&partner); err != nil {
			return PairSync{}, err
		}
		if partner.Valid && hours.IsPositive() {
			cost, err := syncPairHoursTx(ctx, tx, partner.Int64, hours)
			if err != nil {
				return PairSync{}, err
			}
			sync = PairSync{PartnerID: partner.Int64, Hours: hours, Cost: cost}
		}
	}
	return sync, tx.Commit()
}

// DeleteEntry removes an entry.
func (s *Store) DeleteEntry(ctx context.Context, id int64) error {
	yearID, neighborID, err := s.entryAccount(ctx, id)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMutableBookingAccount(ctx, tx, yearID, neighborID); err != nil {
		return err
	}
	if err := lockEntryDeletion(ctx, tx, id); err != nil {
		return err
	}
	if err := auditEntriesTx(ctx, tx, "delete", []int64{id}, ""); err != nil {
		return err
	}
	if err := matchedRow(tx.ExecContext(ctx, `DELETE FROM entries WHERE id=$1`, id)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) entryAccount(ctx context.Context, id int64) (yearID, neighborID int64, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT billing_year_id, neighbor_id FROM entries WHERE id=$1`, id).Scan(&yearID, &neighborID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

// EntryMachineIDs returns the machine ids linked to an entry (for edit prefill).
func (s *Store) EntryMachineIDs(ctx context.Context, entryID int64) ([]int64, error) {
	return entryMachineIDsTx(ctx, s.db, entryID)
}

// entryMachineIDsTx is EntryMachineIDs on the caller's transaction.
func entryMachineIDsTx(ctx context.Context, q statementQueryer, entryID int64) ([]int64, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT machine_id FROM entry_machines WHERE entry_id=$1 AND machine_id IS NOT NULL`, entryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// EntryMachineIDsByNeighborYear returns the machine ids of a neighbor's
// non-voided bookings in a year, grouped by entry id — a single query so the
// beleg's Kostengrundlage doesn't fan out one lookup per booking.
func (s *Store) EntryMachineIDsByNeighborYear(ctx context.Context, neighborID, yearID int64) (map[int64][]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT em.entry_id, em.machine_id
		  FROM entry_machines em
		  JOIN entries e ON e.id = em.entry_id
		 WHERE e.neighbor_id = $1 AND e.billing_year_id = $2
		   AND NOT e.voided AND em.machine_id IS NOT NULL`, neighborID, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var eid, mid int64
		if err := rows.Scan(&eid, &mid); err != nil {
			return nil, err
		}
		out[eid] = append(out[eid], mid)
	}
	return out, rows.Err()
}

// GetEntry returns an entry by id.
func (s *Store) GetEntry(ctx context.Context, id int64) (*models.Entry, error) {
	row := s.db.QueryRowContext(ctx, entrySelect+` WHERE id=$1`, id)
	e, err := scanEntry(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// ListEntries returns entries for a neighbor within a billing year.
func (s *Store) ListEntries(ctx context.Context, neighborID, yearID int64) ([]models.Entry, error) {
	rows, err := s.db.QueryContext(ctx,
		entrySelect+` WHERE neighbor_id=$1 AND billing_year_id=$2 ORDER BY entry_date, id`,
		neighborID, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

// ListEntriesByYear returns all entries within a billing year for export.
func (s *Store) ListEntriesByYear(ctx context.Context, yearID int64) ([]models.Entry, error) {
	rows, err := s.db.QueryContext(ctx,
		entrySelect+` WHERE billing_year_id=$1 ORDER BY neighbor_id, entry_date, id`, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

// NeighborTotal returns the summed cost and hours for a neighbor in a year,
// excluding voided (canceled) entries.
func (s *Store) NeighborTotal(ctx context.Context, neighborID, yearID int64) (cost, hours decimal.Decimal, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(cost),0), COALESCE(SUM(hours),0)
		   FROM entries WHERE neighbor_id=$1 AND billing_year_id=$2 AND NOT voided`, neighborID, yearID).
		Scan(&cost, &hours)
	return
}

// YearPaymentTotals returns the received (paid) and outstanding (open) totals for
// a billing year in a single query: paid = the sum of recorded payments, open =
// the sum of each neighbor's payable balance. Issued invoices use frozen gross;
// accounts without one use live booking net. Replaces a
// per-neighbor fan-out of NeighborTotal calls.
func (s *Store) YearPaymentTotals(ctx context.Context, yearID int64) (paid, open, credit decimal.Decimal, err error) {
	// Per neighbor: payable = frozen invoice gross (or live bookings before
	// issuance) plus credits and ledger postings; paid = recorded
	// payments. Aggregate each side in scalar subqueries first so joining can't
	// multiply rows. "open" clamps each neighbor's remainder at 0 (GREATEST) so a
	// credit does not silently cancel another neighbor's genuine debt; the netted
	// credit is returned separately as "credit".
	err = s.db.QueryRowContext(ctx,
		`WITH per_neighbor AS (`+perNeighborPayablePaid+`
		  WHERE byn.billing_year_id = $1
		)
		SELECT COALESCE(SUM(paid), 0),
		       COALESCE(SUM(GREATEST(payable - paid, 0)), 0),
		       COALESCE(SUM(GREATEST(paid - payable, 0)), 0)
		FROM per_neighbor`, yearID).Scan(&paid, &open, &credit)
	return
}

// perNeighborPayablePaid yields one row per (billing year, neighbor) with the
// payable amount and the amount actually paid. Shared verbatim by the single-year
// and all-years roll-ups so the two can never drift apart — it is a compile-time
// constant, never built from input.
const perNeighborPayablePaid = `
		  SELECT byn.billing_year_id AS year_id,
		    COALESCE((SELECT SUM(iv.gross) FROM invoices iv
		        WHERE iv.neighbor_id = byn.neighbor_id
		          AND iv.billing_year_id = byn.billing_year_id
		          AND iv.kind='invoice' AND iv.status='issued'), 0)
		    + (SELECT COALESCE(SUM(e.cost),0) FROM entries e
		        WHERE e.neighbor_id = byn.neighbor_id
		          AND e.billing_year_id = byn.billing_year_id AND NOT e.voided
		          AND NOT EXISTS(SELECT 1 FROM invoice_entries ie WHERE ie.entry_id=e.id AND ie.active))
		    + COALESCE((SELECT SUM(iv.gross) FROM invoices iv
		                 WHERE iv.neighbor_id = byn.neighbor_id
		                   AND iv.billing_year_id = byn.billing_year_id
		                   AND iv.kind='gutschrift' AND iv.status='issued'), 0)
		    + COALESCE((SELECT SUM(l.amount) FROM neighbor_ledger l
		                 WHERE l.neighbor_id = byn.neighbor_id
		                   AND l.billing_year_id = byn.billing_year_id
		                   AND NOT l.voided), 0) AS payable,
		    COALESCE((SELECT SUM(p.amount) FROM payments p
		               WHERE p.neighbor_id = byn.neighbor_id
		                 AND p.billing_year_id = byn.billing_year_id AND p.deleted_at IS NULL), 0) AS paid
		  FROM billing_year_neighbors byn`

// YearPaymentTotal is one billing year's payment roll-up.
type YearPaymentTotal struct {
	YearID             int64
	Paid, Open, Credit decimal.Decimal
}

// AllYearPaymentTotals returns the payment roll-up for EVERY billing year in one
// round trip, keyed by year id. The all-years statistics page needs one per year;
// calling YearPaymentTotals in a loop made that page's cost grow with the number
// of billing years, which is the same N+1 YearlyTotals already removed for the
// bookings/ledger side. Years with no members simply have no entry in the map —
// the zero value is the correct answer for them.
func (s *Store) AllYearPaymentTotals(ctx context.Context) (map[int64]YearPaymentTotal, error) {
	rows, err := s.db.QueryContext(ctx,
		`WITH per_neighbor AS (`+perNeighborPayablePaid+`
		)
		SELECT year_id,
		       COALESCE(SUM(paid), 0),
		       COALESCE(SUM(GREATEST(payable - paid, 0)), 0),
		       COALESCE(SUM(GREATEST(paid - payable, 0)), 0)
		FROM per_neighbor
		GROUP BY year_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int64]YearPaymentTotal)
	for rows.Next() {
		var t YearPaymentTotal
		if err := rows.Scan(&t.YearID, &t.Paid, &t.Open, &t.Credit); err != nil {
			return nil, err
		}
		out[t.YearID] = t
	}
	return out, rows.Err()
}

// YearNeighborSummary is one dashboard row for a neighbor in a billing year:
// the net owed (non-voided bookings + signed ledger), hours, the entry count
// (voided included, matching CountEntriesForNeighborYear) and the payment flag.
type YearNeighborSummary struct {
	NeighborID int64
	Name       string
	Cost       decimal.Decimal // net owed (bookings + signed ledger)
	Hours      decimal.Decimal
	Entries    int
	PaidAmount decimal.Decimal // sum of recorded payments
	Payable    decimal.Decimal // frozen gross or live net, plus credits and ledger
	Remaining  decimal.Decimal // Payable − PaidAmount
	Paid       bool            // fully settled (Remaining == 0)
	Credit     bool            // neighbor holds a Guthaben: I owe them (Remaining < 0)
}

// YearNeighborSummaries returns one row per neighbor in the year in a single
// query, replacing the dashboard's per-neighbor NeighborTotal +
// CountEntriesForNeighborYear + NeighborLedgerSum fan-out (2+3N round-trips).
// Aggregates ride in scalar subqueries so joins can't multiply rows. Ordered by
// name to match the dashboard list.
func (s *Store) YearNeighborSummaries(ctx context.Context, yearID int64) ([]YearNeighborSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.id, n.name,
		  COALESCE((SELECT SUM(e.cost) FROM entries e
		             WHERE e.neighbor_id = n.id AND e.billing_year_id = byn.billing_year_id
		               AND NOT e.voided), 0)
		  + COALESCE((SELECT SUM(l.amount) FROM neighbor_ledger l
		               WHERE l.neighbor_id = n.id AND l.billing_year_id = byn.billing_year_id
		                 AND NOT l.voided), 0) AS net,
		  COALESCE((SELECT SUM(iv.gross) FROM invoices iv
		      WHERE iv.neighbor_id = n.id AND iv.billing_year_id = byn.billing_year_id
		        AND iv.kind='invoice' AND iv.status='issued'), 0)
		  + (SELECT COALESCE(SUM(e.cost),0) FROM entries e
		      WHERE e.neighbor_id = n.id AND e.billing_year_id = byn.billing_year_id
		        AND NOT e.voided
		        AND NOT EXISTS(SELECT 1 FROM invoice_entries ie WHERE ie.entry_id=e.id AND ie.active))
		  + COALESCE((SELECT SUM(iv.gross) FROM invoices iv
		               WHERE iv.neighbor_id = n.id AND iv.billing_year_id = byn.billing_year_id
		                 AND iv.kind='gutschrift' AND iv.status='issued'), 0)
		  + COALESCE((SELECT SUM(l.amount) FROM neighbor_ledger l
		               WHERE l.neighbor_id = n.id AND l.billing_year_id = byn.billing_year_id
		                 AND NOT l.voided), 0) AS payable,
		  COALESCE((SELECT SUM(e.hours) FROM entries e
		             WHERE e.neighbor_id = n.id AND e.billing_year_id = byn.billing_year_id
		               AND NOT e.voided), 0) AS hours,
		  (SELECT count(*) FROM entries e
		             WHERE e.neighbor_id = n.id AND e.billing_year_id = byn.billing_year_id) AS entries,
		  COALESCE((SELECT SUM(p.amount) FROM payments p
		             WHERE p.neighbor_id = n.id AND p.billing_year_id = byn.billing_year_id AND p.deleted_at IS NULL), 0) AS paid
		FROM billing_year_neighbors byn
		JOIN neighbors n ON n.id = byn.neighbor_id
		WHERE byn.billing_year_id = $1
		ORDER BY n.name`, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []YearNeighborSummary
	for rows.Next() {
		var r YearNeighborSummary
		if err := rows.Scan(
			&r.NeighborID,
			&r.Name,
			&r.Cost,
			&r.Payable,
			&r.Hours,
			&r.Entries,
			&r.PaidAmount,
		); err != nil {
			return nil, err
		}
		r.Remaining = models.RoundMoney(r.Payable.Sub(r.PaidAmount))
		// A negative rest is money I owe the neighbor, not a settled account.
		// Judged at cent precision, like the dunning list and the checklist.
		r.Paid, r.Credit = models.BalanceState(r.Remaining)
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateEntry replaces the editable fields (and pricing snapshot) of an entry
// and its machine links.
func (s *Store) UpdateEntry(ctx context.Context, e *models.Entry, machineIDs []int64) error {
	ensureUnit(e)
	yearID, neighborID, err := s.entryAccount(ctx, e.ID)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMutableBookingAccount(ctx, tx, yearID, neighborID); err != nil {
		return err
	}
	if err := updateEntryTx(ctx, tx, e, machineIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// updateEntryTx replaces the editable snapshot without changing account,
// linkage, void state or original request identity. The caller holds its locks.
func updateEntryTx(ctx context.Context, tx *sql.Tx, e *models.Entry, machineIDs []int64) error {
	if err := lockUninvoicedEntry(ctx, tx, e.ID); err != nil {
		return err
	}
	ensureUnit(e)
	res, err := tx.ExecContext(ctx, `
		UPDATE entries SET entry_date=$1, task_label=$2, gespann_id=$3, tractor_id=$4,
			load_level_id=$5, tractor_label=$6, load_label=$7, machine_labels=$8,
			hours=$9, hourly_rate=$10, fuel_adjustment_label=$11, fuel_adjustment_per_h=$12,
			cost=$13, note=$14, unit=$15, quantity=$16, unit_price=$17, person_id=$19,
			person_name=COALESCE(NULLIF($20,''),(SELECT name FROM persons WHERE id=$19),''),
			price_term_label=$21, price_term_pct=$22, price_term_per_h=$23, field_id=$24, field_label=$25,
			meter_start=$26, meter_end=$27 WHERE id=$18`,
		e.Date, e.TaskLabel, nullInt(e.GespannID), nullInt(e.TractorID), nullInt(e.LoadLevelID),
		e.TractorLabel, e.LoadLabel, e.MachineLabels, e.Hours, e.HourlyRate,
		e.FuelAdjustmentLabel, e.FuelAdjustmentPerH, e.Cost, e.Note, e.Unit,
		e.Quantity, e.UnitPrice, e.ID, nullInt(e.PersonID), e.PersonName,
		e.PriceTermLabel, e.PriceTermPct, e.PriceTermPerH, nullInt(e.FieldID), e.FieldLabel, e.MeterStart, e.MeterEnd)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM entry_machines WHERE entry_id=$1`, e.ID); err != nil {
		return err
	}
	for _, mid := range machineIDs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO entry_machines (entry_id,machine_id) VALUES ($1,$2)`, e.ID, mid); err != nil {
			return err
		}
	}
	return replaceEntryMachineSnapshotsTx(ctx, tx, e.ID, machineIDs)
}

// ErrVoidUnchanged reports a void or restore that was already done. The first
// one's reason and time stay.
var ErrVoidUnchanged = errors.New("booking already has this void state")

// setVoidedSQL voids the bookings with the ids $1 for the reason $3, or restores
// them. The statement's time is one value for all of them and, taken under the
// account lock, no other action's.
const setVoidedSQL = `UPDATE entries SET voided=$2, void_reason=CASE WHEN $2 THEN $3 ELSE '' END,
	       voided_at=CASE WHEN $2 THEN statement_timestamp() END
	 WHERE id=ANY($1) AND voided<>$2`

// SetEntryVoided cancels or restores an entry (kept for traceability).
// A repeat is ErrVoidUnchanged.
func (s *Store) SetEntryVoided(ctx context.Context, id int64, voided bool, reason string) error {
	yearID, neighborID, err := s.entryAccount(ctx, id)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockMutableBookingAccount(ctx, tx, yearID, neighborID); err != nil {
		return err
	}
	if err := lockUninvoicedEntry(ctx, tx, id); err != nil {
		return err
	}
	if err := matchedRow(tx.ExecContext(ctx, setVoidedSQL, []int64{id}, voided, reason)); errors.Is(err, ErrNotFound) {
		return ErrVoidUnchanged // the row itself is locked above
	} else if err != nil {
		return err
	}
	if err := auditVoidTx(ctx, tx, []int64{id}, voided, reason); err != nil {
		return err
	}
	return tx.Commit()
}

func auditVoidTx(ctx context.Context, tx *sql.Tx, ids []int64, voided bool, reason string) error {
	if !voided {
		return auditEntriesTx(ctx, tx, "unvoid", ids, "")
	}
	return auditEntriesTx(ctx, tx, "void", ids, reason)
}

// auditEntriesTx records one action on each of the bookings, in the transaction
// that performs it (see EntryAudit). Several IDs are one linked group.
func auditEntriesTx(ctx context.Context, tx *sql.Tx, action string, ids []int64, reason string) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.id, n.name, COALESCE(NULLIF(e.tractor_label,''), e.task_label), e.hours, e.cost
		FROM entries e JOIN neighbors n ON n.id=e.neighbor_id WHERE e.id=ANY($1) ORDER BY e.id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	details := make(map[int64]string, len(ids))
	for rows.Next() {
		var id int64
		var neighbor, label string
		var hours, cost decimal.Decimal
		if err := rows.Scan(&id, &neighbor, &label, &hours, &cost); err != nil {
			return err
		}
		detail := neighbor + " · " + label
		if !hours.IsZero() {
			detail += ", " + hours.StringFixed(2) + " h"
		}
		detail += ", " + cost.StringFixed(2) + " €"
		if reason != "" {
			detail += " " + reason
		}
		if len(ids) > 1 {
			detail += " (verknüpfte Gruppe)"
		}
		details[id] = detail
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(details)) {
		if err := addAuditTx(ctx, tx, action, "entry", strconv.FormatInt(id, 10), details[id]); err != nil {
			return err
		}
	}
	return nil
}

// entryCols is the entry column list, in scanEntry's destination order.
const entryCols = `id, neighbor_id, billing_year_id, entry_date, task_label, gespann_id,
	tractor_id, load_level_id, tractor_label, load_label, machine_labels,
	hours, hourly_rate, fuel_adjustment_label, fuel_adjustment_per_h, cost, note, voided, void_reason, voided_at, created_at,
	unit, quantity, unit_price, person_id, linked_entry_id, request_fingerprint, person_name,
	price_term_label, price_term_pct, price_term_per_h, field_id, field_label, meter_start, meter_end`

const entrySelect = `SELECT ` + entryCols + `,
	EXISTS(SELECT 1 FROM invoice_entries ie WHERE ie.entry_id=entries.id AND ie.active) AS invoice_locked
	FROM entries`

func collectEntries(rows *sql.Rows) ([]models.Entry, error) {
	var out []models.Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// scanEntry reads an entry using entrySelect's column order.
func scanEntry(sc scanner) (models.Entry, error) {
	var (
		e           models.Entry
		gespann     sql.NullInt64
		tractor     sql.NullInt64
		load        sql.NullInt64
		person      sql.NullInt64
		linked      sql.NullInt64
		fingerprint sql.NullString
		field       sql.NullInt64
		date        time.Time
		voidedAt    sql.NullTime
	)
	dest := []any{&e.ID, &e.NeighborID, &e.BillingYearID, &date, &e.TaskLabel, &gespann,
		&tractor, &load, &e.TractorLabel, &e.LoadLabel, &e.MachineLabels,
		&e.Hours, &e.HourlyRate, &e.FuelAdjustmentLabel, &e.FuelAdjustmentPerH,
		&e.Cost, &e.Note, &e.Voided, &e.VoidReason, &voidedAt, &e.Created,
		&e.Unit, &e.Quantity, &e.UnitPrice, &person, &linked, &fingerprint, &e.PersonName,
		&e.PriceTermLabel, &e.PriceTermPct, &e.PriceTermPerH, &field, &e.FieldLabel, &e.MeterStart, &e.MeterEnd, &e.InvoiceLocked}
	if err := sc.Scan(dest...); err != nil {
		return e, err
	}
	if person.Valid {
		e.PersonID = &person.Int64
	}
	if field.Valid {
		e.FieldID = &field.Int64
	}
	if linked.Valid {
		e.LinkedEntryID = &linked.Int64
	}
	e.RequestFingerprint = fingerprint.String
	e.Date, e.VoidedAt = date, voidedAt.Time
	if gespann.Valid {
		e.GespannID = &gespann.Int64
	}
	if tractor.Valid {
		e.TractorID = &tractor.Int64
	}
	if load.Valid {
		e.LoadLevelID = &load.Int64
	}
	return e, nil
}
