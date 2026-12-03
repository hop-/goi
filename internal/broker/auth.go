package broker

import "context"

// Action is what a caller wants to do (spec-interfaces §11).
type Action string

// Actions the broker authorizes.
const (
	ActionPublish Action = "publish" // Publish
	ActionConsume Action = "consume" // Fetch, Ack, Nack, Extend
	ActionRead    Action = "read"    // Peek, ListTopics, TopicStats, ListGroups, GroupStats
	ActionAdmin   Action = "admin"   // topic and group management, ReplayDLQ
)

// Principal identifies the caller of a broker method. It comes from the
// session: Hello.auth_token on the wire, the bearer header on MCP later.
type Principal struct {
	// AuthToken is the token the client presented, "" when none.
	AuthToken string
	// Name describes the session for logs (client name, remote address).
	Name string
}

// Resource is what an action applies to. Group is "" for topic-level
// actions, Topic is "" for ListTopics.
type Resource struct {
	Topic string
	Group string
}

// Authorizer decides whether a principal may perform an action. The broker
// calls it at the top of every public method; a non-nil error is returned
// to the caller wrapped, so it should wrap ErrPermissionDenied.
type Authorizer interface {
	Authorize(ctx context.Context, p Principal, a Action, r Resource) error
}

// AllowAll is the authorizer of this version: every request is allowed
// and the token is ignored (plan D3).
type AllowAll struct{}

// Authorize always returns nil.
func (AllowAll) Authorize(context.Context, Principal, Action, Resource) error { return nil }

type principalKey struct{}

// WithPrincipal returns a context that carries p to the broker. Transports
// call it once per session or request.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal carried by ctx, or the zero
// (anonymous) principal.
func PrincipalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(principalKey{}).(Principal)
	return p
}
