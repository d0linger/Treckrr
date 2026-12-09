package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/config"
	"github.com/d0linger/treckrr/internal/store"
	"github.com/d0linger/treckrr/internal/web"
)

func TestBackupPageExplainsUnavailableSettingsAndRetries(t *testing.T) {
	t.Parallel()
	tpl, err := web.Templates()
	if err != nil {
		t.Fatal(err)
	}
	// A closed store models a database outage without opening a connection.
	db, err := sql.Open("pgx", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	readErr := errors.New("settings read failed")
	s := &Server{cfg: &config.Config{BackupStatusFile: path}, store: store.New(db, "test-key"), templates: tpl,
		backup: backup.New(backup.Options{EncKey: "test-key", Dir: dir, SettingsFn: func(context.Context) (backup.Settings, error) {
			return backup.Settings{VolumeCron: "0 3 * * *"}, readErr
		}}, nil)}
	get := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleBackupStatus(w, httptest.NewRequest(http.MethodGet, "/admin/backup", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET /admin/backup returned %d", w.Code)
		}
		return w.Body.String()
	}
	for _, withHistory := range []bool{false, true} {
		if withHistory {
			if err := os.WriteFile(path, []byte(`{"ok":true,"last_backup":"2026-03-01T04:05:00Z"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		page := get()
		for _, want := range []string{"Backup-Einstellungen nicht lesbar", "Zeitplan und Aufbewahrungsregeln", `href="/admin/backup">Einstellungen erneut laden</a>`} {
			if !strings.Contains(page, want) {
				t.Errorf("history=%t: missing %q", withHistory, want)
			}
		}
		for _, wrong := range []string{"Kein geplantes Backup", "Noch kein Volume-Backup gelaufen", "Volume-Zeitplan", `action="/admin/backup/settings"`} {
			if strings.Contains(page, wrong) {
				t.Errorf("history=%t: displayed %q during settings outage", withHistory, wrong)
			}
		}
		if strings.Contains(page, "Letztes Volume-Backup") != withHistory {
			t.Errorf("history=%t: wrong historical backup visibility", withHistory)
		}
	}
	readErr = nil
	if page := get(); strings.Contains(page, "Einstellungen erneut laden") || !strings.Contains(page, `action="/admin/backup/settings"`) {
		t.Error("reloading after settings recovery did not restore the schedule form")
	}
}

// A future last_backup timestamp (clock skew or a bad write) must not read as
// "ok": the age is clamped to zero and the state flagged stale.
func TestReadBackupStatusFutureTimestamp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	body := `{"last_backup":"` + future + `","ok":true,"size_bytes":1048576}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	st := readBackupStatus(path)
	if st.State != "stale" {
		t.Errorf("state = %q, want stale for a future timestamp", st.State)
	}
	if st.AgeHours != 0 {
		t.Errorf("AgeHours = %d, want 0 (clamped) for a future timestamp", st.AgeHours)
	}
}

// A backup within the minimum five-minute schedule grace reads as ok.
func TestReadBackupStatusOK(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	recent := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	body := `{"last_backup":"` + recent + `","ok":true,"size_bytes":2097152}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	st := readBackupStatus(path)
	if st.State != "ok" {
		t.Errorf("state = %q, want ok", st.State)
	}
	if st.AgeHours < 0 {
		t.Errorf("AgeHours = %d, want >= 0", st.AgeHours)
	}
}

func TestReadBackupStatusS3DeadlineUsesLastSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	last := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().UTC().Format(time.RFC3339)
	body := `{"last_s3":"` + recent + `","last_s3_success":"` + last.Format(time.RFC3339) + `","s3_ok":false}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	st := readBackupStatus(path, backup.Settings{S3Cron: "0 * * * *"})
	if st.S3Health.State != "failed" || !st.S3Health.LastSuccess.Equal(last) || !st.S3Health.Deadline.Before(time.Now()) {
		t.Fatalf("last failed attempt moved the success deadline: %+v", st.S3Health)
	}
}

func TestHumanAgeDE(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		t    time.Time
		want string
	}{
		{"zero", time.Time{}, "—"},
		{"future clamps to now", now.Add(48 * time.Hour), "gerade eben"},
		// Offsets carry a half-unit margin so the sub-second test runtime can't flip
		// the truncated integer.
		{"minutes", now.Add(-(5*time.Minute + 30*time.Second)), "vor 5 Min."},
		{"hours", now.Add(-(3*time.Hour + 30*time.Minute)), "vor 3 Std."},
		{"one day", now.Add(-25 * time.Hour), "vor 1 Tag"},
		{"days", now.Add(-(2*24*time.Hour + 12*time.Hour)), "vor 2 Tagen"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := humanAgeDE(c.t); got != c.want {
				t.Errorf("humanAgeDE = %q, want %q", got, c.want)
			}
		})
	}
}

// backupHealth maps the classified status to the dashboard tile's tone; verify the
// enabled ok/stale/failed cases and the "not activated" fallback.
func TestBackupHealthTone(t *testing.T) {
	writeStatus := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "status.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	enabled := backup.New(backup.Options{EncKey: "not-a-real-secret"}, nil)
	recent := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	old := time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339)

	cases := []struct {
		name, body, wantTone string
	}{
		{"ok", `{"last_backup":"` + recent + `","ok":true,"size_bytes":1048576}`, "ok"},
		{"stale", `{"last_backup":"` + old + `","ok":true,"size_bytes":1048576}`, "warn"},
		{"failed", `{"last_backup":"` + recent + `","ok":false}`, "bad"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &Server{cfg: &config.Config{BackupStatusFile: writeStatus(t, c.body)}, backup: enabled}
			if got := s.currentBackupStatus(t.Context()).health().Tone; got != c.wantTone {
				t.Errorf("tone = %q, want %q", got, c.wantTone)
			}
		})
	}

	t.Run("not activated", func(t *testing.T) {
		s := &Server{cfg: &config.Config{}} // no backup service
		v := s.currentBackupStatus(t.Context()).health()
		if v.Tone != "warn" || v.Title != "Backups nicht aktiviert" {
			t.Errorf("got tone=%q title=%q, want warn / not-activated", v.Tone, v.Title)
		}
	})
}

func TestRequestReusesBackupStatusAndPropagatesCancellation(t *testing.T) {
	reads := 0
	s := &Server{cfg: &config.Config{}, backup: backup.New(backup.Options{EncKey: "test-key",
		SettingsFn: func(ctx context.Context) (backup.Settings, error) {
			reads++
			return backup.Settings{}, ctx.Err()
		}}, nil)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := withUserCache(httptest.NewRequestWithContext(ctx, "GET", "/admin/system", nil))
	for range 2 {
		st := s.currentBackupStatus(r.Context())
		if !st.SettingsUnavailable || st.health().Tone != "bad" {
			t.Fatalf("unavailable status = %+v", st)
		}
	}
	if reads != 1 {
		t.Fatalf("settings reads=%d; want one per request", reads)
	}
}

// The notification key must name the problem the header reports. A recorded
// rehearsal failure is not that problem while settings are unreadable or no
// schedule runs, so its dismissal must not hide those warnings.
func TestBackupNoticeIdentityFollowsHealth(t *testing.T) {
	last := time.Date(2026, 3, 1, 4, 5, 0, 0, time.UTC)
	tested := last.Add(-time.Hour)
	episode := func(state string) string { return state + ":" + strconv.FormatInt(last.Unix(), 10) }
	for _, tc := range []struct {
		name, title, key string
		st               backupStatus
	}{
		{"settings unreadable after a failed rehearsal", "Backup-Einstellungen nicht lesbar", episode("unknown"),
			backupStatus{Enabled: true, Configured: true, SettingsUnavailable: true, State: "unknown", LastBackup: last, RehearsalFailed: true, RestoreTested: tested}},
		{"schedules off after a failed rehearsal", "Backup-Zeitpläne deaktiviert", episode("none"),
			backupStatus{Enabled: true, State: "none", LastBackup: last, RehearsalFailed: true, RestoreTested: tested}},
		{"failed rehearsal", "Restore-Probe fehlgeschlagen", "rehearsal_failed:" + tested.Format(time.RFC3339Nano),
			backupStatus{Enabled: true, Configured: true, State: "ok", LastBackup: last, RehearsalFailed: true, RestoreTested: tested}},
		{"stale backup", "Backup veraltet", episode("stale"),
			backupStatus{Enabled: true, Configured: true, State: "stale", LastBackup: last}},
		{"backups not enabled", "Backups nicht aktiviert", "disabled",
			backupStatus{State: "none", RehearsalFailed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.st.health().Title; got != tc.title {
				t.Fatalf("health title %q, want %q", got, tc.title)
			}
			if got := tc.st.noticeIdentity(); got != tc.key {
				t.Fatalf("notice identity %q, want %q", got, tc.key)
			}
		})
	}
}
