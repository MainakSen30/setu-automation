package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// VerificationEmail is the message handed to an EmailSender. It deliberately
// lives only at the delivery boundary; callers must never log Token.
type VerificationEmail struct {
	To          string
	DisplayName string
	Token       string
	ExpiresAt   time.Time
}

// EmailSender is the small delivery boundary for verification messages.
// Implementations must not log tokens.
type EmailSender interface {
	Available() bool
	SendVerification(ctx context.Context, msg VerificationEmail) error
}

// UnavailableSender is used when no delivery mechanism is configured. It never
// pretends that a message was delivered.
type UnavailableSender struct{}

func (UnavailableSender) Available() bool { return false }

func (UnavailableSender) SendVerification(context.Context, VerificationEmail) error {
	return ErrEmailDeliveryUnavailable
}

// FileSender is a development-only outbox that writes each verification email
// as a mode-0600 JSON file in a local directory for manual inspection/testing.
// It must not be configured in production (see Config.Validate).
type FileSender struct {
	dir string
}

// NewFileSender prepares dir (creating it with mode 0700 if needed) and returns
// a development outbox sender.
func NewFileSender(dir string) (*FileSender, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("dev email directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create dev email directory: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat dev email directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("dev email path is not a directory")
	}
	return &FileSender{dir: dir}, nil
}

func (*FileSender) Available() bool { return true }

type devEmailFile struct {
	To          string    `json:"to"`
	DisplayName string    `json:"display_name"`
	Token       string    `json:"token"`
	ExpiresAt   time.Time `json:"expires_at"`
	CreatedAt   time.Time `json:"created_at"`
}

// SendVerification writes the message to a new file. Errors never include the
// token. The file is created with mode 0600 and O_EXCL.
func (s *FileSender) SendVerification(ctx context.Context, msg VerificationEmail) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	payload, err := json.Marshal(devEmailFile{
		To:          msg.To,
		DisplayName: msg.DisplayName,
		Token:       msg.Token,
		ExpiresAt:   msg.ExpiresAt,
		CreatedAt:   time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("%w: encode dev email: %v", ErrEmailDeliveryUnavailable, err)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("%w: generate dev email filename", ErrEmailDeliveryUnavailable)
	}
	name := fmt.Sprintf("verification-%d-%s.json", time.Now().UnixNano(), hex.EncodeToString(suffix))
	path := filepath.Join(s.dir, name)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("%w: create dev email file: %v", ErrEmailDeliveryUnavailable, err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("%w: write dev email file: %v", ErrEmailDeliveryUnavailable, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("%w: close dev email file: %v", ErrEmailDeliveryUnavailable, err)
	}
	return nil
}

// NewEmailSender selects the delivery boundary from configuration. In
// production no provider is implemented yet, so an UnavailableSender is
// returned unless a development outbox was explicitly configured (which
// Config.Validate rejects in production).
func NewEmailSender(cfg Config) (EmailSender, error) {
	if cfg.DevEmailDir != "" {
		if cfg.Environment == "production" {
			return nil, errors.New("dev email outbox is not allowed in production")
		}
		return NewFileSender(cfg.DevEmailDir)
	}
	return UnavailableSender{}, nil
}
