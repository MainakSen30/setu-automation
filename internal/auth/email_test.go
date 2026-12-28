package auth

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnavailableSender(t *testing.T) {
	sender := UnavailableSender{}
	if sender.Available() {
		t.Error("Available() = true, want false")
	}
	if err := sender.SendVerification(context.Background(), VerificationEmail{}); !errors.Is(err, ErrEmailDeliveryUnavailable) {
		t.Errorf("SendVerification() error = %v, want ErrEmailDeliveryUnavailable", err)
	}
}

func TestNewEmailSenderSelection(t *testing.T) {
	sender, err := NewEmailSender(Config{})
	if err != nil {
		t.Fatalf("NewEmailSender(default) error = %v", err)
	}
	if sender.Available() {
		t.Error("default sender Available() = true, want false")
	}

	if _, err := NewEmailSender(Config{Environment: "production", DevEmailDir: t.TempDir()}); err == nil {
		t.Error("NewEmailSender(production with dev outbox) error = nil, want error")
	}

	dir := filepath.Join(t.TempDir(), "outbox")
	sender, err = NewEmailSender(Config{Environment: "development", DevEmailDir: dir})
	if err != nil {
		t.Fatalf("NewEmailSender(development) error = %v", err)
	}
	if !sender.Available() {
		t.Error("development sender Available() = false, want true")
	}
}

func TestFileSenderWritesPrivateOutboxFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "outbox")
	sender, err := NewFileSender(dir)
	if err != nil {
		t.Fatalf("NewFileSender() error = %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat outbox: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("outbox mode = %o, want 700", perm)
	}

	msg := VerificationEmail{
		To:          "user@example.com",
		DisplayName: "Ada",
		Token:       "raw-verification-token-must-not-leak",
		ExpiresAt:   time.Now().Add(time.Hour).UTC(),
	}
	if err := sender.SendVerification(context.Background(), msg); err != nil {
		t.Fatalf("SendVerification() error = %v", err)
	}
	if err := sender.SendVerification(context.Background(), msg); err != nil {
		t.Fatalf("second SendVerification() error = %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("outbox entries = %d, want 2", len(entries))
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat outbox file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %o, want 600", entry.Name(), perm)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read outbox file: %v", err)
		}
		var got devEmailFile
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("decode outbox file: %v", err)
		}
		if got.To != msg.To || got.DisplayName != msg.DisplayName || got.Token != msg.Token || !got.ExpiresAt.Equal(msg.ExpiresAt) {
			t.Errorf("outbox file = %+v, want message %+v", got, msg)
		}
	}
}

func TestFileSenderValidationAndSafeErrors(t *testing.T) {
	if _, err := NewFileSender("   "); err == nil {
		t.Error("NewFileSender(blank) error = nil, want error")
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileSender(file); err == nil {
		t.Error("NewFileSender(file) error = nil, want error")
	}

	dir := filepath.Join(t.TempDir(), "readonly")
	sender, err := NewFileSender(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	token := "raw-token-that-must-not-appear-in-error"
	err = sender.SendVerification(context.Background(), VerificationEmail{To: "a@b.com", Token: token})
	if !errors.Is(err, ErrEmailDeliveryUnavailable) {
		t.Fatalf("SendVerification() error = %v, want ErrEmailDeliveryUnavailable", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Error("SendVerification() error contains the raw token")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sender.SendVerification(ctx, VerificationEmail{}); !errors.Is(err, context.Canceled) {
		t.Errorf("SendVerification(canceled) error = %v, want context.Canceled", err)
	}
}
