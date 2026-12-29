package organisation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestLoadInvitationTTL(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv(envInvitationTTL, "")
		got, err := LoadInvitationTTL()
		if err != nil || got != DefaultInvitationTTL {
			t.Fatalf("LoadInvitationTTL() = (%v, %v), want (%v, nil)", got, err, DefaultInvitationTTL)
		}
	})
	t.Run("configured", func(t *testing.T) {
		t.Setenv(envInvitationTTL, "30m")
		got, err := LoadInvitationTTL()
		if err != nil || got != 30*time.Minute {
			t.Fatalf("LoadInvitationTTL() = (%v, %v), want (30m, nil)", got, err)
		}
	})
	for _, raw := range []string{"not-a-duration", "0s", "-1h", "721h"} {
		t.Run("invalid "+raw, func(t *testing.T) {
			t.Setenv(envInvitationTTL, raw)
			if _, err := LoadInvitationTTL(); err == nil {
				t.Fatalf("LoadInvitationTTL(%q) error = nil, want error", raw)
			}
		})
	}
}

func TestInvitationValidation(t *testing.T) {
	email, err := normaliseInvitationEmail("  Invitee@Example.COM  ")
	if err != nil || email != "invitee@example.com" {
		t.Fatalf("normaliseInvitationEmail() = (%q, %v), want lowercase trimmed", email, err)
	}
	for _, raw := range []string{"", "   ", "no-at", "a@b@c", "a@", "@b", "a b@example.com", "user@example.com\x00"} {
		if _, err := normaliseInvitationEmail(raw); !IsValidationError(err) {
			t.Errorf("normaliseInvitationEmail(%q) error = %v, want validation error", raw, err)
		}
	}
	for raw, want := range map[string]Role{"admin": RoleAdmin, " Member ": RoleMember} {
		got, err := normaliseInvitationRole(raw)
		if err != nil || got != want {
			t.Errorf("normaliseInvitationRole(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "owner", "superadmin"} {
		if _, err := normaliseInvitationRole(raw); !IsValidationError(err) {
			t.Errorf("normaliseInvitationRole(%q) error = %v, want validation error", raw, err)
		}
	}
	for raw, want := range map[string]Role{"admin": RoleAdmin, "member": RoleMember} {
		got, err := normaliseMemberRole(raw)
		if err != nil || got != want {
			t.Errorf("normaliseMemberRole(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "owner", "superadmin"} {
		if _, err := normaliseMemberRole(raw); !IsValidationError(err) {
			t.Errorf("normaliseMemberRole(%q) error = %v, want validation error", raw, err)
		}
	}
}

func TestInvitationTokenGeneration(t *testing.T) {
	first, err := generateInvitationToken()
	if err != nil {
		t.Fatalf("generateInvitationToken() error = %v", err)
	}
	second, err := generateInvitationToken()
	if err != nil {
		t.Fatalf("generateInvitationToken() second error = %v", err)
	}
	if len(first) != 43 || strings.ContainsAny(first, "+/=") {
		t.Errorf("token = %q, want 43-char unpadded base64url", first)
	}
	if first == second {
		t.Error("two generated tokens are equal")
	}
	if hashInvitationToken(first) == hashInvitationToken(second) {
		t.Error("two generated tokens hash to the same value")
	}
	if hashInvitationToken(first) != hashInvitationToken(first) {
		t.Error("hashInvitationToken is not deterministic")
	}
}

func TestInvitationSenders(t *testing.T) {
	var unavailable UnavailableInvitationSender
	if unavailable.Available() {
		t.Error("UnavailableInvitationSender.Available() = true, want false")
	}
	if err := unavailable.SendInvitation(context.Background(), InvitationEmail{}); !errors.Is(err, ErrInvitationDeliveryUnavailable) {
		t.Errorf("UnavailableInvitationSender.SendInvitation() error = %v, want ErrInvitationDeliveryUnavailable", err)
	}
	if _, err := NewInvitationSender(" "); err != nil {
		t.Fatalf("NewInvitationSender(empty) error = %v", err)
	}
	sender, err := NewInvitationSender(t.TempDir())
	if err != nil || !sender.Available() {
		t.Fatalf("NewInvitationSender(dir) = (%v, %v)", sender, err)
	}

	dir := t.TempDir()
	fileSender, err := NewFileInvitationSender(dir)
	if err != nil {
		t.Fatalf("NewFileInvitationSender() error = %v", err)
	}
	msg := InvitationEmail{
		To:               "invitee@example.com",
		OrganisationName: "Acme",
		Role:             "member",
		Token:            "test-token-value",
		ExpiresAt:        time.Now().Add(time.Hour).UTC(),
	}
	if err := fileSender.SendInvitation(context.Background(), msg); err != nil {
		t.Fatalf("SendInvitation() error = %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("dev outbox entries = %d, err = %v, want 1", len(entries), err)
	}
	info, err := os.Stat(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("stat dev invitation file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("dev invitation file mode = %o, want 600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("read dev invitation file: %v", err)
	}
	var decoded devInvitationEmail
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode dev invitation file: %v", err)
	}
	if decoded.To != msg.To || decoded.OrganisationName != msg.OrganisationName || decoded.Role != msg.Role || decoded.Token != msg.Token {
		t.Errorf("decoded dev invitation = %+v", decoded)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := fileSender.SendInvitation(ctx, msg); !errors.Is(err, context.Canceled) {
		t.Errorf("SendInvitation(cancelled) error = %v, want context.Canceled", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("dev outbox entries after cancelled send = %d, want 1", len(entries))
	}
}

func TestMapDomainPgError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{name: "permission", err: &pgconn.PgError{Message: "setu_permission_denied"}, want: ErrPermissionDenied},
		{name: "membership not found", err: &pgconn.PgError{Message: "setu_membership_not_found"}, want: ErrMembershipNotFound},
		{name: "invitation not found", err: &pgconn.PgError{Message: "setu_invitation_not_found"}, want: ErrInvitationNotFound},
		{name: "invitation not pending", err: &pgconn.PgError{Message: "setu_invitation_not_pending"}, want: ErrInvitationNotPending},
		{name: "invalid invitation", err: &pgconn.PgError{Message: "setu_invalid_invitation"}, want: ErrInvitationInvalid},
		{name: "already member", err: &pgconn.PgError{Message: "setu_already_member"}, want: ErrAlreadyMember},
		{name: "invalid membership state", err: &pgconn.PgError{Message: "setu_invalid_membership_state"}, want: ErrInvalidMembershipState},
		{name: "pending invitation unique", err: &pgconn.PgError{Code: "23505", ConstraintName: "organisation_invitations_one_pending_per_email_idx"}, want: ErrInvitationExists},
		{name: "membership unique", err: &pgconn.PgError{Code: "23505", ConstraintName: "organisation_memberships_organisation_id_user_id_key"}, want: ErrAlreadyMember},
		{name: "last owner", err: &pgconn.PgError{Code: "23514", Message: "organisation abc must have at least one active owner"}, want: ErrLastOwner},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mapDomainPgError(tc.err); !errors.Is(got, tc.want) {
				t.Errorf("mapDomainPgError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
	if got := mapDomainPgError(errors.New("plain")); got != nil {
		t.Errorf("mapDomainPgError(plain) = %v, want nil", got)
	}
	if got := mapDomainPgError(nil); got != nil {
		t.Errorf("mapDomainPgError(nil) = %v, want nil", got)
	}
}
