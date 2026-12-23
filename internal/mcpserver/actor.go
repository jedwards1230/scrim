package mcpserver

import "context"

// Actor headers (scrim mcp → hub). The OAuth middleware (oauth.go) validates a
// caller's token, and hubBackend names that person to the hub in these headers
// on top of the attestor credential -- the only credential the hub takes an
// actor from (internal/server/hubgate.go).
const (
	hdrActorID     = "X-Scrim-Actor-Id"
	hdrActorEmail  = "X-Scrim-Actor-Email"
	hdrActorGroups = "X-Scrim-Actor-Groups"
	// hdrActorClientID carries the OAuth client the token was minted for; with
	// the id it names the agent connection the hub lists and can revoke. Not
	// sent when the token names none.
	hdrActorClientID = "X-Scrim-Actor-Client-Id"
	// hdrActorIssuer carries the validated token's `iss`: the hub takes an
	// actor id for one of its accounts' `sub` only when this names its own OIDC
	// issuer (#208).
	hdrActorIssuer = "X-Scrim-Actor-Issuer"
)

// actor is the person a call acts as, derived from a validated OAuth token
// (actorFromToken). It is mcpserver's OWN small identity type -- deliberately
// not internal/server's identity.Claims -- so this package keeps no dependency
// on internal/server.
type actor struct {
	ID     string
	Email  string
	Groups []string
	// ClientID is the OAuth client the token was minted for (`azp`, falling
	// back to `client_id`). It makes an agent connection nameable on the hub's
	// devices page and revocable there: the pair (ID, ClientID) IS the
	// connection.
	ClientID string
	// Issuer is the validated token's `iss`: which identity provider the ID
	// belongs to.
	Issuer string
}

// actorCtxKey is the private context key the OAuth middleware stashes the
// actor under. The go-sdk's streamable-HTTP handler derives a tool call's
// context from the HTTP request's, so hubBackend reads it back from there;
// localBackend ignores it.
type actorCtxKey struct{}

// ctxWithActor returns ctx carrying a.
func ctxWithActor(ctx context.Context, a actor) context.Context {
	return context.WithValue(ctx, actorCtxKey{}, a)
}

// actorFromContext returns the actor the OAuth middleware stashed, and whether
// one was present: there is none on stdio, or over HTTP without OAuth.
func actorFromContext(ctx context.Context) (actor, bool) {
	a, ok := ctx.Value(actorCtxKey{}).(actor)
	return a, ok
}
