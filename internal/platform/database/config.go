// Package database provides PostgreSQL connection pooling and versioned
// migration infrastructure. It does not define application schema or tenant
// logic.
package database

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	envDatabaseURL          = "SETU_DATABASE_URL"
	envMigrationDatabaseURL = "SETU_MIGRATION_DATABASE_URL"
	envWorkerDatabaseURL    = "SETU_WORKER_DATABASE_URL"
	envDatabaseMaxConns     = "SETU_DATABASE_MAX_CONNS"
	envDatabaseMinConns     = "SETU_DATABASE_MIN_CONNS"
	envDatabaseMaxConnLife  = "SETU_DATABASE_MAX_CONN_LIFETIME"

	defaultMaxConns        = 10
	defaultMinConns        = 0
	defaultMaxConnLifetime = time.Hour
)

// Config holds PostgreSQL connection and pool settings.
type Config struct {
	// URL is a PostgreSQL connection URL, for example
	// postgres://user:password@localhost:5432/setu?sslmode=disable.
	URL string
	// MaxConns is the maximum number of connections in the pool.
	MaxConns int32
	// MinConns is the minimum number of idle connections kept in the pool.
	MinConns int32
	// MaxConnLifetime is the maximum amount of time a connection may be reused.
	MaxConnLifetime time.Duration
}

// EnvWorkerDatabaseURL names the dedicated worker connection environment variable.
const EnvWorkerDatabaseURL = envWorkerDatabaseURL

// LoadConfig reads runtime API database configuration from the environment.
// The runtime connection is never borrowed from the migration configuration.
//
// SETU_DATABASE_URL is required. Optional variables and their defaults:
//
//	SETU_DATABASE_MAX_CONNS         10
//	SETU_DATABASE_MIN_CONNS         0
//	SETU_DATABASE_MAX_CONN_LIFETIME 1h (Go duration syntax)
func LoadConfig() (Config, error) {
	rawURL := strings.TrimSpace(os.Getenv(envDatabaseURL))
	if rawURL == "" {
		return Config{}, fmt.Errorf("%s is required", envDatabaseURL)
	}

	cfg := Config{
		URL:             rawURL,
		MaxConns:        defaultMaxConns,
		MinConns:        defaultMinConns,
		MaxConnLifetime: defaultMaxConnLifetime,
	}

	if v := strings.TrimSpace(os.Getenv(envDatabaseMaxConns)); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be a whole number", envDatabaseMaxConns)
		}
		cfg.MaxConns = int32(n)
	}
	if v := strings.TrimSpace(os.Getenv(envDatabaseMinConns)); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be a whole number", envDatabaseMinConns)
		}
		cfg.MinConns = int32(n)
	}
	if v := strings.TrimSpace(os.Getenv(envDatabaseMaxConnLife)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be a Go duration such as 30m or 1h", envDatabaseMaxConnLife)
		}
		cfg.MaxConnLifetime = d
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadMigrationConfig reads the schema migration connection from the
// environment. Only SETU_MIGRATION_DATABASE_URL is accepted; the runtime URL
// is never used as a fallback. Pool settings do not apply to the migrator.
func LoadMigrationConfig() (Config, error) {
	rawURL := strings.TrimSpace(os.Getenv(envMigrationDatabaseURL))
	if rawURL == "" {
		return Config{}, fmt.Errorf("%s is required", envMigrationDatabaseURL)
	}
	cfg := Config{
		URL:             rawURL,
		MaxConns:        defaultMaxConns,
		MinConns:        defaultMinConns,
		MaxConnLifetime: defaultMaxConnLifetime,
	}
	if err := validateURL(rawURL); err != nil {
		return Config{}, fmt.Errorf("%s: %w", envMigrationDatabaseURL, err)
	}
	return cfg, nil
}

// Validate checks the connection URL and pool settings. Error messages never
// include the URL, any embedded password, or raw invalid parameter values.
func (c Config) Validate() error {
	if strings.TrimSpace(c.URL) == "" {
		return fmt.Errorf("%s is required", envDatabaseURL)
	}
	if err := validateURL(c.URL); err != nil {
		return fmt.Errorf("%s: %w", envDatabaseURL, err)
	}
	if c.MaxConns < 1 {
		return fmt.Errorf("%s must be at least 1", envDatabaseMaxConns)
	}
	if c.MinConns < 0 {
		return fmt.Errorf("%s must not be negative", envDatabaseMinConns)
	}
	if c.MinConns > c.MaxConns {
		return fmt.Errorf("%s must not exceed %s", envDatabaseMinConns, envDatabaseMaxConns)
	}
	if c.MaxConnLifetime <= 0 {
		return fmt.Errorf("%s must be greater than zero", envDatabaseMaxConnLife)
	}
	return nil
}

// Redact returns s with the connection URL and any embedded password replaced,
// so the result is safe to log or return in errors.
func (c Config) Redact(s string) string {
	return redact(s, c.URL)
}

func validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New(redact(err.Error(), raw))
	}
	if scheme := strings.ToLower(u.Scheme); scheme != "postgres" && scheme != "postgresql" {
		return errors.New("URL scheme must be postgres or postgresql")
	}
	if u.Hostname() == "" {
		return errors.New("URL must include a host")
	}
	if strings.TrimPrefix(u.Path, "/") == "" {
		return errors.New("URL must include a database name")
	}
	if _, err := pgxpool.ParseConfig(raw); err != nil {
		return fmt.Errorf("invalid connection parameters: %s", redact(err.Error(), raw))
	}
	return nil
}

// sanitizeError redacts URL credentials from err's message. It returns err
// unchanged when no redaction was needed, preserving error wrapping.
func sanitizeError(err error, rawURLs ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	clean := redact(msg, rawURLs...)
	if clean == msg {
		return err
	}
	return errors.New(clean)
}

func redact(s string, rawURLs ...string) string {
	for _, raw := range rawURLs {
		if raw == "" {
			continue
		}
		s = strings.ReplaceAll(s, raw, "<redacted-url>")

		u, err := url.Parse(raw)
		if err != nil || u.User == nil {
			continue
		}
		pw, ok := u.User.Password()
		if !ok || pw == "" {
			continue
		}
		s = strings.ReplaceAll(s, pw, "<redacted>")
		if enc := strings.TrimPrefix(url.UserPassword("", pw).String(), ":"); enc != "" {
			s = strings.ReplaceAll(s, enc, "<redacted>")
		}
	}
	return s
}

// LoadWorkerConfig reads the dedicated setu_worker connection from
// SETU_WORKER_DATABASE_URL. It never falls back to the API runtime URL.
func LoadWorkerConfig() (Config, error) {
	rawURL := strings.TrimSpace(os.Getenv(envWorkerDatabaseURL))
	if rawURL == "" {
		return Config{}, fmt.Errorf("%s is required", envWorkerDatabaseURL)
	}
	cfg := Config{
		URL:             rawURL,
		MaxConns:        defaultMaxConns,
		MinConns:        defaultMinConns,
		MaxConnLifetime: defaultMaxConnLifetime,
	}
	if err := validateURL(rawURL); err != nil {
		return Config{}, fmt.Errorf("%s: %w", envWorkerDatabaseURL, err)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil || u.User.Username() != "setu_worker" {
		return Config{}, fmt.Errorf("%s must authenticate as setu_worker", envWorkerDatabaseURL)
	}
	return cfg, nil
}
