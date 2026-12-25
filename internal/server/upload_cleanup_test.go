package server

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// TestLargeUploadLeavesNoTempFile checks that the part of an upload that Go
// parks in the temp directory is gone after the request, no matter which layer
// parsed the form. Production keeps /tmp in memory, so a leftover backup would
// take that space until the next restart.
func TestLargeUploadLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir) // the same on Windows
	s := testServer()
	session := &http.Cookie{Name: sessionCookie, Value: "session"}
	probe := httptest.NewRequest(http.MethodGet, "/", nil)
	probe.AddCookie(session)
	token := s.csrfToken(probe)

	for _, tc := range []struct {
		name, header, field, query string
		status                     int
	}{
		{"token in the form", "", token, "", http.StatusOK},
		{"token in the header", token, "", "", http.StatusOK},
		{"refused token", "", "wrong", "", http.StatusForbidden},
		// Go stores the files and then reports the address.
		{"unreadable address", token, "", "?%zz", http.StatusBadRequest},
	} {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		_ = form.WriteField(csrfFieldName, tc.field)
		file, _ := form.CreateFormFile("file", "backup.dump.enc")
		_, _ = file.Write(bytes.Repeat([]byte("x"), 44<<20))
		_ = form.Close()

		var parked int
		handler := s.csrf(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Later middleware passes on a copy of the request, as here.
			r = r.WithContext(r.Context())
			cleanup, err := parseUpload(r)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer cleanup()
			entries, _ := os.ReadDir(dir)
			parked = len(entries)
			upload, _, err := r.FormFile("file")
			if err != nil {
				t.Fatal(err)
			}
			defer upload.Close()
			if n, _ := io.Copy(io.Discard, upload); n != 44<<20 {
				t.Errorf("%s: read %d bytes", tc.name, n)
			}
		}))
		req := httptest.NewRequest(http.MethodPost, "/admin/backup/validate"+tc.query, &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.AddCookie(session)
		if tc.header != "" {
			req.Header.Set(csrfHeaderName, tc.header)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s: status %d, want %d", tc.name, rec.Code, tc.status)
		}
		if tc.status == http.StatusOK && parked == 0 {
			t.Fatalf("%s: the upload was not parked on disk, so this test proves nothing", tc.name)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: %d temp files left", tc.name, len(left))
		}
	}
}
