package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/d0linger/treckrr/internal/config"
)

// TestNewerRelease compares release tags and never claims an update for a
// development build.
func TestNewerRelease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		current, latest string
		newer, known    bool
	}{
		{"v1.4.2", "v1.5.0", true, true},
		{"v1.4.2", "1.4.10", true, true},
		{"v1.4.2", "v1.4.2", false, true},
		{"v1.5.0", "v1.4.9", false, true},
		{"v2.0.0-rc1", "v2.0.0", true, true},
		{"v2.0.0-rc1", "v1.9.0", false, true},
		{"dev", "v9.9.9", false, false},
		{"abc1234567*", "v1.0.0", false, false},
		{"v1.4.2", "latest", false, false},
		{"v1.4.2", "v2.0.0-rc1", false, false},
		// What Go calls a build of a commit without a tag, or with local changes.
		{"v0.0.0-20261224150405-0a1b2c3d4e5f+dirty", "v1.0.0", false, false},
		{"v1.4.3-0.20261224150405-0a1b2c3d4e5f", "v1.4.2", false, false},
		{"v1.4.2+dirty", "v1.4.2", false, false},
	} {
		if newer, known := newerRelease(tc.current, tc.latest); newer != tc.newer || known != tc.known {
			t.Errorf("newerRelease(%q, %q) = %v, %v, want %v, %v", tc.current, tc.latest, newer, known, tc.newer, tc.known)
		}
	}
}

// TestUpdateLine never calls a build current that could not be compared.
func TestUpdateLine(t *testing.T) {
	previous := releaseVersion
	t.Cleanup(func() { releaseVersion = previous })
	for current, want := range map[string]systemCheck{
		"v1.4.2":      {Value: "Neue Version v1.5.0 verfügbar", Tone: "warn"},
		"v1.5.0":      {Value: "aktuell (neueste Veröffentlichung v1.5.0)", Tone: "ok"},
		"dev-0a1b2c3": {Value: "nicht vergleichbar mit der neuesten Veröffentlichung v1.5.0", Tone: "ok"},
	} {
		releaseVersion = current
		s := &Server{cfg: &config.Config{UpdateCheck: true}}
		s.updates.latest, s.updates.url = "v1.5.0", "https://example.invalid/release"
		want.Area, want.Label, want.Href = "Betrieb", "Update-Hinweis", s.updates.url
		if got := s.updateStatus().check(); got != want {
			t.Errorf("%s: %+v, want %+v", current, got, want)
		}
	}
}

// TestCheckForUpdate reads a release feed once per interval, ignores drafts
// and pre-releases, keeps errors visible and stays silent when switched off.
func TestCheckForUpdate(t *testing.T) {
	calls := 0
	body := `{"tag_name":"v9.0.0","html_url":"https://example.invalid/release","published_at":"2026-10-01T10:00:00Z"}`
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("User-Agent") != "Treckrr-update-check" {
			t.Errorf("unexpected user agent %q", r.Header.Get("User-Agent"))
		}
		_, _ = w.Write([]byte(body))
	}))
	defer feed.Close()

	off := &Server{cfg: &config.Config{UpdateCheckURL: feed.URL}}
	off.CheckForUpdate(context.Background())
	if calls != 0 || off.updateStatus().Enabled {
		t.Fatal("update check ran although UPDATE_CHECK is off")
	}

	previous := releaseVersion
	releaseVersion = "v1.4.2"
	t.Cleanup(func() { releaseVersion = previous })
	s := &Server{cfg: &config.Config{UpdateCheck: true, UpdateCheckURL: feed.URL}}
	s.CheckForUpdate(context.Background())
	s.CheckForUpdate(context.Background())
	if calls != 1 {
		t.Fatalf("feed called %d times within one interval, want 1", calls)
	}
	v := s.updateStatus()
	if !v.Newer || v.Latest != "v9.0.0" || v.URL != "https://example.invalid/release" || v.Current != "v1.4.2" {
		t.Fatalf("status %+v", v)
	}

	for name, doc := range map[string]string{
		"draft":      `{"tag_name":"v9.1.0","draft":true}`,
		"prerelease": `{"tag_name":"v9.1.0","prerelease":true}`,
		"garbage":    `not json`,
	} {
		body = doc
		fresh := &Server{cfg: &config.Config{UpdateCheck: true, UpdateCheckURL: feed.URL}}
		fresh.CheckForUpdate(context.Background())
		if got := fresh.updateStatus(); got.Newer || got.Error == "" {
			t.Errorf("%s: status %+v, want an error and no update", name, got)
		}
	}
}
