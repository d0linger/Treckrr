//go:build integration

package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

// TestEnsureAdminNeverPromotesWithoutResetIntegration pins AUTH-02: a normal
// boot neither promotes a non-admin named ADMIN_USERNAME nor re-creates a
// missing bootstrap admin while another admin exists; the explicit reset still
// works as break-glass.
func TestEnsureAdminNeverPromotesWithoutResetIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	role := func(name string) string {
		var r string
		if err := pool.QueryRowContext(ctx, `SELECT role FROM users WHERE username=$1`, name).Scan(&r); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ""
			}
			t.Fatal(err)
		}
		return r
	}

	// No admin at all: the bootstrap admin is created.
	if err := st.EnsureAdmin(ctx, "boss", "Bootstrap-pass-123", false); err != nil {
		t.Fatal(err)
	}
	if role("boss") != models.RoleAdmin {
		t.Fatal("bootstrap admin not created on an empty instance")
	}

	// A demoted / re-assigned account under ADMIN_USERNAME stays what it is.
	if _, err := st.CreateUser(ctx, "admin", "Viewer-pass-123", models.RoleViewer); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureAdmin(ctx, "admin", "Bootstrap-pass-123", false); err != nil {
		t.Fatal(err)
	}
	if got := role("admin"); got != models.RoleViewer {
		t.Fatalf("normal boot promoted the viewer to %q", got)
	}

	// A renamed-away bootstrap name is not revived while an admin exists.
	if err := st.EnsureAdmin(ctx, "ghost", "Bootstrap-pass-123", false); err != nil {
		t.Fatal(err)
	}
	if role("ghost") != "" {
		t.Fatal("bootstrap admin re-created although an admin exists")
	}

	// Break-glass: explicit reset promotes and resets deliberately.
	if err := st.EnsureAdmin(ctx, "admin", "Break-glass-pass-456", true); err != nil {
		t.Fatal(err)
	}
	if role("admin") != models.RoleAdmin {
		t.Fatal("explicit reset did not promote")
	}
	u, err := st.AuthenticateUser(ctx, "admin", "Break-glass-pass-456")
	if err != nil || !u.MustChangePassword {
		t.Fatalf("reset password not applied with forced change: %v", err)
	}
}

func addTestPasskey(t *testing.T, st *store.Store, userID int64, id string, count uint32) {
	t.Helper()
	if err := st.AddWebauthnCredential(t.Context(), userID, models.WebauthnCredential{
		CredentialID: []byte(id), PublicKey: []byte("pk"), AAGUID: make([]byte, 16), SignCount: count, Name: id,
	}); err != nil {
		t.Fatal(err)
	}
}

func passkeyCount(t *testing.T, pool *sql.DB, userID int64) int {
	t.Helper()
	var n int
	if err := pool.QueryRowContext(t.Context(), `SELECT count(*) FROM webauthn_credentials WHERE user_id=$1`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAdminResetsRevokePasskeysIntegration pins AUTH-03: both admin resets
// evict passkeys (and say so in the audit), a self-service change keeps them.
func TestAdminResetsRevokePasskeysIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	uid, err := st.CreateUser(ctx, "passkey-owner", "Owner-pass-123", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}

	addTestPasskey(t, st, uid, "self-change", 0)
	session, err := st.CreateSession(ctx, uid, time.Hour, "test", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChangePassword(ctx, store.PasswordChange{
		UserID: uid, CurrentPassword: "Owner-pass-123", NewPassword: "Owner-pass-456", CurrentToken: session,
		TTL: time.Hour, AbsoluteTTL: 24 * time.Hour, UserAgent: "test", IP: "192.0.2.1",
	}); err != nil {
		t.Fatal(err)
	}
	if passkeyCount(t, pool, uid) != 1 {
		t.Fatal("self-service password change removed the user's own passkey")
	}

	if err := st.ResetPassword(ctx, uid, "Admin-reset-789", true); err != nil {
		t.Fatal(err)
	}
	if passkeyCount(t, pool, uid) != 0 {
		t.Fatal("admin password reset kept a passkey")
	}

	addTestPasskey(t, st, uid, "after-reset", 0)
	if err := st.SetTotp(ctx, uid, false, totpTestFixture); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureTwoFactor(ctx, store.TwoFactorChange{UserID: uid, Enabled: true, Secret: totpTestFixture, RecoveryHashes: []string{"h"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetTotpForUser(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if passkeyCount(t, pool, uid) != 0 {
		t.Fatal("admin 2FA reset kept a passkey")
	}
	var noted int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM audit_log
		WHERE action IN ('password_reset','2fa_reset') AND detail LIKE '%1 Passkey(s) widerrufen%'`).Scan(&noted); err != nil {
		t.Fatal(err)
	}
	if noted != 2 {
		t.Fatalf("audited passkey revocations = %d, want 2", noted)
	}
}

// TestEnrollmentStepConsumedIntegration pins AUTH-08: enabling TOTP records the
// confirmation code's step, so that code is already spent.
func TestEnrollmentStepConsumedIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	uid, err := st.CreateUser(ctx, "enroll-step", "Enroll-pass-123", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	const step = 57_000_000
	changed := store.TwoFactorChange{UserID: uid, Enabled: true, Secret: "stale-test-seed", RecoveryHashes: []string{"stale"}, AcceptedStep: step}
	if err := st.ConfigureTwoFactor(ctx, changed); !errors.Is(err, store.ErrEnrollmentChanged) {
		t.Fatalf("confirmed missing seed: %v", err)
	}
	if err := st.SetTotp(ctx, uid, false, totpTestFixture); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureTwoFactor(ctx, changed); !errors.Is(err, store.ErrEnrollmentChanged) {
		t.Fatalf("confirmed superseded seed: %v", err)
	}
	if err := st.ConfigureTwoFactor(ctx, store.TwoFactorChange{
		UserID: uid, Enabled: true, Secret: totpTestFixture, RecoveryHashes: []string{"h"}, AcceptedStep: step,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureTwoFactor(ctx, store.TwoFactorChange{
		UserID: uid, Enabled: true, Secret: totpTestFixture, RecoveryHashes: []string{"replacement"}, AcceptedStep: step - 1,
	}); !errors.Is(err, store.ErrEnrollmentChanged) {
		t.Fatalf("reconfirmed active factor: %v", err)
	}
	var saved string
	if err := pool.QueryRowContext(ctx, `SELECT code_hash FROM totp_recovery_codes WHERE user_id=$1`, uid).Scan(&saved); err != nil || saved != "h" {
		t.Fatalf("recovery material changed on rejection: %v", err)
	}
	if ok, err := st.AcceptTotpStep(ctx, uid, step); err != nil || ok {
		t.Fatalf("enrollment step accepted again: ok=%v err=%v", ok, err)
	}
	if ok, err := st.AcceptTotpStep(ctx, uid, step+1); err != nil || !ok {
		t.Fatalf("next step rejected: ok=%v err=%v", ok, err)
	}
}

// TestTouchWebauthnCredentialMonotonicIntegration pins AUTH-09: the stored
// counter never moves backwards and reports when it did not advance.
func TestTouchWebauthnCredentialMonotonicIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	uid, err := st.CreateUser(ctx, "counter-user", "Counter-pass-123", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	addTestPasskey(t, st, uid, "counted", 5)
	addTestPasskey(t, st, uid, "synced", 0)
	for _, tc := range []struct {
		id    string
		count uint32
		want  bool
	}{
		{"counted", 7, true},
		{"counted", 6, false}, // lower count racing in late
		{"counted", 7, false}, // not advanced
		{"counted", 0, false}, // reset to zero
		{"synced", 0, true},   // counter-less passkey
		{"missing", 9, false},
	} {
		token, err := st.CreatePasskeySession(ctx, uid, time.Hour, "", "", store.PasskeyAssertion{CredentialID: []byte(tc.id), PublicKey: []byte("pk"), SignCount: tc.count})
		got := token != ""
		if (err != nil && !errors.Is(err, store.ErrNotFound)) || got != tc.want {
			t.Fatalf("touch %s=%d: advanced=%v err=%v, want %v", tc.id, tc.count, got, err, tc.want)
		}
	}
	var stored int64
	if err := pool.QueryRowContext(ctx, `SELECT sign_count FROM webauthn_credentials WHERE credential_id=$1`, []byte("counted")).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 7 {
		t.Fatalf("stored counter = %d, want 7", stored)
	}
}

// TestRateLimitRefundKeepsFailuresIntegration pins the AUTH-04 primitive: a
// refund returns one attempt and never erases earlier failures.
func TestRateLimitRefundKeepsFailuresIntegration(t *testing.T) {
	st, _ := scratchStore(t)
	ctx := t.Context()
	const key = "192.0.2.10"
	for range 4 {
		if ok, err := st.RateLimitAdmit(ctx, key, 5, time.Minute); err != nil || !ok {
			t.Fatalf("admit: %v %v", ok, err)
		}
	}
	if ok, err := st.RateLimitAdmit(ctx, key, 5, time.Minute); err != nil || !ok { // the success
		t.Fatalf("admit: %v %v", ok, err)
	}
	if err := st.RateLimitRefund(ctx, key); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.RateLimitAdmit(ctx, key, 5, time.Minute); err != nil || !ok {
		t.Fatalf("refunded slot not available: %v %v", ok, err)
	}
	if ok, err := st.RateLimitAdmit(ctx, key, 5, time.Minute); err != nil || ok {
		t.Fatalf("refund erased earlier failures: ok=%v err=%v", ok, err)
	}
	if err := st.RateLimitRefund(ctx, "never-seen"); err != nil {
		t.Fatal(err)
	}
}

func TestCalendarFeedSessionExpiresWhileWaiting(t *testing.T) {
	st, pool := scratchStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	user, err := st.CreateUser(ctx, "expiring-feed", "Original-password-123", models.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	session, err := st.CreateSession(ctx, user, time.Hour, "fixture", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var pid int
	if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM users WHERE id=$1 FOR UPDATE`, user).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- st.SetCalendarFeed(ctx, user, "expired-feed", false, session, time.Hour) }()
	waitForDatabaseBlock(t, ctx, pool, pid)
	// Put expiry between the request's transaction start and its post-lock read.
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET expires_at=clock_timestamp() WHERE token=$1`, store.HashToken(session)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("issuing a feed after session expiry: %v", err)
	}
}

func TestCalendarFeedRevokedByAdministrativeRecovery(t *testing.T) {
	st, _ := scratchStore(t)
	ctx := t.Context()
	setFeed := func(t *testing.T, userID int64, hash string) string {
		t.Helper()
		session, err := st.CreateSession(ctx, userID, time.Hour, "fixture", "192.0.2.1")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetCalendarFeed(ctx, userID, hash, false, session, time.Hour); err != nil {
			t.Fatal(err)
		}
		return session
	}
	checkFeed := func(t *testing.T, hash string, want bool) {
		t.Helper()
		_, _, ok, err := st.ResolveCalendarFeed(ctx, hash)
		if err != nil || ok != want {
			t.Fatalf("feed %s active=%v want %v: %v", hash, ok, want, err)
		}
	}
	other, err := st.CreateUser(ctx, "other-feed", "Other-password-123", models.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	setFeed(t, other, "unrelated")
	for _, name := range []string{"password", "totp"} {
		t.Run(name, func(t *testing.T) {
			id, err := st.CreateUser(ctx, name, "Original-password-123", models.RoleEditor)
			if err != nil {
				t.Fatal(err)
			}
			old := "old-" + name
			session := setFeed(t, id, old)
			if name == "password" {
				err = st.ResetPassword(ctx, id, "New-password-123", false)
			} else {
				err = st.ResetTotpForUser(ctx, id)
			}
			if err != nil {
				t.Fatal(err)
			}
			checkFeed(t, old, false)
			if err := st.SetCalendarFeed(ctx, id, old, false, session, time.Hour); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("revoked session issued a new feed: %v", err)
			}
			setFeed(t, id, "new-"+name)
			checkFeed(t, "new-"+name, true)
			checkFeed(t, "unrelated", true)
		})
	}
}

func TestPasswordLoginRejectsRotationBeforeIssuance(t *testing.T) {
	st, _ := scratchStore(t)
	ctx := t.Context()
	for _, name := range []string{"direct", "staged"} {
		t.Run(name, func(t *testing.T) {
			id, err := st.CreateUser(ctx, name, "Original-password-123", models.RoleEditor)
			if err != nil {
				t.Fatal(err)
			}
			if name == "staged" {
				if err := st.SetTotp(ctx, id, false, totpTestFixture); err != nil {
					t.Fatal(err)
				}
				if err := st.ConfigureTwoFactor(ctx, store.TwoFactorChange{UserID: id, Enabled: true, Secret: totpTestFixture, RecoveryHashes: []string{"fixture"}}); err != nil {
					t.Fatal(err)
				}
			}
			_, proof, err := st.VerifyLogin(ctx, name, "Original-password-123")
			if err != nil {
				t.Fatal(err)
			}
			if name == "staged" {
				_, pending, err := st.PendingLoginState(ctx, id)
				if err != nil || pending != proof {
					t.Fatalf("pending proof differs: %v", err)
				}
				if ok, err := st.AcceptTotpStep(ctx, id, 1000); err != nil || !ok {
					t.Fatalf("second step failed: %v", err)
				}
				proof = pending
			}
			if err := st.ResetPassword(ctx, id, "Rotated-password-456", false); err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreatePasswordSession(ctx, id, time.Hour, "fixture", "192.0.2.1", proof); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("stale proof accepted: %v", err)
			}
			_, fresh, err := st.VerifyLogin(ctx, name, "Rotated-password-456")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreatePasswordSession(ctx, id, time.Hour, "fixture", "192.0.2.1", fresh); err != nil {
				t.Fatalf("fresh proof rejected: %v", err)
			}
		})
	}
}

func TestPasskeyProofsAtFinalWriteIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	const password = "Passkey-password-123"
	uid, err := st.CreateUser(ctx, "registration", password, models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	_, proof, err := st.VerifyLogin(ctx, "registration", password)
	if err != nil {
		t.Fatal(err)
	}
	session, err := st.CreatePasswordSession(ctx, uid, time.Hour, "", "", proof)
	if err != nil {
		t.Fatal(err)
	}
	binding := proof.EnrollmentBinding(session)
	register := func(id, token, binding string) error {
		return st.RegisterWebauthnCredential(ctx, uid, models.WebauthnCredential{
			CredentialID: []byte(id), PublicKey: []byte("public-test-key"),
		}, token, binding, time.Hour)
	}
	if err := register("first", session, binding); err != nil {
		t.Fatal(err)
	}
	otherSession, err := st.CreatePasswordSession(ctx, uid, time.Hour, "", "", proof)
	if err != nil {
		t.Fatal(err)
	}
	if err := register("changed-session", otherSession, binding); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("step-up from a different session accepted: %v", err)
	}
	if _, err := st.DeleteSessionForUser(ctx, uid, store.HashToken(session)); err != nil {
		t.Fatal(err)
	}
	if err := register("signed-out", session, binding); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("signed-out session registered a credential: %v", err)
	}
	assertion := store.PasskeyAssertion{CredentialID: []byte("first"), PublicKey: []byte("public-test-key"), SignCount: 1}
	replaced := assertion
	replaced.PublicKey = []byte("other-key")
	if _, err := st.CreatePasskeySession(ctx, uid, time.Hour, "", "", replaced); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("assertion from a replaced key accepted: %v", err)
	}
	// A later session-write failure must roll back the counter as well.
	if _, err := pool.ExecContext(ctx, `ALTER TABLE sessions ADD CHECK (user_agent <> 'rejected-fixture')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePasskeySession(ctx, uid, time.Hour, "rejected-fixture", "", assertion); err == nil {
		t.Fatal("expected session insert to fail")
	}
	before, err := st.CreatePasskeySession(ctx, uid, time.Hour, "", "", assertion)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ResetPassword(ctx, uid, "New-passkey-password-123", false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserFromSession(ctx, before, time.Hour, time.Hour); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session issued before recovery survived: %v", err)
	}
	assertion.SignCount++
	if _, err := st.CreatePasskeySession(ctx, uid, time.Hour, "", "", assertion); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked credential issued a new session: %v", err)
	}
	fresh, err := st.CreateSession(ctx, uid, time.Hour, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := register("stale-step-up", fresh, proof.EnrollmentBinding(fresh)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rotated password proof accepted: %v", err)
	}
}

// A logout deletes the session and then writes its audit row, whose foreign-key
// check takes KEY SHARE on the user. An enrollment that already locked the user
// and now waits for that session must not block the check: with FOR UPDATE on
// the user the two deadlocked and PostgreSQL aborted one of them.
func TestPasskeyEnrollmentYieldsToConcurrentLogoutIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const password = "Logout-password-123"
	uid, err := st.CreateUser(ctx, "enroll-logout", password, models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	_, proof, err := st.VerifyLogin(ctx, "enroll-logout", password)
	if err != nil {
		t.Fatal(err)
	}
	session, err := st.CreatePasswordSession(ctx, uid, time.Hour, "", "", proof)
	if err != nil {
		t.Fatal(err)
	}
	logout, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logout.Rollback() }()
	var pid int
	if err := logout.QueryRowContext(ctx, `DELETE FROM sessions WHERE token=$1 RETURNING pg_backend_pid()`,
		store.HashToken(session)).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- st.RegisterWebauthnCredential(ctx, uid, models.WebauthnCredential{
			CredentialID: []byte("during-logout"), PublicKey: []byte("public-test-key"),
		}, session, proof.EnrollmentBinding(session), time.Hour)
	}()
	waitForDatabaseBlock(t, ctx, pool, pid)
	// The lock the logout's audit insert takes through audit_log.user_id.
	if _, err := logout.ExecContext(ctx, `SELECT 1 FROM users WHERE id=$1 FOR KEY SHARE`, uid); err != nil {
		t.Fatalf("logout audit check against the enrolling user: %v", err)
	}
	if err := logout.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("enrollment for a logged-out session: %v", err)
	}
	var credentials int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM webauthn_credentials WHERE user_id=$1`, uid).Scan(&credentials); err != nil {
		t.Fatal(err)
	}
	if credentials != 0 {
		t.Fatalf("credential registered for a logged-out session: %d", credentials)
	}
}
