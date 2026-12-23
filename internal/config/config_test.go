package config

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestLoadRejectsPlaceholders proves T-01: the documented Compose placeholder
// secrets are refused even though they pass the presence/length checks, while a
// real configuration loads.
func TestLoadRejectsPlaceholders(t *testing.T) {
	setValid := func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://user:pw@db:5432/treckrr?sslmode=disable")
		t.Setenv("SESSION_SECRET", strings.Repeat("a", 40))
		t.Setenv("ADMIN_PASSWORD", "a-real-admin-password-1")
		t.Setenv("COOKIE_SECURE", "true")
		t.Setenv("TRUST_PROXY", "false")
		t.Setenv("TRUSTED_PROXIES", "")
		t.Setenv("ALLOW_INSECURE_HTTP", "false")
	}

	t.Run("valid config loads", func(t *testing.T) {
		setValid(t)
		for _, owner := range []string{"", "true"} {
			t.Setenv("PROXY_SETS_HSTS", owner)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("valid config should load: %v", err)
			}
			if cfg.ProxySetsHSTS != (owner == "true") {
				t.Fatalf("unexpected HSTS owner for PROXY_SETS_HSTS=%q", owner)
			}
		}
	})

	for _, key := range []string{
		"COOKIE_SECURE", "TRUST_PROXY", "PROXY_SETS_HSTS", "ALLOW_INSECURE_HTTP",
		"ADMIN_PASSWORD_RESET", "DEMO_MODE", "UPDATE_CHECK",
	} {
		t.Run(key+" refuses an unclear value", func(t *testing.T) {
			setValid(t)
			t.Setenv(key, "ture")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("unclear value accepted: %v", err)
			}
		})
	}

	t.Run("switch spellings", func(t *testing.T) {
		setValid(t)
		for value, want := range map[string]bool{
			"": false, "false": false, "0": false, "No": false, "off": false,
			"true": true, " TRUE ": true, "1": true, "yes": true, "On": true,
		} {
			t.Setenv("UPDATE_CHECK", value)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.UpdateCheck != want {
				t.Errorf("UPDATE_CHECK=%q gives %t", value, cfg.UpdateCheck)
			}
		}
	})

	t.Run("localhost origin behind a proxy is reported", func(t *testing.T) {
		setValid(t)
		t.Setenv("TRUST_PROXY", "true")
		t.Setenv("TRUSTED_PROXIES", "10.0.0.5/32")
		previous := slog.Default()
		t.Cleanup(func() { slog.SetDefault(previous) })
		for origin, want := range map[string]bool{"": true, "https://treckrr.example": false} {
			var log bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Setenv("RP_ORIGIN", origin)
			if _, err := Load(); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(log.String(), "RP_ORIGIN"); got != want {
				t.Errorf("RP_ORIGIN=%q warned=%t, want %t", origin, got, want)
			}
		}
	})

	for _, key := range []string{"S3_USE_SSL", "SMTP_STARTTLS"} {
		t.Run(key, func(t *testing.T) {
			setValid(t)
			for _, value := range []string{"", " TRUE ", "false", "ture"} {
				t.Setenv(key, value)
				cfg, err := Load()
				if value == "ture" {
					if err == nil || !strings.Contains(err.Error(), key) {
						t.Fatalf("invalid TLS setting accepted: %v", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				got := cfg.S3UseSSL
				if key == "SMTP_STARTTLS" {
					got = cfg.SMTPStartTLS
				}
				if got != (value != "false") {
					t.Errorf("unexpected TLS setting for %q: %t", value, got)
				}
			}
		})
	}

	t.Run("negative S3 retention is rejected", func(t *testing.T) {
		setValid(t)
		t.Setenv("S3_KEEP", "-1")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "S3_KEEP") {
			t.Fatalf("expected S3_KEEP validation error, got %v", err)
		}
	})

	t.Run("S3 requires a complete destination", func(t *testing.T) {
		setValid(t)
		t.Setenv("S3_ENDPOINT", "s3.example.invalid")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "S3_BUCKET") {
			t.Fatalf("expected incomplete S3 destination error, got %v", err)
		}
	})

	t.Run("S3 requires an installation prefix", func(t *testing.T) {
		setValid(t)
		t.Setenv("S3_ENDPOINT", "s3.example.invalid")
		t.Setenv("S3_BUCKET", "backups")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "S3_PREFIX") {
			t.Fatalf("expected S3_PREFIX error, got %v", err)
		}
	})

	t.Run("S3 prefix is normalized", func(t *testing.T) {
		setValid(t)
		t.Setenv("S3_ENDPOINT", "s3.example.invalid")
		t.Setenv("S3_BUCKET", "backups")
		t.Setenv("S3_PREFIX", `/farm-a/production/`)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.S3Prefix != "farm-a/production/" {
			t.Fatalf("S3Prefix = %q", cfg.S3Prefix)
		}
		if cfg.S3LegacyPrefix == nil || *cfg.S3LegacyPrefix != `/farm-a/production/` {
			t.Fatalf("S3LegacyPrefix = %v", cfg.S3LegacyPrefix)
		}
	})

	t.Run("placeholder SESSION_SECRET is rejected", func(t *testing.T) {
		setValid(t)
		t.Setenv("SESSION_SECRET", placeholderSessionSecret)
		if _, err := Load(); err == nil {
			t.Fatal("expected an error for the placeholder SESSION_SECRET")
		}
	})

	t.Run("placeholder ADMIN_PASSWORD is rejected", func(t *testing.T) {
		setValid(t)
		t.Setenv("ADMIN_PASSWORD", placeholderAdminPassword)
		if _, err := Load(); err == nil {
			t.Fatal("expected an error for the placeholder ADMIN_PASSWORD")
		}
	})

	// Both documented example URLs: the compose default (bootstrap superuser)
	// and .env.example's separate application role, whose placeholder extends
	// the documented one so the same check covers it.
	for _, url := range []string{
		"postgres://treckrr:treckrr-db-password-change-me@db:5432/treckrr?sslmode=disable",
		"postgres://treckrr_app:treckrr-db-password-change-me-app@db:5432/treckrr?sslmode=disable",
	} {
		t.Run("placeholder database password is rejected: "+url, func(t *testing.T) {
			setValid(t)
			t.Setenv("DATABASE_URL", url)
			if _, err := Load(); err == nil {
				t.Fatal("expected an error for the placeholder database password")
			}
		})
	}

	t.Run("placeholder ENCRYPTION_SECRET is rejected", func(t *testing.T) {
		setValid(t)
		t.Setenv("ENCRYPTION_SECRET", placeholderSessionSecret)
		if _, err := Load(); err == nil {
			t.Fatal("expected an error for the placeholder ENCRYPTION_SECRET")
		}
	})

	t.Run("invalid TRUSTED_PROXIES CIDR is rejected", func(t *testing.T) {
		setValid(t)
		t.Setenv("TRUSTED_PROXIES", "not-a-cidr")
		if _, err := Load(); err == nil {
			t.Fatal("expected an error for an invalid TRUSTED_PROXIES CIDR")
		}
	})

	t.Run("TRUST_PROXY requires a nonempty allowlist", func(t *testing.T) {
		setValid(t)
		t.Setenv("TRUST_PROXY", "true")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") {
			t.Fatalf("expected TRUST_PROXY allowlist error, got %v", err)
		}
	})

	t.Run("trusted proxy configuration loads", func(t *testing.T) {
		setValid(t)
		t.Setenv("TRUST_PROXY", "true")
		t.Setenv("TRUSTED_PROXIES", "10.0.0.5/32")
		if _, err := Load(); err != nil {
			t.Fatalf("trusted proxy configuration should load: %v", err)
		}
	})

	t.Run("trusted proxy still requires secure cookies", func(t *testing.T) {
		setValid(t)
		t.Setenv("COOKIE_SECURE", "false")
		t.Setenv("TRUST_PROXY", "true")
		t.Setenv("TRUSTED_PROXIES", "10.0.0.5/32")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ALLOW_INSECURE_HTTP") {
			t.Fatalf("expected secure cookie error, got %v", err)
		}
	})

	t.Run("plain HTTP requires explicit development opt-in", func(t *testing.T) {
		setValid(t)
		t.Setenv("COOKIE_SECURE", "false")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ALLOW_INSECURE_HTTP") {
			t.Fatalf("expected insecure HTTP opt-in error, got %v", err)
		}
	})

	t.Run("explicit direct HTTP development configuration loads", func(t *testing.T) {
		setValid(t)
		t.Setenv("COOKIE_SECURE", "false")
		t.Setenv("ALLOW_INSECURE_HTTP", "true")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("explicit insecure development configuration should load: %v", err)
		}
		if !cfg.AllowInsecureHTTP || cfg.CookieSecure || cfg.TrustProxy {
			t.Fatalf("unexpected insecure development configuration: %+v", cfg)
		}
	})

	t.Run("insecure HTTP cannot be combined with proxy trust", func(t *testing.T) {
		setValid(t)
		t.Setenv("COOKIE_SECURE", "false")
		t.Setenv("ALLOW_INSECURE_HTTP", "true")
		t.Setenv("TRUST_PROXY", "true")
		t.Setenv("TRUSTED_PROXIES", "10.0.0.5/32")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "only valid") {
			t.Fatalf("expected insecure/proxy conflict error, got %v", err)
		}
	})

	t.Run("weak legacy ADMIN_PASSWORD is deferred to the write path", func(t *testing.T) {
		setValid(t)
		t.Setenv("ADMIN_PASSWORD", "weak-password")
		if _, err := Load(); err != nil {
			t.Fatalf("unused legacy ADMIN_PASSWORD blocked startup: %v", err)
		}
	})
}
