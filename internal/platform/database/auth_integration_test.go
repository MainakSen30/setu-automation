//go:build integration

package database_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/config"
	"example.com/setu/internal/httpserver"
	. "example.com/setu/internal/platform/database"
)

// captureSender records verification emails in memory for assertions and never
// logs token values.
type captureSender struct {
	messages []auth.VerificationEmail
}

func (s *captureSender) Available() bool { return true }

func (s *captureSender) SendVerification(ctx context.Context, msg auth.VerificationEmail) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.messages = append(s.messages, msg)
	return nil
}

func (s *captureSender) count() int { return len(s.messages) }

func (s *captureSender) last(t *testing.T) auth.VerificationEmail {
	t.Helper()
	if len(s.messages) == 0 {
		t.Fatal("no verification email sent")
	}
	return s.messages[len(s.messages)-1]
}

func newAuthTestService(t *testing.T, pool *pgxpool.Pool, sender auth.EmailSender) (*auth.Service, auth.Config) {
	t.Helper()
	cfg := auth.Config{
		Environment:     "development",
		CookieName:      "setu_session",
		CookieSecure:    false,
		SessionTTL:      time.Hour,
		VerificationTTL: time.Hour,
	}
	svc, err := auth.NewService(pool, cfg, auth.NewPasswordHasher(), sender)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	return svc, cfg
}

func registerCaptured(t *testing.T, ctx context.Context, svc *auth.Service, sender *captureSender, email, displayName, password string) auth.VerificationEmail {
	t.Helper()
	before := sender.count()
	if err := svc.Register(ctx, auth.RegisterInput{Email: email, DisplayName: displayName, Password: password}); err != nil {
		t.Fatalf("Register(%q) error = %v", email, err)
	}
	if sender.count() != before+1 {
		t.Fatalf("Register(%q) sent %d messages, want 1", email, sender.count()-before)
	}
	return sender.last(t)
}

func loadUserByEmail(t *testing.T, ctx context.Context, pool *pgxpool.Pool, email string) (id, passwordHash, displayName, status string, emailVerifiedAt *time.Time) {
	t.Helper()
	var ph *string
	err := pool.QueryRow(ctx, `
		SELECT id::text, password_hash, display_name, status, email_verified_at
		FROM users
		WHERE lower(email) = lower($1)
	`, email).Scan(&id, &ph, &displayName, &status, &emailVerifiedAt)
	if err != nil {
		t.Fatalf("load user %q: %v", email, err)
	}
	if ph == nil {
		t.Fatalf("user %q has NULL password_hash", email)
	}
	return id, *ph, displayName, status, emailVerifiedAt
}

func TestAuthRegisterIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	sender := &captureSender{}
	svc, _ := newAuthTestService(t, pool, sender)

	password := "correct horse battery staple"
	msg := registerCaptured(t, ctx, svc, sender, "  Ada@Example.com  ", "  Ada Lovelace  ", password)

	if msg.To != "Ada@Example.com" {
		t.Errorf("verification To = %q, want case-preserved trimmed email", msg.To)
	}
	if msg.DisplayName != "Ada Lovelace" {
		t.Errorf("verification DisplayName = %q, want trimmed name", msg.DisplayName)
	}
	if len(msg.Token) != 43 {
		t.Errorf("verification token length = %d, want 43", len(msg.Token))
	}
	now := time.Now()
	if msg.ExpiresAt.Before(now.Add(50*time.Minute)) || msg.ExpiresAt.After(now.Add(61*time.Minute)) {
		t.Errorf("verification ExpiresAt = %v, want about one hour from now", msg.ExpiresAt)
	}

	userID, passwordHash, displayName, status, verifiedAt := loadUserByEmail(t, ctx, pool, "ada@example.com")
	if passwordHash == "" || strings.Contains(passwordHash, password) {
		t.Error("password_hash is empty or contains plaintext password")
	}
	if !strings.HasPrefix(passwordHash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Errorf("password_hash = %q, want Argon2id PHC encoding", passwordHash)
	}
	ok, err := auth.NewPasswordHasher().Verify(password, passwordHash)
	if err != nil || !ok {
		t.Errorf("stored password hash does not verify: (%v, %v)", ok, err)
	}
	if displayName != "Ada Lovelace" || status != "pending_verification" || verifiedAt != nil {
		t.Errorf("new user = (name %q, status %q, verifiedAt %v), want trimmed name/pending/nil", displayName, status, verifiedAt)
	}

	// Only the SHA-256 hash of the verification token is persisted.
	var (
		tokenHash   []byte
		consumedAt  *time.Time
		expiresAt   time.Time
		tokenRows   int
		sessionRows int
	)
	if err := pool.QueryRow(ctx, `
		SELECT token_hash, consumed_at, expires_at
		FROM email_verification_tokens
		WHERE user_id = $1
	`, userID).Scan(&tokenHash, &consumedAt, &expiresAt); err != nil {
		t.Fatalf("load verification token: %v", err)
	}
	wantHash := sha256.Sum256([]byte(msg.Token))
	if len(tokenHash) != 32 || !bytes.Equal(tokenHash, wantHash[:]) {
		t.Errorf("stored token_hash = %x (len %d), want SHA-256 %x", tokenHash, len(tokenHash), wantHash)
	}
	if consumedAt != nil {
		t.Errorf("consumed_at = %v, want nil", consumedAt)
	}
	if !expiresAt.Equal(msg.ExpiresAt) {
		t.Errorf("stored expires_at = %v, want returned %v", expiresAt, msg.ExpiresAt)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM email_verification_tokens WHERE user_id = $1 AND consumed_at IS NULL", userID).Scan(&tokenRows); err != nil {
		t.Fatal(err)
	}
	if tokenRows != 1 {
		t.Errorf("unconsumed verification tokens = %d, want 1", tokenRows)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM user_sessions WHERE user_id = $1", userID).Scan(&sessionRows); err != nil {
		t.Fatal(err)
	}
	if sessionRows != 0 {
		t.Errorf("sessions after registration = %d, want 0", sessionRows)
	}
	var orgs, memberships int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM organisations").Scan(&orgs); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM organisation_memberships").Scan(&memberships); err != nil {
		t.Fatal(err)
	}
	if orgs != 0 || memberships != 0 {
		t.Errorf("registration created organisations/memberships = (%d, %d), want (0, 0)", orgs, memberships)
	}

	// Case-insensitive duplicate registration succeeds silently for the caller
	// without changing the existing account or invalidating its token.
	if err := svc.Register(ctx, auth.RegisterInput{
		Email:       "ada@example.com",
		DisplayName: "Impostor",
		Password:    "another long password value",
	}); err != nil {
		t.Fatalf("duplicate Register() error = %v, want nil", err)
	}
	if sender.count() != 1 {
		t.Errorf("messages after duplicate registration = %d, want 1", sender.count())
	}
	_, afterHash, afterName, afterStatus, _ := loadUserByEmail(t, ctx, pool, "ada@example.com")
	if afterHash != passwordHash || afterName != "Ada Lovelace" || afterStatus != "pending_verification" {
		t.Error("duplicate registration modified the existing account")
	}
	var userCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&userCount); err != nil {
		t.Fatal(err)
	}
	if userCount != 1 {
		t.Errorf("users count = %d, want 1", userCount)
	}
	if err := svc.VerifyEmail(ctx, msg.Token); err != nil {
		t.Errorf("original verification token rejected after duplicate registration: %v", err)
	}

	// Validation failures never create users or send email.
	beforeValidation := sender.count()
	for name, input := range map[string]auth.RegisterInput{
		"invalid email":   {Email: "not-an-email", DisplayName: "A", Password: "a-long-enough-password"},
		"empty name":      {Email: "b@example.com", DisplayName: "  ", Password: "a-long-enough-password"},
		"short password":  {Email: "c@example.com", DisplayName: "C", Password: "too-short"},
		"whitespace only": {Email: "d@example.com", DisplayName: "D", Password: "            "},
	} {
		err := svc.Register(ctx, input)
		var ve *auth.ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: error = %v, want *auth.ValidationError", name, err)
		}
	}
	if sender.count() != beforeValidation {
		t.Errorf("messages after validation failures = %d, want %d", sender.count(), beforeValidation)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&userCount); err != nil {
		t.Fatal(err)
	}
	if userCount != 1 {
		t.Errorf("users after validation failures = %d, want 1", userCount)
	}

	// With no delivery boundary available, registration fails without persisting
	// a user or token.
	unavailableSvc, _ := newAuthTestService(t, pool, auth.UnavailableSender{})
	err = unavailableSvc.Register(ctx, auth.RegisterInput{
		Email:       "unavailable@example.com",
		DisplayName: "Unavailable",
		Password:    "a-long-enough-password",
	})
	if !errors.Is(err, auth.ErrEmailDeliveryUnavailable) {
		t.Fatalf("Register(unavailable sender) error = %v, want ErrEmailDeliveryUnavailable", err)
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM users WHERE email = $1", "unavailable@example.com").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("user created despite unavailable email sender: count = %d", count)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM email_verification_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE u.email = $1
	`, "unavailable@example.com").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("verification tokens for failed registration = %d, want 0", count)
	}
}

func TestAuthVerifyEmailLifecycleIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	sender := &captureSender{}
	svc, _ := newAuthTestService(t, pool, sender)
	password := "correct horse battery staple"

	// Valid verification consumes the token and activates the account once.
	msg := registerCaptured(t, ctx, svc, sender, "ada@example.com", "Ada", password)
	userID, _, _, _, _ := loadUserByEmail(t, ctx, pool, "ada@example.com")
	if err := svc.VerifyEmail(ctx, msg.Token); err != nil {
		t.Fatalf("VerifyEmail() error = %v", err)
	}
	_, _, _, status, verifiedAt := loadUserByEmail(t, ctx, pool, "ada@example.com")
	if status != "active" || verifiedAt == nil {
		t.Errorf("user after verification = (status %q, verifiedAt %v), want active/non-nil", status, verifiedAt)
	}
	var consumedAt *time.Time
	if err := pool.QueryRow(ctx, "SELECT consumed_at FROM email_verification_tokens WHERE user_id = $1", userID).Scan(&consumedAt); err != nil {
		t.Fatal(err)
	}
	if consumedAt == nil {
		t.Error("verification token consumed_at = nil after successful verification")
	}
	if err := svc.VerifyEmail(ctx, msg.Token); !errors.Is(err, auth.ErrInvalidVerificationToken) {
		t.Errorf("reusing consumed token error = %v, want ErrInvalidVerificationToken", err)
	}
	if err := svc.VerifyEmail(ctx, ""); !errors.Is(err, auth.ErrInvalidVerificationToken) {
		t.Errorf("empty token error = %v, want ErrInvalidVerificationToken", err)
	}
	if err := svc.VerifyEmail(ctx, "nonexistent-token-value"); !errors.Is(err, auth.ErrInvalidVerificationToken) {
		t.Errorf("unknown token error = %v, want ErrInvalidVerificationToken", err)
	}

	// Failed verification attempts do not consume a separate valid token.
	retryMsg := registerCaptured(t, ctx, svc, sender, "grace@example.com", "Grace", password)
	for i := 0; i < 3; i++ {
		if err := svc.VerifyEmail(ctx, retryMsg.Token+"x"); !errors.Is(err, auth.ErrInvalidVerificationToken) {
			t.Fatalf("invalid attempt %d error = %v", i+1, err)
		}
	}
	if err := svc.VerifyEmail(ctx, retryMsg.Token); err != nil {
		t.Fatalf("valid verification after failed attempts error = %v", err)
	}

	// Expired tokens are rejected and leave account pending and token unconsumed.
	expiredMsg := registerCaptured(t, ctx, svc, sender, "expired@example.com", "Expired", password)
	expiredID, _, _, _, _ := loadUserByEmail(t, ctx, pool, "expired@example.com")
	if _, err := pool.Exec(ctx, `
		UPDATE email_verification_tokens
		SET created_at = now() - interval '2 hours',
		    expires_at = now() - interval '1 hour'
		WHERE user_id = $1
	`, expiredID); err != nil {
		t.Fatalf("backdate verification token: %v", err)
	}
	if err := svc.VerifyEmail(ctx, expiredMsg.Token); !errors.Is(err, auth.ErrInvalidVerificationToken) {
		t.Errorf("expired token error = %v, want ErrInvalidVerificationToken", err)
	}
	_, _, _, expiredStatus, expiredVerifiedAt := loadUserByEmail(t, ctx, pool, "expired@example.com")
	if expiredStatus != "pending_verification" || expiredVerifiedAt != nil {
		t.Errorf("expired verification changed user to (%q, %v), want pending/nil", expiredStatus, expiredVerifiedAt)
	}
	if err := pool.QueryRow(ctx, "SELECT consumed_at FROM email_verification_tokens WHERE user_id = $1", expiredID).Scan(&consumedAt); err != nil {
		t.Fatal(err)
	}
	if consumedAt != nil {
		t.Error("expired verification attempt consumed the token")
	}

	// Issuing a new token invalidates the prior unconsumed token, including an
	// expired one, so only one unconsumed token exists per user.
	if err := svc.IssueEmailVerificationToken(ctx, expiredID); err != nil {
		t.Fatalf("IssueEmailVerificationToken(expired pending user) error = %v", err)
	}
	reissued := sender.last(t)
	if reissued.Token == expiredMsg.Token || reissued.To != "expired@example.com" {
		t.Errorf("reissued verification email = (%q, %q), want new token for expired@example.com", reissued.To, reissued.Token)
	}
	if err := svc.VerifyEmail(ctx, expiredMsg.Token); !errors.Is(err, auth.ErrInvalidVerificationToken) {
		t.Errorf("old token after reissue error = %v, want ErrInvalidVerificationToken", err)
	}
	var unconsumed int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM email_verification_tokens WHERE user_id = $1 AND consumed_at IS NULL", expiredID).Scan(&unconsumed); err != nil {
		t.Fatal(err)
	}
	if unconsumed != 1 {
		t.Errorf("unconsumed tokens for user = %d, want 1", unconsumed)
	}
	if err := svc.VerifyEmail(ctx, reissued.Token); err != nil {
		t.Fatalf("VerifyEmail(reissued) error = %v", err)
	}

	// Completed accounts cannot receive another verification token.
	before := sender.count()
	if err := svc.IssueEmailVerificationToken(ctx, expiredID); !errors.Is(err, auth.ErrAccountNotActive) {
		t.Errorf("IssueEmailVerificationToken(active user) error = %v, want ErrAccountNotActive", err)
	}
	if sender.count() != before {
		t.Error("IssueEmailVerificationToken(active user) sent an email")
	}

	// Concurrent attempts to verify the same token succeed exactly once.
	raceMsg := registerCaptured(t, ctx, svc, sender, "race@example.com", "Race", password)
	raceID, _, _, _, _ := loadUserByEmail(t, ctx, pool, "race@example.com")
	const workers = 8
	start := make(chan struct{})
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- svc.VerifyEmail(ctx, raceMsg.Token)
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, auth.ErrInvalidVerificationToken) {
			t.Errorf("concurrent verification error = %v, want nil or ErrInvalidVerificationToken", err)
		}
	}
	if successes != 1 {
		t.Errorf("successful concurrent verifications = %d, want 1", successes)
	}
	_, _, _, raceStatus, raceVerifiedAt := loadUserByEmail(t, ctx, pool, "race@example.com")
	if raceStatus != "active" || raceVerifiedAt == nil {
		t.Errorf("concurrently verified user = (%q, %v), want active/verified", raceStatus, raceVerifiedAt)
	}
	var consumedRows int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM email_verification_tokens WHERE user_id = $1 AND consumed_at IS NOT NULL", raceID).Scan(&consumedRows); err != nil {
		t.Fatal(err)
	}
	if consumedRows != 1 {
		t.Errorf("consumed token rows = %d, want 1", consumedRows)
	}
}

func TestAuthLoginAndSessionIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	sender := &captureSender{}
	svc, _ := newAuthTestService(t, pool, sender)
	password := "correct horse battery staple"

	pendingMsg := registerCaptured(t, ctx, svc, sender, "pending@example.com", "Pending", password)
	adaMsg := registerCaptured(t, ctx, svc, sender, "Ada@Example.com", "Ada Lovelace", password)
	if err := svc.VerifyEmail(ctx, adaMsg.Token); err != nil {
		t.Fatalf("VerifyEmail(ada) error = %v", err)
	}
	adaID, _, _, _, _ := loadUserByEmail(t, ctx, pool, "ada@example.com")
	_ = pendingMsg

	// Validation failures are distinct from credential failures.
	for _, tc := range []struct {
		name     string
		email    string
		password string
	}{
		{"invalid email", "not-an-email", password},
		{"empty password", "ada@example.com", ""},
		{"too long password", "ada@example.com", strings.Repeat("x", 129)},
	} {
		if _, err := svc.Login(ctx, tc.email, tc.password); err == nil || !auth.IsValidationError(err) {
			t.Errorf("%s: Login() error = %v, want *auth.ValidationError", tc.name, err)
		}
	}

	// Unknown accounts and wrong passwords share one generic sentinel error.
	if _, err := svc.Login(ctx, "nobody@example.com", password); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("Login(unknown user) error = %v, want ErrInvalidCredentials", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", "wrong password value"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("Login(wrong password) error = %v, want ErrInvalidCredentials", err)
	}
	if _, err := svc.Login(ctx, "pending@example.com", "wrong password value"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("Login(pending, wrong password) error = %v, want ErrInvalidCredentials", err)
	}
	if _, err := svc.Login(ctx, "pending@example.com", password); !errors.Is(err, auth.ErrAccountNotActive) {
		t.Errorf("Login(pending, correct password) error = %v, want ErrAccountNotActive", err)
	}
	var sessionCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM user_sessions").Scan(&sessionCount); err != nil {
		t.Fatal(err)
	}
	if sessionCount != 0 {
		t.Errorf("sessions after failed logins = %d, want 0", sessionCount)
	}

	// Case-insensitive login succeeds and creates a fresh opaque session.
	beforeLogin := time.Now()
	result, err := svc.Login(ctx, "  ADA@EXAMPLE.COM  ", password)
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if result.User.ID != adaID || result.User.Email != "Ada@Example.com" || result.User.DisplayName != "Ada Lovelace" ||
		result.User.Status != "active" || !result.User.EmailVerified {
		t.Errorf("Login() user = %+v", result.User)
	}
	if len(result.SessionToken) != 43 || len(result.CSRFToken) != 43 || result.SessionToken == result.CSRFToken {
		t.Errorf("token lengths/distinctness invalid: session %d, csrf %d", len(result.SessionToken), len(result.CSRFToken))
	}
	if result.ExpiresAt.Before(beforeLogin.Add(55*time.Minute)) || result.ExpiresAt.After(beforeLogin.Add(61*time.Minute)) {
		t.Errorf("ExpiresAt = %v, want about one hour", result.ExpiresAt)
	}

	var (
		sessionID   string
		tokenHash   []byte
		csrfHash    []byte
		revokedAt   *time.Time
		sessionExp  time.Time
		sessionCr   time.Time
		sessionLast time.Time
	)
	if err := pool.QueryRow(ctx, `
		SELECT id::text, token_hash, csrf_token_hash, revoked_at, expires_at, created_at, last_used_at
		FROM user_sessions
		WHERE user_id = $1
	`, adaID).Scan(&sessionID, &tokenHash, &csrfHash, &revokedAt, &sessionExp, &sessionCr, &sessionLast); err != nil {
		t.Fatalf("load session: %v", err)
	}
	wantSessionHash := sha256.Sum256([]byte(result.SessionToken))
	wantCSRFHash := sha256.Sum256([]byte(result.CSRFToken))
	if len(tokenHash) != 32 || !bytes.Equal(tokenHash, wantSessionHash[:]) {
		t.Errorf("stored session token_hash = %x, want SHA-256 %x", tokenHash, wantSessionHash)
	}
	if len(csrfHash) != 32 || !bytes.Equal(csrfHash, wantCSRFHash[:]) {
		t.Errorf("stored csrf_token_hash = %x, want SHA-256 %x", csrfHash, wantCSRFHash)
	}
	if revokedAt != nil {
		t.Errorf("new session revoked_at = %v, want nil", revokedAt)
	}
	if !sessionExp.Equal(result.ExpiresAt) || sessionExp.Sub(sessionCr) < 59*time.Minute {
		t.Errorf("session times = (created %v, expires %v)", sessionCr, sessionExp)
	}
	if !sessionLast.Equal(sessionCr) {
		t.Errorf("initial last_used_at = %v, want created_at %v", sessionLast, sessionCr)
	}

	// Each login issues a distinct session token (no reuse/fixation).
	second, err := svc.Login(ctx, "ada@example.com", password)
	if err != nil {
		t.Fatalf("second Login() error = %v", err)
	}
	if second.SessionToken == result.SessionToken || second.CSRFToken == result.CSRFToken {
		t.Error("second login reused tokens")
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM user_sessions WHERE user_id = $1", adaID).Scan(&sessionCount); err != nil {
		t.Fatal(err)
	}
	if sessionCount != 2 {
		t.Errorf("sessions after two logins = %d, want 2", sessionCount)
	}

	// Authenticate resolves the opaque cookie token to a minimal identity.
	principal, err := svc.Authenticate(ctx, result.SessionToken)
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}
	if principal.SessionID != sessionID || principal.User.ID != adaID || principal.User.Email != "Ada@Example.com" ||
		principal.User.DisplayName != "Ada Lovelace" || principal.User.Status != "active" || !principal.User.EmailVerified {
		t.Errorf("Authenticate() principal = %+v", principal)
	}
	for _, bad := range []string{"", result.SessionToken + "x", second.SessionToken[:42]} {
		if _, err := svc.Authenticate(ctx, bad); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("Authenticate(invalid %q) error = %v, want ErrUnauthenticated", bad, err)
		}
	}

	// CSRF tokens must match the cookie/header pair and the session-bound hash.
	if err := svc.ValidateCSRF(ctx, sessionID, result.CSRFToken, result.CSRFToken); err != nil {
		t.Errorf("ValidateCSRF(valid) error = %v", err)
	}
	for name, tokens := range map[string][2]string{
		"mismatched pair": {result.CSRFToken, second.CSRFToken},
		"wrong token":     {"wrong-csrf-token", "wrong-csrf-token"},
		"empty":           {"", ""},
		"other session":   {second.CSRFToken, second.CSRFToken},
	} {
		want := auth.ErrInvalidCSRF
		if name == "other session" {
			// The second login's CSRF token belongs to the second session, not
			// the first; validation must be bound to the session ID.
			if err := svc.ValidateCSRF(ctx, sessionID, tokens[0], tokens[1]); !errors.Is(err, want) {
				t.Errorf("ValidateCSRF(%s) error = %v, want ErrInvalidCSRF", name, err)
			}
			continue
		}
		if err := svc.ValidateCSRF(ctx, sessionID, tokens[0], tokens[1]); !errors.Is(err, want) {
			t.Errorf("ValidateCSRF(%s) error = %v, want ErrInvalidCSRF", name, err)
		}
	}

	// last_used_at is only refreshed when older than the throttle window.
	if _, err := svc.Authenticate(ctx, result.SessionToken); err != nil {
		t.Fatalf("second Authenticate() error = %v", err)
	}
	var lastUsedAfter time.Time
	if err := pool.QueryRow(ctx, "SELECT last_used_at FROM user_sessions WHERE id = $1", sessionID).Scan(&lastUsedAfter); err != nil {
		t.Fatal(err)
	}
	if !lastUsedAfter.Equal(sessionLast) {
		t.Errorf("last_used_at changed inside throttle window: %v -> %v", sessionLast, lastUsedAfter)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE user_sessions
		SET created_at = now() - interval '20 minutes',
		    last_used_at = now() - interval '10 minutes',
		    expires_at = now() + interval '1 hour'
		WHERE id = $1
	`, sessionID); err != nil {
		t.Fatalf("backdate last_used_at: %v", err)
	}
	if _, err := svc.Authenticate(ctx, result.SessionToken); err != nil {
		t.Fatalf("Authenticate() after backdate error = %v", err)
	}
	var touched time.Time
	if err := pool.QueryRow(ctx, "SELECT last_used_at FROM user_sessions WHERE id = $1", sessionID).Scan(&touched); err != nil {
		t.Fatal(err)
	}
	if time.Since(touched) > time.Minute || time.Until(touched) > time.Minute {
		t.Errorf("last_used_at = %v, want refreshed near now", touched)
	}
	if _, err := svc.Authenticate(ctx, result.SessionToken); err != nil {
		t.Fatalf("Authenticate() after touch error = %v", err)
	}
	var touchedAgain time.Time
	if err := pool.QueryRow(ctx, "SELECT last_used_at FROM user_sessions WHERE id = $1", sessionID).Scan(&touchedAgain); err != nil {
		t.Fatal(err)
	}
	if !touchedAgain.Equal(touched) {
		t.Errorf("last_used_at updated twice inside throttle window: %v -> %v", touched, touchedAgain)
	}

	// Suspended and disabled accounts cannot use existing sessions or log in.
	for _, status := range []string{"suspended", "disabled"} {
		if _, err := pool.Exec(ctx, "UPDATE users SET status = $2, updated_at = now() WHERE id = $1", adaID, status); err != nil {
			t.Fatalf("set user %s: %v", status, err)
		}
		if _, err := svc.Authenticate(ctx, result.SessionToken); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("Authenticate(%s user) error = %v, want ErrUnauthenticated", status, err)
		}
		if _, err := svc.Login(ctx, "ada@example.com", "wrong password value"); !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Errorf("Login(%s, wrong password) error = %v, want ErrInvalidCredentials", status, err)
		}
		if _, err := svc.Login(ctx, "ada@example.com", password); !errors.Is(err, auth.ErrAccountNotActive) {
			t.Errorf("Login(%s, correct password) error = %v, want ErrAccountNotActive", status, err)
		}
		if err := svc.ValidateCSRF(ctx, sessionID, result.CSRFToken, result.CSRFToken); !errors.Is(err, auth.ErrInvalidCSRF) {
			t.Errorf("ValidateCSRF(%s user) error = %v, want ErrInvalidCSRF", status, err)
		}
	}
	if _, err := pool.Exec(ctx, "UPDATE users SET status = 'active', updated_at = now() WHERE id = $1", adaID); err != nil {
		t.Fatalf("restore active user: %v", err)
	}
	if _, err := svc.Authenticate(ctx, result.SessionToken); err != nil {
		t.Errorf("Authenticate() after restore error = %v", err)
	}

	// Logout revokes only the targeted session.
	if err := svc.Logout(ctx, sessionID); err != nil {
		t.Fatalf("Logout() error = %v", err)
	}
	if _, err := svc.Authenticate(ctx, result.SessionToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("Authenticate(logged out) error = %v, want ErrUnauthenticated", err)
	}
	var storedRevoked *time.Time
	if err := pool.QueryRow(ctx, "SELECT revoked_at FROM user_sessions WHERE id = $1", sessionID).Scan(&storedRevoked); err != nil {
		t.Fatal(err)
	}
	if storedRevoked == nil {
		t.Error("revoked_at = nil after Logout()")
	}
	if err := svc.ValidateCSRF(ctx, sessionID, result.CSRFToken, result.CSRFToken); !errors.Is(err, auth.ErrInvalidCSRF) {
		t.Errorf("ValidateCSRF(revoked session) error = %v, want ErrInvalidCSRF", err)
	}
	if _, err := svc.Authenticate(ctx, second.SessionToken); err != nil {
		t.Errorf("Authenticate(other session after logout) error = %v", err)
	}
	if err := svc.Logout(ctx, sessionID); err != nil {
		t.Errorf("second Logout() error = %v, want nil", err)
	}

	// RevokeAllSessions revokes every remaining active session for the user.
	revoked, err := svc.RevokeAllSessions(ctx, adaID)
	if err != nil || revoked != 1 {
		t.Errorf("RevokeAllSessions() = (%d, %v), want (1, nil)", revoked, err)
	}
	if _, err := svc.Authenticate(ctx, second.SessionToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("Authenticate(after RevokeAllSessions) error = %v, want ErrUnauthenticated", err)
	}
	revoked, err = svc.RevokeAllSessions(ctx, adaID)
	if err != nil || revoked != 0 {
		t.Errorf("second RevokeAllSessions() = (%d, %v), want (0, nil)", revoked, err)
	}
	if _, err := svc.RevokeAllSessions(ctx, ""); err == nil {
		t.Error("RevokeAllSessions(empty user ID) error = nil, want error")
	}

	// Expired sessions are rejected even when not explicitly revoked.
	expired, err := svc.Login(ctx, "ada@example.com", password)
	if err != nil {
		t.Fatalf("Login() for expiry test error = %v", err)
	}
	var expiredID string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM user_sessions WHERE token_hash = $1", sha256Bytes(expired.SessionToken)).Scan(&expiredID); err != nil {
		t.Fatalf("load expired session ID: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE user_sessions
		SET created_at = now() - interval '2 hours',
		    last_used_at = now() - interval '2 hours',
		    expires_at = now() - interval '1 hour'
		WHERE id = $1
	`, expiredID); err != nil {
		t.Fatalf("backdate session expiry: %v", err)
	}
	if _, err := svc.Authenticate(ctx, expired.SessionToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("Authenticate(expired) error = %v, want ErrUnauthenticated", err)
	}
	if err := svc.ValidateCSRF(ctx, expiredID, expired.CSRFToken, expired.CSRFToken); !errors.Is(err, auth.ErrInvalidCSRF) {
		t.Errorf("ValidateCSRF(expired) error = %v, want ErrInvalidCSRF", err)
	}
	if _, err := svc.Login(ctx, "ada@example.com", password); err != nil {
		t.Errorf("Login() after expired session error = %v", err)
	}
}

func sha256Bytes(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func TestAuthConcurrentRevocationIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	sender := &captureSender{}
	svc, _ := newAuthTestService(t, pool, sender)
	password := "correct horse battery staple"

	msg := registerCaptured(t, ctx, svc, sender, "race-sessions@example.com", "Race", password)
	if err := svc.VerifyEmail(ctx, msg.Token); err != nil {
		t.Fatalf("VerifyEmail() error = %v", err)
	}
	userID, _, _, _, _ := loadUserByEmail(t, ctx, pool, "race-sessions@example.com")

	const initialSessions = 3
	var results []auth.LoginResult
	for i := 0; i < initialSessions; i++ {
		result, err := svc.Login(ctx, "race-sessions@example.com", password)
		if err != nil {
			t.Fatalf("Login() %d error = %v", i+1, err)
		}
		results = append(results, result)
	}

	// Concurrent RevokeAllSessions calls must together revoke each session once.
	const revokers = 8
	start := make(chan struct{})
	counts := make(chan int64, revokers)
	errs := make(chan error, revokers)
	var wg sync.WaitGroup
	for i := 0; i < revokers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			n, err := svc.RevokeAllSessions(ctx, userID)
			counts <- n
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(counts)
	close(errs)
	var totalRevoked int64
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent RevokeAllSessions() error = %v", err)
		}
	}
	for n := range counts {
		totalRevoked += n
	}
	if totalRevoked != initialSessions {
		t.Errorf("total sessions revoked concurrently = %d, want %d", totalRevoked, initialSessions)
	}
	for i, result := range results {
		if _, err := svc.Authenticate(ctx, result.SessionToken); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("Authenticate(session %d after revoke all) error = %v, want ErrUnauthenticated", i, err)
		}
	}

	// Authenticate racing with Logout must never race or return unexpected errors;
	// after logout completes the session is unusable.
	finalResult, err := svc.Login(ctx, "race-sessions@example.com", password)
	if err != nil {
		t.Fatalf("Login() race session error = %v", err)
	}
	principal, err := svc.Authenticate(ctx, finalResult.SessionToken)
	if err != nil {
		t.Fatalf("Authenticate() to get session ID error = %v", err)
	}
	start = make(chan struct{})
	authErrs := make(chan error, 8)
	logoutErrs := make(chan error, 1)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.Authenticate(ctx, finalResult.SessionToken)
			authErrs <- err
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		logoutErrs <- svc.Logout(ctx, principal.SessionID)
	}()
	close(start)
	wg.Wait()
	close(authErrs)
	close(logoutErrs)
	if err := <-logoutErrs; err != nil {
		t.Errorf("Logout() during authenticate races error = %v", err)
	}
	for err := range authErrs {
		if err != nil && !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("Authenticate() during logout returned unexpected error = %v", err)
		}
	}
	if _, err := svc.Authenticate(ctx, finalResult.SessionToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("Authenticate() after racing logout error = %v, want ErrUnauthenticated", err)
	}
}

func testHash(seed byte) []byte {
	b := make([]byte, 32)
	for i := range b {
		b[i] = seed + byte(i)
	}
	return b
}

func TestAuthSchemaConstraintsIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)

	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (email, display_name, status)
		VALUES ('constraints@example.com', 'Constraints', 'pending_verification')
		RETURNING id::text
	`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	sessionHash := testHash(1)
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_sessions (user_id, token_hash, csrf_token_hash, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 hour')
	`, userID, sessionHash, testHash(2)); err != nil {
		t.Fatalf("insert valid session: %v", err)
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO user_sessions (user_id, token_hash, csrf_token_hash, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 hour')
	`, userID, sessionHash, testHash(3))
	RequirePgError(t, err, "23505", "user_sessions_token_hash_key")

	_, err = pool.Exec(ctx, `
		INSERT INTO user_sessions (user_id, token_hash, csrf_token_hash, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 hour')
	`, userID, []byte("short"), testHash(4))
	RequirePgError(t, err, "23514", "user_sessions_token_hash_check")

	_, err = pool.Exec(ctx, `
		INSERT INTO user_sessions (user_id, token_hash, csrf_token_hash, created_at, expires_at)
		VALUES ($1, $2, $3, now(), now())
	`, userID, testHash(5), testHash(6))
	RequirePgError(t, err, "23514", "user_sessions_expiry_check")

	_, err = pool.Exec(ctx, `
		INSERT INTO user_sessions (user_id, token_hash, csrf_token_hash, expires_at)
		VALUES ('00000000-0000-7000-8000-000000000000', $1, $2, now() + interval '1 hour')
	`, testHash(7), testHash(8))
	RequirePgError(t, err, "23503", "user_sessions_user_id_fkey")

	_, err = pool.Exec(ctx, "DELETE FROM users WHERE id = $1", userID)
	RequirePgError(t, err, "23001", "user_sessions_user_id_fkey")

	// Email verification tokens: at most one unconsumed token per user.
	var tokenID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO email_verification_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + interval '1 hour')
		RETURNING id::text
	`, userID, testHash(10)).Scan(&tokenID); err != nil {
		t.Fatalf("insert verification token: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO email_verification_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + interval '1 hour')
	`, userID, testHash(11))
	RequirePgError(t, err, "23505", "email_verification_tokens_one_unconsumed_per_user_idx")

	if _, err := pool.Exec(ctx, "UPDATE email_verification_tokens SET consumed_at = now() WHERE id = $1", tokenID); err != nil {
		t.Fatalf("consume token: %v", err)
	}
	secondTokenID := ""
	if err := pool.QueryRow(ctx, `
		INSERT INTO email_verification_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + interval '1 hour')
		RETURNING id::text
	`, userID, testHash(12)).Scan(&secondTokenID); err != nil {
		t.Fatalf("insert second token after consuming first: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO email_verification_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + interval '1 hour')
	`, userID, testHash(13))
	RequirePgError(t, err, "23505", "email_verification_tokens_one_unconsumed_per_user_idx")

	_, err = pool.Exec(ctx, `
		INSERT INTO email_verification_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + interval '1 hour')
	`, "00000000-0000-7000-8000-000000000000", testHash(14))
	RequirePgError(t, err, "23503", "email_verification_tokens_user_id_fkey")
	_ = secondTokenID
}

func TestAuthHTTPFlowIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	sender := &captureSender{}
	cfg := auth.Config{
		Environment:     "development",
		CookieName:      "setu_session",
		CookieSecure:    true,
		SessionTTL:      time.Hour,
		VerificationTTL: time.Hour,
	}
	svc, err := auth.NewService(pool, cfg, auth.NewPasswordHasher(), sender)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	handler := httpserver.New(config.Config{HTTPAddr: ":0"}, logger, httpserver.Dependencies{
		Auth:       svc,
		AuthConfig: cfg,
	}).Handler()

	do := func(method, path, body string, cookies []*http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "192.0.2.55:4321"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	const password = "correct horse battery staple"

	// Register twice (second duplicate differs only by email case) and observe the
	// same accepted response with a single verification email.
	regBody := `{"email":"Ada@Example.com","display_name":"Ada Lovelace","password":"` + password + `"}`
	rec := do(http.MethodPost, "/api/v1/auth/register", regBody, nil, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("register status = %d, want 202; body = %s", rec.Code, rec.Body.String())
	}
	firstBody := rec.Body.String()
	dupBody := `{"email":"ada@example.com","display_name":"Other Name","password":"another long password"}`
	rec = do(http.MethodPost, "/api/v1/auth/register", dupBody, nil, nil)
	if rec.Code != http.StatusAccepted || rec.Body.String() != firstBody {
		t.Errorf("duplicate register = (%d, %s), want (202, %s)", rec.Code, rec.Body.String(), firstBody)
	}
	if sender.count() != 1 {
		t.Fatalf("verification messages = %d, want 1", sender.count())
	}
	verificationToken := sender.last(t).Token

	// Verification: invalid token is generic, valid token activates the account.
	rec = do(http.MethodPost, "/api/v1/auth/verify-email", `{"token":"invalid-token"}`, nil, nil)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "invalid-token") {
		t.Errorf("invalid verify = (%d, %s), want 400 without echoing token", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "/api/v1/auth/verify-email", `{"token":"`+verificationToken+`"}`, nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("verify status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}

	// Unknown account and wrong password return the same generic body.
	rec = do(http.MethodPost, "/api/v1/auth/login", `{"email":"nobody@example.com","password":"wrong password value"}`, nil, nil)
	unknownBody := rec.Body.String()
	if rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
		t.Errorf("unknown login = (%d, %v), want 401 without cookies", rec.Code, rec.Result().Cookies())
	}
	rec = do(http.MethodPost, "/api/v1/auth/login", `{"email":"ada@example.com","password":"wrong password value"}`, nil, nil)
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != unknownBody {
		t.Errorf("wrong-password login = (%d, %s), want (401, %s)", rec.Code, rec.Body.String(), unknownBody)
	}

	// Valid login: session/csrf cookies only, no token in JSON.
	rec = do(http.MethodPost, "/api/v1/auth/login", `{"email":"ada@example.com","password":"`+password+`"}`, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("login Cache-Control = %q, want no-store", got)
	}
	loginCookies := rec.Result().Cookies()
	sessionCookie := findCookie(loginCookies, "setu_session")
	csrfCookie := findCookie(loginCookies, "setu_session_csrf")
	if sessionCookie == nil || csrfCookie == nil {
		t.Fatalf("login cookies = %v, want session and csrf cookies", loginCookies)
	}
	if !sessionCookie.HttpOnly || !sessionCookie.Secure || sessionCookie.SameSite != http.SameSiteLaxMode ||
		csrfCookie.HttpOnly || !csrfCookie.Secure || csrfCookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie attributes: session=%+v csrf=%+v", sessionCookie, csrfCookie)
	}
	if strings.Contains(rec.Body.String(), sessionCookie.Value) || strings.Contains(rec.Body.String(), csrfCookie.Value) {
		t.Error("login response body contains session or csrf token")
	}
	var loginBody struct {
		User map[string]any `json:"user"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &loginBody); err != nil {
		t.Fatalf("decode login body: %v", err)
	}
	if len(loginBody.User) != 5 || loginBody.User["email"] != "Ada@Example.com" || loginBody.User["email_verified"] != true {
		t.Errorf("login user body = %v", loginBody.User)
	}

	// /me: missing, tampered and valid cookies.
	rec = do(http.MethodGet, "/api/v1/auth/me", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/me without cookie status = %d, want 401", rec.Code)
	}
	rec = do(http.MethodGet, "/api/v1/auth/me", "", []*http.Cookie{{Name: "setu_session", Value: "tampered-session-token"}}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/me with tampered cookie status = %d, want 401", rec.Code)
	}
	sessionCookies := []*http.Cookie{{Name: "setu_session", Value: sessionCookie.Value}}
	rec = do(http.MethodGet, "/api/v1/auth/me", "", sessionCookies, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/me status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	var meBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &meBody); err != nil {
		t.Fatalf("decode /me body: %v", err)
	}
	if len(meBody) != 5 || meBody["email"] != "Ada@Example.com" || meBody["display_name"] != "Ada Lovelace" ||
		meBody["status"] != "active" || meBody["email_verified"] != true {
		t.Errorf("/me body = %v", meBody)
	}
	if strings.Contains(rec.Body.String(), sessionCookie.Value) || strings.Contains(rec.Body.String(), csrfCookie.Value) {
		t.Error("/me body contains token values")
	}

	// Logout is CSRF protected, revokes only the session, and clears cookies.
	fullCookies := []*http.Cookie{
		{Name: "setu_session", Value: sessionCookie.Value},
		{Name: "setu_session_csrf", Value: csrfCookie.Value},
	}
	rec = do(http.MethodPost, "/api/v1/auth/logout", "", fullCookies, nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("logout without csrf header status = %d, want 403", rec.Code)
	}
	rec = do(http.MethodPost, "/api/v1/auth/logout", "", fullCookies, map[string]string{"X-CSRF-Token": "wrong-token"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("logout with wrong csrf status = %d, want 403", rec.Code)
	}
	rec = do(http.MethodGet, "/api/v1/auth/me", "", sessionCookies, nil)
	if rec.Code != http.StatusOK {
		t.Errorf("/me after failed logout status = %d, want 200 (session intact)", rec.Code)
	}

	rec = do(http.MethodPost, "/api/v1/auth/logout", "", fullCookies, map[string]string{"X-CSRF-Token": csrfCookie.Value})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}
	if cleared := rec.Result().Cookies(); len(cleared) != 2 || findCookie(cleared, "setu_session") == nil || findCookie(cleared, "setu_session_csrf") == nil {
		t.Errorf("logout clear cookies = %v, want both cookies cleared", cleared)
	}
	rec = do(http.MethodGet, "/api/v1/auth/me", "", sessionCookies, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/me after logout status = %d, want 401", rec.Code)
	}

	// Expired session cookie is rejected by /me.
	rec = do(http.MethodPost, "/api/v1/auth/login", `{"email":"ada@example.com","password":"`+password+`"}`, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("second login status = %d, want 200", rec.Code)
	}
	secondCookies := rec.Result().Cookies()
	secondSession := findCookie(secondCookies, "setu_session")
	if secondSession == nil || secondSession.Value == sessionCookie.Value {
		t.Fatalf("second login did not rotate session token: %v", secondCookies)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE user_sessions
		SET created_at = now() - interval '2 hours',
		    last_used_at = now() - interval '2 hours',
		    expires_at = now() - interval '1 hour'
		WHERE token_hash = $1
	`, sha256Bytes(secondSession.Value)); err != nil {
		t.Fatalf("expire second session: %v", err)
	}
	rec = do(http.MethodGet, "/api/v1/auth/me", "", []*http.Cookie{{Name: "setu_session", Value: secondSession.Value}}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/me with expired cookie status = %d, want 401", rec.Code)
	}

	// Suspended account: login rejected and existing session rejected.
	rec = do(http.MethodPost, "/api/v1/auth/login", `{"email":"ada@example.com","password":"`+password+`"}`, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("third login status = %d, want 200", rec.Code)
	}
	activeCookies := rec.Result().Cookies()
	activeSession := findCookie(activeCookies, "setu_session")
	if activeSession == nil {
		t.Fatal("third login missing session cookie")
	}
	if _, err := pool.Exec(ctx, "UPDATE users SET status = 'suspended', updated_at = now() WHERE lower(email) = 'ada@example.com'"); err != nil {
		t.Fatalf("suspend user: %v", err)
	}
	rec = do(http.MethodGet, "/api/v1/auth/me", "", []*http.Cookie{{Name: "setu_session", Value: activeSession.Value}}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/me for suspended user status = %d, want 401", rec.Code)
	}
	rec = do(http.MethodPost, "/api/v1/auth/login", `{"email":"ada@example.com","password":"`+password+`"}`, nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("login for suspended user status = %d, want 403", rec.Code)
	}

	// Logs must never contain passwords or raw tokens.
	logs := logBuf.String()
	if logs == "" || !strings.Contains(logs, "http request") {
		t.Errorf("expected request logs, got %q", logs)
	}
	for _, secret := range []string{
		password,
		verificationToken,
		sessionCookie.Value,
		csrfCookie.Value,
		secondSession.Value,
		activeSession.Value,
	} {
		if secret != "" && strings.Contains(logs, secret) {
			t.Errorf("logs contain secret material %q", secret)
		}
	}
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}
