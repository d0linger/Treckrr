package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/shopspring/decimal"
)

// AssignableInvoice is one issued invoice offered for manual assignment in the
// bank-import preview.
type AssignableInvoice struct {
	ID           int64
	YearID       int64
	NeighborID   int64
	Number       string
	NeighborName string
	Gross        decimal.Decimal
}

// ListAssignableInvoices returns the issued invoices (newest first) a credit can
// be assigned to by hand when neither reference nor IBAN matched. Invoices of
// anonymized neighbors are excluded: ImportPayment refuses to book on an erased
// account (ErrNeighborAnonymized), so offering them only produces a failed row.
func (s *Store) ListAssignableInvoices(ctx context.Context) ([]AssignableInvoice, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT iv.id, iv.billing_year_id, iv.neighbor_id, iv.number, n.name, COALESCE(iv.gross, 0)
		   FROM invoices iv JOIN neighbors n ON n.id = iv.neighbor_id
		  WHERE iv.kind='invoice' AND iv.status='issued' AND NOT n.anonymized
		  ORDER BY iv.id DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AssignableInvoice
	for rows.Next() {
		var a AssignableInvoice
		if err := rows.Scan(&a.ID, &a.YearID, &a.NeighborID, &a.Number, &a.NeighborName, &a.Gross); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SeenPaymentHashes reports when each of the given hashes was imported, if it was —
// one query for the whole statement instead of one EXISTS per transaction.
func (s *Store) SeenPaymentHashes(ctx context.Context, hashes []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time, len(hashes))
	if len(hashes) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT hash, imported_at FROM payment_imports WHERE hash = ANY($1)`, hashes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		var at time.Time
		if err := rows.Scan(&h, &at); err != nil {
			return nil, err
		}
		out[h] = at
	}
	return out, rows.Err()
}

// InvoiceRefTarget is one issued invoice as a bank-import match target: enough
// to book a credit against it, plus the reference and the payer-side name.
type InvoiceRefTarget struct {
	ID               int64
	YearID           int64
	NeighborID       int64
	Number           string
	PaymentReference string
	NeighborName     string
}

// IssuedInvoiceTargets returns EVERY issued invoice with year, neighbor,
// reference and neighbor name — the whole match table in one query. The
// per-transaction path (a regex query per credit, plus a neighbor-name SELECT
// per match) cost a 400-line statement ~1600 round trips per preview and the
// same again on commit.
//
// Anonymized neighbors are not targets: ImportPayment refuses to book on an
// erased account, and a matched-but-unbookable credit used to abort the whole
// import. Such a credit now simply stays unmatched in the preview.
func (s *Store) IssuedInvoiceTargets(ctx context.Context) ([]InvoiceRefTarget, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT iv.id, iv.billing_year_id, iv.neighbor_id, iv.number,
		        COALESCE(iv.payment_reference, ''), n.name
		   FROM invoices iv JOIN neighbors n ON n.id = iv.neighbor_id
		  WHERE iv.kind = 'invoice' AND iv.status = 'issued' AND NOT n.anonymized
		  ORDER BY iv.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InvoiceRefTarget
	for rows.Next() {
		var t InvoiceRefTarget
		if err := rows.Scan(&t.ID, &t.YearID, &t.NeighborID, &t.Number, &t.PaymentReference, &t.NeighborName); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// NeighborIBANMap maps every active neighbor's normalized IBAN to their id.
// An IBAN carried by SEVERAL neighbors maps to 0 — an ambiguous account must
// never auto-book against an arbitrary one of them (same rule as the old
// per-transaction NeighborIDByIBAN, whose upper(replace(...)) predicate no
// index could serve, one sequential scan of neighbors per credit).
func (s *Store) NeighborIBANMap(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT upper(replace(iban, ' ', '')), CASE WHEN count(*) = 1 THEN min(id) ELSE 0 END
		   FROM neighbors
		  WHERE NOT archived AND NOT anonymized AND btrim(iban) <> ''
		  GROUP BY upper(replace(iban, ' ', ''))`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var iban string
		var id int64
		if err := rows.Scan(&iban, &id); err != nil {
			return nil, err
		}
		out[iban] = id
	}
	return out, rows.Err()
}

// RecordedPayment is a payment that no bank import accounts for. A credit on a
// statement may be the same money.
type RecordedPayment struct {
	ID, YearID, NeighborID int64
	NeighborName           string
	Amount                 decimal.Decimal
	PaidOn                 time.Time
}

// recordedOnly selects such payments (alias p): received, not deleted, not
// known to be cash or an offset, and in no import journal.
const recordedOnly = `p.deleted_at IS NULL AND p.amount > 0 AND p.method NOT IN ('bar', 'verrechnung')
	AND NOT EXISTS (SELECT 1 FROM payment_import_rows r WHERE r.payment_id=p.id)
	AND NOT EXISTS (SELECT 1 FROM payment_imports i WHERE i.payment_id=p.id)`

// ListRecordedPayments returns the payments that a bank credit may repeat,
// oldest first. Erased neighbors are left out, as they are for the matching.
func (s *Store) ListRecordedPayments(ctx context.Context) ([]RecordedPayment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.billing_year_id, p.neighbor_id, n.name, p.amount, p.paid_on
		  FROM payments p JOIN neighbors n ON n.id=p.neighbor_id
		 WHERE NOT n.anonymized AND `+recordedOnly+`
		 ORDER BY p.paid_on, p.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecordedPayment
	for rows.Next() {
		var p RecordedPayment
		if err := rows.Scan(&p.ID, &p.YearID, &p.NeighborID, &p.NeighborName, &p.Amount, &p.PaidOn); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// InvoicesOpen returns what an invoice still lacks or, for invoice 0, all invoices
// of the account together. An account that cannot be allocated counts as paid,
// so that the caller asks instead of booking.
func (s *Store) InvoicesOpen(ctx context.Context, yearID, neighborID, invoiceID int64) (decimal.Decimal, error) {
	account, err := s.AccountInvoiceAllocations(ctx, yearID, neighborID)
	if errors.Is(err, ErrNotFound) || errors.Is(err, errInvalidAllocationInput) {
		return decimal.Zero, nil
	}
	if err != nil {
		return decimal.Zero, err
	}
	open := decimal.Zero
	for _, invoice := range account.Invoices {
		if invoiceID == 0 || invoice.InvoiceID == invoiceID {
			open = open.Add(invoice.Remaining)
		}
	}
	return open, nil
}

var (
	// ErrPaymentRecordedSince refuses a credit when the operator recorded a
	// payment of that neighbor after the preview, which could not show it.
	ErrPaymentRecordedSince = errors.New("a payment was recorded since the preview")
	// ErrRecordedPaymentChanged refuses to link a credit to a payment that was
	// changed, deleted or linked meanwhile.
	ErrRecordedPaymentChanged = errors.New("the recorded payment changed")
)

// claimImportRow reserves a pending row and its transaction for one outcome.
// taken means that another import has the transaction; the row then says so. The
// caller holds the account lock: erasure and reversal lock account, batch and
// row in this order too.
func claimImportRow(ctx context.Context, tx *sql.Tx, rowID int64, hash string) (taken bool, amount decimal.Decimal, err error) {
	if err := touchImportBatch(ctx, tx, rowID); err != nil {
		return false, amount, err
	}
	var batchID int64
	var rowStatus string
	if err := tx.QueryRowContext(ctx, `
		SELECT batch_id, status, amount FROM payment_import_rows
		 WHERE id=$1 AND transaction_hash=$2 FOR UPDATE`, rowID, hash).Scan(&batchID, &rowStatus, &amount); errors.Is(err, sql.ErrNoRows) {
		return false, amount, ErrNotFound
	} else if err != nil {
		return false, amount, err
	}
	if rowStatus != PaymentImportPending {
		return false, amount, ErrNotFound
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO payment_imports (hash, batch_id, row_id)
		VALUES ($1,$2,$3) ON CONFLICT (hash) DO NOTHING`, hash, batchID, rowID)
	if err != nil {
		return false, amount, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return false, amount, err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE payment_import_rows
		   SET status='duplicate', reason='Bereits in einem anderen Import verbucht',
		       reference='', payer_name='', payer_iban=''
		 WHERE id=$1`, rowID)
	return true, amount, err
}

// LinkImportedPayment accounts for a bank credit with a payment that the
// operator had recorded before. It books nothing: the payment joins the import
// journal, so neither the credit nor the payment is offered again. Returns false
// when a concurrent import already took the credit, like ImportPayment.
func (s *Store) LinkImportedPayment(ctx context.Context, rowID int64, hash string, paymentID int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	yearID, neighborID, err := paymentAccount(ctx, tx, paymentID)
	if err != nil {
		return false, err
	}
	ok, err := lockAccountBoundary(ctx, tx, yearID, neighborID, false, false)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrNotFound
	}
	taken, amount, err := claimImportRow(ctx, tx, rowID, hash)
	if err != nil {
		return false, err
	}
	if taken {
		return false, tx.Commit()
	}
	var paidOn time.Time
	var method string
	err = tx.QueryRowContext(ctx, `SELECT p.paid_on, p.method FROM payments p
		WHERE p.id=$1 AND p.amount=$2 AND `+recordedOnly+` FOR UPDATE OF p`, paymentID, amount).Scan(&paidOn, &method)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrRecordedPaymentChanged
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payment_imports SET payment_id=$2 WHERE hash=$1`, hash, paymentID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE payment_import_rows
		   SET status='booked', payment_id=$2, billing_year_id=$3, neighbor_id=$4, invoice_id=NULL,
		       reason='Mit erfasster Zahlung vom ' || to_char($5::date,'DD.MM.YYYY') || ' verknüpft, nicht erneut verbucht'
		 WHERE id=$1`, rowID, paymentID, yearID, neighborID, paidOn); err != nil {
		return false, err
	}
	if err := addAuditTx(ctx, tx, "payment_import_link", "payment", strconv.FormatInt(paymentID, 10),
		paymentAuditState(amount, paidOn, method)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ImportPayment books a bank credit and records its de-dup hash, payment and
// batch-row outcome atomically. Returns false when a concurrent import already
// booked the hash; that row is retained as a duplicate in its own batch.
// previewed is when the operator saw the credit next to the recorded payments.
func (s *Store) ImportPayment(ctx context.Context, rowID int64, hash string, yearID, neighborID, invoiceID int64, amount decimal.Decimal, paidOn time.Time, note string, previewed time.Time) (bool, error) {
	if !amount.IsPositive() || !wholeAllocationCents(amount) {
		return false, ErrPaymentAmount
	}
	if paidOn.IsZero() {
		return false, ErrPaymentDate
	}
	if invoiceID < 0 {
		return false, ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	ok, err := lockAccountBoundary(ctx, tx, yearID, neighborID, false, false)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, ErrNotFound
	}
	taken, _, err := claimImportRow(ctx, tx, rowID, hash)
	if err != nil {
		return false, err
	}
	if taken {
		return false, tx.Commit()
	}
	var recordedSince bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM payments p
		WHERE p.neighbor_id=$1 AND p.created_at >= $2 AND `+recordedOnly+`)`, neighborID, previewed).Scan(&recordedSince); err != nil {
		return false, err
	}
	if recordedSince {
		return false, ErrPaymentRecordedSince
	}
	if invoiceID != 0 {
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM invoices
			 WHERE id=$1 AND billing_year_id=$2 AND neighbor_id=$3
			   AND kind='invoice' AND status='issued')`, invoiceID, yearID, neighborID).Scan(&valid); err != nil {
			return false, err
		}
		if !valid {
			return false, ErrNotFound
		}
	}
	// A bank credit is by definition an Überweisung, and the matcher already
	// resolved the invoice — store both instead of re-deriving them.
	var paymentID int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO payments (billing_year_id, neighbor_id, amount, paid_on, note, method, invoice_id, preferred_invoice_id)
		 VALUES ($1,$2,$3,$4,$5,'überweisung',
		         COALESCE(NULLIF($6::bigint,0),(SELECT CASE WHEN COUNT(*)=1 THEN MIN(id) END FROM invoices
		           WHERE billing_year_id=$1 AND neighbor_id=$2 AND kind='invoice' AND status='issued')),
		         NULLIF($6::bigint,0)) RETURNING id`,
		yearID, neighborID, amount, paidOn, note, invoiceID).Scan(&paymentID); err != nil {
		return false, err // rollback also undoes the hash insert
	}
	if _, err := tx.ExecContext(ctx, `
		WITH linked AS (
			UPDATE payment_imports SET payment_id=$2 WHERE hash=$1 RETURNING hash
		)
		UPDATE payment_import_rows SET status='booked', reason='', payment_id=$2
		 WHERE id=$3 AND EXISTS (SELECT 1 FROM linked)`,
		hash, paymentID, rowID); err != nil {
		return false, err
	}
	if err := addAuditTx(ctx, tx, "payment_import", "payment", strconv.FormatInt(paymentID, 10),
		paymentAuditState(amount, paidOn, "überweisung")); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
