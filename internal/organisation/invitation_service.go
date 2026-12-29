package organisation

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/setu/internal/platform/database"
)

// CreateInvitation creates a single pending invitation for an email and role,
// revoking any previous pending invitation for the same organisation and email.
// Delivery is synchronous inside the transaction: a delivery failure rolls back
// the creation, so retries cannot leave duplicate invitations.
func (s *Service) CreateInvitation(ctx context.Context, orgCtx Context, input CreateInvitationInput) (Invitation, error) {
	if !orgCtx.HasAnyRole(RoleOwner, RoleAdmin) {
		return Invitation{}, ErrPermissionDenied
	}
	email, err := normaliseInvitationEmail(input.Email)
	if err != nil {
		return Invitation{}, err
	}
	role, err := normaliseInvitationRole(input.Role)
	if err != nil {
		return Invitation{}, err
	}
	if !s.invitationSender.Available() {
		return Invitation{}, ErrInvitationDeliveryUnavailable
	}

	rawToken, err := generateInvitationToken()
	if err != nil {
		return Invitation{}, err
	}
	tokenHash := hashInvitationToken(rawToken)

	var invitation Invitation
	err = database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		var roleStr string
		err := tx.QueryRow(ctx, `
			SELECT invitation_id::text, invitation_email, invitation_role,
			       invited_by_user_id::text, invitation_expires_at, invitation_created_at
			FROM public.setu_create_invitation($1, $2, $3, $4)
		`, email, string(role), tokenHash[:], int(s.invitationTTL.Seconds())).Scan(
			&invitation.ID, &invitation.Email, &roleStr,
			&invitation.InvitedByUserID, &invitation.ExpiresAt, &invitation.CreatedAt,
		)
		if err != nil {
			return err
		}
		invitation.Role = Role(roleStr)
		invitation.UpdatedAt = invitation.CreatedAt
		if err := s.invitationSender.SendInvitation(ctx, InvitationEmail{
			To:               invitation.Email,
			OrganisationName: orgCtx.Organisation.Name,
			Role:             string(invitation.Role),
			Token:            rawToken,
			ExpiresAt:        invitation.ExpiresAt,
		}); err != nil {
			return fmt.Errorf("%w: send invitation email", ErrInvitationDeliveryUnavailable)
		}
		return nil
	})
	if err != nil {
		return Invitation{}, mapServiceError(err, "create invitation")
	}
	return invitation, nil
}

// ListInvitations returns invitations for the current organisation. RLS
// restricts visibility to active owners and admins in organisation context.
func (s *Service) ListInvitations(ctx context.Context, orgCtx Context) ([]Invitation, error) {
	if !orgCtx.HasAnyRole(RoleOwner, RoleAdmin) {
		return nil, ErrPermissionDenied
	}
	invitations := make([]Invitation, 0)
	err := database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, email, role, invited_by_user_id::text,
			       expires_at, accepted_at, accepted_membership_id::text,
			       revoked_at, created_at, updated_at
			FROM public.organisation_invitations
			WHERE organisation_id = $1
			ORDER BY created_at DESC, id DESC
		`, orgCtx.Organisation.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var inv Invitation
			var role string
			if err := rows.Scan(
				&inv.ID, &inv.Email, &role, &inv.InvitedByUserID,
				&inv.ExpiresAt, &inv.AcceptedAt, &inv.AcceptedMembershipID,
				&inv.RevokedAt, &inv.CreatedAt, &inv.UpdatedAt,
			); err != nil {
				return err
			}
			inv.Role = Role(role)
			invitations = append(invitations, inv)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapServiceError(err, "list invitations")
	}
	return invitations, nil
}

// RevokeInvitation revokes a pending invitation in the current organisation.
func (s *Service) RevokeInvitation(ctx context.Context, orgCtx Context, rawInvitationID string) error {
	if !orgCtx.HasAnyRole(RoleOwner, RoleAdmin) {
		return ErrPermissionDenied
	}
	invitationID, err := normaliseUUID(rawInvitationID, "invitation")
	if err != nil {
		return err
	}
	err = database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		var id string
		var revokedAt time.Time
		return tx.QueryRow(ctx, `
			SELECT invitation_id::text, revoked_at
			FROM public.setu_revoke_invitation($1)
		`, invitationID).Scan(&id, &revokedAt)
	})
	if err != nil {
		return mapServiceError(err, "revoke invitation")
	}
	return nil
}

// AcceptInvitation consumes an invitation token for an authenticated user and
// creates an active membership atomically. The accepting user must be active
// and email-verified with an email matching the invitation.
func (s *Service) AcceptInvitation(ctx context.Context, userID, rawToken string) (AcceptInvitationResult, error) {
	if rawToken == "" {
		return AcceptInvitationResult{}, ErrInvitationInvalid
	}
	tokenHash := hashInvitationToken(rawToken)
	var result AcceptInvitationResult
	err := database.WithUserContext(ctx, s.db, userID, func(tx pgx.Tx) error {
		var role string
		err := tx.QueryRow(ctx, `
			SELECT membership_id::text,
			       organisation_id::text, organisation_name, organisation_slug,
			       organisation_status, membership_role, membership_status
			FROM public.setu_accept_invitation($1)
		`, tokenHash[:]).Scan(
			&result.Membership.ID,
			&result.Organisation.ID, &result.Organisation.Name,
			&result.Organisation.Slug, &result.Organisation.Status,
			&role, &result.Membership.Status,
		)
		if err != nil {
			return err
		}
		result.Membership.Role = Role(role)
		return nil
	})
	if err != nil {
		return AcceptInvitationResult{}, mapServiceError(err, "accept invitation")
	}
	return result, nil
}
