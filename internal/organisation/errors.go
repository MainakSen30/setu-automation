package organisation

import "errors"

// Sentinel errors returned by the organisation service. HTTP handlers map
// these to generic client responses without exposing database details.
var (
	// ErrSlugTaken is returned when an organisation slug is already in use.
	ErrSlugTaken = errors.New("organisation slug already exists")
	// ErrAccessDenied is returned when an organisation does not exist or the
	// user has no active membership in an active organisation. Callers must not
	// distinguish between those cases.
	ErrAccessDenied = errors.New("organisation access denied")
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

// IsValidationError reports whether err is a client-safe validation error.
func IsValidationError(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}
