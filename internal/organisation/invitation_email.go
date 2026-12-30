package organisation

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// InvitationEmail is the message handed to an InvitationSender. It lives only
// at the delivery boundary; callers must never log Token.
type InvitationEmail struct {
	To               string
	OrganisationName string
	Role             string
	Token            string
	ExpiresAt        time.Time
}

// InvitationSender is the delivery boundary for invitation messages.
// Implementations must not log or persist raw tokens.
type InvitationSender interface {
	Available() bool
	SendInvitation(ctx context.Context, msg InvitationEmail) error
}

// UnavailableInvitationSender is used when no delivery mechanism is configured.
type UnavailableInvitationSender struct{}

func (UnavailableInvitationSender) Available() bool { return false }

func (UnavailableInvitationSender) SendInvitation(context.Context, InvitationEmail) error {
	return ErrInvitationDeliveryUnavailable
}

// FileInvitationSender is a development-only outbox that writes each invitation
// as a mode-0600 JSON file in a local directory for manual inspection/testing.
type FileInvitationSender struct {
	dir string
}

// NewInvitationSender selects the delivery boundary. An empty devDir returns
// the fail-closed UnavailableInvitationSender.
func NewInvitationSender(devDir string) (InvitationSender, error) {
	devDir = strings.TrimSpace(devDir)
	if devDir == "" {
		return UnavailableInvitationSender{}, nil
	}
	return NewFileInvitationSender(devDir)
}

// NewFileInvitationSender prepares dir (mode 0700 if needed) and returns a
// development outbox sender.
func NewFileInvitationSender(dir string) (*FileInvitationSender, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, fmt.Errorf("dev invitation directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create dev invitation directory: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat dev invitation directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("dev invitation path is not a directory")
	}
	return &FileInvitationSender{dir: dir}, nil
}

func (*FileInvitationSender) Available() bool { return true }

// SendInvitationWithKey implements IdempotentInvitationSender for local dev:
// the filename is derived from the outbox idempotency key so a repeated
// delivery attempt reuses the same file instead of writing a duplicate.
func (s *FileInvitationSender) SendInvitationWithKey(ctx context.Context, msg InvitationEmail, idempotencyKey string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(idempotencyKey))
	name := "invitation-" + hex.EncodeToString(sum[:16]) + ".json"
	if err := s.writeEmail(name, msg); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return name, nil
}

type devInvitationEmail struct {
	To               string    `json:"to"`
	OrganisationName string    `json:"organisation_name"`
	Role             string    `json:"role"`
	Token            string    `json:"token"`
	ExpiresAt        time.Time `json:"expires_at"`
	CreatedAt        time.Time `json:"created_at"`
}

// SendInvitation writes the message to a new mode-0600 file. Errors never
// include the token.
func (s *FileInvitationSender) SendInvitation(ctx context.Context, msg InvitationEmail) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("%w: generate dev invitation filename", ErrInvitationDeliveryUnavailable)
	}
	return s.writeEmail(fmt.Sprintf("invitation-%d-%s.json", time.Now().UnixNano(), hex.EncodeToString(suffix)), msg)
}

func (s *FileInvitationSender) writeEmail(name string, msg InvitationEmail) error {
	payload, err := json.Marshal(devInvitationEmail{
		To:               msg.To,
		OrganisationName: msg.OrganisationName,
		Role:             msg.Role,
		Token:            msg.Token,
		ExpiresAt:        msg.ExpiresAt,
		CreatedAt:        time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("%w: encode dev invitation email: %v", ErrInvitationDeliveryUnavailable, err)
	}
	path := filepath.Join(s.dir, name)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("%w: create dev invitation file: %v", ErrInvitationDeliveryUnavailable, err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("%w: write dev invitation file: %v", ErrInvitationDeliveryUnavailable, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("%w: close dev invitation file: %v", ErrInvitationDeliveryUnavailable, err)
	}
	return nil
}
