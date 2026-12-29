package database

import (
	"strings"
	"testing"
	"time"
)

const validDatabaseURL = "postgres://setu:local-secret@localhost:5432/setu?sslmode=disable"

func setDatabaseEnv(t *testing.T, url, maxConns, minConns, lifetime string) {
	t.Helper()
	t.Setenv(envDatabaseURL, url)
	t.Setenv(envDatabaseMaxConns, maxConns)
	t.Setenv(envDatabaseMinConns, minConns)
	t.Setenv(envDatabaseMaxConnLife, lifetime)
}

func TestLoadConfigMissingURL(t *testing.T) {
	setDatabaseEnv(t, "", "", "", "")

	_, err := LoadConfig()
	if err == nil {
		t.Fatal("LoadConfig() error = nil, want error")
	}
	if !strings.Contains(err.Error(), envDatabaseURL) {
		t.Errorf("error = %q, want mention of %s", err, envDatabaseURL)
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	setDatabaseEnv(t, validDatabaseURL, "", "", "")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.URL != validDatabaseURL {
		t.Errorf("URL = %q, want %q", cfg.URL, validDatabaseURL)
	}
	if cfg.MaxConns != 10 {
		t.Errorf("MaxConns = %d, want 10", cfg.MaxConns)
	}
	if cfg.MinConns != 0 {
		t.Errorf("MinConns = %d, want 0", cfg.MinConns)
	}
	if cfg.MaxConnLifetime != time.Hour {
		t.Errorf("MaxConnLifetime = %v, want 1h", cfg.MaxConnLifetime)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	setDatabaseEnv(t, validDatabaseURL, "25", "3", "30m")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.MaxConns != 25 {
		t.Errorf("MaxConns = %d, want 25", cfg.MaxConns)
	}
	if cfg.MinConns != 3 {
		t.Errorf("MinConns = %d, want 3", cfg.MinConns)
	}
	if cfg.MaxConnLifetime != 30*time.Minute {
		t.Errorf("MaxConnLifetime = %v, want 30m", cfg.MaxConnLifetime)
	}
}

func TestLoadConfigInvalid(t *testing.T) {
	const secret = "local-secret"

	cases := []struct {
		name        string
		url         string
		maxConns    string
		minConns    string
		lifetime    string
		wantContain string
	}{
		{name: "not a URL", url: "not-a-url", wantContain: envDatabaseURL},
		{name: "unsupported scheme", url: "mysql://setu:" + secret + "@localhost:3306/setu", wantContain: "scheme"},
		{name: "missing host", url: "postgres://setu:" + secret + "@/setu", wantContain: "host"},
		{name: "missing database name", url: "postgres://setu:" + secret + "@localhost:5432", wantContain: "database name"},
		{name: "empty database name", url: "postgres://setu:" + secret + "@localhost:5432/", wantContain: "database name"},
		{name: "invalid port", url: "postgres://setu:" + secret + "@localhost:notaport/setu", wantContain: envDatabaseURL},
		{name: "invalid connection parameter", url: "postgres://setu:" + secret + "@localhost:5432/setu?sslmode=bogus", wantContain: envDatabaseURL},
		{name: "max conns not a number", url: validDatabaseURL, maxConns: "ten", wantContain: envDatabaseMaxConns},
		{name: "max conns zero", url: validDatabaseURL, maxConns: "0", wantContain: envDatabaseMaxConns},
		{name: "min conns negative", url: validDatabaseURL, minConns: "-1", wantContain: envDatabaseMinConns},
		{name: "min conns exceeds max", url: validDatabaseURL, maxConns: "5", minConns: "6", wantContain: envDatabaseMinConns},
		{name: "lifetime invalid duration", url: validDatabaseURL, lifetime: "soon", wantContain: envDatabaseMaxConnLife},
		{name: "lifetime zero", url: validDatabaseURL, lifetime: "0s", wantContain: envDatabaseMaxConnLife},
		{name: "lifetime negative", url: validDatabaseURL, lifetime: "-5m", wantContain: envDatabaseMaxConnLife},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setDatabaseEnv(t, tc.url, tc.maxConns, tc.minConns, tc.lifetime)

			_, err := LoadConfig()
			if err == nil {
				t.Fatal("LoadConfig() error = nil, want error")
			}
			if !strings.Contains(err.Error(), tc.wantContain) {
				t.Errorf("error = %q, want substring %q", err, tc.wantContain)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaks password: %q", err)
			}
		})
	}
}

func TestConfigRedact(t *testing.T) {
	const secret = "local-secret"
	cfg := Config{URL: validDatabaseURL}

	got := cfg.Redact("connecting to " + validDatabaseURL + " with password " + secret)
	if strings.Contains(got, validDatabaseURL) || strings.Contains(got, secret) {
		t.Errorf("Redact() = %q, still contains URL or password", got)
	}
}

func TestConfigValidateAcceptsPostgresqlScheme(t *testing.T) {
	cfg := Config{
		URL:             "postgresql://setu:local-secret@localhost:5432/setu",
		MaxConns:        1,
		MinConns:        0,
		MaxConnLifetime: time.Minute,
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate() error = %v, want nil", err)
	}
}

func TestConfigValidateRejectsEmptyURL(t *testing.T) {
	cfg := Config{MaxConns: 1, MaxConnLifetime: time.Minute}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() error = nil, want error")
	}
}

func TestLoadMigrationConfigRequiresOnlyMigrationURL(t *testing.T) {
	t.Setenv(envDatabaseURL, validDatabaseURL)
	t.Setenv(envMigrationDatabaseURL, "")

	_, err := LoadMigrationConfig()
	if err == nil {
		t.Fatal("LoadMigrationConfig() error = nil, want error")
	}
	if !strings.Contains(err.Error(), envMigrationDatabaseURL) {
		t.Errorf("error = %q, want mention of %s", err, envMigrationDatabaseURL)
	}
}

func TestLoadMigrationConfigDefaultsAndIgnoresRuntimeSettings(t *testing.T) {
	const migrationURL = "postgres://setu_migrator:migration-secret@localhost:5432/setu?sslmode=disable"
	t.Setenv(envDatabaseURL, "postgres://setu_runtime:runtime-secret@localhost:5432/setu?sslmode=disable")
	t.Setenv(envMigrationDatabaseURL, migrationURL)
	t.Setenv(envDatabaseMaxConns, "not-a-number")
	t.Setenv(envDatabaseMinConns, "-1")
	t.Setenv(envDatabaseMaxConnLife, "not-a-duration")

	cfg, err := LoadMigrationConfig()
	if err != nil {
		t.Fatalf("LoadMigrationConfig() error = %v", err)
	}
	if cfg.URL != migrationURL {
		t.Errorf("URL = %q, want %q", cfg.URL, migrationURL)
	}
	if cfg.MaxConns != defaultMaxConns || cfg.MinConns != defaultMinConns || cfg.MaxConnLifetime != defaultMaxConnLifetime {
		t.Errorf("migration pool defaults = (%d, %d, %v), want defaults", cfg.MaxConns, cfg.MinConns, cfg.MaxConnLifetime)
	}
}

func TestLoadMigrationConfigRejectsInvalidURLAndRedacts(t *testing.T) {
	const secret = "migration-secret"
	t.Setenv(envMigrationDatabaseURL, "postgres://setu_migrator:"+secret+"@localhost:notaport/setu")

	_, err := LoadMigrationConfig()
	if err == nil {
		t.Fatal("LoadMigrationConfig() error = nil, want error")
	}
	if !strings.Contains(err.Error(), envMigrationDatabaseURL) {
		t.Errorf("error = %q, want mention of %s", err, envMigrationDatabaseURL)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks password: %q", err)
	}
}
