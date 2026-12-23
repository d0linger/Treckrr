package store_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
)

const totpTestFixture = "JBSWY3DPEHPK3PXP" // #nosec G101 -- public test seed, not a credential

// TestEnsureAdminValidatesOnlyCredentialWritesIntegration proves an unused weak
// legacy bootstrap value cannot block normal startup or reach a create/reset.
func TestEnsureAdminValidatesOnlyCredentialWritesIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	// With no administrator yet, a missing ADMIN_USERNAME is created — so a weak
	// bootstrap value must be rejected before that write.
	if err := st.EnsureAdmin(ctx, "fresh-bootstrap", "weak-password", false); err == nil {
		t.Fatal("weak bootstrap password was accepted for a new admin")
	}
	username := fmt.Sprintf("legacy-admin-%d", time.Now().UnixNano())
	if _, err := st.CreateUser(ctx, username, "existing-admin-123", models.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureAdmin(ctx, username, "weak-password", false); err != nil {
		t.Fatalf("unused legacy value blocked existing admin: %v", err)
	}
	if err := st.EnsureAdmin(ctx, username, "weak-password", true); err == nil {
		t.Fatal("weak reset password was accepted")
	}
	if _, err := st.AuthenticateUser(ctx, username, "existing-admin-123"); err != nil {
		t.Fatalf("rejected reset changed the existing credential: %v", err)
	}
	// Once an administrator exists, a missing ADMIN_USERNAME is not re-created at
	// all (AUTH-02), so the unused weak value cannot block startup either.
	if err := st.EnsureAdmin(ctx, username+"-missing", "weak-password", false); err != nil {
		t.Fatalf("unused bootstrap value blocked startup with an admin present: %v", err)
	}

	editor := fmt.Sprintf("legacy-editor-%d", time.Now().UnixNano())
	if _, err := st.CreateUser(ctx, editor, "existing-editor-123", models.RoleEditor); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureAdmin(ctx, editor, "weak-password", true); err == nil {
		t.Fatal("weak reset password was accepted while promoting a non-admin")
	}
	var role string
	if err := pool.QueryRowContext(ctx, `SELECT role FROM users WHERE username=$1`, editor).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if role != string(models.RoleEditor) {
		t.Fatalf("rejected reset promoted non-admin to %q", role)
	}
}

// TestCredentialRotationAtomicIntegration verifies password, session, role, and
// audit changes preserve their transaction boundaries under failure.
func TestCredentialRotationAtomicIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	userID, err := st.CreateUser(ctx, "rotate-user", "original-pass-123", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	ctx = store.WithAuditActor(ctx, store.AuditActor{UserID: &userID, Username: "rotate-user"})
	oldToken, err := st.CreateSession(ctx, userID, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	otherToken, err := st.CreateSession(ctx, userID, time.Hour, "other", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	logoutToken, err := st.CreateSession(ctx, userID, time.Hour, "logout", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	change := store.PasswordChange{UserID: userID, CurrentPassword: "original-pass-123", NewPassword: "replacement-pass-456", CurrentToken: oldToken, TTL: time.Hour, AbsoluteTTL: 24 * time.Hour}
	if _, err := pool.ExecContext(ctx, `CREATE FUNCTION reject_test_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test audit unavailable'; END $$;
		CREATE TRIGGER reject_test_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION reject_test_audit()`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChangePassword(ctx, change); err == nil {
		t.Fatal("audit failure must roll back password rotation")
	}
	if _, err := st.LogoutSession(ctx, logoutToken, "127.0.0.1"); err == nil {
		t.Fatal("logout ignored audit failure")
	}
	if _, err := st.AuthenticateUser(ctx, "rotate-user", change.CurrentPassword); err != nil {
		t.Fatal("old password lost on rollback", err)
	}
	if _, err := st.UserFromSession(ctx, oldToken, time.Hour, 24*time.Hour); err != nil {
		t.Fatal("old session lost on rollback", err)
	}
	if _, err := st.UserFromSession(ctx, logoutToken, time.Hour, 24*time.Hour); err != nil {
		t.Fatal("logout session lost on audit rollback", err)
	}
	if err := st.ResetPassword(ctx, userID, "admin-password-789", true); err == nil {
		t.Fatal("admin reset ignored audit failure")
	}
	if err := st.SetRoleSafe(ctx, userID, models.RoleViewer); err == nil {
		t.Fatal("role change ignored audit failure")
	}
	if err := st.DeleteUserSafe(ctx, userID); err == nil {
		t.Fatal("deactivation ignored audit failure")
	}
	if err := st.UpdateUserAccount(ctx, userID, "renamed", "test@example.invalid"); err == nil {
		t.Fatal("identity update ignored audit failure")
	}
	if _, err := st.CreateAccount(ctx, store.NewAccount{Username: "rejected-account", Password: "test-password-123", Role: models.RoleAdmin, MustChangePassword: true}); err == nil {
		t.Fatal("account creation ignored audit failure")
	}
	var rejectedAccounts int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE username='rejected-account'`).Scan(&rejectedAccounts); err != nil {
		t.Fatal(err)
	}
	if rejectedAccounts != 0 {
		t.Fatal("account creation was not rolled back")
	}
	user, err := st.GetUser(ctx, userID)
	if err != nil || user.Disabled || user.Role != models.RoleEditor || user.Username != "rotate-user" {
		t.Fatalf("credential changes not rolled back: user=%+v err=%v", user, err)
	}
	if _, err := pool.ExecContext(ctx, `DROP TRIGGER reject_test_audit ON audit_log`); err != nil {
		t.Fatal(err)
	}
	deleted, err := st.LogoutSession(ctx, logoutToken, "127.0.0.1")
	if err != nil || !deleted {
		t.Fatalf("logout session deleted=%v err=%v", deleted, err)
	}
	if _, err := st.UserFromSession(ctx, logoutToken, time.Hour, 24*time.Hour); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("logout session survived: %v", err)
	}
	var logoutAudits int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE user_id=$1 AND action='logout'`, userID).Scan(&logoutAudits); err != nil {
		t.Fatal(err)
	}
	if logoutAudits != 1 {
		t.Fatalf("logout audit count = %d, want 1", logoutAudits)
	}
	changed, err := st.ChangePassword(ctx, change)
	if err != nil {
		t.Fatal(err)
	}
	newToken := changed.Token
	if changed.FeedRevoked {
		t.Fatal("a change without a calendar feed reported a revoked one")
	}
	if newToken == oldToken {
		t.Fatal("current bearer was not rotated")
	}
	for _, token := range []string{oldToken, otherToken} {
		if _, err := st.UserFromSession(ctx, token, time.Hour, 24*time.Hour); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("old session survived: %v", err)
		}
	}
	if _, err := st.UserFromSession(ctx, newToken, time.Hour, 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AuthenticateUser(ctx, "rotate-user", change.NewPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChangePassword(ctx, change); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale request rotated credentials: %v", err)
	}
}

func TestDeactivatePreservesAuditAndRevokesAccessIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	id, err := st.CreateUser(ctx, "retired", "retire-pass-123", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	ctx = store.WithAuditActor(ctx, store.AuditActor{UserID: &id, Username: "retired"})
	token, err := st.CreateSession(ctx, id, time.Hour, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	handle, err := st.WebauthnHandle(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetTotp(ctx, id, true, totpTestFixture); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceRecoveryCodes(ctx, id, []string{"test-hash"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddWebauthnCredential(ctx, id, models.WebauthnCredential{CredentialID: []byte("credential"), PublicKey: []byte("test")}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO calendar_feeds(user_id,token_hash) VALUES ($1,'retired-feed')`, id); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserSafe(ctx, id); err != nil {
		t.Fatal(err)
	}
	var feeds int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM calendar_feeds WHERE user_id=$1`, id).Scan(&feeds); err != nil || feeds != 0 {
		t.Fatalf("calendar feeds left = %d, %v", feeds, err)
	}
	if _, err := st.CreateAccount(ctx, store.NewAccount{Username: "retired", Password: "retire-pass-456", Role: models.RoleEditor}); !errors.Is(err, store.ErrUsernameTaken) {
		t.Fatalf("name of a retired account given away: %v", err)
	}
	user, err := st.GetUser(ctx, id)
	if err != nil || !user.Disabled || user.CanWrite() || user.IsAdmin {
		t.Fatalf("offboarding state: %+v, %v", user, err)
	}
	if _, err := st.AuthenticateUser(ctx, "retired", "retire-pass-123"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("password login survived: %v", err)
	}
	if _, err := st.UserFromSession(ctx, token, time.Hour, 24*time.Hour); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session survived: %v", err)
	}
	if _, err := st.CreateSession(ctx, id, time.Hour, "test", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("disabled account got session: %v", err)
	}
	if _, err := st.UserByWebauthnHandle(ctx, handle); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("passkey lookup survived: %v", err)
	}
	if err := st.AddWebauthnCredential(ctx, id, models.WebauthnCredential{CredentialID: []byte("late"), PublicKey: []byte("test")}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("late passkey enrollment succeeded: %v", err)
	}
	if err := st.ReplaceRecoveryCodes(ctx, id, []string{"late-code"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("late recovery enrollment succeeded: %v", err)
	}
	if err := st.SetTotp(ctx, id, true, totpTestFixture); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("late TOTP enrollment succeeded: %v", err)
	}
	var auditCount, credentialCount int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE user_id=$1`, id).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 4 {
		t.Fatalf("audit attribution lost or duplicated: %d", auditCount)
	}
	if err := pool.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sessions WHERE user_id=$1)+(SELECT count(*) FROM webauthn_credentials WHERE user_id=$1)+(SELECT count(*) FROM totp_recovery_codes WHERE user_id=$1)`, id).Scan(&credentialCount); err != nil {
		t.Fatal(err)
	}
	if credentialCount != 0 {
		t.Fatal("credentials survived deactivation")
	}
	if err := st.EnsureAdmin(ctx, "retired", "retire-pass-123", false); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureAdmin(ctx, "retired", "retire-pass-123", true); err == nil {
		t.Fatal("bootstrap reset must not reactivate a retired identity")
	}
	adminID, err := st.CreateUser(ctx, "only-admin", "admin-pass-123", models.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserSafe(ctx, adminID); !errors.Is(err, store.ErrLastAdmin) {
		t.Fatalf("last admin retired: %v", err)
	}
}

func TestMFAAuditAtomicIntegration(t *testing.T) {
	st, pool := scratchStore(t)
	ctx := t.Context()
	id, err := st.CreateUser(ctx, "mfa-user", "test-password-123", models.RoleEditor)
	if err != nil {
		t.Fatal(err)
	}
	ctx = store.WithAuditActor(ctx, store.AuditActor{UserID: &id, Username: "mfa-user"})
	if err := st.SetTotp(ctx, id, false, totpTestFixture); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureTwoFactor(ctx, store.TwoFactorChange{UserID: id, Enabled: true, Secret: totpTestFixture, RecoveryHashes: []string{"original"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTotp(ctx, id, false, totpTestFixture); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale setup disabled active factor: %v", err)
	}
	if err := st.AddWebauthnCredential(ctx, id, models.WebauthnCredential{CredentialID: []byte("original"), PublicKey: []byte("test")}); err != nil {
		t.Fatal(err)
	}
	creds, err := st.ListWebauthnCredentials(ctx, id)
	if err != nil || len(creds) != 1 {
		t.Fatalf("initial credentials: %d %v", len(creds), err)
	}
	if _, err := pool.ExecContext(ctx, `CREATE FUNCTION reject_test_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test audit unavailable'; END $$;
		CREATE TRIGGER reject_test_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION reject_test_audit()`); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureTwoFactor(ctx, store.TwoFactorChange{UserID: id}); err == nil {
		t.Fatal("MFA disable ignored audit failure")
	}
	if err := st.ReplaceRecoveryCodes(ctx, id, []string{"replacement"}); err == nil {
		t.Fatal("recovery regeneration ignored audit failure")
	}
	if err := st.AddWebauthnCredential(ctx, id, models.WebauthnCredential{CredentialID: []byte("replacement"), PublicKey: []byte("test")}); err == nil {
		t.Fatal("passkey enrollment ignored audit failure")
	}
	if _, err := st.DeleteWebauthnCredential(ctx, id, creds[0].ID); err == nil {
		t.Fatal("passkey removal ignored audit failure")
	}
	user, err := st.GetUser(ctx, id)
	if err != nil || !user.TotpEnabled {
		t.Fatalf("MFA disabled despite rollback: %v", err)
	}
	var originalCodes int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM totp_recovery_codes WHERE user_id=$1 AND code_hash='original'`, id).Scan(&originalCodes); err != nil {
		t.Fatal(err)
	}
	if originalCodes != 1 {
		t.Fatal("original recovery codes lost on rollback")
	}
	remaining, err := st.ListWebauthnCredentials(ctx, id)
	if err != nil || len(remaining) != 1 || remaining[0].ID != creds[0].ID {
		t.Fatal("passkey changes not rolled back")
	}
	if _, err := pool.ExecContext(ctx, `DROP TRIGGER reject_test_audit ON audit_log`); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureTwoFactor(ctx, store.TwoFactorChange{UserID: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteWebauthnCredential(ctx, id, creds[0].ID); err != nil {
		t.Fatal(err)
	}
	user, err = st.GetUser(ctx, id)
	if err != nil || user.TotpEnabled {
		t.Fatal("MFA disable failed")
	}
	if n, err := st.CountUnusedRecoveryCodes(ctx, id); err != nil || n != 0 {
		t.Fatalf("recovery codes remain after disable: %d %v", n, err)
	}
}

func TestAttemptReservationConcurrentIntegration(t *testing.T) {
	st, _ := scratchStore(t)
	for _, limit := range []int{5, 30} {
		var admitted atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 40 {
			wg.Go(func() {
				<-start
				allowed, err := st.RateLimitAdmit(t.Context(), "concurrent", limit, time.Hour)
				if err != nil {
					t.Errorf("reserve: %v", err)
					return
				}
				if allowed {
					admitted.Add(1)
				}
			})
		}
		close(start)
		wg.Wait()
		if got := int(admitted.Load()); got != limit {
			t.Fatalf("admitted %d, want %d", got, limit)
		}
		if err := st.RateLimitReset(t.Context(), "concurrent"); err != nil {
			t.Fatal(err)
		}
	}
}
