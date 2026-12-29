package organisation

import (
	"context"

	"github.com/jackc/pgx/v5"

	"example.com/setu/internal/platform/database"
)

// ListMembers returns all memberships in the current organisation. Any active
// member may view the roster; the database function revalidates context.
func (s *Service) ListMembers(ctx context.Context, orgCtx Context) ([]Member, error) {
	members := make([]Member, 0)
	err := database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT membership_id::text, user_id::text, email, display_name,
			       role, status, created_at, updated_at
			FROM public.setu_list_organisation_members()
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m Member
			var role string
			if err := rows.Scan(
				&m.ID, &m.UserID, &m.Email, &m.DisplayName,
				&role, &m.Status, &m.CreatedAt, &m.UpdatedAt,
			); err != nil {
				return err
			}
			m.Role = Role(role)
			members = append(members, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapServiceError(err, "list organisation members")
	}
	return members, nil
}

// UpdateMemberRole changes an active member between admin and member. Owner
// assignment is only available through TransferOwnership.
func (s *Service) UpdateMemberRole(ctx context.Context, orgCtx Context, rawMembershipID, rawRole string) (Member, error) {
	if !orgCtx.HasAnyRole(RoleOwner, RoleAdmin) {
		return Member{}, ErrPermissionDenied
	}
	role, err := normaliseMemberRole(rawRole)
	if err != nil {
		return Member{}, err
	}
	membershipID, err := normaliseUUID(rawMembershipID, "membership")
	if err != nil {
		return Member{}, err
	}
	var member Member
	err = database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		var roleStr string
		err := tx.QueryRow(ctx, `
			SELECT membership_id::text, user_id::text, role, status, updated_at
			FROM public.setu_update_membership_role($1, $2)
		`, membershipID, string(role)).Scan(
			&member.ID, &member.UserID, &roleStr, &member.Status, &member.UpdatedAt,
		)
		if err != nil {
			return err
		}
		member.Role = Role(roleStr)
		return nil
	})
	if err != nil {
		return Member{}, mapServiceError(err, "update membership role")
	}
	return member, nil
}

// SuspendMember suspends an active membership.
func (s *Service) SuspendMember(ctx context.Context, orgCtx Context, rawMembershipID string) (Member, error) {
	return s.changeMemberStatus(ctx, orgCtx, rawMembershipID, "setu_suspend_membership", "suspend membership")
}

// ReactivateMember reactivates a suspended membership.
func (s *Service) ReactivateMember(ctx context.Context, orgCtx Context, rawMembershipID string) (Member, error) {
	return s.changeMemberStatus(ctx, orgCtx, rawMembershipID, "setu_reactivate_membership", "reactivate membership")
}

func (s *Service) changeMemberStatus(ctx context.Context, orgCtx Context, rawMembershipID, function, operation string) (Member, error) {
	if !orgCtx.HasAnyRole(RoleOwner, RoleAdmin) {
		return Member{}, ErrPermissionDenied
	}
	membershipID, err := normaliseUUID(rawMembershipID, "membership")
	if err != nil {
		return Member{}, err
	}
	var member Member
	err = database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		var roleStr string
		err := tx.QueryRow(ctx, `
			SELECT membership_id::text, user_id::text, role, status, updated_at
			FROM public.`+function+`($1)
		`, membershipID).Scan(
			&member.ID, &member.UserID, &roleStr, &member.Status, &member.UpdatedAt,
		)
		if err != nil {
			return err
		}
		member.Role = Role(roleStr)
		return nil
	})
	if err != nil {
		return Member{}, mapServiceError(err, operation)
	}
	return member, nil
}

// RemoveMember deletes a membership from the current organisation.
func (s *Service) RemoveMember(ctx context.Context, orgCtx Context, rawMembershipID string) error {
	if !orgCtx.HasAnyRole(RoleOwner, RoleAdmin) {
		return ErrPermissionDenied
	}
	membershipID, err := normaliseUUID(rawMembershipID, "membership")
	if err != nil {
		return err
	}
	err = database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		var removedID string
		return tx.QueryRow(ctx, `
			SELECT public.setu_remove_membership($1)
		`, membershipID).Scan(&removedID)
	})
	if err != nil {
		return mapServiceError(err, "remove membership")
	}
	return nil
}

// TransferOwnership atomically promotes the target membership to active owner
// and demotes the caller to admin.
func (s *Service) TransferOwnership(ctx context.Context, orgCtx Context, rawMembershipID string) (OwnershipTransferResult, error) {
	if !orgCtx.HasAnyRole(RoleOwner) {
		return OwnershipTransferResult{}, ErrPermissionDenied
	}
	membershipID, err := normaliseUUID(rawMembershipID, "membership")
	if err != nil {
		return OwnershipTransferResult{}, err
	}
	var result OwnershipTransferResult
	err = database.WithOrganisationContext(ctx, s.db, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		var prevRole, newRole, newStatus string
		err := tx.QueryRow(ctx, `
			SELECT previous_owner_membership_id::text, previous_owner_role,
			       new_owner_membership_id::text, new_owner_role, new_owner_status
			FROM public.setu_transfer_ownership($1)
		`, membershipID).Scan(
			&result.PreviousOwner.ID, &prevRole,
			&result.NewOwner.ID, &newRole, &newStatus,
		)
		if err != nil {
			return err
		}
		result.PreviousOwner.Role = Role(prevRole)
		result.PreviousOwner.Status = "active"
		result.NewOwner.Role = Role(newRole)
		result.NewOwner.Status = newStatus
		return nil
	})
	if err != nil {
		return OwnershipTransferResult{}, mapServiceError(err, "transfer ownership")
	}
	return result, nil
}
