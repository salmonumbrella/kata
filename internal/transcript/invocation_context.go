package transcript

import "context"

type invocationKey struct{}

// WithInvocation sets or clears the invocation associated with a request.
func WithInvocation(ctx context.Context, invocation *Invocation) context.Context {
	if invocation == nil {
		return context.WithValue(ctx, invocationKey{}, Invocation{})
	}
	return context.WithValue(ctx, invocationKey{}, *invocation)
}

// InvocationFromContext returns the request's validated invocation, if any.
func InvocationFromContext(ctx context.Context) (Invocation, bool) {
	value, ok := ctx.Value(invocationKey{}).(Invocation)
	return value, ok && value.Agent != ""
}
