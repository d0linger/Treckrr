//go:build integration

package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/config"
	"github.com/d0linger/treckrr/internal/store"
)

// backupNoticeEnv writes status.json and refreshes the notification center,
// returning the backup notices the signed-in administrator sees.
type backupNoticeEnv struct {
	t      *testing.T
	e      *itEnv
	srv    *Server
	root   *os.Root
	userID int64
}

func newBackupNoticeEnv(t *testing.T, settings func(context.Context) (backup.Settings, error)) *backupNoticeEnv {
	t.Helper()
	e := newItEnv(t)
	var userID int64
	if err := e.pool.QueryRowContext(e.ctx, `SELECT id FROM users WHERE username=$1`, e.uname).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	srv := &Server{
		cfg:   &config.Config{BackupStatusFile: filepath.Join(dir, "status.json")},
		store: e.st,
		backup: backup.New(backup.Options{
			EncKey: "test-only-backup-key", SkipStartupCleanup: true, SettingsFn: settings,
		}, nil),
	}
	return &backupNoticeEnv{t: t, e: e, srv: srv, root: root, userID: userID}
}

func (b *backupNoticeEnv) refresh(status backup.Status) []store.Notification {
	b.t.Helper()
	data, err := json.Marshal(status)
	if err != nil {
		b.t.Fatal(err)
	}
	if err := b.root.WriteFile("status.json", data, 0o600); err != nil {
		b.t.Fatal(err)
	}
	if err := b.srv.RefreshNotifications(b.e.ctx); err != nil {
		b.t.Fatal(err)
	}
	all, err := b.e.st.ListNotifications(b.e.ctx, b.userID, 200)
	if err != nil {
		b.t.Fatal(err)
	}
	var notices []store.Notification
	for _, notice := range all {
		if notice.Kind == "backup" {
			notices = append(notices, notice)
		}
	}
	return notices
}

func (b *backupNoticeEnv) dismiss(id int64) {
	b.t.Helper()
	if err := b.e.st.DismissNotification(b.e.ctx, b.userID, id); err != nil {
		b.t.Fatal(err)
	}
}

func TestBackupRehearsalNotificationAfterDismissedWarningIntegration(t *testing.T) {
	env := newBackupNoticeEnv(t, nil)
	status := backup.Status{LastBackup: time.Now().UTC().Add(-72 * time.Hour), OK: true, Encrypted: true}
	stale := env.refresh(status)
	if len(stale) != 1 || stale[0].Title != "Backup veraltet" {
		t.Fatalf("stale backup notice: %+v", stale)
	}
	env.dismiss(stale[0].ID)
	failed := false
	status.RehearsalOK = &failed
	notices := env.refresh(status)
	if len(notices) != 1 || notices[0].ID == stale[0].ID || notices[0].Title != "Restore-Probe fehlgeschlagen" ||
		notices[0].Tone != "bad" || notices[0].ReadAt != nil || notices[0].Href != "/admin/backup" {
		t.Fatalf("restore failure hidden by dismissed backup warning: %+v", notices)
	}
	firstFailure := notices[0].ID
	if again := env.refresh(status); len(again) != 1 || again[0].ID != firstFailure {
		t.Fatalf("retry duplicated restore failure: %+v", again)
	}
	env.dismiss(firstFailure)
	// Ordinary backup progress must not revive the same dismissed failure.
	status.LastBackup = time.Now().UTC()
	if again := env.refresh(status); len(again) != 0 {
		t.Fatalf("backup progress duplicated restore failure: %+v", again)
	}
	succeeded := true
	status.RehearsalOK = &succeeded
	status.RestoreTested = time.Now().UTC()
	if healthy := env.refresh(status); len(healthy) != 0 {
		t.Fatalf("healthy backup generated warning: %+v", healthy)
	}
	status.RehearsalOK = &failed
	if next := env.refresh(status); len(next) != 1 || next[0].ID == firstFailure || next[0].ReadAt != nil {
		t.Fatalf("new failure episode did not generate a fresh notification: %+v", next)
	}
}

// A dismissed restore failure must not hide a later settings outage: the
// notification follows the problem the header reports, not the stale
// rehearsal result still recorded in status.json.
func TestBackupSettingsOutageNotificationAfterDismissedRehearsalIntegration(t *testing.T) {
	var settingsErr error
	env := newBackupNoticeEnv(t, func(context.Context) (backup.Settings, error) {
		return backup.Settings{VolumeCron: "0 3 * * *"}, settingsErr
	})
	failed := false
	now := time.Now().UTC()
	status := backup.Status{LastBackup: now.Add(-time.Hour), OK: true, Encrypted: true,
		RehearsalOK: &failed, RestoreTested: now.Add(-2 * time.Hour)}
	rehearsal := env.refresh(status)
	if len(rehearsal) != 1 || rehearsal[0].Title != "Restore-Probe fehlgeschlagen" {
		t.Fatalf("restore failure notice: %+v", rehearsal)
	}
	env.dismiss(rehearsal[0].ID)

	settingsErr = errors.New("settings read failed")
	outage := env.refresh(status)
	if len(outage) != 1 || outage[0].ID == rehearsal[0].ID || outage[0].Title != "Backup-Einstellungen nicht lesbar" ||
		outage[0].Tone != "bad" || outage[0].ReadAt != nil {
		t.Fatalf("settings outage hidden by dismissed restore failure: %+v", outage)
	}
	if again := env.refresh(status); len(again) != 1 || again[0].ID != outage[0].ID {
		t.Fatalf("retry duplicated settings outage: %+v", again)
	}
}
