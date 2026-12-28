package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const lastUsedTouchInterval = 5 * time.Minute

// RegisterInput is the input to Service.Register.
type RegisterInput struct {
	Email       string
	DisplayName string
	Password    string
}

// LoginResult contains the raw credentials the HTTP layer must deliver to the
// client. SessionToken and CSRFToken are never serialized into JSON bodies.
type LoginResult struct {
	SessionToken string
	CSRFToken    string
	ExpiresAt    time.Time
	User         User
}

// Service implements registration, email verification, login and opaque
// database-backed sessions.
type Service struct {
	db              *pgxpool.Pool
	sessionTTL      time.Duration
	verificationTTL time.Duration
	hasher          *PasswordHasher
	sender          EmailSender
	dummyHash       string
}

// NewService constructs the authentication service. Email delivery problems
// surface when registration is attempted, not by pretending delivery worked.
func NewService(db *pgxpool.Pool, cfg Config, hasher *PasswordHasher, sender EmailSender) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid auth config: %w", err)
	}
	if db == nil {
		return nil, errors.New("database pool is required")
	}
	if hasher == nil {
		return nil, errors.New("password hasher is required")
	}
	if sender == nil {
		sender = UnavailableSender{}
	}
	// A valid hash with the same cost as real hashes is used for unknown
	// accounts and accounts without a password, reducing login timing leaks.
	dummyHash, err := hasher.Hash("setu-timing-equalisation-dummy-password")
	if err != nil {
		return nil, fmt.Errorf("initialize password verification: %w", err)
	}
	return &Service{
		db:              db,
		sessionTTL:      cfg.SessionTTL,
		verificationTTL: cfg.VerificationTTL,
		hasher:          hasher,
		sender:          sender,
		dummyHash:       dummyHash,
	}, nil
}

// Register creates a pending-verification user and issues an email verification
// token. Duplicate emails (case-insensitive) return nil without creating or
// modifying an account, so callers can return a generic accepted response.
func (s *Service) Register(ctx context.Context, input RegisterInput) error {
	email, err := normalizeEmail(input.Email)
	if err != nil {
		return err
	}
	displayName, err := normalizeDisplayName(input.DisplayName)
	if err != nil {
		return err
	}
	if err := validateNewPassword(input.Password); err != nil {
		return err
	}
	if !s.sender.Available() {
		return ErrEmailDeliveryUnavailable
	}

	passwordHash, err := s.hasher.Hash(input.Password)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin registration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var userID string
	err = tx.QueryRow(ctx, `
		INSERT INTO users (email, display_name, password_hash, status)
		VALUES ($1, $2, $3, 'pending_verification')
		RETURNING id::text
	`, email, displayName, passwordHash).Scan(&userID)
	if err != nil {
		if isUniqueViolation(err, "users_email_lower_key") {
			_ = tx.Rollback(ctx)
			return nil
		}
		return fmt.Errorf("insert user: %w", err)
	}

	token, expiresAt, err := insertVerificationToken(ctx, tx, userID, s.verificationTTL)
	if err != nil {
		return fmt.Errorf("insert verification token: %w", err)
	}
	if err := s.sender.SendVerification(ctx, VerificationEmail{
		To:          email,
		DisplayName: displayName,
		Token:       token,
		ExpiresAt:   expiresAt,
	}); err != nil {
		return fmt.Errorf("%w: send verification email: %w", ErrEmailDeliveryUnavailable, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit registration: %w", err)
	}
	return nil
}

// IssueEmailVerificationToken invalidates any unconsumed token for the user and
// issues/delivers a new one. It is an internal capability for future resend
// flows (no HTTP endpoint exists yet). Only pending-verification accounts can
// receive a verification token.
func (s *Service) IssueEmailVerificationToken(ctx context.Context, userID string) error {
	if !s.sender.Available() {
		return ErrEmailDeliveryUnavailable
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin verification token transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var email, displayName string
	err = tx.QueryRow(ctx, `
		SELECT email, display_name
		FROM users
		WHERE id = $1 AND status = 'pending_verification' AND email_verified_at IS NULL
		FOR UPDATE
	`, userID).Scan(&email, &displayName)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAccountNotActive
	}
	if err != nil {
		return fmt.Errorf("lock pending user: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM email_verification_tokens
		WHERE user_id = $1 AND consumed_at IS NULL
	`, userID); err != nil {
		return fmt.Errorf("invalidate previous verification tokens: %w", err)
	}

	token, expiresAt, err := insertVerificationToken(ctx, tx, userID, s.verificationTTL)
	if err != nil {
		return fmt.Errorf("insert verification token: %w", err)
	}
	if err := s.sender.SendVerification(ctx, VerificationEmail{
		To:          email,
		DisplayName: displayName,
		Token:       token,
		ExpiresAt:   expiresAt,
	}); err != nil {
		return fmt.Errorf("%w: send verification email: %w", ErrEmailDeliveryUnavailable, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit verification token: %w", err)
	}
	return nil
}

// VerifyEmail atomically consumes a valid, unexpired verification token and
// activates the pending-verification user. Concurrent attempts with the same
// token result in exactly one success.
func (s *Service) VerifyEmail(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return ErrInvalidVerificationToken
	}
	tokenHash := hashToken(rawToken)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin email verification transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var userID string
	err = tx.QueryRow(ctx, `
		SELECT user_id::text
		FROM email_verification_tokens
		WHERE token_hash = $1
		  AND consumed_at IS NULL
		  AND expires_at > now()
	`, tokenHash[:]).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidVerificationToken
	}
	if err != nil {
		return fmt.Errorf("load verification token: %w", err)
	}

	// Lock the user before updating the token. Issuance also locks the user
	// first, giving both paths the same lock order (user -> token) and avoiding
	// deadlocks while serialising concurrent verification/issuance.
	var lockedUserID string
	err = tx.QueryRow(ctx, "SELECT id::text FROM users WHERE id = $1 FOR UPDATE", userID).Scan(&lockedUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidVerificationToken
	}
	if err != nil {
		return fmt.Errorf("lock user for verification: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE email_verification_tokens
		SET consumed_at = now()
		WHERE token_hash = $1
		  AND user_id = $2
		  AND consumed_at IS NULL
		  AND expires_at > now()
	`, tokenHash[:], userID)
	if err != nil {
		return fmt.Errorf("consume verification token: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrInvalidVerificationToken
	}

	tag, err = tx.Exec(ctx, `
		UPDATE users
		SET status = 'active', email_verified_at = now(), updated_at = now()
		WHERE id = $1
		  AND status = 'pending_verification'
		  AND email_verified_at IS NULL
	`, userID)
	if err != nil {
		return fmt.Errorf("activate verified user: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrInvalidVerificationToken
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit email verification: %w", err)
	}
	return nil
}

// Login verifies email and password and creates a new opaque session. Invalid
// credentials, including unknown accounts and accounts without a password
// hash, return the same ErrInvalidCredentials after comparable Argon2id work.
func (s *Service) Login(ctx context.Context, emailInput, password string) (LoginResult, error) {
	email, err := normalizeEmail(emailInput)
	if err != nil {
		return LoginResult{}, err
	}
	if err := validateLoginPassword(password); err != nil {
		return LoginResult{}, err
	}

	var (
		user         User
		passwordHash *string
		verifiedAt   *time.Time
	)
	err = s.db.QueryRow(ctx, `
		SELECT id::text, email, display_name, password_hash, status, email_verified_at
		FROM users
		WHERE lower(email) = lower($1)
	`, email).Scan(&user.ID, &user.Email, &user.DisplayName, &passwordHash, &user.Status, &verifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := s.hasher.Verify(password, s.dummyHash); err != nil {
			return LoginResult{}, fmt.Errorf("verify password: %w", err)
		}
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("load user for login: %w", err)
	}
	if passwordHash == nil {
		if _, err := s.hasher.Verify(password, s.dummyHash); err != nil {
			return LoginResult{}, fmt.Errorf("verify password: %w", err)
		}
		return LoginResult{}, ErrInvalidCredentials
	}

	valid, err := s.hasher.Verify(password, *passwordHash)
	if err != nil {
		return LoginResult{}, fmt.Errorf("verify password: %w", err)
	}
	if !valid {
		return LoginResult{}, ErrInvalidCredentials
	}
	if user.Status != "active" || verifiedAt == nil {
		return LoginResult{}, ErrAccountNotActive
	}
	user.EmailVerified = true

	sessionToken, err := generateToken()
	if err != nil {
		return LoginResult{}, err
	}
	csrfToken, err := generateToken()
	if err != nil {
		return LoginResult{}, err
	}
	sessionHash := hashToken(sessionToken)
	csrfHash := hashToken(csrfToken)

	var expiresAt time.Time
	err = s.db.QueryRow(ctx, `
		INSERT INTO user_sessions (user_id, token_hash, csrf_token_hash, expires_at)
		VALUES ($1, $2, $3, now() + make_interval(secs => $4))
		RETURNING expires_at
	`, user.ID, sessionHash[:], csrfHash[:], s.sessionTTL.Seconds()).Scan(&expiresAt)
	if err != nil {
		return LoginResult{}, fmt.Errorf("create session: %w", err)
	}

	return LoginResult{
		SessionToken: sessionToken,
		CSRFToken:    csrfToken,
		ExpiresAt:    expiresAt,
		User:         user,
	}, nil
}

// Authenticate resolves a raw session token to an active, email-verified user
// and refreshes last_used_at at most once per five minutes.
func (s *Service) Authenticate(ctx context.Context, rawSessionToken string) (Principal, error) {
	if rawSessionToken == "" {
		return Principal{}, ErrUnauthenticated
	}
	tokenHash := hashToken(rawSessionToken)

	var (
		sessionID  string
		needsTouch bool
		user       User
		verifiedAt *time.Time
	)
	err := s.db.QueryRow(ctx, `
		SELECT s.id::text,
		       s.last_used_at <= now() - make_interval(secs => $2),
		       u.id::text, u.email, u.display_name, u.status, u.email_verified_at
		FROM user_sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1
		  AND s.revoked_at IS NULL
		  AND s.expires_at > now()
	`, tokenHash[:], lastUsedTouchInterval.Seconds()).Scan(
		&sessionID, &needsTouch,
		&user.ID, &user.Email, &user.DisplayName, &user.Status, &verifiedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrUnauthenticated
	}
	if err != nil {
		return Principal{}, fmt.Errorf("load session: %w", err)
	}
	if user.Status != "active" || verifiedAt == nil {
		return Principal{}, ErrUnauthenticated
	}
	user.EmailVerified = true

	if needsTouch {
		if _, err := s.db.Exec(ctx, `
			UPDATE user_sessions
			SET last_used_at = now()
			WHERE id = $1
			  AND revoked_at IS NULL
			  AND expires_at > now()
			  AND last_used_at <= now() - make_interval(secs => $2)
		`, sessionID, lastUsedTouchInterval.Seconds()); err != nil {
			return Principal{}, fmt.Errorf("update session last used: %w", err)
		}
	}

	return Principal{User: user, SessionID: sessionID}, nil
}

// ValidateCSRF verifies that the header and cookie CSRF tokens match each other
// and the hash bound to the active session.
func (s *Service) ValidateCSRF(ctx context.Context, sessionID, headerToken, cookieToken string) error {
	if sessionID == "" || headerToken == "" || cookieToken == "" {
		return ErrInvalidCSRF
	}
	if subtle.ConstantTimeCompare([]byte(headerToken), []byte(cookieToken)) != 1 {
		return ErrInvalidCSRF
	}
	tokenHash := hashToken(headerToken)

	var storedHash []byte
	err := s.db.QueryRow(ctx, `
		SELECT s.csrf_token_hash
		FROM user_sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.id = $1
		  AND s.revoked_at IS NULL
		  AND s.expires_at > now()
		  AND u.status = 'active'
		  AND u.email_verified_at IS NOT NULL
	`, sessionID).Scan(&storedHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidCSRF
	}
	if err != nil {
		return fmt.Errorf("load session csrf token: %w", err)
	}
	if subtle.ConstantTimeCompare(storedHash, tokenHash[:]) != 1 {
		return ErrInvalidCSRF
	}
	return nil
}

// Logout revokes one session.
func (s *Service) Logout(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return ErrUnauthenticated
	}
	if _, err := s.db.Exec(ctx, `
		UPDATE user_sessions
		SET revoked_at = now()
		WHERE id = $1 AND revoked_at IS NULL
	`, sessionID); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

// RevokeAllSessions revokes every currently unrevoked session for a user. It is
// an internal service capability for future account-security controls.
func (s *Service) RevokeAllSessions(ctx context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, errors.New("user ID is required")
	}
	tag, err := s.db.Exec(ctx, `
		UPDATE user_sessions
		SET revoked_at = now()
		WHERE user_id = $1 AND revoked_at IS NULL
	`, userID)
	if err != nil {
		return 0, fmt.Errorf("revoke user sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}

func insertVerificationToken(ctx context.Context, tx pgx.Tx, userID string, ttl time.Duration) (string, time.Time, error) {
	token, err := generateToken()
	if err != nil {
		return "", time.Time{}, err
	}
	tokenHash := hashToken(token)
	var expiresAt time.Time
	err = tx.QueryRow(ctx, `
		INSERT INTO email_verification_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + make_interval(secs => $3))
		RETURNING expires_at
	`, userID, tokenHash[:], ttl.Seconds()).Scan(&expiresAt)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	return constraint == "" || pgErr.ConstraintName == constraint
}
