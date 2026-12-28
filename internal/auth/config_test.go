package auth

import (
	"strings"
	"testing"
	"time"
)

func clearAuthEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		envEnvironment, envCookieName, envCookieDomain, envCookieSecure,
		envSessionTTL, envVerificationTTL, envDevEmailDir,
	} {
		t.Setenv(key, "")
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	clearAuthEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.Environment != "production" {
		t.Errorf("Environment = %q, want production", cfg.Environment)
	}
	if cfg.CookieName != "setu_session" || cfg.CSRFCookieName() != "setu_session_csrf" {
		t.Errorf("cookie names = (%q, %q)", cfg.CookieName, cfg.CSRFCookieName())
	}
	if cfg.CookieDomain != "" || !cfg.CookieSecure {
		t.Errorf("cookie domain/secure = (%q, %v), want empty/true", cfg.CookieDomain, cfg.CookieSecure)
	}
	if cfg.SessionTTL != 24*time.Hour || cfg.VerificationTTL != 24*time.Hour {
		t.Errorf("TTLs = (%v, %v), want 24h/24h", cfg.SessionTTL, cfg.VerificationTTL)
	}
	if cfg.DevEmailDir != "" {
		t.Errorf("DevEmailDir = %q, want empty", cfg.DevEmailDir)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv(envEnvironment, "development")
	t.Setenv(envCookieName, "setu_dev_session")
	t.Setenv(envCookieSecure, "false")
	t.Setenv(envSessionTTL, "2h")
	t.Setenv(envVerificationTTL, "30m")
	t.Setenv(envDevEmailDir, "/tmp/setu-outbox")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.Environment != "development" || cfg.CookieName != "setu_dev_session" ||
		cfg.CookieSecure || cfg.SessionTTL != 2*time.Hour || cfg.VerificationTTL != 30*time.Minute ||
		cfg.DevEmailDir != "/tmp/setu-outbox" {
		t.Errorf("LoadConfig() = %+v", cfg)
	}
}

func TestLoadConfigRejectsUnsafeSettings(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"bad environment", map[string]string{envEnvironment: "staging"}, envEnvironment},
		{"bad cookie name", map[string]string{envCookieName: "bad name"}, envCookieName},
		{"long cookie name", map[string]string{envCookieName: strings.Repeat("a", 49)}, envCookieName},
		{"bad cookie secure", map[string]string{envCookieSecure: "maybe"}, envCookieSecure},
		{"bad session ttl", map[string]string{envSessionTTL: "tomorrow"}, envSessionTTL},
		{"zero session ttl", map[string]string{envSessionTTL: "0s"}, envSessionTTL},
		{"bad verification ttl", map[string]string{envVerificationTTL: "soon"}, envVerificationTTL},
		{"negative verification ttl", map[string]string{envVerificationTTL: "-1m"}, envVerificationTTL},
		{"production insecure cookie", map[string]string{envCookieSecure: "false"}, envCookieSecure},
		{"production dev outbox", map[string]string{envDevEmailDir: "/tmp/outbox"}, envDevEmailDir},
		{"bad cookie domain", map[string]string{envCookieDomain: "-bad.example"}, envCookieDomain},
		{"empty label domain", map[string]string{envCookieDomain: "bad..example"}, envCookieDomain},
		{"invalid domain character", map[string]string{envCookieDomain: "bad_example.com"}, envCookieDomain},
		{"host prefix with domain", map[string]string{envCookieName: "__Host-setu", envCookieDomain: "example.com"}, envCookieName},
		{"host prefix insecure", map[string]string{envCookieName: "__Host-setu", envCookieSecure: "false", envEnvironment: "development"}, envCookieName},
		{"secure prefix insecure", map[string]string{envCookieName: "__Secure-setu", envCookieSecure: "false", envEnvironment: "development"}, envCookieName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAuthEnv(t)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			_, err := LoadConfig()
			if err == nil {
				t.Fatal("LoadConfig() error = nil, want error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("LoadConfig() error = %q, want mention of %s", err, tc.want)
			}
		})
	}
}

func TestConfigValidateAcceptsPrefixedCookies(t *testing.T) {
	base := Config{
		Environment:     "production",
		CookieName:      "__Host-setu_session",
		CookieSecure:    true,
		SessionTTL:      time.Hour,
		VerificationTTL: time.Hour,
	}
	if err := base.Validate(); err != nil {
		t.Errorf("Validate(__Host- secure host-only) error = %v", err)
	}
	base.CookieName = "__Secure-setu_session"
	base.CookieDomain = "example.com"
	if err := base.Validate(); err != nil {
		t.Errorf("Validate(__Secure- with domain) error = %v", err)
	}
}
