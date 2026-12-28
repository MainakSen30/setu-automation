package config

import "testing"

func TestLoadDefault(t *testing.T) {
	t.Setenv("SETU_HTTP_ADDR", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.HTTPAddr != defaultHTTPAddr {
		t.Errorf("HTTPAddr = %q, want %q", cfg.HTTPAddr, defaultHTTPAddr)
	}
}

func TestLoadOverride(t *testing.T) {
	t.Setenv("SETU_HTTP_ADDR", "127.0.0.1:9090")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.HTTPAddr != "127.0.0.1:9090" {
		t.Errorf("HTTPAddr = %q, want 127.0.0.1:9090", cfg.HTTPAddr)
	}
}

func TestLoadInvalidAddr(t *testing.T) {
	for _, addr := range []string{"not-an-address", "localhost", "localhost:"} {
		t.Run(addr, func(t *testing.T) {
			t.Setenv("SETU_HTTP_ADDR", addr)

			if _, err := Load(); err == nil {
				t.Fatal("Load() error = nil, want error")
			}
		})
	}
}
