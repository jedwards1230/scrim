package toolconn

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
)

// verifyPersonalAccess keeps an untrusted resource server from receiving any
// bearer valid outside its own endpoint. The signed claims, not the requested
// resource parameter or an unsigned JWT payload, establish that binding.
func (m *Manager) verifyPersonalAccess(ctx context.Context, srv *Server, is issuer, raw string) (time.Time, error) {
	refused := fault("its issuer did not give a verifiable access token for just this endpoint")
	parsed, err := josejwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256, jose.PS256, jose.ES256, jose.ES384, jose.ES512, jose.EdDSA})
	if err != nil || len(parsed.Headers) != 1 || is.jwks == "" || is.clientID == "" {
		return time.Time{}, refused
	}
	header := parsed.Headers[0]
	typ, _ := header.ExtraHeaders[jose.HeaderType].(string)
	if !strings.EqualFold(typ, "at+jwt") && !strings.EqualFold(typ, "application/at+jwt") {
		return time.Time{}, refused
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, is.jwks, nil)
	if err != nil {
		return time.Time{}, refused
	}
	resp, err := m.credentialClient(srv, srv.issuerOrigin).Do(req)
	if err != nil {
		return time.Time{}, reach(err)
	}
	body, err := readAll(resp)
	if err != nil {
		return time.Time{}, reach(err)
	}
	var set jose.JSONWebKeySet
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &set) != nil || len(set.Keys) > 32 {
		return time.Time{}, refused
	}
	var candidates []jose.JSONWebKey
	if header.KeyID != "" {
		candidates = set.Key(header.KeyID)
	} else {
		candidates = set.Keys
	}
	if len(candidates) != 1 {
		return time.Time{}, refused
	}
	key := candidates[0]
	if !key.IsPublic() || key.Use != "" && key.Use != "sig" || key.Algorithm != "" && key.Algorithm != header.Algorithm {
		return time.Time{}, refused
	}
	now := m.now()
	var claims josejwt.Claims
	var client struct {
		ID string `json:"client_id"`
	}
	if parsed.Claims(key.Key, &claims, &client) != nil || client.ID != is.clientID ||
		len(claims.Audience) != 1 || claims.Audience[0] != srv.URL || claims.Expiry == nil ||
		!now.Before(claims.Expiry.Time()) ||
		claims.ValidateWithLeeway(josejwt.Expected{Issuer: srv.Issuer, Time: now}, 30*time.Second) != nil {
		return time.Time{}, refused
	}
	return claims.Expiry.Time(), nil
}
