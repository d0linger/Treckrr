package backup

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
	_ "time/tzdata"
)

func TestCheckSchedule(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name, cron string
		last       time.Time
		failed     bool
		want       string
	}{
		{"daily current", "0 3 * * *", now.Add(-7 * time.Hour), false, "ok"},
		{"daily late", "0 3 * * *", now.Add(-31 * time.Hour), false, "stale"},
		{"weekly current", "0 3 * * 2", now.Add(-5 * 24 * time.Hour), false, "ok"},
		{"weekly late", "0 3 * * 0", now.Add(-9 * 24 * time.Hour), false, "stale"},
		{"hourly grace", "0 * * * *", now.Add(-time.Hour), false, "ok"},
		{"hourly late", "0 * * * *", now.Add(-2 * time.Hour), false, "stale"},
		{"future untrusted", "0 3 * * *", now.Add(time.Hour), false, "stale"},
		{"never", "0 3 * * *", time.Time{}, false, "never"},
		{"first failed", "0 3 * * *", time.Time{}, true, "failed"},
		{"disabled", "", time.Time{}, true, "disabled"},
		{"invalid", "broken", now, false, "invalid"},
		{"failed", "0 3 * * *", now, true, "failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := CheckSchedule(tt.cron, tt.last, tt.failed, now)
			if h.State != tt.want {
				t.Fatalf("state=%s want %s (%+v)", h.State, tt.want, h)
			}
		})
	}
}

func TestCheckScheduleDSTAndDeadline(t *testing.T) {
	t.Parallel()
	loc, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		t.Fatal(err)
	}
	// JSON timestamps retain an offset, not an IANA zone. Scheduling must still
	// use the scheduler's current local zone over the spring DST transition.
	last := time.Date(2026, 3, 28, 3, 0, 0, 0, loc).UTC()
	now := time.Date(2026, 3, 29, 4, 0, 0, 0, loc)
	h := CheckSchedule("0 3 * * *", last, false, now)
	want := time.Date(2026, 3, 29, 3, 0, 0, 0, loc)
	if !h.Expected.Equal(want) || h.State != "ok" {
		t.Fatalf("DST health=%+v", h)
	}
	if got := CheckSchedule("0 3 * * *", last, false, h.Deadline); got.State != "ok" {
		t.Fatal(got)
	}
	if got := CheckSchedule("0 3 * * *", last, false, h.Deadline.Add(time.Nanosecond)); got.State != "stale" {
		t.Fatal(got)
	}
}

func TestUnreadableRetentionSkipsBackup(t *testing.T) {
	want := errors.New("settings unavailable")
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	s := New(Options{EncKey: "test-key", Dir: dir, StatusFile: path, SettingsFn: func(context.Context) (Settings, error) {
		return Settings{VolumeKeep: 1, VolumeCron: "* * * * *"}, want
	}}, nil)
	s.tick(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, run := range []func(context.Context) error{s.RunScheduled, s.ManualVolume} {
		if err := run(t.Context()); !errors.Is(err, want) {
			t.Fatalf("got %v, want settings error", err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected backup status: %v", err)
	}
}

func TestLastSuccessfulS3SurvivesFailedAttempt(t *testing.T) {
	last := time.Now().Add(-24 * time.Hour).UTC()
	dir := t.TempDir()
	s := newFakeS3Service(t, &fakeS3{}, Options{
		Dir: dir, EncKey: "test-key", StatusFile: filepath.Join(dir, "status.json"),
	})
	if err := s.updateStatus(func(st *Status) {
		ok := true
		st.LastS3, st.S3OK = last, &ok // legacy status with no last_s3_success
	}); err != nil {
		t.Fatal(err)
	}
	// Interrupt the first post-upgrade run before any S3 result was written.
	if err := s.markDestinationFailed("s3"); err != nil {
		t.Fatal(err)
	}
	assertFailed := func() Status {
		t.Helper()
		st := s.readStatus()
		if !st.LastS3Success.Equal(last) || st.S3OK == nil || *st.S3OK {
			t.Fatalf("failure status lost the previous success: %+v", st)
		}
		state, err := s.loadSchedulerState(t.Context(), st)
		if err != nil || !state.s3Last.Equal(last) {
			t.Fatalf("scheduler success clock = %v, error = %v", state.s3Last, err)
		}
		return st
	}
	assertFailed()
	// Both scheduled and manual S3-only runs may fail before uploading.
	t.Setenv("PATH", t.TempDir())
	if err := s.runS3Mirror(t.Context(), 1); err == nil {
		t.Fatal("scheduled S3 backup succeeded without pg_dump")
	}
	if st := assertFailed(); !st.LastS3.After(last) {
		t.Fatalf("scheduled attempt did not update its own clock: %+v", st)
	}
	if err := s.updateStatus(func(st *Status) { st.setS3Result(true, last) }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ManualS3(t.Context()); err == nil {
		t.Fatal("manual S3 backup succeeded without pg_dump")
	}
	if st := assertFailed(); !st.LastS3.After(last) {
		t.Fatalf("manual attempt did not update its own clock: %+v", st)
	}
}
