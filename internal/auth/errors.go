package auth

import "errors"

// Sentinel errors returned by the authentication service. HTTP handlers map
// these to generic client responses without exposing internal details.
var (
	ErrInvalidCredentials       = errors.New("invalid email or password")
	ErrAccountNotActive         = errors.New("account is not active")
	ErrInvalidVerificationToken = errors.New("invalid or expired verification token")
	ErrUnauthenticated          = errors.New("authentication required")
	ErrInvalidCSRF              = errors.New("invalid csrf token")
	ErrEmailDeliveryUnavailable = errors.New("email delivery unavailable")
)
