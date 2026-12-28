package organisation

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
// supplied roles. It is a small building block for future role-restricted
// endpoints, not a permission framework.
func (c Context) HasAnyRole(roles ...Role) bool {
	for _, role := range roles {
		if c.Membership.Role == role {
			return true
		}
	}
	return false
}
