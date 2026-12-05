//go:build integration

package backup

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	appdb "github.com/d0linger/treckrr/internal/db"
)

func TestSchedulerResumesAfterSettingsReadFailure(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := appdb.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := appdb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	oldTime := time.Now().Add(-2 * minRetention)
	old := filepath.Join(dir, Filename(oldTime))
	if err := os.WriteFile(old, []byte("prior backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	var readErr error = errors.New("settings database unavailable")
	// Use a real archive source with local scheduler state to isolate these
	// ticks from other tests using the same PostgreSQL fixture.
	s := New(Options{DatabaseURL: dsn, EncKey: "test-key", Dir: dir, StatusFile: filepath.Join(dir, "status.json"),
		SettingsFn: func(context.Context) (Settings, error) {
			return Settings{VolumeKeep: 1, VolumeCron: "* * * * *"}, readErr
		}}, nil)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	s.tick(ctx, logger)
	if _, err := os.Stat(old); err != nil || !s.readStatus().LastBackup.IsZero() {
		t.Fatalf("failed settings read changed the backup or status: %v", err)
	}
	readErr = nil
	s.tick(ctx, logger)
	st := s.readStatus()
	files, err := s.List()
	if err != nil || len(files) != 1 || files[0].Name == filepath.Base(old) || !st.OK || st.ArchiveVerified.IsZero() {
		t.Fatalf("second tick did not back up, verify and prune: status=%+v files=%+v error=%v", st, files, err)
	}
}

// TestSchedulerLeaseAndStateAreClusterWide verifies one scheduler runs across replicas.
func TestSchedulerLeaseAndStateAreClusterWide(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	pool, err := appdb.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := appdb.Migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	one := New(Options{}, pool)
	two := New(Options{}, pool)
	release, acquired, err := one.acquireSchedulerLease(t.Context())
	if err != nil || !acquired {
		t.Fatalf("first scheduler lease = %v, %v", acquired, err)
	}
	if otherRelease, acquired, err := two.acquireSchedulerLease(t.Context()); err != nil || acquired {
		if acquired {
			_ = otherRelease()
		}
		t.Fatalf("second scheduler lease = %v, %v; want busy", acquired, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}

	var oldLast, oldRetry sql.NullTime
	if err := pool.QueryRowContext(t.Context(), `
		SELECT volume_last_success, volume_retry_at
		  FROM backup_scheduler_state WHERE id=1`).Scan(&oldLast, &oldRetry); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.ExecContext(ctx, `
			UPDATE backup_scheduler_state
			   SET volume_last_success=$1, volume_retry_at=$2, updated_at=now()
			 WHERE id=1`, nullableTime(oldLast), nullableTime(oldRetry))
	})
	want := time.Now().UTC().Truncate(time.Microsecond)
	if err := one.recordSchedulerResult(t.Context(), "volume", true, want); err != nil {
		t.Fatal(err)
	}
	state, err := two.loadSchedulerState(t.Context(), Status{})
	if err != nil {
		t.Fatal(err)
	}
	if !state.volumeLast.Equal(want) || !state.volumeRetry.IsZero() {
		t.Fatalf("shared state = %#v, want last=%v and no retry", state, want)
	}
}

// nullableTime converts a nullable database timestamp for stable assertions.
func nullableTime(value sql.NullTime) any {
	if !value.Valid {
		return nil
	}
	return value.Time
}
