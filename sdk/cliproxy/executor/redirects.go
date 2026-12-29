package executor

import "context"

type redirectsDisabledContextKey struct{}

// WithRedirectsDisabled marks an executor HTTP passthrough so its client never
// follows a redirect. The 3xx response is returned to the caller unfollowed,
// which lets routes with a fixed upstream reject redirects before any request
// reaches the redirect target.
func WithRedirectsDisabled(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, redirectsDisabledContextKey{}, true)
}

// RedirectsDisabled reports whether WithRedirectsDisabled marked the context.
func RedirectsDisabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	disabled, _ := ctx.Value(redirectsDisabledContextKey{}).(bool)
	return disabled
}
