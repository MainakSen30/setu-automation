package organisation

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	envWorkerPollInterval = "SETU_WORKER_POLL_INTERVAL"
	envWorkerLeaseSeconds = "SETU_WORKER_LEASE_SECONDS"
	envWorkerBatchSize    = "SETU_WORKER_BATCH_SIZE"
	envWorkerConcurrency  = "SETU_WORKER_CONCURRENCY"
	envWorkerID           = "SETU_WORKER_ID"

	defaultPollInterval = time.Second
	idlePollInterval    = 5 * time.Second
	defaultLeaseSeconds = 60
	defaultBatchSize    = 10
	defaultConcurrency  = 4
	maxConcurrency      = 32
	providerTimeout     = 10 * time.Second
)

// WorkerConfig holds in-process invitation outbox worker settings. The
// authoritative max_attempts value lives in PostgreSQL and is never overridden
// by configuration.
type WorkerConfig struct {
	PollInterval time.Duration
	IdleInterval time.Duration
	LeaseSeconds int
	BatchSize    int
	Concurrency  int
	WorkerID     string
}

// LoadWorkerConfig reads optional worker tuning from the environment.
func LoadWorkerConfig() (WorkerConfig, error) {
	cfg := WorkerConfig{
		PollInterval: defaultPollInterval,
		IdleInterval: idlePollInterval,
		LeaseSeconds: defaultLeaseSeconds,
		BatchSize:    defaultBatchSize,
		Concurrency:  defaultConcurrency,
		WorkerID:     strings.TrimSpace(os.Getenv(envWorkerID)),
	}
	if v := strings.TrimSpace(os.Getenv(envWorkerPollInterval)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 50*time.Millisecond || d > time.Minute {
			return WorkerConfig{}, fmt.Errorf("%s must be a Go duration between 50ms and 1m", envWorkerPollInterval)
		}
		cfg.PollInterval = d
	}
	if v := strings.TrimSpace(os.Getenv(envWorkerLeaseSeconds)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 5 || n > 3600 {
			return WorkerConfig{}, fmt.Errorf("%s must be a whole number between 5 and 3600", envWorkerLeaseSeconds)
		}
		cfg.LeaseSeconds = n
	}
	if v := strings.TrimSpace(os.Getenv(envWorkerBatchSize)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			return WorkerConfig{}, fmt.Errorf("%s must be a whole number between 1 and 100", envWorkerBatchSize)
		}
		cfg.BatchSize = n
	}
	if v := strings.TrimSpace(os.Getenv(envWorkerConcurrency)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxConcurrency {
			return WorkerConfig{}, fmt.Errorf("%s must be a whole number between 1 and %d", envWorkerConcurrency, maxConcurrency)
		}
		cfg.Concurrency = n
	}
	if cfg.WorkerID != "" && (len(cfg.WorkerID) > 128 || strings.TrimSpace(cfg.WorkerID) != cfg.WorkerID) {
		return WorkerConfig{}, fmt.Errorf("%s must be at most 128 characters with no surrounding whitespace", envWorkerID)
	}
	return cfg, nil
}

// LoadOutboxKeyring reads the versioned outbox KEK file using
// SETU_OUTBOX_KEYRING_FILE and optional SETU_OUTBOX_KEY_VERSION.
func LoadOutboxKeyring() (*Keyring, error) {
	return LoadKeyring(os.Getenv(envOutboxKeyringFile), os.Getenv(envOutboxKeyVersion))
}

// Validate checks worker settings for use by tests and runtime wiring.
func (c WorkerConfig) Validate() error {
	if c.PollInterval < 50*time.Millisecond || c.IdleInterval < c.PollInterval {
		return errors.New("invalid worker poll interval")
	}
	if c.LeaseSeconds < 5 || c.LeaseSeconds > 3600 {
		return errors.New("invalid worker lease seconds")
	}
	if c.BatchSize < 1 || c.BatchSize > 100 {
		return errors.New("invalid worker batch size")
	}
	if c.Concurrency < 1 || c.Concurrency > maxConcurrency {
		return errors.New("invalid worker concurrency")
	}
	if c.WorkerID != "" && (len(c.WorkerID) > 128 || strings.TrimSpace(c.WorkerID) != c.WorkerID) {
		return errors.New("invalid worker ID")
	}
	return nil
}
