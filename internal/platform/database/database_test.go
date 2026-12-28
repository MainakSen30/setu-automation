package database

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func testPoolConfig(url string) Config {
	return Config{
		URL:             url,
		MaxConns:        4,
		MinConns:        0,
		MaxConnLifetime: time.Minute,
	}
}

func TestPoolConfigAppliesSettings(t *testing.T) {
	cfg := Config{
		URL:             validDatabaseURL,
		MaxConns:        7,
		MinConns:        2,
		MaxConnLifetime: 20 * time.Minute,
	}

	poolCfg, err := poolConfig(cfg)
	if err != nil {
		t.Fatalf("poolConfig() error = %v", err)
	}
	if poolCfg.MaxConns != 7 {
		t.Errorf("MaxConns = %d, want 7", poolCfg.MaxConns)
	}
	if poolCfg.MinConns != 2 {
		t.Errorf("MinConns = %d, want 2", poolCfg.MinConns)
	}
	if poolCfg.MaxConnLifetime != 20*time.Minute {
		t.Errorf("MaxConnLifetime = %v, want 20m", poolCfg.MaxConnLifetime)
	}
	if poolCfg.ConnConfig.ConnectTimeout != defaultConnectTimeout {
		t.Errorf("ConnectTimeout = %v, want %v", poolCfg.ConnConfig.ConnectTimeout, defaultConnectTimeout)
	}
}

func TestPoolConfigUsesEnvironmentDefaults(t *testing.T) {
	setDatabaseEnv(t, validDatabaseURL, "", "", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	poolCfg, err := poolConfig(cfg)
	if err != nil {
		t.Fatalf("poolConfig() error = %v", err)
	}
	if poolCfg.MaxConns != 10 {
		t.Errorf("MaxConns = %d, want 10", poolCfg.MaxConns)
	}
	if poolCfg.MinConns != 0 {
		t.Errorf("MinConns = %d, want 0", poolCfg.MinConns)
	}
	if poolCfg.MaxConnLifetime != time.Hour {
		t.Errorf("MaxConnLifetime = %v, want 1h", poolCfg.MaxConnLifetime)
	}
	if poolCfg.ConnConfig.ConnectTimeout != defaultConnectTimeout {
		t.Errorf("ConnectTimeout = %v, want %v", poolCfg.ConnConfig.ConnectTimeout, defaultConnectTimeout)
	}
}

func TestPoolConfigPreservesURLConnectTimeout(t *testing.T) {
	cfg := testPoolConfig(validDatabaseURL + "&connect_timeout=3")

	poolCfg, err := poolConfig(cfg)
	if err != nil {
		t.Fatalf("poolConfig() error = %v", err)
	}
	if poolCfg.ConnConfig.ConnectTimeout != 3*time.Second {
		t.Errorf("ConnectTimeout = %v, want 3s", poolCfg.ConnConfig.ConnectTimeout)
	}
}

func TestNewInvalidConfig(t *testing.T) {
	const secret = "s3cr3t-password"

	cases := []struct {
		name string
		cfg  Config
	}{
		{name: "missing URL", cfg: Config{MaxConns: 1, MaxConnLifetime: time.Minute}},
		{name: "invalid URL", cfg: Config{URL: "postgres://setu:" + secret + "@localhost:notaport/setu", MaxConns: 1, MaxConnLifetime: time.Minute}},
		{name: "invalid max conns", cfg: Config{URL: validDatabaseURL, MaxConns: 0, MaxConnLifetime: time.Minute}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, err := New(context.Background(), tc.cfg)
			if err == nil {
				t.Fatal("New() error = nil, want error")
			}
			if pool != nil {
				t.Errorf("New() pool = %v, want nil", pool)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaks password: %q", err)
			}
		})
	}
}

func TestNewConnectionFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	const secret = "s3cr3t-password"
	cfg := Config{
		URL:             "postgres://setu:" + secret + "@" + addr + "/setu?sslmode=disable&connect_timeout=1",
		MaxConns:        2,
		MinConns:        0,
		MaxConnLifetime: time.Minute,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := New(ctx, cfg)
	if err == nil {
		pool.Close()
		t.Fatal("New() error = nil, want connection error")
	}
	if pool != nil {
		t.Errorf("New() pool = %v, want nil", pool)
	}
	if !strings.Contains(err.Error(), "ping database") {
		t.Errorf("error = %q, want ping context", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks password: %q", err)
	}
}

func TestNewHonoursCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	const secret = "s3cr3t-password"
	cfg := testPoolConfig("postgres://setu:" + secret + "@127.0.0.1:1/setu?sslmode=disable")

	pool, err := New(ctx, cfg)
	if err == nil {
		pool.Close()
		t.Fatal("New() error = nil, want error")
	}
	if pool != nil {
		t.Errorf("New() pool = %v, want nil", pool)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled in chain", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks password: %q", err)
	}
}

func TestNewMigratorRejectsMissingDirectory(t *testing.T) {
	cfg := testPoolConfig(validDatabaseURL)

	m, err := NewMigrator(cfg, t.TempDir()+"/missing")
	if err == nil {
		t.Fatal("NewMigrator() error = nil, want error")
	}
	if m != nil {
		t.Errorf("NewMigrator() = %v, want nil", m)
	}
	if !strings.Contains(err.Error(), "migrations directory") {
		t.Errorf("error = %q, want migrations directory context", err)
	}
}

func TestNewMigratorRejectsInvalidConfig(t *testing.T) {
	const secret = "s3cr3t-password"
	cfg := Config{
		URL:             "postgres://setu:" + secret + "@localhost:notaport/setu",
		MaxConns:        1,
		MaxConnLifetime: time.Minute,
	}

	m, err := NewMigrator(cfg, t.TempDir())
	if err == nil {
		t.Fatal("NewMigrator() error = nil, want error")
	}
	if m != nil {
		t.Errorf("NewMigrator() = %v, want nil", m)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks password: %q", err)
	}
}
