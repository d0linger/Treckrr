package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/d0linger/treckrr/internal/db"
)

// HoldMailOnRecovery resumes the delivery fence before starting any request
// handler or sender. Concurrent boots wait for the same marker transaction.
func (s *Store) HoldMailOnRecovery(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var pending bool
	err = tx.QueryRowContext(ctx, `DELETE FROM public.treckrr_restore_guard WHERE pending RETURNING pending`).Scan(&pending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := holdOutboxAfterRestoreTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ReconcileAfterRestore brings the database back in step with THIS binary right
// after an in-place restore (GUI upload / S3), so no container restart is needed.
// A restored backup can be a schema version behind the running code — its
// schema_migrations, and thus the columns its migrations added, are the backup's —
// and `pg_restore --clean` dropped and recreated every table, leaving pooled
// connections with cached statements bound to the old relations. Steps in order:
//
//  1. Reset the pool — discard connections holding stale cached plans.
//  2. Migrate — re-apply whatever the backup lacked (forward-only; a backup NEWER
//     than this binary is left as-is, there is no matching migration to apply).
//  3. Invalidate restored sessions and pending WebAuthn ceremonies, and hold
//     every restored pending/sending outbox mail for operator release: it may
//     already have been delivered after the backup was taken (HeldMailCount).
//  4. Backfill invoice snapshots — the same idempotent step run at boot, so a
//     restored pre-Festschreibung backup gets its frozen snapshots without a
//     restart.
//  5. Migrate legacy TOTP seeds to the current at-rest format.
func (s *Store) ReconcileAfterRestore(ctx context.Context) error {
	db.ResetPool(s.db)
	if err := db.Migrate(ctx, s.db); err != nil {
		return err
	}
	// A backup must not resurrect revoked logins or pending passkey ceremonies.
	// This runs only after an explicitly requested restore, never ordinary boot.
	{
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck // no-op after Commit
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM webauthn_ceremonies`); err != nil {
			return err
		}
		if _, err := holdOutboxAfterRestoreTx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM public.treckrr_restore_guard WHERE pending`); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if _, err := s.BackfillInvoiceSnapshots(ctx); err != nil {
		return err
	}
	// A restored older dump can reintroduce legacy plaintext/v1 TOTP seeds — re-run
	// the v2 migration so they don't linger (T-06).
	_, err := s.MigrateTotpSecretsToV2(ctx)
	return err
}
