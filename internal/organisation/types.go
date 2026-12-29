package organisation

import "time"

// Role values mirror the organisation_memberships_role_check constraint.
type Role string

const (
	RoleOwner  Role = "owner"
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
)

// Organisation is the organisation identity and status exposed by the API.
type Organisation struct {
	ID     string
	Name   string
	Slug   string
	Status string
}

// Membership is a user's membership in an organisation.
type Membership struct {
	ID     string
	Role   Role
	Status string
}

// Member is the membership record exposed by the member-management API.
type Member struct {
	ID          string
	UserID      string
	Email       string
	DisplayName string
	Role        Role
	Status      string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Invitation is an organisation invitation record. TokenHash is deliberately
// not part of this type; raw tokens exist only at creation/delivery time.
type Invitation struct {
	ID                   string
	Email                string
	Role                 Role
	InvitedByUserID      string
	ExpiresAt            time.Time
	AcceptedAt           *time.Time
	AcceptedMembershipID *string
	RevokedAt            *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// CreateInput is the input to Service.Create.
type CreateInput struct {
	Name string
	Slug string
}

// CreateResult is the organisation and initial owner membership created
// atomically by Service.Create.
type CreateResult struct {
	Organisation Organisation
	Membership   Membership
}

// Listing is an active organisation with the user's active membership.
type Listing struct {
	Organisation Organisation
	Membership   Membership
}

// CreateInvitationInput is the input to Service.CreateInvitation.
type CreateInvitationInput struct {
	Email string
	Role  string
}

// AcceptInvitationResult is the membership created by accepting an invitation.
type AcceptInvitationResult struct {
	Organisation Organisation
	Membership   Membership
}

// OwnershipTransferResult reports the previous owner (now admin) and the new
// active owner after an atomic transfer.
type OwnershipTransferResult struct {
	PreviousOwner Membership
	NewOwner      Membership
}

// Context is the validated organisation context attached to a request by the
// organisation-context middleware. UserID is the authenticated global user;
// Organisation.ID, Membership.ID and Membership.Role identify the selected
// organisation, membership and role resolved from PostgreSQL.
type Context struct {
	UserID       string
	Organisation Organisation
	Membership   Membership
}

// HasAnyRole reports whether the resolved membership role matches any of the
// supplied roles.
func (c Context) HasAnyRole(roles ...Role) bool {
	for _, role := range roles {
		if c.Membership.Role == role {
			return true
		}
	}
	return false
}
