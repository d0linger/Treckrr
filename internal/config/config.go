// Package config loads runtime configuration from environment variables.
package config

import (
	"fmt"
	"log/slog"
	"net"
	netmail "net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/robfig/cron/v3"
)

// Documented Compose placeholders that must never reach a running instance
// (T-01): they satisfy the presence/length checks but leave the signing/
// encryption key and the admin login publicly known.
const (
	placeholderSessionSecret = "change-me-please-generate-a-random-value"
	placeholderAdminPassword = "change-me-admin-password"
	// The Compose default for the database. It reaches the app inside
	// DATABASE_URL rather than as its own variable, which is why it slipped past
	// the placeholder checks above — but a publicly known database password is
	// the same class of problem as a known admin password.
	// #nosec G101 -- this is the published placeholder the check below REJECTS,
	// not a credential the application ever uses.
	placeholderDBPassword = "treckrr-db-password-change-me"
)

// Config holds all runtime settings for the application.
type Config struct {
	Port          string
	DatabaseURL   string
	SessionSecret string
	// EncryptionSecret derives the AES key for data-at-rest (TOTP secrets). It
	// defaults to SessionSecret for backward compatibility, but can be set
	// independently so SessionSecret may be rotated/lengthened without changing
	// the encryption key (which would make stored TOTP secrets undecryptable).
	EncryptionSecret string
	CookieSecure     bool
	TrustProxy       bool
	// ProxySetsHSTS delegates the HTTPS response header to the TLS terminator.
	ProxySetsHSTS bool
	// AllowInsecureHTTP is an explicit development-only opt-in for cookies that
	// must round-trip over plain HTTP. Production defaults fail closed to Secure.
	AllowInsecureHTTP bool
	// TrustedProxies, when set via TRUSTED_PROXIES (comma-separated CIDRs),
	// restricts TRUST_PROXY so forwarded headers are only honored when the direct
	// peer (RemoteAddr) is inside one of these networks (SH-05).
	TrustedProxies []*net.IPNet
	AdminUsername  string
	AdminPassword  string
	// AdminPasswordReset is a deliberate break-glass: when true, the bootstrap
	// resets the existing admin's password to AdminPassword (and revokes sessions).
	// Off by default so a normal restart never reverts a UI-changed password.
	AdminPasswordReset bool
	// BackupStatusFile is the path to the backup status.json, surfaced on the
	// admin Backup panel. Absent/unreadable -> panel shows "not configured".
	BackupStatusFile string
	// BackupEncryptionKey encrypts every backup at rest (AES-256-GCM). It is
	// deliberately separate from SessionSecret/EncryptionSecret so the backup key
	// can be held apart from the running app's secrets. Empty -> backups disabled.
	BackupEncryptionKey string
	// BackupDir is where the scheduled in-app backup writer drops encrypted dumps.
	BackupDir string
	// S3Keep is how many objects to retain off-box. It seeds backup_settings on
	// first boot only — afterwards the GUI value wins, exactly like BackupKeep.
	// 0 means "keep everything", which is what an unset value used to mean with
	// no way to change it from the environment at all.
	S3Keep int
	// BackupRehearseURL enables real restore rehearsals: a Postgres URL on a
	// server where a scratch database may be created and dropped. Empty (the
	// default) leaves rehearsals off — they need CREATE DATABASE rights, which
	// is not something to switch on behind an operator's back.
	BackupRehearseURL string
	// BackupRehearseCron opts in to scheduled rehearsals; empty keeps them manual.
	BackupRehearseCron string
	// BackupKeep is how many encrypted dumps to retain (older ones are pruned).
	// The schedule itself is cron-based and configured in the admin panel.
	BackupKeep int
	// Optional S3-compatible off-box destination for scheduled backups (3-2-1).
	// Empty S3Endpoint/S3Bucket disables it.
	S3Endpoint     string
	S3Bucket       string
	S3AccessKey    string
	S3SecretKey    string
	S3Prefix       string
	S3LegacyPrefix *string
	S3UseSSL       bool
	// WebAuthn (passkeys). RPID is the effective domain (host only, no scheme);
	// RPOrigin is the full origin the browser sees. Both must match the site.
	RPID     string
	RPOrigin string
	// MetricsToken, when set via METRICS_TOKEN, enables GET /metrics (Prometheus
	// text format) guarded by an "Authorization: Bearer <token>" header. Empty
	// (the default) leaves the endpoint unregistered, so metrics are opt-in.
	MetricsToken string

	// SMTP settings enable sending a Beleg/Rechnung by e-mail. Feature is opt-in:
	// e-mail send is offered only when SMTPHost and SMTPFrom are both set.
	SMTPHost     string
	SMTPPort     string
	SMTPUser     string
	SMTPPassword string
	SMTPFrom     string
	SMTPStartTLS bool

	// DemoMode (DEMO_MODE=true) marks a practice instance: every page shows a
	// banner, PDFs carry a watermark, and everything that could reach the outside
	// world (mail, off-box S3 backups, restore rehearsals) is switched off even if
	// real credentials were copied into its environment.
	DemoMode bool

	// UpdateCheck (UPDATE_CHECK=true) lets the app look up the newest release
	// once a day and tell administrators. Off by default, so nothing calls out
	// unless the operator opts in. UpdateCheckURL is the releases endpoint.
	UpdateCheck    bool
	UpdateCheckURL string
	// RetentionYears (RETENTION_YEARS, default 7 full calendar years) is when
	// an archived neighbor is offered for anonymization by the retention
	// assistant. It never anonymizes on its own.
	RetentionYears int
}

// DefaultUpdateCheckURL is the public release feed of the project.
const DefaultUpdateCheckURL = "https://api.github.com/repos/d0linger/treckrr/releases/latest"

// DemoWatermark is printed on every PDF page of a practice instance.
const DemoWatermark = "ÜBUNGSINSTANZ · KEIN ECHTER BELEG"

// applyDemoMode clears every setting that would let a practice instance send
// mail or write to shared off-box storage.
func (c *Config) applyDemoMode() {
	c.SMTPHost, c.SMTPFrom, c.SMTPUser, c.SMTPPassword = "", "", "", ""
	c.S3Endpoint, c.S3Bucket, c.S3AccessKey, c.S3SecretKey, c.S3Prefix = "", "", "", "", ""
	c.BackupRehearseURL, c.BackupRehearseCron = "", ""
	c.UpdateCheck = false
}

// MailEnabled reports whether e-mail sending is configured.
func (c *Config) MailEnabled() bool {
	return strings.TrimSpace(c.SMTPHost) != "" && strings.TrimSpace(c.SMTPFrom) != ""
}

// parseBool reads a switch. Anything unclear is refused: a misspelled value that
// counted as "off" would silently drop a protection or leave DEMO_MODE disabled.
func parseBool(key string, fallback bool) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "":
		return fallback, nil
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true or false", key)
	}
}

// Load reads configuration from the environment and validates required values.
func Load() (*Config, error) {
	c := &Config{
		Port:                getenv("APP_PORT", "8080"),
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		SessionSecret:       os.Getenv("SESSION_SECRET"),
		AdminUsername:       getenv("ADMIN_USERNAME", "admin"),
		AdminPassword:       os.Getenv("ADMIN_PASSWORD"),
		BackupStatusFile:    getenv("BACKUP_STATUS_FILE", "/backups/status.json"),
		BackupEncryptionKey: os.Getenv("BACKUP_ENCRYPTION_KEY"),
		BackupDir:           getenv("BACKUP_DIR", "/backups"),
		BackupKeep:          getenvInt("BACKUP_KEEP", 7),
		S3Keep:              getenvInt("S3_KEEP", 0),
		BackupRehearseURL:   getenv("BACKUP_REHEARSE_URL", ""),
		BackupRehearseCron:  strings.TrimSpace(os.Getenv("BACKUP_REHEARSE_CRON")),
		S3Endpoint:          os.Getenv("S3_ENDPOINT"),
		S3Bucket:            os.Getenv("S3_BUCKET"),
		S3AccessKey:         os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:         os.Getenv("S3_SECRET_KEY"),
		S3Prefix:            os.Getenv("S3_PREFIX"),
		RPID:                getenv("RP_ID", "localhost"),
		RPOrigin:            getenv("RP_ORIGIN", "http://localhost:8080"),
		MetricsToken:        os.Getenv("METRICS_TOKEN"),
		SMTPHost:            os.Getenv("SMTP_HOST"),
		SMTPPort:            getenv("SMTP_PORT", "587"),
		SMTPUser:            os.Getenv("SMTP_USER"),
		SMTPPassword:        os.Getenv("SMTP_PASSWORD"),
		SMTPFrom:            os.Getenv("SMTP_FROM"),
		UpdateCheckURL:      strings.TrimSpace(getenv("UPDATE_CHECK_URL", DefaultUpdateCheckURL)),
		RetentionYears:      getenvInt("RETENTION_YEARS", 7),
	}
	for _, option := range []struct {
		target   *bool
		key      string
		fallback bool
	}{
		{&c.CookieSecure, "COOKIE_SECURE", true},
		{&c.TrustProxy, "TRUST_PROXY", false},
		{&c.ProxySetsHSTS, "PROXY_SETS_HSTS", false},
		{&c.AllowInsecureHTTP, "ALLOW_INSECURE_HTTP", false},
		{&c.AdminPasswordReset, "ADMIN_PASSWORD_RESET", false},
		{&c.S3UseSSL, "S3_USE_SSL", true},
		{&c.SMTPStartTLS, "SMTP_STARTTLS", true},
		{&c.DemoMode, "DEMO_MODE", false},
		{&c.UpdateCheck, "UPDATE_CHECK", false},
	} {
		value, err := parseBool(option.key, option.fallback)
		if err != nil {
			return nil, err
		}
		*option.target = value
	}
	if c.RetentionYears < 1 || c.RetentionYears > 30 {
		return nil, fmt.Errorf("RETENTION_YEARS must be between 1 and 30 full years")
	}
	if c.UpdateCheck && !strings.HasPrefix(c.UpdateCheckURL, "https://") {
		return nil, fmt.Errorf("UPDATE_CHECK_URL must be an https:// URL")
	}
	if c.DemoMode {
		c.applyDemoMode()
	}
	if c.BackupRehearseCron != "" {
		if _, err := cron.ParseStandard(c.BackupRehearseCron); err != nil {
			return nil, fmt.Errorf("BACKUP_REHEARSE_CRON: %w", err)
		}
		if c.BackupRehearseURL == "" || c.BackupEncryptionKey == "" {
			return nil, fmt.Errorf("BACKUP_REHEARSE_CRON requires BACKUP_REHEARSE_URL and BACKUP_ENCRYPTION_KEY")
		}
	}

	// Data-at-rest encryption key. Defaults to SessionSecret so existing
	// deployments keep decrypting their TOTP secrets; set ENCRYPTION_SECRET to
	// the *previous* SessionSecret before lengthening SESSION_SECRET to migrate
	// safely.
	c.EncryptionSecret = getenv("ENCRYPTION_SECRET", c.SessionSecret)
	if c.S3Keep < 0 {
		return nil, fmt.Errorf("S3_KEEP must be nonnegative (0 means unlimited retention)")
	}
	c.S3Endpoint = strings.TrimSpace(c.S3Endpoint)
	c.S3Bucket = strings.TrimSpace(c.S3Bucket)
	if (c.S3Endpoint == "") != (c.S3Bucket == "") {
		return nil, fmt.Errorf("S3_ENDPOINT and S3_BUCKET must either both be set or both be empty")
	}
	if c.S3Endpoint != "" {
		legacyPrefix := c.S3Prefix
		prefix, err := normalizeS3Prefix(legacyPrefix)
		if err != nil {
			return nil, err
		}
		c.S3Prefix = prefix
		if legacyPrefix != prefix {
			c.S3LegacyPrefix = &legacyPrefix
		}
	}

	// Optional allowlist of trusted reverse-proxy networks (SH-05). Invalid CIDRs
	// fail fast rather than silently disabling the tightening.
	if raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if part = strings.TrimSpace(part); part == "" {
				continue
			}
			_, ipnet, err := net.ParseCIDR(part)
			if err != nil {
				return nil, fmt.Errorf("TRUSTED_PROXIES: invalid CIDR %q: %w", part, err)
			}
			c.TrustedProxies = append(c.TrustedProxies, ipnet)
		}
	}
	if c.TrustProxy && len(c.TrustedProxies) == 0 {
		return nil, fmt.Errorf("TRUST_PROXY=true requires at least one TRUSTED_PROXIES CIDR")
	}
	if origin, err := url.Parse(c.RPOrigin); c.TrustProxy && err == nil && origin.Hostname() == "localhost" {
		slog.Warn("TRUST_PROXY=true, but RP_ORIGIN still names localhost: passkeys and links in e-mails do not work under the public address",
			"rp_origin", c.RPOrigin)
	}
	if c.AllowInsecureHTTP && (c.CookieSecure || c.TrustProxy) {
		return nil, fmt.Errorf("ALLOW_INSECURE_HTTP=true is only valid with COOKIE_SECURE=false and TRUST_PROXY=false")
	}
	if !c.CookieSecure && !c.AllowInsecureHTTP {
		return nil, fmt.Errorf("COOKIE_SECURE=false requires explicit ALLOW_INSECURE_HTTP=true for local development")
	}

	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	if strings.Contains(c.DatabaseURL, placeholderDBPassword) {
		// Actionable on purpose: POSTGRES_PASSWORD only takes effect when the data
		// directory is FIRST created, so changing it in .env does nothing to an
		// existing database. Without saying so, the obvious fix appears not to work.
		return nil, fmt.Errorf("DATABASE_URL still contains the documented placeholder database password. " +
			"Set POSTGRES_PASSWORD and DATABASE_URL to a real secret; for a database that already exists, " +
			"also rotate the role itself: docker exec treckrr-db psql -U treckrr -d treckrr " +
			"-c \"ALTER USER treckrr WITH PASSWORD '<new>'\"")
	}
	if c.SessionSecret == "" || len(c.SessionSecret) < 32 {
		return nil, fmt.Errorf("SESSION_SECRET is required and must be at least 32 characters (e.g. `openssl rand -hex 32`)")
	}
	// Refuse the documented Compose placeholders (T-01): they pass the length check
	// but leave signing/encryption material and the admin account publicly known.
	if c.SessionSecret == placeholderSessionSecret {
		return nil, fmt.Errorf("SESSION_SECRET is still the documented placeholder — set a real secret (e.g. `openssl rand -hex 32`)")
	}
	if len(c.EncryptionSecret) < 16 {
		return nil, fmt.Errorf("ENCRYPTION_SECRET must be at least 16 characters")
	}
	if c.EncryptionSecret == placeholderSessionSecret {
		return nil, fmt.Errorf("ENCRYPTION_SECRET is still the documented placeholder — set a real secret")
	}
	if c.AdminPassword == "" {
		return nil, fmt.Errorf("ADMIN_PASSWORD is required to bootstrap the admin user")
	}
	if c.AdminPassword == placeholderAdminPassword {
		return nil, fmt.Errorf("ADMIN_PASSWORD is still the documented placeholder — set a real admin password")
	}
	// EnsureAdmin validates the password immediately before a bootstrap or reset
	// write. A normal restart must not reject an unused legacy bootstrap value.
	// Backups are optional (unset = off). If a key is set it must be a real
	// secret: reject a whitespace-only value (it would derive a guessable key)
	// and require real length. The original key bytes are kept untrimmed.
	if strings.TrimSpace(c.BackupEncryptionKey) == "" {
		if c.BackupEncryptionKey != "" {
			return nil, fmt.Errorf("BACKUP_ENCRYPTION_KEY must not be whitespace only (leave it unset to disable backups)")
		}
	} else if len(c.BackupEncryptionKey) < 16 {
		return nil, fmt.Errorf("BACKUP_ENCRYPTION_KEY must be at least 16 characters")
	}
	// A configured sender must be a well-formed address, or every send fails at
	// runtime with an opaque error. Blank stays valid (e-mail is simply disabled).
	if from := strings.TrimSpace(c.SMTPFrom); from != "" {
		if _, err := netmail.ParseAddress(from); err != nil {
			return nil, fmt.Errorf("SMTP_FROM is not a valid e-mail address: %w", err)
		}
	}
	return c, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// normalizeS3Prefix canonicalizes and validates the installation-owned S3
// namespace, always returning one trailing slash.
func normalizeS3Prefix(raw string) (string, error) {
	prefix := strings.Trim(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"), "/")
	if prefix == "" {
		return "", fmt.Errorf("S3_PREFIX is required and must be unique to this Treckrr installation when S3 is enabled")
	}
	for _, segment := range strings.Split(prefix, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("S3_PREFIX contains an invalid path segment")
		}
		for _, r := range segment {
			if r < 0x20 || r == 0x7f {
				return "", fmt.Errorf("S3_PREFIX contains a control character")
			}
		}
	}
	return prefix + "/", nil
}

// getenvInt parses an integer option. An unparseable value is REPORTED, not
// silently replaced: BACKUP_KEEP=sieben used to fall back to 7 without a word,
// so an operator who mistyped a retention setting learned nothing until the
// backups did the wrong thing. Every other option in Load is strict; this one
// was the exception.
func getenvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		slog.Warn("ignoring unparseable integer option, using default",
			"key", key, "value", v, "default", fallback)
		return fallback
	}
	return n
}
