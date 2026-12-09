//go:build integration

package backup_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/db"
	"github.com/d0linger/treckrr/internal/store"
)

func TestRestoreOmitsSessionsBeforeReconciliation(t *testing.T) {
	requirePGTools(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := "treckrr_restore_test_" + hex.EncodeToString(nonce[:])
	u.Path = "/postgres"
	q := u.Query()
	q.Del("dbname")
	u.RawQuery = q.Encode()
	admin, err := db.Connect(t.Context(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if _, err := admin.ExecContext(t.Context(), `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE "`+name+`" WITH (FORCE)`); err != nil {
			t.Errorf("cleanup scratch database: %v", err)
		}
	})
	u.Path = "/" + name
	pool, err := db.Connect(t.Context(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.Migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	var userID int64
	if err := pool.QueryRowContext(t.Context(), `INSERT INTO users (username,password_hash) VALUES ('restore-test','test-only') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), `INSERT INTO sessions (token,user_id,expires_at) VALUES ('archived-session',$1,now()+interval '1 day')`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), `INSERT INTO webauthn_ceremonies (id,session_data,expires_at) VALUES ('archived-challenge','{}',now()+interval '5 minutes')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), `
		INSERT INTO price_bases(year,name) VALUES (2030,'fixture');
		INSERT INTO billing_years(year,base_id) SELECT 2030,id FROM price_bases;
		INSERT INTO neighbors(name) VALUES ('fixture');
		INSERT INTO billing_year_neighbors(billing_year_id,neighbor_id) SELECT y.id,n.id FROM billing_years y,neighbors n;
		INSERT INTO statement_shares(token_hash,neighbor_id,billing_year_id,expires_at)
			SELECT 'old-statement', neighbor_id,billing_year_id,now()+interval '1 day' FROM billing_year_neighbors;
		INSERT INTO statement_feedback(share_id,neighbor_id,billing_year_id,status)
			SELECT id,neighbor_id,billing_year_id,'confirmed' FROM statement_shares;
		INSERT INTO beleg_shares(token_hash,neighbor_id,billing_year_id,expires_at)
			SELECT 'old-invoice', neighbor_id,billing_year_id,now()+interval '1 day' FROM billing_year_neighbors;
		INSERT INTO neighbor_portal_shares(token_hash,neighbor_id,expires_at)
			SELECT 'old-portal',id,now()+interval '1 day' FROM neighbors WHERE name='fixture';
		INSERT INTO neighbor_portal_requests(share_id,neighbor_id,kind,note)
			SELECT id,neighbor_id,'job','fixture request' FROM neighbor_portal_shares WHERE token_hash='old-portal';
		INSERT INTO calendar_feeds(user_id,token_hash) SELECT id,'old-calendar' FROM users`); err != nil {
		t.Fatal(err)
	}
	const key = "synthetic-backup-restore-test-key"
	if _, err := pool.ExecContext(t.Context(), `INSERT INTO mail_outbox(kind,recipient,subject,body,status)
		VALUES ('beleg','fixture@example.invalid','restore','fixture','pending'),
		       ('beleg','fixture@example.invalid','restore','fixture','sending')`); err != nil {
		t.Fatal(err)
	}
	svc := backup.New(backup.Options{DatabaseURL: u.String(), EncKey: key, Dir: t.TempDir()}, pool)
	enc, _, err := svc.CreateEncrypted(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := backup.DecryptWith(enc, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), `DELETE FROM statement_shares; DELETE FROM beleg_shares; DELETE FROM calendar_feeds; DELETE FROM neighbor_portal_shares`); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestoreRaw(t.Context(), raw, u.String()); err != nil {
		t.Fatal(err)
	}
	db.ResetPool(pool)
	// Deliberately no ReconcileAfterRestore call: the restore commit itself
	// must leave ephemeral auth state empty, including on an immediate crash.
	var sessions, ceremonies, users int
	if err := pool.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM sessions),(SELECT count(*) FROM webauthn_ceremonies),(SELECT count(*) FROM users)`).Scan(&sessions, &ceremonies, &users); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 || ceremonies != 0 || users != 1 {
		t.Fatalf("sessions=%d ceremonies=%d users=%d", sessions, ceremonies, users)
	}
	var neighborID, yearID int64
	if err := pool.QueryRowContext(t.Context(), `SELECT f.neighbor_id,f.billing_year_id FROM statement_feedback f
		JOIN statement_shares sh ON sh.id=f.share_id WHERE f.status='confirmed'`).Scan(&neighborID, &yearID); err != nil {
		t.Fatalf("restore lost feedback or its share reference: %v", err)
	}
	var stale int
	if err := pool.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM statement_shares WHERE token_hash='old-statement' OR expires_at>now())
		+ (SELECT count(*) FROM beleg_shares WHERE token_hash='old-invoice' OR expires_at>now()) + (SELECT count(*) FROM calendar_feeds)`).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("restored live bearers: %d %v", stale, err)
	}
	st := store.New(pool, key)
	if err := st.HoldMailOnRecovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	if held, err := st.HeldMailCount(t.Context()); err != nil || held != 2 {
		t.Fatalf("boot after raw commit held %d messages: %v", held, err)
	}
	if _, _, err := st.ProcessMailOutbox(t.Context(), func(context.Context, string, string, string, string, string, string, []byte) error {
		t.Fatal("sent mail from interrupted recovery")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.HoldMailOnRecovery(t.Context()); err != nil {
		t.Fatalf("second startup: %v", err)
	}
	if _, err := st.CreateStatementShare(t.Context(), "new-statement", neighborID, yearID, time.Now().Add(time.Hour), "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := st.ResolveStatementShare(t.Context(), "new-statement"); err != nil || !ok {
		t.Fatalf("reissued share unavailable: %v", err)
	}

	var hash string
	var expired bool
	if err := pool.QueryRowContext(t.Context(), `
		SELECT s.token_hash,s.expires_at <= now() FROM neighbor_portal_requests r
		JOIN neighbor_portal_shares s ON s.id=r.share_id AND s.neighbor_id=r.neighbor_id
		WHERE r.note='fixture request'`).Scan(&hash, &expired); err != nil {
		t.Fatalf("restore lost the portal request or its share reference: %v", err)
	}
	if hash == "old-portal" || !expired {
		t.Fatal("restore revived the neighbor portal bearer")
	}
	if _, ok, err := st.ResolvePortalShare(t.Context(), "old-portal"); err != nil || ok {
		t.Fatalf("archived portal link resolved=%t: %v", ok, err)
	}
	perms := store.PortalPermissions{Jobs: true}
	id, err := st.CreatePortalShare(t.Context(), "new-portal", neighborID, time.Now().Add(time.Hour), perms, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if share, ok, err := st.ResolvePortalShare(t.Context(), "new-portal"); err != nil || !ok || share.ID != id || share.NeighborID != neighborID || share.PortalPermissions != perms {
		t.Fatalf("reissued portal link resolved=%t share=%+v: %v", ok, share, err)
	}
}
