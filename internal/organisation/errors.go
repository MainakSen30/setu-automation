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
	// ErrPermissionDenied is returned when the authenticated member lacks the
	// role required for a management action.
	ErrPermissionDenied = errors.New("permission denied")
	// ErrMembershipNotFound is returned when a membership does not exist in the
	// current organisation.
	ErrMembershipNotFound = errors.New("membership not found")
	// ErrInvitationNotFound is returned when an invitation does not exist in the
	// current organisation.
	ErrInvitationNotFound = errors.New("invitation not found")
	// ErrInvitationInvalid is returned for unknown, expired, revoked, consumed
	// or mismatched invitations. Callers must not distinguish these cases.
	ErrInvitationInvalid = errors.New("invalid or expired invitation")
	// ErrInvitationNotPending is returned when revoking an accepted or already
	// revoked invitation.
	ErrInvitationNotPending = errors.New("invitation is not pending")
	// ErrInvitationExists is returned when another pending invitation for the
	// same organisation and email wins a concurrent race.
	ErrInvitationExists = errors.New("invitation already pending")
	// ErrAlreadyMember is returned when accepting an invitation for an email
	// that already has a membership in the organisation.
	ErrAlreadyMember = errors.New("already a member")
	// ErrInvalidMembershipState is returned when the current membership status
	// does not allow the requested transition.
	ErrInvalidMembershipState = errors.New("membership state does not allow this action")
	// ErrLastOwner is returned when a change would leave an organisation without
	// an active owner.
	ErrLastOwner = errors.New("organisation must have at least one active owner")
	// ErrInvitationDeliveryUnavailable is returned when invitation encryption
	// or delivery is not configured.
	ErrInvitationDeliveryUnavailable = errors.New("email delivery unavailable")
	// ErrOutboxCapExceeded is returned when an organisation has too many active
	// outbox deliveries queued.
	ErrOutboxCapExceeded = errors.New("invitation outbox capacity exceeded")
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
