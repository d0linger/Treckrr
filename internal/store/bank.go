package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/db"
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

// ImportedCredit is a credit that an earlier import booked or linked.
type ImportedCredit struct {
	Hash         string
	NeighborID   int64
	NeighborName string
	Year         int
	Date         time.Time
	Amount       decimal.Decimal
	PayerIBAN    string
	ByHand       bool // the operator chose the account
}

// ListImportedCredits returns the credits that earlier imports put on an account
// and that are dated in the period. Imports from before the journal (0067) left
// no link, see recordedOnly.
func (s *Store) ListImportedCredits(ctx context.Context, from, to time.Time) ([]ImportedCredit, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT hash, neighbor_id, n.name, y.year, day, amount, payer_iban, by_hand FROM (
			SELECT i.hash, p.neighbor_id, p.billing_year_id, COALESCE(r.transaction_date, p.paid_on) AS day, p.amount,
			       COALESCE(r.payer_iban, '') AS payer_iban, COALESCE(r.match_method NOT IN ($3,$4), FALSE) AS by_hand
			  FROM payment_imports i JOIN payments p ON p.id=i.payment_id
			  LEFT JOIN payment_import_rows r ON r.id=i.row_id
			UNION ALL
			SELECT i.hash, p.neighbor_id, p.billing_year_id, p.paid_on, p.amount, '', FALSE
			  FROM payment_imports i JOIN payments p ON p.created_at=i.imported_at
			 WHERE i.payment_id IS NULL) credits
		  JOIN neighbors n ON n.id=neighbor_id JOIN billing_years y ON y.id=billing_year_id
		 WHERE day BETWEEN $1::date AND $2::date
		 ORDER BY day, hash`, from, to, MatchReference, MatchIBAN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImportedCredit
	for rows.Next() {
		var c ImportedCredit
		if err := rows.Scan(&c.Hash, &c.NeighborID, &c.NeighborName, &c.Year, &c.Date, &c.Amount, &c.PayerIBAN, &c.ByHand); err != nil {
			return nil, err
		}
		out = append(out, c)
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
	Year                   int
	NeighborName           string
	Amount                 decimal.Decimal
	PaidOn                 time.Time
}

// Mark names the payment as it is now. Another amount or day changes its mark.
func (p RecordedPayment) Mark() string {
	return fmt.Sprintf("%d:%s:%s", p.ID, p.Amount, p.PaidOn.Format("20060102"))
}

// recordedMarks lists the payments that a preview is based on. The commit refuses
// a credit that may be any other one.
func recordedMarks(payments []RecordedPayment) string {
	marks := make([]string, len(payments))
	for i, p := range payments {
		marks[i] = p.Mark()
	}
	return strings.Join(marks, " ")
}

// recordedOnly selects such payments (alias p): received, not deleted, not
// known to be cash or an offset, and neither booked by an import nor linked to
// one. Imports from before the journal (0067) left no link, but the payment and
// the hash of its credit were written in one transaction, at the same time.
const recordedOnly = `p.deleted_at IS NULL AND p.amount > 0 AND p.method NOT IN ('bar', 'verrechnung')
	AND NOT EXISTS (SELECT 1 FROM payment_import_rows r WHERE r.payment_id=p.id)
	AND NOT EXISTS (SELECT 1 FROM payment_imports i WHERE i.payment_id=p.id)
	AND NOT EXISTS (SELECT 1 FROM payment_imports i WHERE i.imported_at=p.created_at)`

const recordedPayments = `
	SELECT p.id, p.billing_year_id, p.neighbor_id, y.year, n.name, p.amount, p.paid_on
	  FROM payments p JOIN neighbors n ON n.id=p.neighbor_id JOIN billing_years y ON y.id=p.billing_year_id
	 WHERE NOT n.anonymized AND ` + recordedOnly

// ListRecordedPayments returns the payments that a bank credit may repeat,
// oldest first. Erased neighbors are left out, as they are for the matching.
func (s *Store) ListRecordedPayments(ctx context.Context) ([]RecordedPayment, error) {
	return queryRecordedPayments(ctx, s.db, recordedPayments+` ORDER BY p.paid_on, p.id`)
}

func queryRecordedPayments(ctx context.Context, q statementQueryer, query string, args ...any) ([]RecordedPayment, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecordedPayment
	for rows.Next() {
		var p RecordedPayment
		if err := rows.Scan(&p.ID, &p.YearID, &p.NeighborID, &p.Year, &p.NeighborName, &p.Amount, &p.PaidOn); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// InvoicesOpen returns what each invoice of an account still lacks. The invoices
// of an account that cannot be allocated are missing, so that the caller asks
// instead of booking.
func (s *Store) InvoicesOpen(ctx context.Context, yearID, neighborID int64) (map[int64]decimal.Decimal, error) {
	account, err := s.AccountInvoiceAllocations(ctx, yearID, neighborID)
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, errInvalidAllocationInput) {
		return nil, err
	}
	open := make(map[int64]decimal.Decimal, len(account.Invoices))
	for _, invoice := range account.Invoices {
		open[invoice.InvoiceID] = invoice.Remaining
	}
	return open, nil
}

// SettledInvoices returns the issued invoices that lack nothing more. It is empty
// when some account cannot be allocated.
func (s *Store) SettledInvoices(ctx context.Context) (map[int64]bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	accounts, err := invoiceAllocationsTx(ctx, tx, 0, 0)
	if err != nil && !errors.Is(err, errInvalidAllocationInput) {
		return nil, err
	}
	settled := make(map[int64]bool)
	for _, account := range accounts {
		for _, invoice := range account.Invoices {
			if invoice.Remaining.IsZero() {
				settled[invoice.InvoiceID] = true
			}
		}
	}
	return settled, nil
}

var (
	// ErrPaymentRecordedSince refuses a credit that may be a recorded payment that
	// the preview did not know: a new one, or one that was changed, restored or
	// unlinked meanwhile. Also one next to a link that the preview took for made.
	ErrPaymentRecordedSince = errors.New("a payment was recorded since the preview")
	// ErrRecordedPaymentChanged refuses to link a credit to a payment that was
	// changed, deleted or linked since the preview.
	ErrRecordedPaymentChanged = errors.New("the recorded payment changed")
	// ErrImportNotLinked makes taking a link back twice a harmless refusal.
	ErrImportNotLinked = errors.New("import row is not linked to a recorded payment")
	// ErrImportRunning refuses an import while another one is at work.
	ErrImportRunning = errors.New("another payment import is at work")
)

const paymentImportLockKey = int64(472019261225)

// PaymentImport is the import at work. It books on the connection that has the
// lock: if that breaks off, nothing more is booked next to another import.
type PaymentImport struct {
	conn *sql.Conn
	// The credits that the operator found recorded payments for, and those payments.
	links struct {
		hashes   []string
		payments []int64
	}
}

// StartPaymentImport keeps every other import from booking or linking anything
// until End. The credits of a statement are assigned by what is booked and linked,
// so no other import may change that before the last of them is booked.
func (s *Store) StartPaymentImport(ctx context.Context) (*PaymentImport, error) {
	conn, err := db.TryLock(ctx, s.db, paymentImportLockKey)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, ErrImportRunning
	}
	return &PaymentImport{conn: conn}, nil
}

// End lets the next import start.
func (p *PaymentImport) End() { _ = db.Unlock(p.conn, paymentImportLockKey) }

// linksMade tells whether each of these credits is linked to its payment.
func (p *PaymentImport) linksMade(ctx context.Context, tx *sql.Tx) (made bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM unnest($1::text[], $2::bigint[]) l(hash, payment_id)
		 WHERE NOT EXISTS (SELECT 1 FROM payment_imports i WHERE i.hash=l.hash AND i.payment_id=l.payment_id))`,
		p.links.hashes, p.links.payments).Scan(&made)
	return made, err
}

// How the import found the account of a credit, as the journal names it. Text or
// account of the payer prove that the credit is that neighbor's, a choice of the
// operator ("manuell") does not.
const (
	MatchReference = "Referenz"
	MatchIBAN      = "IBAN"
	// matchMethodLink marks a credit that was linked to a recorded payment. The
	// import did not write that payment.
	matchMethodLink = "Verknüpfung"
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
// operator had recorded before, if that still is as it was chosen. It books
// nothing: the payment joins the import journal, so neither the credit nor the
// payment is offered again until UnlinkImportedPayment. Returns false when another
// import already has the credit, like ImportPayment.
func (p *PaymentImport) LinkImportedPayment(ctx context.Context, rowID int64, hash string, payment RecordedPayment) (bool, error) {
	if slices.Contains(p.links.payments, payment.ID) {
		return false, ErrRecordedPaymentChanged // chosen for two credits, the first one has it
	}
	p.links.hashes, p.links.payments = append(p.links.hashes, hash), append(p.links.payments, payment.ID)
	tx, err := p.conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	ok, err := lockAccountBoundary(ctx, tx, payment.YearID, payment.NeighborID, false, false)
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
	var method string
	err = tx.QueryRowContext(ctx, `SELECT p.method FROM payments p
		WHERE p.id=$1 AND p.amount=$2 AND p.paid_on=$3 AND `+recordedOnly+` FOR UPDATE OF p`,
		payment.ID, amount, payment.PaidOn).Scan(&method)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrRecordedPaymentChanged
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payment_imports SET payment_id=$2 WHERE hash=$1`, hash, payment.ID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE payment_import_rows
		   SET status='booked', payment_id=$2, billing_year_id=$3, neighbor_id=$4, invoice_id=NULL,
		       match_method=$6, reason='Mit erfasster Zahlung vom ' || to_char($5::date,'DD.MM.YYYY') || ' verknüpft, nicht erneut verbucht'
		 WHERE id=$1`, rowID, payment.ID, payment.YearID, payment.NeighborID, payment.PaidOn, matchMethodLink); err != nil {
		return false, err
	}
	if err := addAuditTx(ctx, tx, "payment_import_link", "payment", strconv.FormatInt(payment.ID, 10),
		paymentAuditState(amount, payment.PaidOn, method)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// UnlinkImportedPayment takes a link back: the credit can be imported again, and
// the recorded payment changed or linked again. The row leaves the account, whose
// neighbor may be the wrong one and must not get to see the payer. It keeps the
// neighbor so that an erasure finds it.
func (s *Store) UnlinkImportedPayment(ctx context.Context, rowID int64) (batchID int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var yearID, neighborID int64
	if err := tx.QueryRowContext(ctx, `
		SELECT r.batch_id, COALESCE(p.billing_year_id,0), COALESCE(p.neighbor_id,0)
		  FROM payment_import_rows r LEFT JOIN payments p ON p.id=r.payment_id
		 WHERE r.id=$1`, rowID).Scan(&batchID, &yearID, &neighborID); errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	} else if err != nil {
		return 0, err
	}
	if yearID == 0 {
		return batchID, ErrImportNotLinked
	}
	// Also after an erasure, like a counter-entry.
	ok, err := lockAccountBoundary(ctx, tx, yearID, neighborID, false, true)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM payment_import_batches WHERE id=$1 FOR UPDATE`, batchID); err != nil {
		return 0, err
	}
	var hash, method string
	var paymentID int64
	var amount decimal.Decimal
	var paidOn time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT r.transaction_hash, p.id, p.amount, p.paid_on, p.method
		  FROM payment_import_rows r JOIN payments p ON p.id=r.payment_id
		 WHERE r.id=$1 AND r.status='booked' AND r.match_method=$2 FOR UPDATE OF r, p`, rowID, matchMethodLink).
		Scan(&hash, &paymentID, &amount, &paidOn, &method)
	if errors.Is(err, sql.ErrNoRows) {
		return batchID, ErrImportNotLinked
	}
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM payment_imports WHERE hash=$1 AND row_id=$2`, hash, rowID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE payment_import_rows
		   SET status='unmatched', payment_id=NULL, billing_year_id=NULL, match_method='',
		       reason='Verknüpfung mit der Zahlung vom ' || to_char($2::date,'DD.MM.YYYY') || ' gelöst'
		 WHERE id=$1`, rowID, paidOn); err != nil {
		return 0, err
	}
	if err := addAuditTx(ctx, tx, "payment_import_unlink", "payment", strconv.FormatInt(paymentID, 10),
		paymentAuditState(amount, paidOn, method)); err != nil {
		return 0, err
	}
	if err := refreshPaymentImportBatchCountersTx(ctx, tx, batchID); err != nil {
		return 0, err
	}
	return batchID, tx.Commit()
}

// ImportPayment books a bank credit and records its de-dup hash, payment and
// batch-row outcome atomically. Returns false when another import already
// has the hash; that row is retained as a duplicate in its own batch.
// known has the marks of the recorded payments that the preview was based on. Any
// other one refuses the credit, if it is that neighbor's or has the amount of the
// credit: somebody else may have paid.
// The links of the import come first. Unless all of them are made, every credit is
// refused, because the preview assigned it as if they were.
func (p *PaymentImport) ImportPayment(ctx context.Context, rowID int64, hash string, yearID, neighborID, invoiceID int64, amount decimal.Decimal, paidOn time.Time, note string, known map[string]bool) (bool, error) {
	if !amount.IsPositive() || !wholeAllocationCents(amount) {
		return false, ErrPaymentAmount
	}
	if paidOn.IsZero() {
		return false, ErrPaymentDate
	}
	if invoiceID < 0 {
		return false, ErrNotFound
	}
	tx, err := p.conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// Whoever is recording a payment now, for whatever year, comes before the check
	// of known or after the booking.
	if err := lockEveryYear(ctx, tx); err != nil {
		return false, err
	}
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
	linksMade, err := p.linksMade(ctx, tx)
	if err != nil {
		return false, err
	}
	recorded, err := queryRecordedPayments(ctx, tx, recordedPayments+` AND (p.neighbor_id=$1 OR p.amount=$2)`, neighborID, amount)
	if err != nil {
		return false, err
	}
	if !linksMade || slices.ContainsFunc(recorded, func(r RecordedPayment) bool { return !known[r.Mark()] }) {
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
