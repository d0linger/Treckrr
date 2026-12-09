package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// ErrEnrollmentChanged means setup was superseded or the factor is already active.
var ErrEnrollmentChanged = errors.New("two-factor enrollment changed")

// TwoFactorChange enables/disables a factor together with its recovery codes.
// AcceptedStep is the TOTP time-step the enrollment code matched; it is stored
// as totp_last_step so that very code cannot be replayed at login.
type TwoFactorChange struct {
	UserID         int64
	Enabled        bool
	Secret         string
	RecoveryHashes []string
	AcceptedStep   uint64
}

// PendingTwoFactorBinding returns a digest of the credential state a pending
// second login step depends on: the password hash, the TOTP factor and its
// last accepted step, and the number of unused recovery codes. The pending-2FA
// token is MACed over it, so a completed second step, a password change or an
// admin reset invalidates every token issued before it — without server-side
// token state. ErrNotFound for a missing or disabled account.
func (s *Store) PendingTwoFactorBinding(ctx context.Context, userID int64) ([]byte, error) {
	binding, _, err := s.PendingLoginState(ctx, userID)
	return binding, err
}

// PendingLoginState reads the single-use second-step binding and the credential
// proof from the same snapshot. Consuming a code changes only the binding.
func (s *Store) PendingLoginState(ctx context.Context, userID int64) ([]byte, PasswordProof, error) {
	var (
		passwordHash, secret string
		enabled              bool
		lastStep             sql.NullInt64
		unused               int
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT u.password_hash, u.totp_enabled, u.totp_secret, u.totp_last_step,
		        (SELECT count(*) FROM totp_recovery_codes c WHERE c.user_id=u.id AND c.used_at IS NULL)
		   FROM users u WHERE u.id=$1 AND NOT u.disabled`, userID).
		Scan(&passwordHash, &enabled, &secret, &lastStep, &unused)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, PasswordProof{}, ErrNotFound
	}
	if err != nil {
		return nil, PasswordProof{}, err
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%q|%t|%q|%t|%d|%d", passwordHash, enabled, secret, lastStep.Valid, lastStep.Int64, unused)
	return h.Sum(nil), accountStateProof(userID, passwordHash, enabled, secret), nil
}

// ConfigureTwoFactor commits the factor, recovery codes and audit as one unit.
func (s *Store) ConfigureTwoFactor(ctx context.Context, change TwoFactorChange) error {
	if change.Enabled && (change.Secret == "" || len(change.RecoveryHashes) == 0) {
		return errors.New("2fa enrollment requires a secret and recovery codes")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var secret string
	if change.Enabled {
		// Lock the pending seed so an outdated form cannot confirm a replacement.
		err := tx.QueryRowContext(ctx, `SELECT totp_secret FROM users
			WHERE id=$1 AND NOT disabled AND NOT totp_enabled FOR NO KEY UPDATE`, change.UserID).Scan(&secret)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEnrollmentChanged
		}
		if err != nil {
			return err
		}
		pending, err := s.decryptTotp(secret)
		if err != nil {
			return err
		}
		if pending != change.Secret {
			return ErrEnrollmentChanged
		}
		// Even a legacy pending seed goes active in the current encrypted format.
		secret, err = s.encryptTotp(pending)
		if err != nil {
			return err
		}
	} else {
		if err := checkFactorRemovalTx(ctx, tx, change.UserID, 0, true); err != nil {
			return err
		}
	}
	// Enabling records the step the confirmation code matched, so the code typed
	// at enrollment is already consumed; disabling clears replay state with the
	// factor.
	var lastStep sql.NullInt64
	if change.Enabled && change.AcceptedStep > 0 {
		lastStep = sql.NullInt64{Int64: int64(change.AcceptedStep), Valid: true} //nosec G115 -- TOTP step (unix/30) fits int64 for millennia
	}
	res, err := tx.ExecContext(ctx, `UPDATE users SET totp_enabled=$2, totp_secret=$3, totp_last_step=$4 WHERE id=$1 AND NOT disabled`, change.UserID, change.Enabled, secret, lastStep)
	if err := activeUserUpdateResult(res, err); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM totp_recovery_codes WHERE user_id=$1`, change.UserID); err != nil {
		return err
	}
	if change.Enabled {
		for _, hash := range change.RecoveryHashes {
			if _, err := tx.ExecContext(ctx, `INSERT INTO totp_recovery_codes (user_id,code_hash) VALUES ($1,$2)`, change.UserID, hash); err != nil {
				return err
			}
		}
	}
	action := "2fa_disable"
	if change.Enabled {
		action = "2fa_enable"
	}
	if err := addAuditTx(ctx, tx, action, "user", strconv.FormatInt(change.UserID, 10), ""); err != nil {
		return err
	}
	return tx.Commit()
}
