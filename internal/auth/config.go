package auth

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	envEnvironment     = "SETU_ENV"
	envCookieName      = "SETU_AUTH_COOKIE_NAME"
	envCookieDomain    = "SETU_AUTH_COOKIE_DOMAIN"
	envCookieSecure    = "SETU_AUTH_COOKIE_SECURE"
	envSessionTTL      = "SETU_AUTH_SESSION_TTL"
	envVerificationTTL = "SETU_AUTH_VERIFICATION_TTL"
	envDevEmailDir     = "SETU_AUTH_DEV_EMAIL_DIR"

	defaultEnvironment     = "production"
	defaultCookieName      = "setu_session"
	defaultSessionTTL      = 24 * time.Hour
	defaultVerificationTTL = 24 * time.Hour
)

var cookieNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Config holds authentication transport and token lifetime configuration.
// Hasher parameters are fixed in code; see DefaultPasswordParams.
type Config struct {
	// Environment is "development" or "production".
	Environment string
	// CookieName is the session cookie name. The CSRF cookie name is derived
	// by appending "_csrf".
	CookieName string
	// CookieDomain is optional; empty means host-only cookies.
	CookieDomain string
	// CookieSecure controls the Secure attribute; it must be true in production.
	CookieSecure bool
	// SessionTTL is the absolute lifetime of a session from creation.
	SessionTTL time.Duration
	// VerificationTTL is the lifetime of an email verification token.
	VerificationTTL time.Duration
	// DevEmailDir enables the development-only file outbox when non-empty.
	// It is rejected in production.
	DevEmailDir string
}

// CSRFCookieName returns the derived CSRF cookie name.
func (c Config) CSRFCookieName() string {
	return c.CookieName + "_csrf"
}

// LoadConfig reads authentication settings from the environment. Safe
// production defaults apply when optional variables are unset:
//
//	SETU_ENV                        production (development|production)
//	SETU_AUTH_COOKIE_NAME           setu_session
//	SETU_AUTH_COOKIE_DOMAIN         (empty, host-only)
//	SETU_AUTH_COOKIE_SECURE         true
//	SETU_AUTH_SESSION_TTL           24h
//	SETU_AUTH_VERIFICATION_TTL      24h
//	SETU_AUTH_DEV_EMAIL_DIR         (empty; development only)
func LoadConfig() (Config, error) {
	cfg := Config{
		Environment:     defaultEnvironment,
		CookieName:      defaultCookieName,
		CookieSecure:    true,
		SessionTTL:      defaultSessionTTL,
		VerificationTTL: defaultVerificationTTL,
	}

	if v := strings.TrimSpace(os.Getenv(envEnvironment)); v != "" {
		cfg.Environment = strings.ToLower(v)
	}
	if v := strings.TrimSpace(os.Getenv(envCookieName)); v != "" {
		cfg.CookieName = v
	}
	if v := strings.TrimSpace(os.Getenv(envCookieDomain)); v != "" {
		cfg.CookieDomain = v
	}
	if v := strings.TrimSpace(os.Getenv(envCookieSecure)); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be true or false", envCookieSecure)
		}
		cfg.CookieSecure = b
	}
	if v := strings.TrimSpace(os.Getenv(envSessionTTL)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be a Go duration such as 24h", envSessionTTL)
		}
		cfg.SessionTTL = d
	}
	if v := strings.TrimSpace(os.Getenv(envVerificationTTL)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be a Go duration such as 24h", envVerificationTTL)
		}
		cfg.VerificationTTL = d
	}
	if v := strings.TrimSpace(os.Getenv(envDevEmailDir)); v != "" {
		cfg.DevEmailDir = v
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks authentication configuration. Errors name the offending
// environment variable and never include secret values.
func (c Config) Validate() error {
	if c.Environment != "development" && c.Environment != "production" {
		return fmt.Errorf("%s must be development or production", envEnvironment)
	}
	if len(c.CookieName) == 0 || len(c.CookieName) > 48 || !cookieNamePattern.MatchString(c.CookieName) {
		return fmt.Errorf("%s must be 1-48 characters using letters, digits, underscore or hyphen", envCookieName)
	}
	if c.CookieDomain != "" && !validCookieDomain(c.CookieDomain) {
		return fmt.Errorf("%s is not a valid cookie domain", envCookieDomain)
	}
	if c.SessionTTL <= 0 {
		return fmt.Errorf("%s must be greater than zero", envSessionTTL)
	}
	if c.VerificationTTL <= 0 {
		return fmt.Errorf("%s must be greater than zero", envVerificationTTL)
	}
	if strings.HasPrefix(c.CookieName, "__Host-") && (!c.CookieSecure || c.CookieDomain != "") {
		return fmt.Errorf("%s: __Host- cookie names require Secure cookies and no domain", envCookieName)
	}
	if strings.HasPrefix(c.CookieName, "__Secure-") && !c.CookieSecure {
		return fmt.Errorf("%s: __Secure- cookie names require Secure cookies", envCookieName)
	}
	if c.Environment == "production" {
		if !c.CookieSecure {
			return fmt.Errorf("%s must be true when %s=production", envCookieSecure, envEnvironment)
		}
		if c.DevEmailDir != "" {
			return fmt.Errorf("%s is not allowed when %s=production", envDevEmailDir, envEnvironment)
		}
	}
	return nil
}

func validCookieDomain(domain string) bool {
	if len(domain) > 253 {
		return false
	}
	d := strings.TrimPrefix(domain, ".")
	if d == "" || strings.HasPrefix(d, "-") || strings.HasSuffix(d, "-") || strings.Contains(d, "..") {
		return false
	}
	for _, r := range d {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}
