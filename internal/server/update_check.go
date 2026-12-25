package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// releaseVersion is the release this binary was built as. The Dockerfile sets
// it from the git tag through -ldflags; local builds keep "".
var releaseVersion = ""

// updateCheckInterval spaces the optional release lookups; the maintenance
// tick runs more often and simply skips until the interval has passed.
const updateCheckInterval = 24 * time.Hour

// updateState holds the latest release lookup in memory only.
type updateState struct {
	mu        sync.Mutex
	attempted time.Time
	checked   time.Time
	latest    string
	url       string
	published time.Time
	err       string
}

// updateView is what the system page shows about releases.
type updateView struct {
	Enabled   bool
	Current   string
	Latest    string
	URL       string
	Published time.Time
	Checked   time.Time
	Newer     bool
	// Comparable is false when one of the two is no release, for example in a
	// development build.
	Comparable bool
	Error      string
}

// check is the line about updates on the system page.
func (v updateView) check() systemCheck {
	line := systemCheck{Area: "Betrieb", Label: "Update-Hinweis", Tone: "ok"}
	switch {
	case !v.Enabled:
		line.Value = "aus (UPDATE_CHECK=true schaltet ihn ein)"
	case v.Error != "":
		line.Value, line.Tone = "Abfrage fehlgeschlagen: "+v.Error, "warn"
	case v.Latest == "":
		line.Value = "noch nicht abgefragt"
	case !v.Comparable:
		line.Value, line.Href = "nicht vergleichbar mit der neuesten Veröffentlichung "+v.Latest, v.URL
	case v.Newer:
		line.Value, line.Tone, line.Href = "Neue Version "+v.Latest+" verfügbar", "warn", v.URL
	default:
		line.Value, line.Href = "aktuell (neueste Veröffentlichung "+v.Latest+")", v.URL
	}
	return line
}

var (
	// releaseTag matches "v1.2.3" and a pre-release of it, "v1.2.3-rc1".
	releaseTag = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?$`)
	// untagged matches the end of the version that Go gives a build of a commit
	// without a tag: "v0.0.0-20261224150405-0a1b2c3d4e5f".
	untagged = regexp.MustCompile(`\d{14}-[0-9a-f]{12}$`)
)

// parseRelease reads the three numbers of a release, and whether it is a
// pre-release. A build of anything else has no place in the order of releases.
func parseRelease(version string) (number [3]int, pre, ok bool) {
	m := releaseTag.FindStringSubmatch(strings.TrimSpace(version))
	if m == nil || untagged.MatchString(m[4]) {
		return number, false, false
	}
	for i := range number {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return number, false, false
		}
		number[i] = n
	}
	return number, m[4] != "", true
}

// newerRelease reports whether latest comes after current, and whether the two
// can be compared at all.
func newerRelease(current, latest string) (newer, known bool) {
	c, preC, okC := parseRelease(current)
	l, preL, okL := parseRelease(latest)
	if !okC || !okL || preL {
		return false, false
	}
	order := slices.Compare(l[:], c[:])
	return order > 0 || order == 0 && preC, true
}

// CheckForUpdate looks up the newest release at most once per interval when
// UPDATE_CHECK is on. It sends nothing but the request itself and stores only
// the tag, link and date in memory.
func (s *Server) CheckForUpdate(ctx context.Context) {
	if s.cfg == nil || !s.cfg.UpdateCheck {
		return
	}
	s.updates.mu.Lock()
	if time.Since(s.updates.attempted) < updateCheckInterval {
		s.updates.mu.Unlock()
		return
	}
	s.updates.attempted = time.Now()
	s.updates.mu.Unlock()

	tag, link, published, err := fetchLatestRelease(ctx, s.cfg.UpdateCheckURL)
	s.updates.mu.Lock()
	defer s.updates.mu.Unlock()
	if err != nil {
		s.updates.err = err.Error()
		slog.Warn("update check failed", "err", sanitizeLog(err.Error()))
		return
	}
	s.updates.err = ""
	s.updates.checked, s.updates.latest, s.updates.url, s.updates.published = time.Now(), tag, link, published
}

// fetchLatestRelease reads a GitHub-style "latest release" document.
func fetchLatestRelease(ctx context.Context, url string) (tag, link string, published time.Time, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", time.Time{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Treckrr-update-check")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G107: operator-configured https URL, validated at startup
	if err != nil {
		return "", "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", time.Time{}, fmt.Errorf("release feed answered %d", resp.StatusCode)
	}
	var doc struct {
		TagName     string    `json:"tag_name"`
		HTMLURL     string    `json:"html_url"`
		PublishedAt time.Time `json:"published_at"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return "", "", time.Time{}, fmt.Errorf("release feed unreadable: %w", err)
	}
	if doc.Draft || doc.Prerelease || doc.TagName == "" {
		return "", "", time.Time{}, fmt.Errorf("release feed has no stable release")
	}
	if !strings.HasPrefix(doc.HTMLURL, "https://") {
		doc.HTMLURL = ""
	}
	return doc.TagName, doc.HTMLURL, doc.PublishedAt, nil
}

// updateStatus summarizes the in-memory lookup for the system page.
func (s *Server) updateStatus() updateView {
	v := updateView{Current: buildLabel()}
	if s.cfg == nil || !s.cfg.UpdateCheck {
		return v
	}
	s.updates.mu.Lock()
	defer s.updates.mu.Unlock()
	v.Enabled = true
	v.Latest, v.URL, v.Published, v.Checked, v.Error = s.updates.latest, s.updates.url, s.updates.published, s.updates.checked, s.updates.err
	v.Newer, v.Comparable = newerRelease(v.Current, v.Latest)
	return v
}
