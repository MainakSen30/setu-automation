package auth

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxEmailLength       = 254
	maxDisplayNameLength = 200
	minPasswordRunes     = 12
	maxPasswordRunes     = 128
	maxPasswordBytes     = 512
)

// ValidationError is a safe, client-facing validation failure. Messages never
// include raw submitted values.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func validationError(message string) error {
	return &ValidationError{Message: message}
}

// normalizeEmail trims surrounding whitespace, preserves the supplied case and
// enforces the same basic shape as the users_email_check constraint (no
// internal whitespace, one @, non-empty local/domain, at most 254 characters).
func normalizeEmail(raw string) (string, error) {
	email := strings.TrimSpace(raw)
	if email == "" {
		return "", validationError("email is required")
	}
	if !utf8.ValidString(email) || strings.ContainsRune(email, 0) {
		return "", validationError("email is invalid")
	}
	if utf8.RuneCountInString(email) > maxEmailLength {
		return "", validationError("email is too long")
	}
	if strings.Count(email, "@") != 1 {
		return "", validationError("email is invalid")
	}
	for _, r := range email {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '@' {
			// @ is allowed exactly once; handled below by splitting.
			if r != '@' {
				return "", validationError("email is invalid")
			}
		}
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" {
		return "", validationError("email is invalid")
	}
	return email, nil
}

func normalizeDisplayName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", validationError("display name is required")
	}
	if !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return "", validationError("display name is invalid")
	}
	if utf8.RuneCountInString(name) > maxDisplayNameLength {
		return "", validationError("display name is too long")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", validationError("display name is invalid")
		}
	}
	return name, nil
}

func validateNewPassword(password string) error {
	if !utf8.ValidString(password) {
		return validationError("password is invalid")
	}
	runes := utf8.RuneCountInString(password)
	if runes < minPasswordRunes || runes > maxPasswordRunes || len(password) > maxPasswordBytes {
		return validationError("password must be between 12 and 128 characters")
	}
	if strings.TrimSpace(password) == "" {
		return validationError("password must not contain only whitespace")
	}
	return nil
}

func validateLoginPassword(password string) error {
	if password == "" {
		return validationError("password is required")
	}
	if !utf8.ValidString(password) || utf8.RuneCountInString(password) > maxPasswordRunes || len(password) > maxPasswordBytes {
		return validationError("password is too long")
	}
	return nil
}

// IsValidationError reports whether err is a client-safe validation error.
func IsValidationError(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}
