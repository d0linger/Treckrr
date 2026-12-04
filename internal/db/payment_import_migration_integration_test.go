//go:build integration

package db

import "testing"

func TestPaymentImportMigrationAfterPortalIntegration(t *testing.T) {
	pool := invoiceSourceRehearsalDatabase(t)
	ctx := t.Context()
	const paymentMigration = "0096_payment_import_recovery.sql"
	rehearsalExec(t, pool, `CREATE TABLE schema_migrations (
		name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`)
	files, err := migrationFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.IsDir() || file.Name() == paymentMigration || file.Name() > "0098_notification_neighbor.sql" {
			continue
		}
		content, err := migrationFS.ReadFile("migrations/" + file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if err := applyMigrationOnce(ctx, pool, file.Name(), string(content)); err != nil {
			t.Fatal(err)
		}
	}
	rehearsalExec(t, pool, `INSERT INTO neighbors(name) VALUES ('Synthetic portal owner');
		INSERT INTO price_bases(year,name) VALUES (2026,'Synthetic rates');
		INSERT INTO billing_years(year,base_id,label) SELECT 2026,id,'Synthetic year' FROM price_bases WHERE year=2026;
		INSERT INTO payments(billing_year_id,neighbor_id,amount,paid_on,idempotency_key)
		SELECT y.id,n.id,12.34,DATE '2026-12-01','historical-payment'
		  FROM billing_years y, neighbors n WHERE y.year=2026 AND n.name='Synthetic portal owner';
		INSERT INTO neighbor_portal_requests (neighbor_id, kind, note)
		SELECT id, 'contact', 'existing request' FROM neighbors WHERE name='Synthetic portal owner';
		INSERT INTO payment_import_batches (source_sha256) VALUES (repeat('f',64))`)
	for range 2 {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	var ok bool
	if err := pool.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM payments WHERE idempotency_key='historical-payment' AND amount=12.34 AND request_skonto_pct IS NULL) AND
		EXISTS (SELECT 1 FROM schema_migrations WHERE name=$1) AND
		EXISTS (SELECT 1 FROM payment_import_batches WHERE source_sha256=repeat('f',64) AND last_progress_at IS NULL) AND
		EXISTS (SELECT 1 FROM neighbor_portal_requests WHERE kind='contact' AND note='existing request')`,
		paymentMigration).Scan(&ok); err != nil || !ok {
		t.Fatalf("out-of-order payment migration: ok=%v err=%v", ok, err)
	}
}
