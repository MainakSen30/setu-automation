package organisation

import "context"

type contextKey struct{}

// WithContext stores the validated organisation context in ctx.
func WithContext(ctx context.Context, orgCtx Context) context.Context {
	return context.WithValue(ctx, contextKey{}, orgCtx)
}

// FromContext returns the validated organisation context stored in ctx.
func FromContext(ctx context.Context) (Context, bool) {
	c, ok := ctx.Value(contextKey{}).(Context)
	return c, ok
}
