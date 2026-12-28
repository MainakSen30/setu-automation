// Package config loads API process configuration from the environment.
package config

import (
	"fmt"
	"net"
	"os"
)

const (
	httpAddrEnv     = "SETU_HTTP_ADDR"
	defaultHTTPAddr = ":8090"
)

// Config holds the runtime configuration for the API process.
type Config struct {
	// HTTPAddr is the TCP address the API listens on, for example ":8090".
	HTTPAddr string
}

// Load reads configuration from environment variables, applying defaults.
// It returns an error when a value is present but invalid.
func Load() (Config, error) {
	addr := os.Getenv(httpAddrEnv)
	if addr == "" {
		addr = defaultHTTPAddr
	}
	if err := validateAddr(addr); err != nil {
		return Config{}, fmt.Errorf("%s: %w", httpAddrEnv, err)
	}
	return Config{HTTPAddr: addr}, nil
}

func validateAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid TCP address %q: %w", addr, err)
	}
	if port == "" {
		return fmt.Errorf("invalid TCP address %q: missing port", addr)
	}
	return nil
}
