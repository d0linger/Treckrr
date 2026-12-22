package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/web"
)

// pageData is the map passed to templates. Handlers add page-specific keys.
type pageData map[string]any

// newPage returns page data pre-filled with common fields (user, flash, nav).
func (s *Server) newPage(w http.ResponseWriter, r *http.Request, title, active string) pageData {
	u := userFromCtx(r)
	p := pageData{
		"Title":    title,
		"Active":   active,
		"User":     u,
		"BasePath": r.URL.Path,
		"Theme":    s.themeFromCookie(r),
		"CSRF":     s.csrfToken(r),
	}
	// Backup-health dot in the header, for everyone who can act on it (admins +
	// Erfasser, never Nur-Leser). Cheap status-file read; the template decides
	// what each role sees (admins get the manage link).
	if u != nil && u.CanWrite() {
		p["BackupHealth"] = s.currentBackupStatus(r.Context()).health()
		// Requests from the neighbor portal that wait for an answer.
		if count, err := s.store.OpenPortalRequestCount(r.Context()); err == nil {
			p["OpenPortalRequests"] = count
		}
	}
	if u != nil {
		policy, _ := s.securityPolicy(r.Context()) // auth middleware already enforces successful policy reads
		if deadline, applies := policy.Deadline(*u); applies {
			p["MFADeadline"] = deadline
			p["MFAOverdue"] = !time.Now().Before(deadline)
		}
		if count, err := s.store.UnreadNotificationCount(r.Context(), u.ID); err == nil {
			p["UnreadNotifications"] = count
		}
	}
	if u != nil && u.IsAdmin && strings.HasPrefix(r.URL.Path, "/admin/") {
		p["AdminStatus"] = s.adminStatus(r)
	}
	if msg, kind, undoURL := s.readFlash(w, r); msg != "" {
		p["FlashMessage"] = msg
		p["FlashKind"] = kind
		if undoURL != "" {
			p["FlashUndo"] = undoURL
		}
	}
	return p
}

// serverError logs the underlying error with a short context tag and answers
// with a generic 500. Handlers should prefer this over a bare http.Error so a
// production failure leaves a diagnosable trace (which call failed, and why)
// without leaking internals to the client.
func (s *Server) serverError(w http.ResponseWriter, what string, err error) {
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	slog.Error("internal error", "what", sanitizeLog(what), "err", sanitizeLog(errMsg))
	writeErrorPage(w, http.StatusInternalServerError, "Interner Fehler",
		"Es ist ein unerwarteter Fehler aufgetreten. Bitte versuche es erneut.")
}

// flashFailure tells the operator on the next page that an action failed and
// logs the cause, which the message leaves out.
func (s *Server) flashFailure(w http.ResponseWriter, r *http.Request, message string, err error) {
	slog.Error("action failed", "method", r.Method, "path", sanitizeLog(r.URL.Path), "err", sanitizeLog(err.Error()))
	s.setFlash(w, r, "error", message)
}

// handleNotFound is the mux fallback for any path that no route matches; it
// renders the branded 404 instead of net/http's plain-text default.
func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeErrorPage(w, http.StatusNotFound, "Seite nicht gefunden",
		"Diese Seite existiert nicht oder wurde verschoben.")
}

// notFound keeps non-page clients on net/http's compact plain response while
// giving browser navigations the same recoverable page as the mux fallback.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
		s.handleNotFound(w, r)
		return
	}
	http.NotFound(w, r)
}

// badRequest renders the branded error page for a 400 on a user-facing HTML route
// (a manipulated URL, a stale form, a missing/invalid parameter) instead of
// net/http's bare plain-text default. Do NOT use it on JSON/fetch API endpoints —
// those must keep a plain status the client-side code can parse.
func (s *Server) badRequest(w http.ResponseWriter, msg string) {
	if strings.TrimSpace(msg) == "" {
		msg = "Die Anfrage war ungültig."
	}
	writeErrorPage(w, http.StatusBadRequest, "Ungültige Anfrage", msg)
}

// errorPageTmpl is a self-contained, brand-consistent error document: it links
// the app stylesheet (so fonts/colors match) and follows the system light/dark
// preference via prefers-color-scheme. Standalone so it needs neither a session
// nor the full page layout, and works for authenticated and anonymous requests.
var errorPageTmpl = template.Must(template.New("errpage").Parse(
	`<!doctype html><html lang="de"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<title>{{.Title}} · Treckrr</title>` +
		`<link rel="stylesheet" href="/static/css/app.css?v={{.Version}}"></head>` +
		`<body class="errpage-body"><main class="errpage"><div class="errpage__card">` +
		`<div class="errpage__code">{{.Status}}</div>` +
		`<h1 class="errpage__title">{{.Title}}</h1>` +
		`<p class="errpage__msg">{{.Msg}}</p>` +
		`<a class="btn btn--primary" href="/">Zur Übersicht</a>` +
		`</div></main></body></html>`))

func writeErrorPage(w http.ResponseWriter, status int, title, msg string) {
	var buf bytes.Buffer
	if err := errorPageTmpl.Execute(&buf, map[string]any{
		"Status": status, "Title": title, "Msg": msg, "Version": web.AssetVersion(),
	}); err != nil { // never happens for this fixed template
		http.Error(w, title, status)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// render executes the named page template's "layout" into the response.
func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, data pageData) {
	tpl, ok := s.templates[page]
	if !ok {
		slog.Error("unknown template", "page", sanitizeLog(page))
		http.Error(w, "Interner Fehler", http.StatusInternalServerError)
		return
	}
	if _, exists := data["AssetVersion"]; !exists {
		data["AssetVersion"] = web.AssetVersion()
	}
	// Every page of a practice instance says so, including login and shared links.
	if s.cfg != nil && s.cfg.DemoMode {
		data["DemoMode"] = true
	}
	// Render to a buffer first so a template error does not emit a half page.
	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, "layout", data); err != nil {
		slog.Error("render failed", "page", sanitizeLog(page), "err", sanitizeLog(err.Error()))
		http.Error(w, "Interner Fehler", http.StatusInternalServerError)
		return
	}
	// Inject a hidden CSRF token into every POST form of the rendered page so
	// templates stay token-agnostic; validated by the csrf middleware. Pages
	// whose forms carry their own purpose-bound token (the login page) opt out,
	// so a session token derived from a stale cookie is never stamped next to it.
	token := s.csrfToken(r)
	if skip, _ := data[skipCSRFInjectKey].(bool); skip {
		token = ""
	}
	out := injectCSRFField(buf.Bytes(), token)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(out)
}

// ---- Flash messages (cookie based) --------------------------------------

// The flash cookie is HMAC-signed, because its contents are rendered into the
// page AND can arm an action. layout.html turns FlashUndo into a POST form, and
// injectCSRFField then stamps a VALID CSRF token into that form — so an
// attacker-written flash cookie would be a one-click, CSRF-valid state change to
// any same-origin path, plus an attacker-chosen message to talk the user into
// clicking it. Signing means only this server can mint one; the __Host- prefix
// (setCookie) additionally stops a sibling host under the same registrable domain
// from writing the cookie at all. The baked-in expiry bounds replay of a captured
// cookie, since MaxAge is enforced by the client and an attacker holds the jar.
const flashTTL = 30 * time.Second

// signFlash returns "base64url(payload).hex(hmac)". The "flash:" context prefix
// binds the MAC to this use, mirroring the "csrf:" / "2fa:" prefixes elsewhere.
func (s *Server) signFlash(payload string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.SessionSecret))
	mac.Write([]byte("flash:" + payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + hex.EncodeToString(mac.Sum(nil))
}

// maxFlashCookieLen bounds the raw cookie input so an oversized value cannot
// drive needless base64 decoding and HMAC work on every page render.
const maxFlashCookieLen = 2048

// maxFlashPayload is what fits into such a cookie: base64 adds a third, a dot and
// the signature in hex follow.
const maxFlashPayload = (maxFlashCookieLen - 1 - 2*sha256.Size) * 3 / 4

// fitFlash escapes msg and shortens it to room bytes. readFlash drops a cookie
// that is too long, and the user would see no message at all.
func fitFlash(msg string, room int) string {
	if escaped := url.QueryEscape(msg); len(escaped) <= room {
		return escaped
	}
	const dots = "%E2%80%A6" // an ellipsis
	var b strings.Builder
	for _, c := range msg {
		escaped := url.QueryEscape(string(c))
		if b.Len()+len(escaped)+len(dots) > room {
			break
		}
		b.WriteString(escaped)
	}
	return b.String() + dots
}

func (s *Server) setFlash(w http.ResponseWriter, r *http.Request, kind, msg string) {
	s.setFlashUndo(w, r, kind, msg, "")
}

// setFlashUndo is setFlash with an optional undo action: the toast renders a
// "Rückgängig" POST button targeting undoURL (only same-origin absolute paths).
func (s *Server) setFlashUndo(w http.ResponseWriter, r *http.Request, kind, msg, undoURL string) {
	head := strconv.FormatInt(time.Now().Add(flashTTL).Unix(), 10) + "|" + kind + "|"
	tail := ""
	if undoURL != "" {
		tail = "|" + url.QueryEscape(undoURL)
	}
	payload := head + fitFlash(msg, maxFlashPayload-len(head)-len(tail)) + tail
	s.setCookie(w, r, &http.Cookie{
		Name:   flashCookie,
		Value:  s.signFlash(payload),
		MaxAge: int(flashTTL.Seconds()),
	})
}

// readFlash returns the flash message, kind and optional undo URL, clearing the
// cookie. A missing, oversized, unsigned, forged or expired cookie yields no
// flash at all. The undo URL is additionally only honored when it is a
// same-origin absolute path.
func (s *Server) readFlash(w http.ResponseWriter, r *http.Request) (msg, kind, undoURL string) {
	c, err := s.cookie(r, flashCookie)
	if err != nil || c.Value == "" {
		return "", "", ""
	}
	s.setCookie(w, r, &http.Cookie{Name: flashCookie, Value: "", MaxAge: -1})
	payload, ok := s.verifyFlash(c.Value)
	if !ok {
		return "", "", ""
	}
	// exp | kind | msg [| undoURL]
	parts := strings.SplitN(payload, "|", 4)
	if len(parts) < 3 {
		return "", "", ""
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return "", "", ""
	}
	decoded, err := url.QueryUnescape(parts[2])
	if err != nil {
		return "", "", ""
	}
	if len(parts) == 4 {
		if u, err := url.QueryUnescape(parts[3]); err == nil &&
			strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "//") &&
			!strings.Contains(u, "\\") { // "/\\evil.com" is read as "//evil.com" by browsers
			undoURL = u
		}
	}
	return decoded, parts[1], undoURL
}

// verifyFlash checks the signature and returns the raw payload.
func (s *Server) verifyFlash(value string) (string, bool) {
	if len(value) > maxFlashCookieLen {
		return "", false
	}
	enc, sig, ok := strings.Cut(value, ".")
	if !ok {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", false
	}
	mac := hmac.New(sha256.New, []byte(s.cfg.SessionSecret))
	mac.Write([]byte("flash:" + string(raw)))
	if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(sig)) {
		return "", false
	}
	return string(raw), true
}

// ---- Form helpers -------------------------------------------------------

// errNonPositiveID rejects a path ID below 1. Database identities start at 1,
// so such a value can only come from a crafted URL; refusing it here keeps it
// away from every lookup instead of relying on each one to miss.
var errNonPositiveID = errors.New("path id must be positive")

// pathID parses the {id} path value as a positive int64.
func pathID(r *http.Request) (int64, error) {
	return formInt64FromPath(r, "id")
}

// formInt64FromPath parses a named path value (e.g. a second {pid}) as a
// positive int64.
func formInt64FromPath(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil {
		return 0, err
	}
	if id < 1 {
		return 0, errNonPositiveID
	}
	return id, nil
}

// formInt64 parses a form field as int64 (0 on empty/invalid).
func formInt64(r *http.Request, name string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(r.FormValue(name)), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// formInt parses a form field as a platform int, treating an empty or invalid
// value as 0 (mirroring formInt64). strconv.Atoi yields an int directly, so the
// value never passes through a lossy int64->int narrowing on 32-bit builds.
func formInt(r *http.Request, name string) int {
	v, err := strconv.Atoi(strings.TrimSpace(r.FormValue(name)))
	if err != nil {
		return 0
	}
	return v
}

// formInt64Ptr returns a pointer to the parsed id, or nil when empty/zero.
func formInt64Ptr(r *http.Request, name string) *int64 {
	v := formInt64(r, name)
	if v == 0 {
		return nil
	}
	return &v
}

// formDecimal parses a form field as an exact decimal, accepting both "," and
// "." as the decimal separator (German users type commas). Empty/invalid -> 0.
func formDecimal(r *http.Request, name string) decimal.Decimal {
	return parseGermanDecimal(r.FormValue(name))
}

// catalogDecimal reads a non-negative price or size. Unlike formDecimal it
// refuses unreadable input: storing 0 for a typing mistake would change every
// price calculated from the field. Empty means 0 unless the form requires it.
// On false the German message is set and the caller redirects.
func (s *Server) catalogDecimal(w http.ResponseWriter, r *http.Request, name, label string, required bool) (decimal.Decimal, bool) {
	raw := trimmed(r, name)
	if s.tooLong(w, r, label, raw, maxDecimalLen) {
		return decimal.Zero, false
	}
	if raw == "" && !required {
		return decimal.Zero, true
	}
	if groupedThousands.MatchString(raw) {
		s.setFlash(w, r, "error", label+": "+msgNumberGrouping)
		return decimal.Zero, false
	}
	value, ok := parseGermanDecimalOK(raw)
	if !ok || value.IsNegative() {
		s.setFlash(w, r, "error", label+" muss eine nichtnegative Zahl sein.")
		return decimal.Zero, false
	}
	return value, true
}

// groupedThousands matches "1.500": a German reader means 1500, the parser reads
// 1.5. Fields for money and prices refuse it instead of choosing a meaning.
var groupedThousands = regexp.MustCompile(`^\s*[+-]?[1-9]\d{0,2}\.\d{3}\s*$`)

const msgNumberGrouping = "Bitte ohne Tausenderpunkt und mit Dezimalkomma eingeben, zum Beispiel 1500 oder 2,955."

// groupedPriceMessage checks the price fields of a booking form. They allow four
// decimals and are prefilled with a decimal point, so "1.255" may be the form's
// own value; "1.250" is not, because a prefill has no trailing zeros.
func groupedPriceMessage(r *http.Request) string {
	for _, field := range []string{"amount", "unit_price", "partner_rate", "person_rate", "partner_person_rate"} {
		for _, raw := range r.Form[field] {
			if groupedThousands.MatchString(raw) && strings.HasSuffix(strings.TrimSpace(raw), "0") {
				return msgNumberGrouping
			}
		}
	}
	return ""
}

// moneyInputError explains why a typed amount cannot be used as euros and
// cents, or returns "". raw is the text that amount was parsed from.
func moneyInputError(raw string, amount decimal.Decimal) string {
	switch {
	case groupedThousands.MatchString(raw):
		return msgNumberGrouping
	case models.HasSubCent(amount):
		return msgMoneyCents
	}
	return ""
}

// maxDecimalLen bounds the input decimal parsing will even attempt. Building the
// mantissa runs through big.Int, whose base-10 parse is superlinear: measured at
// 95 µs for 100 digits, 32 ms for 100k, and 2.7 SECONDS for a megabyte — which
// limitBody's 1 MiB ceiling allows in a single field. Every real amount, rate,
// quantity or width fits in a handful of characters, so anything past this is not
// a number a person typed.
//
// A length cap alone is not enough, because SCIENTIFIC NOTATION packs an enormous
// value into a handful of characters: "1e1000000" is nine, sails past this limit,
// and parses cheaply — the cost lands on whatever touches the value afterwards.
// Measured on decimal v1.4.0: at exponent 1e6, Round(2) takes 60 ms, String() —
// which the SQL driver calls to store it — 207 ms, and GreaterThan(), i.e. the
// range check meant to REJECT the value, 58 ms. The exponent is an int32, so
// twelve characters reach 1e2147483647 and those figures grow superlinearly.
// Nobody types an exponent into a Betrag or a Stundenzahl, so the notation is
// refused outright, before any decimal operation runs on it.
const maxDecimalLen = 32

// parseGermanDecimal parses a raw string as an exact decimal, accepting "," or
// "." as the decimal separator. Empty/invalid -> 0.
//
// The length guard sits HERE rather than at the call sites because the expensive
// parse is here: twelve form fields across six handlers reach this function, and
// a per-field check would have to be remembered twelve times and again for every
// field added later. Over-long input is treated as invalid, which is the same
// answer these callers already get for anything unparseable.
func parseGermanDecimal(raw string) decimal.Decimal {
	d, _ := parseGermanDecimalOK(raw)
	return d
}

// parseGermanDecimalOK is parseGermanDecimal for callers that must tell
// "invalid" apart from a typed 0 (payment amounts reject both, but with a
// message). Three handlers had hand-rolled this — one of them ran the
// exponent guard AFTER the parse the guard exists to precede.
func parseGermanDecimalOK(raw string) (decimal.Decimal, bool) {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), ",", ".")
	if raw == "" || len(raw) > maxDecimalLen || strings.ContainsAny(raw, "eE") {
		return decimal.Zero, false
	}
	d, err := decimal.NewFromString(raw)
	if err != nil {
		return decimal.Zero, false
	}
	return d, true
}

// maxFormListLen bounds how many values one repeated form field may carry.
//
// Every id in these lists costs database work downstream — the neighbor takeover
// runs a membership query and an insert per id — and limitBody's 1 MiB allows on
// the order of twenty thousand of them in a single request. The forms that
// produce these lists are checkbox groups over a price basis' machines (single
// digits here) or a year's neighbors (a farming community, tens), so this is
// two orders of magnitude of headroom and still bounds the work.
const maxFormListLen = 500

// formInt64List collects repeated form values under name as int64s. The bool
// reports whether the request was within maxFormListLen; a caller that gets false
// must REFUSE, not proceed with a shortened list. Truncating silently would drop
// neighbors from a billing year or machines from a rig while still reporting
// success — the caller and the operator would never learn what went missing.
//
// The cap counts the values as SUBMITTED, not the ones that parse, so padding the
// request with unparseable junk cannot buy extra work.
func formInt64List(r *http.Request, name string) ([]int64, bool) {
	raw := r.Form[name]
	if len(raw) > maxFormListLen {
		return nil, false
	}
	ids := make([]int64, 0, len(raw))
	for _, v := range raw {
		if id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, true
}

// formMachineIDs collects repeated "machine_ids" checkbox values. Same contract
// as formInt64List, whose implementation it now shares — the copy it used to
// carry had drifted, missing the TrimSpace the other one applied.
func formMachineIDs(r *http.Request) ([]int64, bool) {
	return formInt64List(r, "machine_ids")
}

// redirect issues a same-origin see-other redirect (post/redirect/get). The
// validation lives at the sink so a newly added caller cannot accidentally turn
// a request, stored value, or Referer into an open redirect.
func redirect(w http.ResponseWriter, r *http.Request, target string) {
	safeTarget := "/"
	normalized := strings.ReplaceAll(target, `\`, "/")
	u, err := url.Parse(normalized)
	if err == nil &&
		target != "" &&
		!strings.Contains(target, `\`) &&
		u.Scheme == "" &&
		u.Host == "" &&
		u.Hostname() == "" &&
		strings.HasPrefix(u.Path, "/") &&
		!strings.HasPrefix(u.Path, "//") &&
		!strings.Contains(u.Path, `\`) &&
		!hasControlChar(u.Path) &&
		!hasControlChar(u.RawQuery) &&
		!hasControlChar(u.Fragment) {
		safeTarget = u.String()
	}
	http.Redirect(w, r, safeTarget, http.StatusSeeOther)
}
