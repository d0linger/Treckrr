package backup

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestVerifyS3ObjectTellsDifferenceFromFailure checks that only a stored object
// that was read and differs counts as damaged. The caller deletes and replaces
// that one; an object behind a failing connection must stay.
func TestVerifyS3ObjectTellsDifferenceFromFailure(t *testing.T) {
	const name = "treckrr-2026-12-22-030000.000000000Z.dump.enc"
	archive := []byte("verified local archive")
	var owner, stored string
	var headStatus, getStatus int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			fmt.Fprint(w, `<LocationConstraint>us-east-1</LocationConstraint>`)
			return
		}
		status := headStatus
		if r.Method == http.MethodGet {
			status = getStatus
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(stored)))
		w.Header().Set("Last-Modified", "Tue, 22 Dec 2026 03:00:00 GMT")
		w.Header().Set("ETag", `"0123456789abcdef0123456789abcdef"`)
		w.Header().Set("X-Amz-Meta-Treckrr-Installation", owner)
		if r.Method == http.MethodGet {
			fmt.Fprint(w, stored)
		}
	}))
	defer ts.Close()
	s := New(Options{S3: S3Options{
		Endpoint: strings.TrimPrefix(ts.URL, "http://"), Bucket: "test",
		AccessKey: "a", SecretKey: "b", Prefix: "site/",
	}}, nil)

	for _, tc := range []struct {
		label          string
		foreign        bool
		stored         string
		head, get      int
		ok, wantDiffer bool
	}{
		{label: "identical", stored: string(archive), head: 200, get: 200, ok: true},
		{label: "other bytes", stored: strings.Repeat("x", len(archive)), head: 200, get: 200, wantDiffer: true},
		{label: "other size", stored: "short", head: 200, get: 200, wantDiffer: true},
		{label: "refused head", stored: string(archive), head: 403, get: 200},
		{label: "refused read", stored: string(archive), head: 200, get: 403},
		{label: "foreign object", foreign: true, stored: "short", head: 200, get: 200},
	} {
		owner, stored, headStatus, getStatus = s.s3InstallationID(), tc.stored, tc.head, tc.get
		if tc.foreign {
			owner = "someone else"
		}
		err := s.verifyS3Object(t.Context(), name, int64(len(archive)), sha256.Sum256(archive))
		if (err == nil) != tc.ok || errors.Is(err, errS3Differs) != tc.wantDiffer {
			t.Errorf("%s: err=%v, want ok=%t differs=%t", tc.label, err, tc.ok, tc.wantDiffer)
		}
	}
}
