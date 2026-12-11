package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/d0linger/treckrr/internal/store"
)

// feedbackResult accepts only the statuses produced by the public feedback forms.
func feedbackResult(r *http.Request) string {
	switch result := r.URL.Query().Get("feedback"); result {
	case "confirmed", "disputed":
		return result
	default:
		return ""
	}
}

// lookupFailed answers a failed store lookup by its cause and reports whether
// there was one: a row that does not exist is a 404, anything else is logged
// and answered as a server error. A database fault must not look like a
// missing page.
func (s *Server) lookupFailed(w http.ResponseWriter, r *http.Request, what string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	default:
		s.serverError(w, what, err)
	}
	return true
}

// shareQRKey names a freshly created link in the URL of its QR image without
// revealing it: a prefix of the token's hash.
func shareQRKey(token string) string { return store.HashToken(token)[:16] }

// shareQRToken returns the link held by a QR cookie, but only to the page
// that displays this link: the image URL has to name it. A link created in
// another tab replaces the cookie and must not be drawn beside this page's
// URL, where it would hand one neighbor's access to another.
func (s *Server) shareQRToken(r *http.Request, cookie string) (string, bool) {
	c, err := s.cookie(r, cookie)
	if err != nil || c.Value == "" || len(c.Value) > maxBelegShareTokenLen {
		return "", false
	}
	if r.URL.Query().Get("link") != shareQRKey(c.Value) {
		return "", false
	}
	return c.Value, true
}

// onceCookieToken returns the raw token of a show-once cookie when owns
// confirms that it belongs to the page being rendered, and only then clears
// the cookie. Another account's page that happens to load first must not
// swallow a link that was just created; an unclaimed cookie expires on its own
// within a minute.
func (s *Server) onceCookieToken(w http.ResponseWriter, r *http.Request, name string, owns func(token string) (bool, error)) (string, error) {
	c, err := s.cookie(r, name)
	if err != nil || c.Value == "" || len(c.Value) > maxBelegShareTokenLen {
		return "", nil
	}
	ok, err := owns(c.Value)
	if err != nil || !ok {
		return "", err
	}
	s.setCookie(w, r, &http.Cookie{Name: name, Value: "", MaxAge: -1})
	return c.Value, nil
}

// resolvePortalShare applies the same bounded, rate-limited token resolution to
// every public portal action. Only token hashes ever reach the store.
func (s *Server) resolvePortalShare(w http.ResponseWriter, r *http.Request) (shareID, neighborID, yearID, invoiceID int64, token string, ok bool) {
	token = r.PathValue("token")
	if token == "" || len(token) > maxBelegShareTokenLen {
		s.notFound(w, r)
		return
	}
	clientIP := s.clientIP(r)
	if s.logins.shareBlocked(r.Context(), clientIP) {
		s.notFound(w, r)
		return
	}
	// Legacy HMAC links encode an account, not a document. Their origin cannot
	// be proved after storno/reissue, so never retarget them to a new invoice.
	if strings.Contains(token, ".") {
		s.logins.shareMiss(r.Context(), clientIP)
		s.notFound(w, r)
		return
	}
	var err error
	shareID, neighborID, yearID, invoiceID, ok, err = s.store.ResolveInvoiceBelegShareAccess(r.Context(), store.HashToken(token))
	if err != nil {
		s.serverError(w, "portal: resolve", err)
		return 0, 0, 0, 0, token, false
	}
	if !ok {
		s.logins.shareMiss(r.Context(), clientIP)
		s.notFound(w, r)
		return 0, 0, 0, 0, token, false
	}
	if !s.admitShareHit(w, r, "beleg", store.HashToken(token)) {
		return 0, 0, 0, 0, token, false
	}
	// Like the portal and statement pages: the path is the credential, so no
	// page or download reached through it may hand it on as a Referer.
	w.Header().Set("Referrer-Policy", "no-referrer")
	return
}

// handleSharedInvoicePDF serves the immutable invoice through the same
// revocable portal credential and records the download event.
func (s *Server) handleSharedInvoicePDF(w http.ResponseWriter, r *http.Request) {
	shareID, neighborID, yearID, invoiceID, _, ok := s.resolvePortalShare(w, r)
	if !ok {
		return
	}
	iv, err := s.store.GetInvoiceDocument(r.Context(), invoiceID)
	if err != nil || iv.Content == nil || iv.Status != "issued" || iv.Kind != "invoice" || iv.NeighborID != neighborID || iv.BillingYearID != yearID {
		s.notFound(w, r)
		return
	}
	view, err := s.loadInvoiceDocumentView(r.Context(), iv)
	if err != nil {
		s.invoiceRequestError(w, r, err)
		return
	}
	blob, err := s.documents().invoicePDF(view)
	if err != nil {
		s.serverError(w, "portal pdf", err)
		return
	}
	if err := s.store.RecordBelegShareEvent(r.Context(), shareID, neighborID, yearID, "download"); err != nil {
		s.serverError(w, "portal pdf event", err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="Rechnung_`+sanitizeFilename(iv.Number)+`.pdf"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(blob)
}

// handlePortalFeedback records communication against the immutable snapshot;
// it never edits bookings, ledger entries or invoice values.
func (s *Server) handlePortalFeedback(w http.ResponseWriter, r *http.Request) {
	shareID, neighborID, yearID, invoiceID, token, ok := s.resolvePortalShare(w, r)
	if !ok {
		return
	}
	if shareID == 0 { // legacy links have no revocable row to bind a response to
		s.notFound(w, r)
		return
	}
	feedback, ok := s.invoiceFeedbackFromForm(w, r)
	if !ok {
		return
	}
	iv, err := s.store.GetInvoiceDocument(r.Context(), invoiceID)
	if err != nil || iv.Content == nil || iv.Status != "issued" || iv.Kind != "invoice" || iv.NeighborID != neighborID || iv.BillingYearID != yearID {
		s.notFound(w, r)
		return
	}
	position, ok := feedback.linePosition(w, s, iv)
	if !ok {
		return
	}
	err = s.store.CreateBelegFeedback(r.Context(), shareID, iv.ID, neighborID, yearID,
		iv.Content.Hash, feedback.Status, position, feedback.Message)
	if !s.feedbackStored(w, r, "portal feedback", err) {
		return
	}
	redirect(w, r, "/s/portal/"+token+"?feedback="+feedback.Status)
}

func (s *Server) handleSharedInvoiceEpcQR(w http.ResponseWriter, r *http.Request) {
	_, neighborID, yearID, invoiceID, _, ok := s.resolvePortalShare(w, r)
	if !ok {
		return
	}
	iv, err := s.store.GetInvoiceDocument(r.Context(), invoiceID)
	if err != nil || iv.Status != "issued" || iv.Kind != "invoice" ||
		iv.NeighborID != neighborID || iv.BillingYearID != yearID {
		s.notFound(w, r)
		return
	}
	s.writeInvoiceEpcQR(w, r, iv)
}
