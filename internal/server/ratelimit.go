package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/d0linger/treckrr/internal/store"
)

const (
	loginMaxFails = 5
	loginWindow   = 15 * time.Minute

	// Account-scoped login throttle: a higher threshold and longer window than
	// the per-IP limiter. It bounds a distributed (many-IP) guessing campaign
	// against a single account without making an account-lockout DoS practical —
	// usernames stay non-enumerable via the constant-time miss path, so an
	// attacker can't reliably tell which usernames to target, and the threshold
	// is far above any legitimate user's failure rate.
	accountMaxFails = 30
	accountWindow   = time.Hour

	// Public share-link throttle. /s/beleg/{token} is the one unauthenticated
	// route that reaches the database, and it runs several queries per hit, so an
	// unthrottled scanner is free DB load even though the 256-bit token makes
	// guessing hopeless. Only MISSES are counted, so a visitor holding a working
	// link never approaches the threshold — it is a scanner signal, not a request
	// budget. Set well above the handful of retries a human with a stale or
	// revoked link will produce before giving up.
	shareMaxMisses = 20
	shareWindow    = 15 * time.Minute
)

// loginLimiter shares persistent counters across instances. Password/MFA
// verification uses fail-closed atomic admission; legacy scanner/ceremony checks
// below keep their separate policies.
type loginLimiter struct{ store *store.Store }

func newLoginLimiter(st *store.Store) *loginLimiter { return &loginLimiter{store: st} }

// admitVerification reserves before any credential work and fails closed on a
// persistence error. Successful authentication clears the reservation bucket.
func (s *Server) admitVerification(w http.ResponseWriter, r *http.Request, key string, maxAttempts int, window time.Duration) (bool, bool) {
	allowed, err := s.store.RateLimitAdmit(r.Context(), key, maxAttempts, window)
	if err != nil {
		slog.Error("ratelimit admission failed", "err", sanitizeLog(err.Error()))
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Anmeldung vorübergehend nicht verfügbar", http.StatusServiceUnavailable)
		return false, true
	}
	return allowed, false
}

// blocked reports whether the key currently exceeds the per-IP failure threshold.
func (l *loginLimiter) blocked(ctx context.Context, key string) bool {
	b, err := l.store.RateLimitBlocked(ctx, key, loginMaxFails, loginWindow)
	if err != nil {
		slog.Warn("ratelimit degraded", "key", sanitizeLog(key), "err", sanitizeLog(err.Error()))
		return false // fail open, but visibly
	}
	return b
}

// fail records a failed attempt and returns the count within the active window.
func (l *loginLimiter) fail(ctx context.Context, key string) int {
	n, err := l.store.RateLimitFail(ctx, key, loginWindow)
	if err != nil {
		slog.Warn("ratelimit fail-record failed", "key", sanitizeLog(key), "err", sanitizeLog(err.Error()))
	}
	return n
}

// reset clears the key after a successful attempt. Only for buckets that belong
// to the authenticated principal (per-user, per-account); a shared per-IP
// bucket must use refund instead.
func (l *loginLimiter) reset(ctx context.Context, key string) {
	if err := l.store.RateLimitReset(ctx, key); err != nil {
		slog.Warn("ratelimit reset failed", "key", sanitizeLog(key), "err", sanitizeLog(err.Error()))
	}
}

// refund returns the one reservation a successful attempt took from a shared
// bucket (admitVerification charges every attempt up front). Earlier failures
// stay counted: a success from the same address must not launder them.
func (l *loginLimiter) refund(ctx context.Context, key string) {
	if err := l.store.RateLimitRefund(ctx, key); err != nil {
		slog.Warn("ratelimit refund failed", "key", sanitizeLog(key), "err", sanitizeLog(err.Error()))
	}
}

// ipv6LimitPrefix is the prefix length IPv6 clients are bucketed by. A /64 is
// the smallest block routinely assigned to one subscriber, and every address in
// it is freely selectable by that client — keying on the full address let one
// client rotate through fresh buckets on every request.
const ipv6LimitPrefix = 64

// rateLimitIP maps a client address to its rate-limit bucket: IPv4 (including
// IPv4-mapped IPv6) as is, IPv6 as its /64 network. Anything unparsable is
// returned unchanged, which also makes the function idempotent. Audit records
// keep the full address; this is for limiter keys only.
func rateLimitIP(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String()
	}
	return parsed.Mask(net.CIDRMask(ipv6LimitPrefix, 8*net.IPv6len)).String() + "/" + strconv.Itoa(ipv6LimitPrefix)
}

// limiterIP is the per-IP rate-limit key for the request's client.
func (s *Server) limiterIP(r *http.Request) string {
	return rateLimitIP(s.clientIP(r))
}

// accountKey namespaces the account-scoped login limiter by normalized username,
// so failures are counted per target account independent of source IP.
func accountKey(username string) string {
	return "pwuser:" + strings.ToLower(strings.TrimSpace(username))
}

// shareKey namespaces the public share-link miss counter by client IP, keeping it
// clear of the login buckets so a blocked scanner cannot also lock out a login.
func shareKey(ip string) string { return "share:" + rateLimitIP(ip) }

// shareBlocked reports whether this client has produced enough share-token misses
// to look like it is scanning.
func (l *loginLimiter) shareBlocked(ctx context.Context, ip string) bool {
	b, err := l.store.RateLimitBlocked(ctx, shareKey(ip), shareMaxMisses, shareWindow)
	if err != nil {
		slog.Warn("ratelimit degraded (share), refusing", "err", sanitizeLog(err.Error()))
		return true // Public token resolution requires a functioning limiter.
	}
	return b
}

// Per-link request budget for VALID public links. The miss counter above never
// fires for a working link, yet every hit re-renders a PDF or rebuilds the
// account, so whoever holds one leaked link could otherwise keep the server busy
// from many addresses. 120 requests per 15 minutes is far above what a neighbor
// clicking through the pages produces, and a calendar app polls a feed a few
// times per hour.
const (
	shareHitMax    = 120
	shareHitWindow = 15 * time.Minute
)

// shareHitKey names the request budget of one resolved link.
// It is keyed by the link's token hash, not by the row it resolves to: a
// replacement link (a new calendar feed keeps the owner's row) starts with a
// fresh budget, while every request to one link shares it.
func shareHitKey(kind, tokenHash string) string {
	return "sharehit:" + kind + ":" + tokenHash
}

// admitShareHit consumes one request from a resolved link's budget. An
// exhausted budget answers 429; a limiter failure answers like any other
// store failure. Either way the caller stops.
func (s *Server) admitShareHit(w http.ResponseWriter, r *http.Request, kind, tokenHash string) bool {
	ok, err := s.store.RateLimitAdmit(r.Context(), shareHitKey(kind, tokenHash), shareHitMax, shareHitWindow)
	if err != nil {
		s.serverError(w, "share link: request budget", err)
		return false
	}
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(shareHitWindow.Seconds())))
		writeErrorPage(w, http.StatusTooManyRequests, "Zu viele Aufrufe",
			"Dieser Link wurde in kurzer Zeit sehr oft aufgerufen. Bitte in einer Viertelstunde erneut versuchen.")
		return false
	}
	return true
}

// shareMiss records one unresolvable share token. There is deliberately no reset
// counterpart: a hit on a valid link must not clear a scanner's tally, and the
// sliding window ages the count out on its own.
func (l *loginLimiter) shareMiss(ctx context.Context, ip string) {
	if _, err := l.store.RateLimitFail(ctx, shareKey(ip), shareWindow); err != nil {
		slog.Warn("ratelimit fail-record failed (share)", "err", sanitizeLog(err.Error()))
	}
}

// accountReset clears the account-scoped counter after a successful login. A
// failure here would leave the account bucket active until it ages out, so log
// it rather than dropping it silently.
func (l *loginLimiter) accountReset(ctx context.Context, username string) {
	if err := l.store.RateLimitReset(ctx, accountKey(username)); err != nil {
		slog.Warn("ratelimit account reset failed", "err", sanitizeLog(err.Error()))
	}
}

// Ceremony-creation throttle for the PUBLIC passkey login-begin route. It needs
// its own key and threshold rather than reusing the per-IP login counter: that
// counter is fed by failed password logins, so charging a *successful* begin to
// it would let a handful of legitimate passkey clicks lock the user out of
// password login entirely. This one only bounds how many server-side ceremony
// rows an unauthenticated client can create — 30 in 15 minutes is far above any
// real use (a login needs one) and far below a useful flood.
const (
	ceremonyMaxBegins = 30
	ceremonyWindow    = 15 * time.Minute
)

func ceremonyKey(ip string) string { return "wabegin:" + rateLimitIP(ip) }

// allowCeremonyBegin consumes one begin permit and reports whether the caller may
// proceed.
//
// It charges BEFORE deciding, rather than checking and then charging: the charge
// is a single atomic upsert returning the in-window count, so concurrent callers
// each get a distinct number and only the first ceremonyMaxBegins of them are
// admitted. A check-then-charge sequence would let a simultaneous burst all pass
// the read before any of them incremented — precisely the flood being bounded.
// The cheap blocked() read stays in front so an already-blocked client is turned
// away without a write.
//
// This counts successful begin requests too: each one creates a ceremony row.
//
// It fails CLOSED, against the fail-open convention used elsewhere. That costs
// nothing here: the very next step, CreateWebauthnCeremony, needs the same
// database, so a limiter error means the request could not have succeeded anyway
// — and failing open on this particular endpoint would hand back the unbounded
// creation path the limiter exists to close.
func (l *loginLimiter) allowCeremonyBegin(ctx context.Context, ip string) (bool, error) {
	key := ceremonyKey(ip)
	blocked, err := l.store.RateLimitBlocked(ctx, key, ceremonyMaxBegins, ceremonyWindow)
	if err != nil {
		return false, err
	}
	if blocked {
		return false, nil
	}
	n, err := l.store.RateLimitFail(ctx, key, ceremonyWindow)
	if err != nil {
		return false, err
	}
	return n <= ceremonyMaxBegins, nil
}

// ceremonyReset clears the counter after a passkey login actually succeeds, so a
// legitimate user who retried a few times doesn't carry the count forward.
func (l *loginLimiter) ceremonyReset(ctx context.Context, ip string) {
	if err := l.store.RateLimitReset(ctx, ceremonyKey(ip)); err != nil {
		slog.Warn("ratelimit reset failed (ceremony)", "err", sanitizeLog(err.Error()))
	}
}
