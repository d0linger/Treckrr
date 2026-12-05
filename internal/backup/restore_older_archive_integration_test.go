//go:build integration

package backup_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/db"
	"github.com/d0linger/treckrr/internal/store"
)

func TestRecoverOlderArchiveIntoEmptyDatabase(t *testing.T) {
	requirePGTools(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" || os.Getenv("TEST_INVOICE_MIGRATION_DATABASES") != "1" {
		t.Skip("requires disposable database creation on the test cluster")
	}
	ctx := t.Context()
	admin, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	sourceURL, source := newRecoveryDatabase(t, admin, dsn)
	destinationURL, destination := newRecoveryDatabase(t, admin, dsn)

	// Use the historical migrations, so the archive genuinely predates the
	// portal foreign keys while its older business data remains valid.
	migrations := os.DirFS("../db/migrations")
	files, err := fs.Glob(migrations, "*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("find migrations: count=%d, error=%v", len(files), err)
	}
	if _, err := source.ExecContext(ctx, `CREATE TABLE schema_migrations (
		name TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file >= "0097_" {
			break
		}
		content, err := fs.ReadFile(migrations, file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := source.ExecContext(ctx, string(content)); err != nil {
			t.Fatalf("apply historical migration %s: %v", file, err)
		}
		if _, err := source.ExecContext(ctx, `INSERT INTO schema_migrations(name) VALUES ($1)`, file); err != nil {
			t.Fatal(err)
		}
	}
	var neighborID int64
	if err := source.QueryRowContext(ctx, `INSERT INTO neighbors(name) VALUES ('archived farm') RETURNING id`).Scan(&neighborID); err != nil {
		t.Fatal(err)
	}
	const key = "test-only-older-archive-key"
	dir := t.TempDir()
	svc := backup.New(backup.Options{EncKey: key, Dir: dir, DatabaseURL: sourceURL}, source)
	encrypted, _, err := svc.CreateEncrypted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "historical.dump.enc")
	if err := os.WriteFile(path, encrypted, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExecContext(ctx, `UPDATE neighbors SET name='current farm' WHERE id=$1`, neighborID); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExecContext(ctx, `INSERT INTO neighbor_portal_shares (token_hash,neighbor_id,expires_at)
		VALUES ('test-only-newer-link',$1,now()+interval '1 hour')`, neighborID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Restore(ctx, path, sourceURL); err == nil || !strings.Contains(err.Error(), "--into-empty") {
		t.Fatalf("in-place restore should report its recovery alternative: %v", err)
	}
	if err := svc.RestoreIntoEmpty(ctx, path, sourceURL); err == nil {
		t.Fatal("empty-destination mode accepted the populated database")
	}
	fresh := backup.New(backup.Options{EncKey: key, Dir: dir, DatabaseURL: destinationURL}, destination)
	if err := fresh.Restore(ctx, path, sourceURL); err == nil || !strings.Contains(err.Error(), "--into-empty") {
		t.Fatalf("preflight failed to inspect the selected populated destination: %v", err)
	}
	if err := fresh.RestoreIntoEmpty(ctx, path, sourceURL); err == nil {
		t.Fatal("empty-destination mode checked the service pool instead of the selected destination")
	}
	alternateURL, _ := newRecoveryDatabase(t, admin, dsn)
	if err := svc.Restore(ctx, path, alternateURL); err != nil {
		t.Fatalf("unrelated service database blocked a compatible restore destination: %v", err)
	}
	if err := fresh.RestoreIntoEmpty(ctx, path, destinationURL); err != nil {
		t.Fatal(err)
	}
	if err := store.New(destination, key).ReconcileAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	var name string
	var forwardSchema bool
	if err := destination.QueryRowContext(ctx, `SELECT name,to_regclass('public.neighbor_portal_shares') IS NOT NULL
		FROM neighbors WHERE id=$1`, neighborID).Scan(&name, &forwardSchema); err != nil || name != "archived farm" || !forwardSchema {
		t.Fatalf("recovered account=%q migrated=%t err=%v", name, forwardSchema, err)
	}
	var targetShares int
	if err := source.QueryRowContext(ctx, `SELECT n.name,count(*) FROM neighbors n JOIN neighbor_portal_shares s
		ON s.neighbor_id=n.id WHERE n.id=$1 GROUP BY n.name`, neighborID).Scan(&name, &targetShares); err != nil || name != "current farm" || targetShares != 1 {
		t.Fatalf("original destination account=%q shares=%d err=%v", name, targetShares, err)
	}
}

func newRecoveryDatabase(t *testing.T, admin *sql.DB, dsn string) (string, *sql.DB) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := "treckrr_recovery_test_" + hex.EncodeToString(nonce[:])
	u.Path = "/" + name
	q := u.Query()
	q.Del("dbname")
	q.Del("database")
	u.RawQuery = q.Encode()
	if _, err := admin.ExecContext(t.Context(), `CREATE DATABASE "`+name+`"`); err != nil { // #nosec G701 -- locally generated hexadecimal suffix
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE "`+name+`" WITH (FORCE)`); err != nil { // #nosec G701 -- same generated name as CREATE
			t.Errorf("remove recovery fixture: %v", err)
		}
	})
	pool, err := db.Connect(t.Context(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return u.String(), pool
}
