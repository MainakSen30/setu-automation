package auth

import "context"

// User is the minimal global identity exposed by authentication. It carries no
// organisation membership or role.
type User struct {
	ID            string
	Email         string
	DisplayName   string
	Status        string
	EmailVerified bool
}

// Principal is the authenticated identity placed in a request context by the
// authentication middleware. SessionID is internal and is never returned by
// the /me endpoint.
type Principal struct {
	User      User
	SessionID string
}

type principalContextKey struct{}

// WithPrincipal stores p in ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext returns the authenticated principal stored in ctx.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalContextKey{}).(Principal)
	return p, ok
}
