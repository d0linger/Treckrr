//go:build integration

package store_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestErasureReachesEveryTextIntegration writes a mark into every text that is
// stored about a neighbor and searches the whole database for it after the
// erasure. A new table needs a row here. A new column that keeps the mark has
// to be erased or, with its reason, named here.
func TestErasureReachesEveryTextIntegration(t *testing.T) {
	const mark = "Huber"
	kept := []string{
		// The names of the price basis, see TestErasureClearsOwnTextsOfBookingsIntegration.
		"entries.fuel_adjustment_label", "entries.load_label", "entries.tractor_label",
		"entry_machine_snapshots.machine_label", "neighbor_ledger.booking.fuel_adjustment_label",
		// An issued document stays as it was sent.
		"dunning_notices.invoice_number", "invoices.issuer", "invoices.lines", "invoices.number",
		"invoices.payment_reference", "invoices.recipient", "invoices.tax_note",
		// Words that the application chooses.
		"beleg_sends.channel", "dunning_notices.channel", "invoices.kind", "invoices.status", "invoices.tax_mode",
		"neighbor_ledger.booking.kind", "neighbor_ledger.booking.mode",
		"payment_import_rows.match_method", "payment_import_rows.reason", "payments.method",
		// Keys that it generates.
		"entries.idempotency_key", "invoices.content_hash", "invoices.issue_request_hash", "neighbor_ledger.idempotency_key",
		"neighbor_ledger.transfer_id", "payment_import_rows.transaction_hash", "payment_imports.hash",
		"payment_plans.idempotency_key", "payments.idempotency_key",
	}
	st, pool, _, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	user, err := st.CreateUser(ctx, "eraser", "eraser-password-long-1", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO neighbor_fields (neighbor_id, name) SELECT id, 'x' FROM neighbors`,
		`INSERT INTO neighbor_equipment (neighbor_id, name, billing_unit, capacity, capacity_unit) SELECT id, 'x', 'h', 1, 'l' FROM neighbors`,
		`INSERT INTO neighbor_price_terms (neighbor_id, label, discount_pct, valid_from) SELECT id, 'x', 5, '2026-01-01' FROM neighbors`,
		`INSERT INTO entries (neighbor_id, billing_year_id, entry_date, tractor_label, load_label, hours, hourly_rate, cost)
			SELECT n.id, y.id, '2026-05-01', '', '', 1, 10, 10 FROM neighbors n, billing_years y`,
		`INSERT INTO entry_photos (entry_id, image) SELECT id, '' FROM entries`,
		`INSERT INTO entry_signatures (entry_id, signer_name, signed_at, image, confirmed_text) SELECT id, 'x', now(), 'x', 'x' FROM entries`,
		`INSERT INTO entry_machine_snapshots (entry_id, machine_label, hourly_rate, self_cost_per_h) SELECT id, '', 0, 0 FROM entries`,
		`INSERT INTO neighbor_ledger (neighbor_id, billing_year_id, amount) SELECT n.id, y.id, 5 FROM neighbors n, billing_years y`,
		`INSERT INTO ledger_photos (ledger_id, image) SELECT id, '' FROM neighbor_ledger`,
		`INSERT INTO invoices (neighbor_id, billing_year_id, number) SELECT n.id, y.id, 'x' FROM neighbors n, billing_years y`,
		`INSERT INTO payments (neighbor_id, billing_year_id, amount) SELECT n.id, y.id, 5 FROM neighbors n, billing_years y`,
		`INSERT INTO payment_plans (neighbor_id, billing_year_id, due_on, amount) SELECT n.id, y.id, '2026-06-01', 5 FROM neighbors n, billing_years y`,
		`INSERT INTO payment_import_batches (source_sha256) VALUES (repeat('a', 64))`,
		`INSERT INTO payment_import_rows (batch_id, row_no, transaction_hash, amount, status, neighbor_id, billing_year_id, payment_id)
			SELECT b.id, 1, 'x', 5, 'booked', p.neighbor_id, p.billing_year_id, p.id FROM payment_import_batches b, payments p`,
		`INSERT INTO payment_imports (hash, batch_id, row_id, payment_id) SELECT 'x', batch_id, id, payment_id FROM payment_import_rows`,
		`INSERT INTO dunning_notices (neighbor_id, billing_year_id, invoice_number, stage) SELECT n.id, y.id, 'x', 1 FROM neighbors n, billing_years y`,
		`INSERT INTO beleg_sends (neighbor_id, billing_year_id) SELECT n.id, y.id FROM neighbors n, billing_years y`,
		`INSERT INTO beleg_shares (neighbor_id, billing_year_id, token_hash, expires_at) SELECT n.id, y.id, 'x', now()+interval '1 day' FROM neighbors n, billing_years y`,
		`INSERT INTO beleg_share_events (neighbor_id, billing_year_id, event) SELECT n.id, y.id, 'access' FROM neighbors n, billing_years y`,
		`INSERT INTO beleg_feedback (neighbor_id, billing_year_id, invoice_id, content_hash, status)
			SELECT neighbor_id, billing_year_id, id, repeat('a', 64), 'confirmed' FROM invoices`,
		`INSERT INTO statement_shares (neighbor_id, billing_year_id, token_hash, expires_at) SELECT n.id, y.id, 'x', now()+interval '1 day' FROM neighbors n, billing_years y`,
		`INSERT INTO statement_feedback (neighbor_id, billing_year_id, status) SELECT n.id, y.id, 'confirmed' FROM neighbors n, billing_years y`,
		`INSERT INTO neighbor_portal_shares (neighbor_id, token_hash, expires_at) SELECT id, 'x', now()+interval '1 day' FROM neighbors`,
		`INSERT INTO neighbor_portal_events (neighbor_id, event) SELECT id, 'access' FROM neighbors`,
		`INSERT INTO neighbor_portal_requests (neighbor_id, kind, new_address) SELECT id, 'contact', 'x' FROM neighbors`,
		`INSERT INTO mail_outbox (neighbor_id, kind, recipient, subject, body) SELECT id, 'beleg', 'x', 'x', 'x' FROM neighbors`,
		`INSERT INTO mail_outbox_attempts (outbox_id, attempt_no) SELECT id, 1 FROM mail_outbox`,
		`INSERT INTO notifications (neighbor_id, user_id, dedupe_key, kind, tone, title, href)
			SELECT n.id, u.id, 'x', 'request', 'info', 'x', '/' FROM neighbors n, users u`,
		`INSERT INTO recurring_entries (neighbor_id, template, interval_kind, next_run) SELECT id, '{}', 'monthly', '2026-07-01' FROM neighbors`,
		`INSERT INTO recurring_exceptions (recurring_id, skipped_on) SELECT id, '2026-06-01' FROM recurring_entries`,
	} {
		if _, err := pool.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, kind := range []string{store.ImportUploadPayment, store.ImportUploadBooking} {
		if _, err := st.SaveImportUpload(ctx, kind, user, 0, []byte("Auftraggeber;"+mark), nil); err != nil {
			t.Fatal(err)
		}
	}

	for _, column := range textColumns(t, pool, true) {
		value := "'" + mark + "'"
		switch {
		case column.name == "neighbor_ledger.booking":
			raw, err := json.Marshal(markedStrings(reflect.TypeFor[models.LedgerBooking](), mark).Interface())
			if err != nil {
				t.Fatal(err)
			}
			value = "'" + string(raw) + "'"
		case column.kind == "jsonb":
			value = `'"` + mark + `"'`
		}
		result, err := pool.ExecContext(ctx, `UPDATE `+column.table()+` SET `+column.field()+`=`+value) //nolint:gosec // names from the catalog
		var refused *pgconn.PgError
		if errors.As(err, &refused) && refused.Code == "23514" {
			continue // a CHECK allows only fixed values
		}
		if err != nil {
			t.Fatalf("%s: %v", column.name, err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			t.Errorf("%s has %d rows (%v): the test needs one", column.name, n, err)
		}
	}

	if err := st.AnonymizeNeighbor(ctx, neighbor); err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, column := range textColumns(t, pool, false) {
		query := `SELECT ` + column.field() + `::text FROM ` + column.table() + ` WHERE ` + column.field() + `::text LIKE '%` + mark + `%'`
		if column.kind == "bytea" {
			query = `SELECT 'bytes' FROM ` + column.table() + ` WHERE position('` + mark + `'::bytea IN ` + column.field() + `) > 0`
		}
		var found string
		if err := pool.QueryRowContext(ctx, query).Scan(&found); errors.Is(err, sql.ErrNoRows) { //nolint:gosec // names from the catalog
			continue
		} else if err != nil {
			t.Fatalf("%s: %v", column.name, err)
		}
		if column.name != "neighbor_ledger.booking" {
			left = append(left, column.name)
			continue
		}
		var booking map[string]any
		if err := json.Unmarshal([]byte(found), &booking); err != nil {
			t.Fatal(err)
		}
		for key, value := range booking {
			if raw, _ := json.Marshal(value); strings.Contains(string(raw), mark) {
				left = append(left, column.name+"."+key)
			}
		}
	}
	for _, name := range left {
		if !slices.Contains(kept, name) {
			t.Errorf("%s still holds the text after the erasure", name)
		}
	}
	for _, name := range kept {
		if !slices.Contains(left, name) {
			t.Errorf("%s does not hold the text any more: take it off the list", name)
		}
	}
}

// TestErasureClearsOwnTextsOfBookingsIntegration: a vehicle and a unit that the
// operator typed may name the neighbor. Those of the price basis do not, and the
// statistics need them.
func TestErasureClearsOwnTextsOfBookingsIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	var baseID int64
	if err := pool.QueryRowContext(ctx, `SELECT base_id FROM billing_years WHERE id=$1`, year).Scan(&baseID); err != nil {
		t.Fatal(err)
	}
	machineID, err := st.CreateMachine(ctx, baseID, "Pflug", dec("1"), dec("10"), "", 0, dec("0"))
	if err != nil {
		t.Fatal(err)
	}
	type booking struct {
		name            string
		machines, unit  string
		ids             []int64
		wantLabel, want string // want is the unit
	}
	bookings := []booking{
		{"typed vehicle", "Fendt vom Huber", "h", nil, "", "h"},
		{"catalog machine", "Pflug", "h", []int64{machineID}, "Pflug", "h"},
		{"catalog machine without a link", "Pflug", "h", nil, "Pflug", "h"},
		{"typed unit", "", "Fuhre Huber", nil, "", "Einheit"},
	}
	for _, unit := range models.KnownUnits {
		bookings = append(bookings, booking{"known unit " + unit, "", unit, nil, "", unit})
	}
	for _, tc := range bookings {
		id, err := st.CreateEntry(ctx, &models.Entry{NeighborID: neighbor, BillingYearID: year, Date: day(2026, 5, 1), TaskLabel: "x",
			MachineLabels: tc.machines, Unit: tc.unit, Hours: dec("1"), Quantity: dec("1"), HourlyRate: dec("10"), UnitPrice: dec("10"), Cost: dec("10")}, tc.ids)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AnonymizeNeighbor(ctx, neighbor); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.ExecContext(ctx, `UPDATE neighbors SET anonymized=FALSE WHERE id=$1`, neighbor); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetEntry(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.MachineLabels != tc.wantLabel || got.Unit != tc.want || !got.Cost.Equal(dec("10")) {
			t.Errorf("%s: vehicle %q, unit %q, %s €", tc.name, got.MachineLabels, got.Unit, got.Cost)
		}
	}
}

// importedCredit is a row of the import journal, for eraseWithCredits.
type importedCredit struct {
	name, iban string
	neighborID int64 // whose account it is assigned to, 0 for none
	after      string
	erased     bool
}

// What happens to an assigned credit instead of or after booking it.
const (
	waits    = "waits" // for the operator's decision
	refused  = "refused"
	reversed = "reversed"
	unlinked = "unlinked"
)

// TestErasureDeletesViewsOfNeighborIntegration: a view of the bookings of one
// neighbor usually has their name.
func TestErasureDeletesViewsOfNeighborIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	ctx := t.Context()
	for i, name := range []string{"operator", "colleague"} {
		user, err := st.CreateUser(ctx, name, "operator-password-1", models.RoleEditor)
		if err != nil {
			t.Fatal(err)
		}
		for view, query := range map[string]string{
			"Huber":          fmt.Sprintf("neighbor_id=%d&year=%d", neighbor, year),
			"Huber, labor":   fmt.Sprintf("kind=labor&neighbor_id=%d", neighbor),
			"Huber, padded":  fmt.Sprintf("neighbor_id=00%d&year=%d", neighbor, year),
			"Huber, signed":  fmt.Sprintf("neighbor_id=%%2B%d", neighbor),
			"another":        fmt.Sprintf("neighbor_id=%d0&year=%d", neighbor, year),
			"all":            fmt.Sprintf("year=%d", neighbor),
			"task by chance": fmt.Sprintf("task=neighbor_id%%3D%d", neighbor),
		} {
			if err := st.SaveView(ctx, user, "bookings", view, query); err != nil {
				t.Fatalf("user %d: %v", i, err)
			}
		}
	}
	if err := st.AnonymizeNeighbor(ctx, neighbor); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := pool.QueryRowContext(ctx, `SELECT string_agg(DISTINCT name, '|' ORDER BY name) || ' ' || count(*) FROM saved_views`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if want := "all|another|task by chance 6"; left != want {
		t.Errorf("views after the erasure: %s, want %s", left, want)
	}
}

// TestErasureFindsCreditsWithoutAccountIntegration: the import journal also holds
// credits of the neighbor that are on no account or were booked on a wrong one.
func TestErasureFindsCreditsWithoutAccountIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	const own, second, shared, foreign, others = "AT611904300234573201", "DE02", "DE03", "DE04", "DE05"
	other := addAccount(t, st, pool, year, "Other neighbor", "de 05")
	if _, err := pool.ExecContext(t.Context(), `UPDATE neighbors SET iban='at61 1904 3002 3457 3201' WHERE id=$1`, neighbor); err != nil {
		t.Fatal(err)
	}
	eraseWithCredits(t, st, pool, year, neighbor, []importedCredit{
		{"booked", second, neighbor, "", true},
		{"left open, stored account", own, 0, "", true},
		{"left open, account of the booked credit", second, 0, "", true},
		{"unlinked, no account", "", neighbor, unlinked, true},
		{"booked back from another neighbor", own, other, reversed, true},
		{"waits for another neighbor's account", own, other, waits, true},
		{"refused for another neighbor", own, other, refused, true},
		{"paid for another neighbor", own, other, "", false},
		{"left open, no account", "", 0, "", false},
		{"left open, another account", foreign, 0, "", false},
		{"a payer for both, this neighbor", shared, neighbor, "", true},
		{"a payer for both, the other neighbor", shared, other, "", false},
		{"left open, a payer for both", shared, 0, "", false},
		{"paid by the other neighbor", others, neighbor, "", true},
		{"left open, the other neighbor's account", others, 0, "", false},
		{"booked back from the other neighbor's own account", others, other, reversed, false},
	})
}

// TestErasureLeavesSharedAccountIntegration: a couple with two farms and one bank
// account. The erasure of one leaves the credits of the other.
func TestErasureLeavesSharedAccountIntegration(t *testing.T) {
	st, pool, year, neighbor := scratchBookingFixture(t)
	const joint = "AT611904300234573201"
	other := addAccount(t, st, pool, year, "Other neighbor", joint)
	if _, err := pool.ExecContext(t.Context(), `UPDATE neighbors SET iban=$2 WHERE id=$1`, neighbor, joint); err != nil {
		t.Fatal(err)
	}
	eraseWithCredits(t, st, pool, year, neighbor, []importedCredit{
		{"booked", joint, neighbor, "", true},
		{"waits for the neighbor's account", joint, neighbor, waits, true},
		{"booked for the other", joint, other, "", false},
		{"booked back from the other", joint, other, reversed, false},
		{"waits for the other's account", joint, other, waits, false},
		{"left open", joint, 0, "", false},
	})
}

// addAccount creates a neighbor with a bank account and an account in the year.
func addAccount(t *testing.T, st *store.Store, pool *sql.DB, year int64, name, iban string) int64 {
	t.Helper()
	id, err := st.CreateNeighbor(t.Context(), name, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddNeighborToYear(t.Context(), year, id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), `UPDATE neighbors SET iban=$2 WHERE id=$1`, id, iban); err != nil {
		t.Fatal(err)
	}
	return id
}

// eraseWithCredits imports the credits, erases the neighbor and compares what is
// left of text and payer.
func eraseWithCredits(t *testing.T, st *store.Store, pool *sql.DB, year, neighbor int64, rows []importedCredit) {
	t.Helper()
	ctx := t.Context()
	inputs := make([]store.PaymentImportRowInput, len(rows))
	for i, row := range rows {
		inputs[i] = store.PaymentImportRowInput{RowNo: i + 1, TransactionHash: row.name, Amount: dec("10"), Status: store.PaymentImportUnmatched,
			Reference: "text", PayerName: "payer", PayerIBAN: row.iban}
		if row.neighborID != 0 {
			inputs[i].YearID, inputs[i].NeighborID = year, row.neighborID
			if row.after != waits {
				inputs[i].Status = store.PaymentImportPending
			}
		}
	}
	batch, ids, err := st.CreatePaymentImportBatch(ctx, 0, strings.Repeat("a", 64), inputs)
	if err != nil {
		t.Fatal(err)
	}
	run := startImport(t, st)
	for i, row := range rows {
		switch {
		case row.neighborID == 0 || row.after == waits:
		case row.after == refused:
			if err := st.MarkPaymentImportRowSkipped(ctx, ids[i], "Rechnung gesperrt"); err != nil {
				t.Fatal(err)
			}
		case row.after == unlinked:
			if err := st.AddPayment(ctx, year, row.neighborID, dec("10"), day(2026, 6, 1), "", "überweisung"); err != nil {
				t.Fatal(err)
			}
			recorded, err := st.ListRecordedPayments(ctx)
			if err != nil || len(recorded) != 1 {
				t.Fatalf("recorded payments: %+v, %v", recorded, err)
			}
			if ok, err := run.LinkImportedPayment(ctx, ids[i], row.name, recorded[0]); err != nil || !ok {
				t.Fatalf("link: %v, %v", ok, err)
			}
			if _, err := st.UnlinkImportedPayment(ctx, ids[i]); err != nil {
				t.Fatal(err)
			}
			run.End() // this import books nothing more without the link
			run = startImport(t, st)
		default:
			if ok, err := run.ImportPayment(ctx, ids[i], row.name, year, row.neighborID, 0, dec("10"), day(2026, 6, 1), "Bank-Import: text", knownPayments(t, st)); err != nil || !ok {
				t.Fatalf("%s: %v, %v", row.name, ok, err)
			}
			if row.after == reversed {
				if _, _, err := st.ReverseImportedPayment(ctx, ids[i]); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := st.AnonymizeNeighbor(ctx, neighbor); err != nil {
		t.Fatal(err)
	}
	_, journal, err := st.GetPaymentImportBatch(ctx, batch)
	if err != nil || len(journal) != len(rows) {
		t.Fatalf("journal: %d rows, %v", len(journal), err)
	}
	for i, row := range rows {
		texts := journal[i].Reference + journal[i].PayerName + journal[i].PayerIBAN
		var note string
		if err := pool.QueryRowContext(ctx, `SELECT note FROM payments WHERE id=$1`, journal[i].PaymentID).Scan(&note); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		if row.erased && texts+note != "" {
			t.Errorf("%s: the erasure leaves %q in the journal and %q on the payment", row.name, texts, note)
		}
		if !row.erased && (texts == "" || journal[i].PaymentID != 0 && note == "") {
			t.Errorf("%s: the erasure cleared somebody else's credit: %q in the journal, %q on the payment", row.name, texts, note)
		}
	}
}

// textColumn is a column "table.field" that can hold what somebody typed.
type textColumn struct{ name, kind string }

func (c textColumn) table() string { table, _, _ := strings.Cut(c.name, "."); return table }
func (c textColumn) field() string { _, field, _ := strings.Cut(c.name, "."); return field }

// textColumns lists the text columns of all tables, or only of those that refer
// to a neighbor, also through another table.
func textColumns(t *testing.T, pool *sql.DB, onlyPersonal bool) []textColumn {
	t.Helper()
	rows, err := pool.QueryContext(t.Context(), `WITH RECURSIVE personal AS (
			SELECT 'neighbors'::regclass::oid AS id
			UNION SELECT c.conrelid FROM pg_constraint c JOIN personal p ON c.confrelid=p.id WHERE c.contype='f')
		SELECT c.relname||'.'||a.attname, a.atttypid::regtype::text
		FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid
		WHERE c.relkind='r' AND c.relnamespace='public'::regnamespace AND a.attnum>0 AND NOT a.attisdropped
		  AND a.atttypid IN ('text'::regtype, 'varchar'::regtype, 'json'::regtype, 'jsonb'::regtype, 'bytea'::regtype, 'text[]'::regtype)
		  AND (NOT $1::boolean OR c.oid IN (SELECT id FROM personal)) ORDER BY 1`, onlyPersonal)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []textColumn
	for rows.Next() {
		var c textColumn
		if err := rows.Scan(&c.name, &c.kind); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		t.Fatalf("text columns: %d, %v", len(out), err)
	}
	return out
}

// markedStrings returns a struct of the type with the mark in every string, also
// in those of a list.
func markedStrings(typ reflect.Type, mark string) reflect.Value {
	v := reflect.New(typ).Elem()
	for i := range typ.NumField() {
		switch f := v.Field(i); {
		case f.Kind() == reflect.String:
			f.SetString(mark)
		case f.Kind() == reflect.Slice && f.Type().Elem().Kind() == reflect.Struct:
			f.Set(reflect.Append(f, markedStrings(f.Type().Elem(), mark)))
		}
	}
	return v
}
