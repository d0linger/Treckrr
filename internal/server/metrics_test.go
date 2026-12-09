package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" sql driver

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/config"
	"github.com/d0linger/treckrr/internal/store"
)

func TestHandleMetricsBackupStatus(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://u:p@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	failure := false
	for _, tc := range []struct {
		name    string
		when    time.Time
		wantAge bool
	}{
		{name: "missing timestamp"},
		{name: "future timestamp", when: time.Now().Add(time.Hour)},
		{name: "valid timestamp", when: time.Now().Add(-time.Hour), wantAge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			data, err := json.Marshal(backup.Status{
				LastBackup: tc.when, RestoreTested: tc.when, S3OK: &failure,
				LastS3: time.Now(), LastS3Success: tc.when,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			s := &Server{cfg: &config.Config{MetricsToken: "tok", BackupStatusFile: path},
				store: store.New(db, "k"), started: time.Now()}
			r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			r.Header.Set("Authorization", "Bearer tok")
			w := httptest.NewRecorder()
			s.handleMetrics(w, r)
			body := w.Body.String()
			if !strings.Contains(body, "\ntreckrr_backup_s3_ok 0\n") {
				t.Error("missing failed S3 gauge")
			}
			wantS3Success := "0"
			if tc.wantAge {
				wantS3Success = "1"
			}
			if !strings.Contains(body, "\ntreckrr_backup_s3_has_success "+wantS3Success+"\n") {
				t.Errorf("want S3 success gauge %s after a failed attempt", wantS3Success)
			}
			for _, metric := range []string{"treckrr_backup_age_seconds", "treckrr_backup_restore_tested_age_seconds"} {
				present := false
				for _, line := range strings.Split(body, "\n") {
					if raw, ok := strings.CutPrefix(line, metric+" "); ok {
						present = true
						age, err := strconv.ParseFloat(raw, 64)
						if err != nil || age < 0 || age > 7200 {
							t.Errorf("invalid age metric %s: %s", metric, raw)
						}
					}
				}
				if present != tc.wantAge {
					t.Errorf("%s present = %v, want %v", metric, present, tc.wantAge)
				}
			}
		})
	}
}

func TestMetricsAuthorized(t *testing.T) {
	s := &Server{cfg: &config.Config{MetricsToken: "s3cret-token"}}
	cases := []struct {
		name, header string
		want         bool
	}{
		{"no header", "", false},
		{"wrong scheme", "Basic s3cret-token", false},
		{"wrong token", "Bearer nope", false},
		{"correct", "Bearer s3cret-token", true},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if c.header != "" {
			r.Header.Set("Authorization", c.header)
		}
		if got := s.metricsAuthorized(r); got != c.want {
			t.Errorf("%s: metricsAuthorized = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestHandleMetrics(t *testing.T) {
	// sql.Open is lazy — no connection is made, so DBStats() returns zeroed pool
	// stats and the handler renders without a live database.
	db, err := sql.Open("pgx", "postgres://u:p@127.0.0.1:1/none")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	s := &Server{cfg: &config.Config{MetricsToken: "tok"}, store: store.New(db, "k"), started: time.Now()}

	// Unauthorized → 401.
	w := httptest.NewRecorder()
	s.handleMetrics(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: status = %d, want 401", w.Code)
	}

	// Authorized → 200 with the expected exposition lines.
	w = httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	r.Header.Set("Authorization", "Bearer tok")
	s.handleMetrics(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("authorized: status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"treckrr_build_info", "treckrr_uptime_seconds", "go_goroutines", "treckrr_db_connections_open"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing metric %q", want)
		}
	}
}

func TestScheduledBackupMetricsWithoutStatus(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://u:p@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		name, cron, content string
		wantSchedule        string
	}{
		{"missing", "0 3 * * *", "", "1"},
		{"malformed", "0 3 * * *", "not JSON", "1"},
		{"null", "0 3 * * *", "null", "1"},
		{"disabled", "", "", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			if tc.content != "" {
				if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s := &Server{cfg: &config.Config{MetricsToken: "token", BackupStatusFile: path, BackupRehearseCron: tc.cron, BackupRehearseURL: "scratch"},
				backup: backup.New(backup.Options{EncKey: "test-key", SettingsFn: func(context.Context) (backup.Settings, error) {
					return backup.Settings{VolumeCron: tc.cron}, nil
				}}, nil), store: store.New(db, "k"), started: time.Now()}
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			req.Header.Set("Authorization", "Bearer token")
			w := httptest.NewRecorder()
			s.handleMetrics(w, req)
			for _, line := range []string{"treckrr_backup_configured 0", "treckrr_backup_volume_scheduled " + tc.wantSchedule, "treckrr_backup_volume_has_success 0",
				"treckrr_backup_rehearsal_scheduled " + tc.wantSchedule, "treckrr_backup_rehearsal_has_success 0", "treckrr_backup_s3_scheduled 0"} {
				if !strings.Contains(w.Body.String(), "\n"+line+"\n") {
					t.Errorf("missing metric %q", line)
				}
			}
		})
	}
}
