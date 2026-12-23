package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
)

// GetCompany returns the single-row company (Absender) settings.
func (s *Store) GetCompany(ctx context.Context) (models.Company, error) {
	return readCompany(ctx, s.db, "")
}

// readCompany reads the settings with an optional row lock, such as " FOR SHARE".
func readCompany(ctx context.Context, q rowQueryer, lock string) (models.Company, error) {
	var c models.Company
	query := `SELECT name, address, tax_id, tax_note, tax_mode, vat_rate, iban, payment_term_days,
		        dunning_fee_1, dunning_fee_2, dunning_grace_days, skonto_pct, skonto_days,
		        invoice_prefix, invoice_start, small_business_limit,
		        travel_flat, travel_per_km, mail_signature, mail_cc,
		        einvoice_street, einvoice_zip, einvoice_town, einvoice_country_code
		   FROM company WHERE id=1` + lock
	err := q.QueryRowContext(ctx, query).
		Scan(&c.Name, &c.Address, &c.TaxID, &c.TaxNote, &c.TaxMode, &c.VATRate, &c.IBAN, &c.PaymentTermDays,
			&c.DunningFee1, &c.DunningFee2, &c.DunningGraceDays, &c.SkontoPct, &c.SkontoDays,
			&c.InvoicePrefix, &c.InvoiceStart, &c.SmallBusinessLimit,
			&c.TravelFlat, &c.TravelPerKm, &c.MailSignature, &c.MailCC,
			&c.EInvoiceStreet, &c.EInvoiceZIP, &c.EInvoiceTown, &c.EInvoiceCountryCode)
	return c, err
}

// UpdateCompany saves the company (Absender) settings.
func (s *Store) UpdateCompany(ctx context.Context, c models.Company) error {
	_, _, err := s.ChangeCompany(ctx, c)
	return err
}

// ChangeCompany saves the settings and returns them as stored before and after.
// The row stays locked in between, so another save cannot mix into the difference.
func (s *Store) ChangeCompany(ctx context.Context, c models.Company) (before, after models.Company, err error) {
	if c.DunningFee1.IsNegative() || c.DunningFee2.IsNegative() {
		return before, after, ErrNegativeDunningFee
	}
	// Zero means omitted by a legacy caller; preserve the stored start in the
	// UPDATE itself so a concurrent settings save cannot be overwritten by a
	// stale read. Explicit negative values retain the minimum-value fallback.
	if c.InvoiceStart < 0 {
		c.InvoiceStart = 1
	}
	if c.EInvoiceCountryCode == "" {
		c.EInvoiceCountryCode = "AT"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer func() { _ = tx.Rollback() }()
	if before, err = readCompany(ctx, tx, " FOR UPDATE"); err != nil {
		return before, after, err
	}
	if _, err = tx.ExecContext(ctx,
		`UPDATE company SET name=$1, address=$2, tax_id=$3, tax_note=$4, tax_mode=$5, vat_rate=$6, iban=$7,
		        payment_term_days=$8, dunning_fee_1=$9, dunning_fee_2=$10, dunning_grace_days=$11,
		        skonto_pct=$12, skonto_days=$13, invoice_prefix=$14,
		        invoice_start=CASE WHEN $15=0 THEN invoice_start ELSE $15 END,
		        small_business_limit=$16, travel_flat=$17, travel_per_km=$18,
		        mail_signature=$19, mail_cc=$20, einvoice_street=$21, einvoice_zip=$22,
		        einvoice_town=$23, einvoice_country_code=$24 WHERE id=1`,
		c.Name, c.Address, c.TaxID, c.TaxNote, c.TaxMode, c.VATRate, c.IBAN, c.PaymentTermDays,
		c.DunningFee1, c.DunningFee2, c.DunningGraceDays, c.SkontoPct, c.SkontoDays,
		c.InvoicePrefix, c.InvoiceStart, c.SmallBusinessLimit, c.TravelFlat, c.TravelPerKm,
		c.MailSignature, c.MailCC, c.EInvoiceStreet, c.EInvoiceZIP, c.EInvoiceTown, c.EInvoiceCountryCode); err != nil {
		return before, after, err
	}
	if after, err = readCompany(ctx, tx, ""); err != nil {
		return before, after, err
	}
	return before, after, tx.Commit()
}

// invoiceCols is the shared column list for scanning a full invoice (identity +
// frozen Festschreibung snapshot).
const invoiceCols = `id, billing_year_id, neighbor_id, number, issued_on, created_at,
	kind, status, references_invoice_id, payment_reference,
	net, vat_rate, vat_amount, gross, show_vat, tax_mode, tax_note,
	service_from, service_to, issuer, recipient, lines, content_hash,
	skonto_pct, skonto_until, payment_term_days`

// scanInvoice reads a full invoice row. The snapshot columns are NULL for legacy
// rows issued before Festschreibung, in which case Content stays nil.
func scanInvoice(sc scanner) (models.Invoice, error) {
	var iv models.Invoice
	var refID sql.NullInt64
	var net, vatRate, vatAmt, gross decimal.NullDecimal
	var showVAT bool
	var taxMode, taxNote, hash string
	var sFrom, sTo sql.NullTime
	var issuer, recipient, lines []byte
	var skontoPct decimal.NullDecimal
	var skontoUntil sql.NullTime
	var paymentTerm sql.NullInt64
	if err := sc.Scan(
		&iv.ID, &iv.BillingYearID, &iv.NeighborID, &iv.Number, &iv.IssuedOn, &iv.Created,
		&iv.Kind, &iv.Status, &refID, &iv.PaymentReference,
		&net, &vatRate, &vatAmt, &gross, &showVAT, &taxMode, &taxNote,
		&sFrom, &sTo, &issuer, &recipient, &lines, &hash,
		&skontoPct, &skontoUntil, &paymentTerm,
	); err != nil {
		return iv, err
	}
	if refID.Valid {
		id := refID.Int64
		iv.ReferencesInvoiceID = &id
	}
	if net.Valid { // a Festschreibung snapshot is present
		c := &models.InvoiceContent{
			Net: net.Decimal, VATRate: vatRate.Decimal, VATAmount: vatAmt.Decimal, Gross: gross.Decimal,
			ShowVAT: showVAT, TaxMode: taxMode, TaxNote: taxNote, Hash: hash,
		}
		if sFrom.Valid {
			c.ServiceFrom = sFrom.Time
		}
		if sTo.Valid {
			c.ServiceTo = sTo.Time
		}
		if skontoPct.Valid {
			c.SkontoPct = skontoPct.Decimal
		}
		if skontoUntil.Valid {
			c.SkontoUntil = skontoUntil.Time
		}
		if paymentTerm.Valid {
			c.PaymentTermDays = int(paymentTerm.Int64)
			c.PaymentTermFrozen = true
		}
		if err := json.Unmarshal(issuer, &c.Issuer); err != nil {
			return iv, fmt.Errorf("scan invoice %d: issuer: %w", iv.ID, err)
		}
		if err := json.Unmarshal(recipient, &c.Recipient); err != nil {
			return iv, fmt.Errorf("scan invoice %d: recipient: %w", iv.ID, err)
		}
		if err := json.Unmarshal(lines, &c.Lines); err != nil {
			return iv, fmt.Errorf("scan invoice %d: lines: %w", iv.ID, err)
		}
		iv.Content = c
	}
	return iv, nil
}

// GetInvoice preserves unselected links only when exactly one active invoice exists.
func (s *Store) GetInvoice(ctx context.Context, yearID, neighborID int64) (models.Invoice, error) {
	invoices, err := s.ListActiveInvoices(ctx, yearID, neighborID)
	if err != nil {
		return models.Invoice{}, err
	}
	return uniqueInvoice(invoices)
}

// InvoiceRemaining preserves the legacy signed annual account balance when at
// least one active invoice exists; otherwise it returns zero. The balance includes
// all active invoice gross amounts, pending net entries, credits, ledger postings,
// and payments. Use InvoiceDocumentRemaining for a selected invoice or its QR code,
// and AccountRemaining for an annual balance independent of invoice presence.
func (s *Store) InvoiceRemaining(ctx context.Context, yearID, neighborID int64) (decimal.Decimal, error) {
	var remaining decimal.Decimal
	err := s.db.QueryRowContext(ctx, `
		SELECT CASE WHEN EXISTS(
			SELECT 1 FROM invoices WHERE billing_year_id=$1 AND neighbor_id=$2
			  AND kind='invoice' AND status='issued'
		) THEN account.balance ELSE 0 END
		FROM (`+remainingSQL+`) AS account(balance)`, yearID, neighborID).Scan(&remaining)
	return remaining, err
}

// BuildInvoiceContent computes the invoice substance from the current live data,
// reproducing exactly what the Beleg shows: USt is charged on the Leistungsentgelt
// (non-voided bookings), shown only for pauschal/regel with a positive rate. This
// all-source projection supports legacy reads. New invoice previews and issuance
// use only pending sources through BuildPendingInvoiceContent instead.
func (s *Store) BuildInvoiceContent(ctx context.Context, yearID, neighborID int64) (models.InvoiceContent, error) {
	company, err := s.GetCompany(ctx)
	if err != nil {
		return models.InvoiceContent{}, err
	}
	structured, err := s.GetCompanyEInvoiceParty(ctx)
	if err != nil {
		return models.InvoiceContent{}, err
	}
	company.EInvoiceStreet, company.EInvoiceZIP = structured.Street, structured.ZIP
	company.EInvoiceTown, company.EInvoiceCountryCode = structured.Town, structured.CountryCode
	return s.buildInvoiceContentWith(ctx, company, yearID, neighborID)
}

func (s *Store) buildInvoiceContentWith(ctx context.Context, company models.Company, yearID, neighborID int64) (models.InvoiceContent, error) {
	neighbor, err := s.GetNeighbor(ctx, neighborID)
	if err != nil {
		return models.InvoiceContent{}, err
	}
	structured, err := s.GetNeighborEInvoiceParty(ctx, neighborID)
	if err != nil {
		return models.InvoiceContent{}, err
	}
	neighbor.EInvoiceStreet, neighbor.EInvoiceZIP = structured.Street, structured.ZIP
	neighbor.EInvoiceTown, neighbor.EInvoiceCountryCode = structured.Town, structured.CountryCode
	neighbor.EInvoiceOrderID = structured.OrderID
	entries, err := s.listInvoiceSourcesWithoutClaims(ctx, neighborID, yearID)
	if err != nil {
		return models.InvoiceContent{}, err
	}
	return invoiceContentFromEntries(company, *neighbor, entries), nil
}

func (s *Store) buildInvoiceContentForSourcesTx(
	ctx context.Context,
	tx *sql.Tx,
	yearID, neighborID int64,
	pending bool,
) (models.InvoiceContent, error) {
	company, err := readCompany(ctx, tx, " FOR SHARE")
	if err != nil {
		return models.InvoiceContent{}, err
	}
	return invoiceContentForSources(ctx, tx, company, yearID, neighborID, pending)
}

func invoiceContentForSources(ctx context.Context, tx *sql.Tx, company models.Company,
	yearID, neighborID int64, pending bool,
) (models.InvoiceContent, error) {
	var neighbor models.Neighbor
	if err := tx.QueryRowContext(ctx, `
		SELECT id, name, note, address, tax_id, email, iban, payment_term_days,
		       einvoice_street, einvoice_zip, einvoice_town, einvoice_country_code, einvoice_order_id,
		       archived, anonymized, created_at
		  FROM neighbors WHERE id=$1`, neighborID).Scan(
		&neighbor.ID,
		&neighbor.Name,
		&neighbor.Note,
		&neighbor.Address,
		&neighbor.TaxID,
		&neighbor.Email,
		&neighbor.IBAN,
		&neighbor.PaymentTermDays,
		&neighbor.EInvoiceStreet,
		&neighbor.EInvoiceZIP,
		&neighbor.EInvoiceTown,
		&neighbor.EInvoiceCountryCode,
		&neighbor.EInvoiceOrderID,
		&neighbor.Archived,
		&neighbor.Anonymized,
		&neighbor.Created,
	); err != nil {
		return models.InvoiceContent{}, err
	}
	query := entrySelect + ` WHERE neighbor_id=$1 AND billing_year_id=$2`
	if pending {
		query += ` AND NOT voided AND NOT EXISTS (
			SELECT 1 FROM invoice_entries ie WHERE ie.entry_id=entries.id AND ie.active)`
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY entry_date, id`, neighborID, yearID)
	if err != nil {
		return models.InvoiceContent{}, err
	}
	entries, err := collectEntries(rows)
	closeErr := rows.Close()
	if err != nil {
		return models.InvoiceContent{}, err
	}
	if closeErr != nil {
		return models.InvoiceContent{}, closeErr
	}
	content := invoiceContentFromEntries(company, neighbor, entries)
	if pending {
		if len(entries) == 0 {
			return models.InvoiceContent{}, ErrNoPendingEntries
		}
		content.Hash = invoiceSourceHash(content.Hash, entries)
	}
	return content, nil
}

func invoiceContentFromEntries(
	company models.Company,
	neighbor models.Neighbor,
	entries []models.Entry,
) models.InvoiceContent {
	net := decimal.Zero
	for _, e := range entries {
		if !e.Voided {
			net = net.Add(e.Cost)
		}
	}
	showVAT := (company.TaxMode == "pauschal" || company.TaxMode == "regel") && company.VATRate.IsPositive()
	var vat decimal.Decimal
	if showVAT {
		rate := company.VATRate.Div(decimal.NewFromInt(100))
		vat = net.Mul(rate).Round(2)
	}
	c := models.InvoiceContent{
		Net: net, VATRate: company.VATRate, VATAmount: vat, Gross: net.Add(vat),
		ShowVAT: showVAT, TaxMode: company.TaxMode, TaxNote: company.TaxNote,
		Issuer:            companyInvoiceParty(company),
		Recipient:         neighborInvoiceParty(neighbor),
		PaymentTermDays:   company.EffectiveTermDays(),
		PaymentTermFrozen: true,
	}
	if neighbor.PaymentTermDays != nil {
		c.PaymentTermDays = *neighbor.PaymentTermDays
	}
	for _, e := range entries {
		if e.Voided {
			continue
		}
		label := e.TaskLabel
		if label == "" {
			label = e.Note
		}
		if label == "" {
			label = "Sonstige"
		}
		if note := models.PriceTermNote(e.PriceTermLabel, e.PriceTermPct); note != "" {
			label += " (" + note + ")"
		}
		qty, up := e.Hours, e.HourlyRate
		if e.Unit != "" && e.Unit != "h" {
			qty, up = e.Quantity, e.UnitPrice
		}
		c.Lines = append(c.Lines, models.InvoiceLine{
			Date: e.Date, Label: label, Unit: e.Unit, Quantity: qty, UnitPrice: up, Cost: e.Cost,
		})
		if c.ServiceFrom.IsZero() || e.Date.Before(c.ServiceFrom) {
			c.ServiceFrom = e.Date
		}
		if e.Date.After(c.ServiceTo) {
			c.ServiceTo = e.Date
		}
	}
	c.Hash = invoiceContentHash(c)
	return c
}

func companyInvoiceParty(company models.Company) models.InvoiceParty {
	return models.InvoiceParty{
		Name: company.Name, Address: company.Address, TaxID: company.TaxID, IBAN: company.IBAN,
		Street: company.EInvoiceStreet, ZIP: company.EInvoiceZIP, Town: company.EInvoiceTown,
		CountryCode: company.EInvoiceCountryCode,
	}
}

func neighborInvoiceParty(neighbor models.Neighbor) models.InvoiceParty {
	return models.InvoiceParty{
		Name: neighbor.Name, Address: neighbor.Address, TaxID: neighbor.TaxID,
		Street: neighbor.EInvoiceStreet, ZIP: neighbor.EInvoiceZIP, Town: neighbor.EInvoiceTown,
		CountryCode: neighbor.EInvoiceCountryCode, OrderID: neighbor.EInvoiceOrderID,
	}
}

func invoiceContentHash(c models.InvoiceContent) string {
	b, _ := json.Marshal(c) // Hash field is json:"-", so it is excluded from the digest
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func nullDate(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// nullSkonto stores a zero Skonto percentage as NULL — "no clause", matching
// the pre-0051 rows, rather than a stored 0.
func nullSkonto(d decimal.Decimal) any {
	if !d.IsPositive() {
		return nil
	}
	return d
}

// InvoicedNeighborIDs returns the set of neighbor IDs that have an active issued
// invoice for the given year. Their bookings are festgeschrieben, so a
// recalculation must skip them (the frozen invoice must never be re-priced).
func (s *Store) InvoicedNeighborIDs(ctx context.Context, yearID int64) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT neighbor_id FROM invoices
		  WHERE billing_year_id=$1 AND kind='invoice' AND status='issued'`, yearID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		set[id] = true
	}
	return set, rows.Err()
}

// BackfillInvoiceSnapshots freezes a content snapshot for every already-issued
// invoice that predates Festschreibung (net IS NULL). It reproduces each
// invoice's substance from the current live data and writes it into the snapshot
// columns, so the Beleg can render from the frozen record without changing any
// displayed value (the live computation is what the Beleg showed until now).
// Idempotent: rows that already carry a snapshot are skipped. Runs once on boot.
func (s *Store) BackfillInvoiceSnapshots(ctx context.Context) (int, error) {
	assigned, err := invoiceSourcesAvailable(ctx, s.db)
	if err != nil {
		return 0, err
	}
	if assigned {
		// A historical document cannot be reconstructed from a year that may
		// now contain several independently frozen invoices and pending work.
		var incomplete bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invoices
			WHERE kind='invoice' AND status='issued'
			  AND (net IS NULL OR gross IS NULL OR lines IS NULL OR content_hash=''))`).Scan(&incomplete); err != nil {
			return 0, err
		}
		if incomplete {
			return 0, ErrInvoiceIncomplete
		}
		// Canceled legacy rows without snapshots remain untouched.
		return 0, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, billing_year_id, neighbor_id FROM invoices
		  WHERE net IS NULL AND kind='invoice' ORDER BY id`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type target struct{ id, yearID, neighborID int64 }
	var todo []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.id, &t.yearID, &t.neighborID); err != nil {
			return 0, err
		}
		todo = append(todo, t)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	n := 0
	for _, t := range todo {
		content, err := s.BuildInvoiceContent(ctx, t.yearID, t.neighborID)
		if err != nil {
			return n, fmt.Errorf("backfill invoice %d: %w", t.id, err)
		}
		issuerJSON, _ := json.Marshal(content.Issuer)
		recipientJSON, _ := json.Marshal(content.Recipient)
		linesJSON, _ := json.Marshal(content.Lines)
		if _, err := s.db.ExecContext(ctx, `
			UPDATE invoices SET
			  net=$2, vat_rate=$3, vat_amount=$4, gross=$5, show_vat=$6, tax_mode=$7, tax_note=$8,
			  service_from=$9, service_to=$10, issuer=$11, recipient=$12, lines=$13, content_hash=$14
			WHERE id=$1 AND net IS NULL`,
			t.id,
			content.Net, content.VATRate, content.VATAmount, content.Gross, content.ShowVAT, content.TaxMode, content.TaxNote,
			nullDate(content.ServiceFrom), nullDate(content.ServiceTo), issuerJSON, recipientJSON, linesJSON, content.Hash,
		); err != nil {
			return n, fmt.Errorf("backfill invoice %d: %w", t.id, err)
		}
		n++
	}
	return n, nil
}

// ErrInvoiceContentChanged reports that the invoice content rebuilt under the
// account lock no longer matches the preview the operator confirmed.
var ErrInvoiceContentChanged = errors.New("invoice content changed since preview")

// IssueInvoice freezes pending, unassigned work under a sequential per-year
// number. Existing documents and their source assignments are not rebuilt.
// With no pending work, an unconfirmed retry returns a sole active invoice.
//
// It freezes whatever the content is at commit time. The operator-facing paths
// use IssueInvoiceConfirmed, which binds the number to the previewed content.
func (s *Store) IssueInvoice(ctx context.Context, yearID, neighborID int64, year int, issuedOn time.Time) (models.Invoice, error) {
	return s.issueInvoice(ctx, yearID, neighborID, year, issuedOn, "")
}

// IssueInvoiceConfirmed is IssueInvoice bound to the content the operator saw:
// confirmedHash is the source-bound hash from BuildPendingInvoiceContent.
// The content is rebuilt under the account lock that serializes every booking
// write, and if it differs — a booking added, edited or voided, a price basis
// or master data changed since the preview — nothing is issued and
// ErrInvoiceContentChanged is returned. A number is legally fixed (§ 131) the
// moment it is issued; it must never cover lines nobody looked at. An empty
// hash is refused the same way.
func (s *Store) IssueInvoiceConfirmed(ctx context.Context, yearID, neighborID int64, year int, issuedOn time.Time, confirmedHash string) (models.Invoice, error) {
	if confirmedHash == "" {
		return models.Invoice{}, ErrInvoiceContentChanged
	}
	return s.issueInvoice(ctx, yearID, neighborID, year, issuedOn, confirmedHash)
}

// issueInvoice implements IssueInvoice; a non-empty confirmedHash must match
// the content rebuilt under the lock.
func (s *Store) issueInvoice(ctx context.Context, yearID, neighborID int64, year int, issuedOn time.Time, confirmedHash string) (models.Invoice, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return models.Invoice{}, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if ok, err := lockAccountBoundary(ctx, tx, yearID, neighborID, false, false); err != nil {
		return models.Invoice{}, err
	} else if !ok {
		return models.Invoice{}, ErrNotFound
	}
	// Replay the exact confirmed source set before inspecting later work.
	// Identical subsequent work has different source IDs and therefore a new hash.
	if confirmedHash != "" {
		iv, err := scanInvoice(tx.QueryRowContext(ctx,
			`SELECT `+invoiceCols+` FROM invoices
			 WHERE billing_year_id=$1 AND neighbor_id=$2 AND kind='invoice'
			   AND status='issued' AND issue_request_hash=$3`,
			yearID, neighborID, confirmedHash))
		if err == nil {
			return iv, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return models.Invoice{}, err
		}
	}
	content, err := s.buildInvoiceContentForSourcesTx(ctx, tx, yearID, neighborID, true)
	if errors.Is(err, ErrNoPendingEntries) && confirmedHash == "" {
		// Preserve the legacy unconfirmed retry only for a sole existing invoice.
		iv, lookupErr := activeInvoiceTx(ctx, tx, yearID, neighborID, 0)
		if lookupErr == nil {
			return iv, tx.Commit()
		}
		if !errors.Is(lookupErr, ErrNotFound) {
			return models.Invoice{}, lookupErr
		}
	}
	if err != nil {
		return models.Invoice{}, err
	}
	// A completed year still permits exact no-op replays, never new documents.
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM billing_years WHERE id=$1`, yearID).Scan(&status); err != nil {
		return models.Invoice{}, err
	}
	if status == "completed" {
		return models.Invoice{}, ErrYearCompleted
	}
	requestHash := content.Hash
	// The pending preview binds both frozen substance and ordered source IDs.
	// Skonto terms are added only after this confirmation check.
	if confirmedHash != "" && content.Hash != confirmedHash {
		return models.Invoice{}, ErrInvoiceContentChanged
	}
	if len(content.MissingMandatory()) > 0 {
		return models.Invoice{}, ErrInvoiceIncomplete
	}
	// Rechnungsdatum (Nr. 48): default today; never in the future, and never
	// before the youngest document already in this year's Nummernkreis — § 11
	// numbers must stay chronologically consistent within their sequence. The
	// check runs under the same lock that serializes numbering.
	if issuedOn.IsZero() {
		issuedOn = time.Now()
	}
	const day = "2006-01-02"
	if issuedOn.Format(day) > time.Now().Format(day) {
		return models.Invoice{}, ErrIssueDateInvalid
	}
	var last sql.NullTime
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(issued_on) FROM invoices WHERE billing_year_id=$1`, yearID).Scan(&last); err != nil {
		return models.Invoice{}, err
	}
	if last.Valid && issuedOn.Format(day) < last.Time.Format(day) {
		return models.Invoice{}, ErrIssueDateInvalid
	}
	// Nummernkreis (Nr. 49): optional prefix and start number from the company
	// settings. The prefix is alphanumeric by CHECK constraint — a separator
	// inside it would break the split_part sequence scan below.
	prefix, start := "", 1
	var skontoPct decimal.Decimal
	var skontoDays int
	if err := tx.QueryRowContext(ctx,
		`SELECT invoice_prefix, invoice_start, skonto_pct, skonto_days FROM company WHERE id=1`).
		Scan(&prefix, &start, &skontoPct, &skontoDays); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return models.Invoice{}, err
	}
	// The persisted content hash remains the historical substance-only digest.
	content.Hash = invoiceContentHash(content)
	// Skonto terms freeze WITH the invoice (see InvoiceContent.SkontoPct): the
	// deadline anchors on the issue date, which only exists from here on.
	if skontoPct.IsPositive() && skontoDays > 0 {
		content.SkontoPct = skontoPct
		content.SkontoUntil = issuedOn.AddDate(0, 0, skontoDays)
		content.Hash = invoiceContentHash(content)
	}
	// Next sequence = highest existing invoice suffix + 1 (robust to gaps), but
	// at least the configured start (continuing an external Nummernkreis). Only
	// numeric suffixes of kind='invoice' are counted, so storno/gutschrift
	// suffixes (…-S / …-G) can't skew or crash the ::int cast.
	var seq int
	if err := tx.QueryRowContext(ctx,
		`SELECT GREATEST(COALESCE(MAX(split_part(number,'-',2)::int), 0)+1, $2)
		   FROM invoices
		  WHERE billing_year_id=$1 AND kind='invoice' AND split_part(number,'-',2) ~ '^[0-9]+$'`,
		yearID, start).Scan(&seq); err != nil {
		return models.Invoice{}, err
	}
	// Credits issued BEFORE the invoice (free Gutschriften) count against it the
	// moment it exists — InvoiceRemaining subtracts them all. An invoice below
	// what was already credited would be born with a negative balance, i.e. a
	// payout-able Guthaben no money ever backed. Refuse; the operator stornos the
	// Gutschrift first (see ErrGutschriftTooLarge).
	var credited, existingGross decimal.Decimal
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(-SUM(gross) FILTER (WHERE kind='gutschrift'),0),
		        COALESCE(SUM(gross) FILTER (WHERE kind='invoice'),0)
		   FROM invoices WHERE billing_year_id=$1 AND neighbor_id=$2 AND status='issued'`,
		yearID, neighborID).Scan(&credited, &existingGross); err != nil {
		return models.Invoice{}, err
	}
	if credited.GreaterThan(existingGross.Add(content.Gross)) {
		return models.Invoice{}, ErrGutschriftTooLarge
	}
	number := fmt.Sprintf("%s%d-%03d", prefix, year, seq)
	iv, err := insertInvoiceDoc(ctx, tx, yearID, neighborID, number, "invoice", nil, issuedOn, content)
	if err != nil {
		return models.Invoice{}, err
	}
	if err := claimInvoiceSources(ctx, tx, iv, requestHash); err != nil {
		return models.Invoice{}, err
	}
	if err := addInvoiceAudit(ctx, tx, "invoice_issue", iv); err != nil {
		return models.Invoice{}, err
	}
	return iv, tx.Commit()
}
