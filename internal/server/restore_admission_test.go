package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/d0linger/treckrr/internal/backup"
	"github.com/d0linger/treckrr/internal/models"
)

func TestRestoreAdmissionAndStickyFailure(t *testing.T) {
	for _, success := range []bool{false, true} {
		s := &Server{}
		finish, err := s.beginRestore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.beginRestore(t.Context()); err == nil {
			t.Fatal("concurrent restore admitted")
		}
		if !s.maintenance.Load() {
			t.Fatal("second restore cleared maintenance")
		}
		finish(success)
		if s.maintenance.Load() == success {
			t.Fatalf("maintenance state after success=%v", success)
		}
		if !s.activity.TryLock() {
			t.Fatal("activity lock leaked")
		}
		s.activity.Unlock()
	}
}

type unreadBackupBody struct{ read bool }

func (b *unreadBackupBody) Read([]byte) (int, error) {
	b.read = true
	return 0, errors.New("must not read")
}
func (*unreadBackupBody) Close() error { return nil }

func TestBusyBackupRejectedBeforeReadingBody(t *testing.T) {
	s := testServer()
	s.backup = backup.New(backup.Options{}, nil)
	_, release, err := s.backup.AcquireWork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	body := &unreadBackupBody{}
	s.policy.policy.RequireAdmin, s.policy.at, s.policy.ok = true, time.Now(), true
	for name, tc := range map[string]struct {
		user     models.User
		status   int
		location string
	}{
		"busy": {models.User{TotpEnabled: true}, http.StatusServiceUnavailable, ""},
		// These may not use the page yet, so they do not get to the backup work.
		"password to change":   {models.User{TotpEnabled: true, MustChangePassword: true}, http.StatusSeeOther, "/account/password"},
		"second factor to add": {models.User{}, http.StatusSeeOther, mfaSetupURL},
	} {
		tc.user.IsAdmin, tc.user.Role = true, models.RoleAdmin
		req := httptest.NewRequest(http.MethodPost, "/admin/backup/validate", body)
		req = req.WithContext(context.WithValue(req.Context(), userCacheKey, &userCache{user: &tc.user, done: true}))
		w := httptest.NewRecorder()
		s.limitBody(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("busy handler reached") })).ServeHTTP(w, req)
		if w.Code != tc.status || w.Header().Get("Location") != tc.location || body.read {
			t.Errorf("%s: status=%d location=%q body read=%v", name, w.Code, w.Header().Get("Location"), body.read)
		}
	}
}

func TestRestoreWaitsForBackgroundAndCancellationReopensGate(t *testing.T) {
	s := &Server{}
	entered, leave, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { defer close(done); s.Background(t.Context(), func() { close(entered); <-leave }) }()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := s.beginRestore(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("active job was not drained: %v", err)
	}
	if s.maintenance.Load() {
		t.Fatal("canceled drain left maintenance enabled before restore")
	}
	close(leave)
	<-done
	finish, err := s.beginRestore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	called := false
	s.Background(t.Context(), func() { called = true })
	if called {
		t.Fatal("background work entered maintenance")
	}
	finish(true)
}

// TestRestoreCancelsAndDrainsRegisteredBackgroundTask verifies exclusive restore
// admission waits for cancellable maintenance work to exit.
func TestRestoreCancelsAndDrainsRegisteredBackgroundTask(t *testing.T) {
	s := &Server{}
	started := make(chan struct{})
	exited := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.BackgroundTask(t.Context(), func(ctx context.Context) {
			defer close(exited)
			close(started)
			<-ctx.Done()
		})
	}()
	<-started
	finish, err := s.beginRestore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	default:
		t.Fatal("restore acquired lease before background task drained")
	}
	// The task must have exited, but its caller's deferred cleanup can still
	// be waiting for a scheduler turn after BackgroundTask releases its lease.
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("background task caller did not finish")
	}
	finish(true)
}

// TestFailClosedCancelsBackgroundAndReadiness verifies lease loss stops work and
// permanently removes the instance from readiness.
func TestFailClosedCancelsBackgroundAndReadiness(t *testing.T) {
	s := &Server{}
	canceled := make(chan struct{})
	go s.BackgroundTask(t.Context(), func(ctx context.Context) {
		<-ctx.Done()
		close(canceled)
	})
	for i := 0; i < 100; i++ {
		s.backgroundMu.Lock()
		registered := len(s.backgroundTasks) == 1
		s.backgroundMu.Unlock()
		if registered {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.FailClosed()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("fail-closed did not cancel background work")
	}
	if !s.maintenance.Load() {
		t.Fatal("fail-closed left readiness enabled")
	}
	if !s.leaseLost.Load() {
		t.Fatal("fail-closed did not record irreversible lease loss")
	}
}

// TestLeaseLossSurvivesRestoreCleanup verifies neither successful completion nor
// a canceled restore drain can reopen traffic after the application lease dies.
func TestLeaseLossSurvivesRestoreCleanup(t *testing.T) {
	t.Run("successful finish", func(t *testing.T) {
		s := &Server{}
		finish, err := s.beginRestore(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		s.FailClosed()
		finish(true)
		if !s.leaseLost.Load() || !s.maintenanceActive() {
			t.Fatal("successful restore finish cleared lease-loss gate")
		}
	})

	t.Run("canceled drain", func(t *testing.T) {
		s := &Server{}
		s.activity.RLock()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := s.beginRestore(ctx)
			done <- err
		}()
		for i := 0; i < 1000 && !s.maintenance.Load(); i++ {
			time.Sleep(time.Millisecond)
		}
		if !s.maintenance.Load() {
			s.activity.RUnlock()
			cancel()
			t.Fatal("restore did not enter maintenance")
		}
		s.FailClosed()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled restore = %v", err)
		}
		s.activity.RUnlock()
		if !s.leaseLost.Load() || !s.maintenanceActive() {
			t.Fatal("restore error path cleared lease-loss gate")
		}
	})
}

func TestRestoreLeaseFailureIsFailClosed(t *testing.T) {
	s := &Server{}
	s.SetRestoreLease(func(context.Context) (func() error, error) { return nil, errors.New("another instance") })
	if _, err := s.beginRestore(t.Context()); err == nil || s.maintenance.Load() {
		t.Fatalf("acquire failure: %v", err)
	}
	s.SetRestoreLease(func(context.Context) (func() error, error) {
		return func() error { return errors.New("connection lost") }, nil
	})
	finish, err := s.beginRestore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	finish(true)
	if !s.maintenance.Load() {
		t.Fatal("failed release reopened traffic")
	}
}

func TestRestoreRequestDrainsItsPreflightWithoutSelfDeadlock(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/admin/backup/restore", nil)
	s.maintenanceGate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.activity.TryLock() {
			s.activity.Unlock()
			t.Fatal("restore preflight was outside the drain gate")
		}
		finish, err := s.beginRestore(r.Context())
		if err != nil {
			t.Fatalf("restore could not upgrade its own admission: %v", err)
		}
		finish(true)
	})).ServeHTTP(httptest.NewRecorder(), req)
	if !s.activity.TryLock() {
		t.Fatal("read admission leaked")
	}
	s.activity.Unlock()
}

func TestMaintenanceExemptRoutesNeverResolveSessions(t *testing.T) {
	s := &Server{} // no config/store: any attempt to resolve a cookie would panic
	for _, path := range []string{"/livez", "/static/css/app.css"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "restored-session"})
		s.userCacheMW(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if s.currentUser(r) != nil {
				t.Fatal("DB-free route resolved a user")
			}
		})).ServeHTTP(httptest.NewRecorder(), req)
	}
}
