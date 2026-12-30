package organisation

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// mapDomainPgError translates database function signals and constraints into
// domain sentinels. It returns nil when err is not a recognised domain error.
func mapDomainPgError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil
	}
	switch pgErr.Message {
	case "setu_permission_denied":
		return ErrPermissionDenied
	case "setu_membership_not_found":
		return ErrMembershipNotFound
	case "setu_invitation_not_found":
		return ErrInvitationNotFound
	case "setu_invitation_not_pending":
		return ErrInvitationNotPending
	case "setu_invalid_invitation":
		return ErrInvitationInvalid
	case "setu_already_member":
		return ErrAlreadyMember
	case "setu_invalid_membership_state":
		return ErrInvalidMembershipState
	case "setu_outbox_cap_exceeded":
		return ErrOutboxCapExceeded
	}
	if pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "organisation_invitations_one_pending_per_email_idx":
			return ErrInvitationExists
		case "organisation_memberships_organisation_id_user_id_key":
			return ErrAlreadyMember
		}
	}
	if pgErr.Code == "23514" && strings.Contains(pgErr.Message, "must have at least one active owner") {
		return ErrLastOwner
	}
	return nil
}

func mapServiceError(err error, operation string) error {
	if err == nil {
		return nil
	}
	if mapped := mapDomainPgError(err); mapped != nil {
		return mapped
	}
	return fmt.Errorf("%s: %w", operation, err)
}
