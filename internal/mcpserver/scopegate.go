package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The OAuth scope gate, in two layers that share one classifier.
//
// Why two: the HTTP pre-check (requiredScopeForBody, called from
// oauthValidator.middleware) is the only place a scope failure can become an
// HTTP 403 with a WWW-Authenticate insufficient_scope challenge, which is how a
// client learns to step up. But it reads the body with encoding/json, and the
// go-sdk decodes the same bytes with segmentio/encoding and
// DontMatchCaseInsensitiveStructFields. The two disagree on bodies an honest
// client never sends: encoding/json folds "Name", "NAME" and even "paramſ"
// (U+017F folds to s) onto a struct field, the SDK matches only the exact key,
// and the SDK ignores anything after the first JSON value where encoding/json
// rejects it. A gate that trusts its own reading of such a body can be shown one
// call while the SDK dispatches another.
//
// So the pre-check reads strictly and refuses (400) any body where the readings
// could differ, and the go-sdk receiving middleware (scopeGateMiddleware)
// re-checks every message against the method and tool the SDK itself decoded.
// That second check is authoritative: it sees exactly what is dispatched. The
// first is there for the 403 step-up.

// bodyVerdict is the HTTP pre-check's verdict on a POST /mcp body, beside the
// scope it requires.
type bodyVerdict int

const (
	// bodyOK: the body was read; the returned scope (possibly "") applies.
	bodyOK bodyVerdict = iota
	// bodyTooLarge: over maxRPCPeekBytes, refused 413 -- never a valid call.
	bodyTooLarge
	// bodyAmbiguous: a body two JSON decoders could read as different calls
	// (a duplicate or case-variant method/params/name key, or data after the
	// message). Refused 400 whatever the token's scopes: no honest client
	// sends one, and step-up would not make it unambiguous.
	bodyAmbiguous
	// bodyUnreadable: reading the body failed partway (a client that aborts
	// mid-body, a read timeout). Nothing can be classified, so it is refused
	// 400 rather than passed on as needing no scope.
	bodyUnreadable
)

// codeInsufficientScope is the JSON-RPC error code scopeGateMiddleware returns
// for a refused message. It sits in the implementation-defined server-error
// range and collides with no code the go-sdk or the MCP spec assigns.
const codeInsufficientScope = -32003

// unscopedMethods need only a valid token: protocol plumbing -- the handshake,
// discovery and listing, liveness, notifications, and session log level. A
// client holding no scrim scope can still connect and see what it could ask
// for.
var unscopedMethods = map[string]bool{
	"initialize":                       true,
	"notifications/initialized":        true,
	"notifications/cancelled":          true,
	"notifications/progress":           true,
	"notifications/roots/list_changed": true,
	"ping":                             true,
	"server/discover":                  true,
	"tools/list":                       true,
	"prompts/list":                     true,
	"resources/list":                   true,
	"resources/templates/list":         true,
	"logging/setLevel":                 true,
	"subscriptions/listen":             true,
	"skills/list":                      true,
}

// readScopedMethods read content other than through a tool. scrim's only
// resources are the pages of its MCP Apps (apps.go) and the files of its skill
// (skills.go), which hold no canvas data. It registers no prompts, so those
// methods only ever fail.
var readScopedMethods = map[string]bool{
	"prompts/get":           true,
	"resources/read":        true,
	"resources/subscribe":   true,
	"resources/unsubscribe": true,
	"completion/complete":   true,
	"skills/get":            true,
}

// scopeForMethod is the single classifier both layers use: the scope a JSON-RPC
// message with this method (and, for tools/call, this tool name) requires. ""
// means a valid token suffices. A method it does not know requires scopeWrite
// (fail closed, the same rule requiredScope applies to an unmapped tool).
func scopeForMethod(method, tool string) string {
	switch {
	case method == "tools/call":
		return requiredScope(tool)
	case unscopedMethods[method]:
		return ""
	case readScopedMethods[method]:
		return scopeRead
	default:
		return scopeWrite
	}
}

// grantedScopesCtxKey carries the verified token's scopes from the HTTP OAuth
// middleware to scopeGateMiddleware. The value is a grantedScopes struct, never
// a bare slice, so "no scopes" and "nothing stashed" stay distinguishable.
type grantedScopesCtxKey struct{}

type grantedScopes struct{ scopes []string }

// ctxWithGrantedScopes returns ctx carrying the scopes of a token the OAuth
// middleware has already verified.
func ctxWithGrantedScopes(ctx context.Context, scopes []string) context.Context {
	return context.WithValue(ctx, grantedScopesCtxKey{}, grantedScopes{scopes: scopes})
}

// grantedScopesFromContext returns the stashed scopes and whether any were
// stashed at all.
func grantedScopesFromContext(ctx context.Context) ([]string, bool) {
	g, ok := ctx.Value(grantedScopesCtxKey{}).(grantedScopes)
	return g.scopes, ok
}

// scopeGateMiddleware is the authoritative scope check, installed as go-sdk
// receiving middleware on an OAuth-protected server only (newHTTPHandler). It
// runs after the SDK has decoded the message and before it dispatches it, so
// the method and tool name it checks are exactly the ones that will run --
// tools/call's name is read from the SDK's own *mcp.CallToolParamsRaw. It
// fails CLOSED: with no verified scopes in the context (a request that somehow
// skipped the OAuth middleware) every message is refused, the unscoped
// handshake included.
func scopeGateMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		scopes, ok := grantedScopesFromContext(ctx)
		if !ok {
			return nil, &jsonrpc.Error{Code: codeInsufficientScope, Message: "insufficient_scope: no verified bearer token on this request"}
		}
		tool := ""
		if method == "tools/call" {
			// Anything but the SDK's own decoded params leaves tool "", which
			// requiredScope maps to scopeWrite.
			if p, isCall := req.GetParams().(*mcp.CallToolParamsRaw); isCall && p != nil {
				tool = p.Name
			}
		}
		if need := scopeForMethod(method, tool); need != "" && !satisfiesScope(scopes, need) {
			return nil, &jsonrpc.Error{Code: codeInsufficientScope, Message: fmt.Sprintf("insufficient_scope: this call requires the %s scope", need)}
		}
		return next(ctx, method, req)
	}
}

// requiredScopeForBody determines the scope a POST /mcp body requires WITHOUT
// consuming it: the body is buffered (bounded by maxRPCPeekBytes) and restored
// so the downstream MCP handler reads it intact. The scope is "" when nothing
// in the body needs one (initialize/tools-list/ping, or a bodyless/non-POST
// request), else the most-privileged scope any message in it requires (a
// JSON-RPC BATCH is an array body).
//
// The verdict is bodyTooLarge for a body over the cap, bodyUnreadable for one
// whose read failed, and bodyAmbiguous for one the go-sdk could read
// differently (see readRPCMessage); the caller refuses all three. Fail-closed rule: a present-but-unparseable body, or a message whose
// method or tool name is not a string, requires scopeWrite, so garbage can never
// slip past as "no scope needed". An empty (or whitespace-only) body needs no
// scope; the SDK rejects it.
func requiredScopeForBody(r *http.Request) (string, bodyVerdict) {
	if r.Method != http.MethodPost || r.Body == nil {
		return "", bodyOK
	}
	var buf []byte
	if bb, ok := r.Body.(*bufferedBody); ok {
		// Admission already read the body (admission.go): use it as is
		// rather than holding a second copy.
		buf = bb.buf
	} else {
		var err error
		buf, err = io.ReadAll(io.LimitReader(r.Body, maxRPCPeekBytes+1))
		if err != nil {
			// Fail closed: a body that could not be read in full cannot be
			// classified, so it never passes as needing no scope.
			return "", bodyUnreadable
		}
	}
	if len(buf) > maxRPCPeekBytes {
		return "", bodyTooLarge
	}
	r.Body = &bufferedBody{Reader: bytes.NewReader(buf), buf: buf}

	// Trim JSON whitespace only. bytes.TrimSpace would also strip Unicode
	// spaces (U+00A0, U+0085) that no JSON parser accepts, and read a body the
	// SDK rejects as a valid message. Left in place, they make the body
	// unparseable here too, which fails closed below.
	trimmed := bytes.Trim(buf, " \t\r\n")
	if len(trimmed) == 0 {
		return "", bodyOK
	}
	switch trimmed[0] {
	case '[':
		var msgs []json.RawMessage
		if json.Unmarshal(trimmed, &msgs) != nil {
			// Unparseable as an array (trailing data included: encoding/json
			// rejects it). The SDK would either reject it or read only a prefix;
			// either way nothing here can say what runs.
			return "", bodyAmbiguous
		}
		need := ""
		for _, m := range msgs {
			s, v := scopeForRawMessage(m)
			if v != bodyOK {
				return "", v
			}
			need = maxScope(need, s)
		}
		return need, bodyOK
	case '{':
		return scopeForRawMessage(trimmed)
	default:
		// Present but neither object nor array (a bare string/number/garbage):
		// fail closed.
		return scopeWrite, bodyOK
	}
}

// scopeForRawMessage reads one JSON-RPC message strictly and returns the scope
// it requires. A message that is not a JSON object fails closed (scopeWrite);
// an ambiguous one is reported as such.
func scopeForRawMessage(raw []byte) (string, bodyVerdict) {
	method, hasMethod, tool, err := readRPCMessage(raw)
	switch {
	case errors.Is(err, errAmbiguousRPC):
		return "", bodyAmbiguous
	case err != nil:
		return scopeWrite, bodyOK
	case !hasMethod:
		// A response to a server-initiated request: dispatches no method.
		return "", bodyOK
	}
	return scopeForMethod(method, tool), bodyOK
}

var (
	// errAmbiguousRPC: the message has a key two decoders resolve differently,
	// or data after it.
	errAmbiguousRPC = errors.New("ambiguous JSON-RPC message")
	// errMalformedRPC: the message is not one the gate can classify (not an
	// object, or a method/name that is not a string).
	errMalformedRPC = errors.New("malformed JSON-RPC message")
)

// readRPCMessage walks one JSON-RPC message token by token, reading the
// top-level "method" and, for tools/call, params' "name", by EXACT key, the way
// the go-sdk matches them. It refuses the message as ambiguous when either
// reading could differ from the SDK's:
//
//   - a key repeated, after escape decoding (`"name"` is "name");
//   - a key that equals method/params/name only under Unicode case folding
//     (strings.EqualFold, the folding encoding/json matches fields with), such
//     as "Method", "NAME" or "paramſ";
//   - anything other than whitespace after the message (the SDK decodes the
//     first value and ignores the rest).
//
// Only those three keys are checked; the SDK's scope-relevant reading of a
// message is its method and, for tools/call, the tool name.
func readRPCMessage(raw []byte) (method string, hasMethod bool, tool string, err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var params json.RawMessage
	var hasParams bool
	err = walkObject(dec, func(key string) error {
		switch {
		case key == "method":
			if hasMethod {
				return errAmbiguousRPC
			}
			hasMethod = true
			return decodeString(dec, &method)
		case key == "params":
			if hasParams {
				return errAmbiguousRPC
			}
			hasParams = true
			if err := dec.Decode(&params); err != nil {
				return errMalformedRPC
			}
			return nil
		case strings.EqualFold(key, "method"), strings.EqualFold(key, "params"):
			return errAmbiguousRPC
		default:
			return skipValue(dec)
		}
	})
	if err != nil {
		return "", false, "", err
	}
	if err := expectEOF(dec); err != nil {
		return "", false, "", err
	}
	if method != "tools/call" {
		return method, hasMethod, "", nil
	}
	if !hasParams {
		return method, true, "", nil
	}
	tool, err = readToolName(params)
	return method, true, tool, err
}

// readToolName reads params' "name" by exact key, with the same ambiguity rules
// as readRPCMessage. Params that are not an object yield errMalformedRPC.
func readToolName(params json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(params))
	var name string
	var hasName bool
	err := walkObject(dec, func(key string) error {
		switch {
		case key == "name":
			if hasName {
				return errAmbiguousRPC
			}
			hasName = true
			return decodeString(dec, &name)
		case strings.EqualFold(key, "name"):
			return errAmbiguousRPC
		default:
			return skipValue(dec)
		}
	})
	return name, err
}

// walkObject reads a JSON object from dec, calling onKey for each key with the
// decoder positioned at that key's value; onKey must consume the value. A
// value that is not an object yields errMalformedRPC.
func walkObject(dec *json.Decoder, onKey func(string) error) error {
	tok, err := dec.Token()
	if err != nil {
		return errMalformedRPC
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return errMalformedRPC
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return errMalformedRPC
		}
		key, ok := tok.(string)
		if !ok {
			return errMalformedRPC
		}
		if err := onKey(key); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing '}'
		return errMalformedRPC
	}
	return nil
}

// decodeString decodes the next value into *s; a non-string is errMalformedRPC.
func decodeString(dec *json.Decoder, s *string) error {
	if err := dec.Decode(s); err != nil {
		return errMalformedRPC
	}
	return nil
}

// skipValue consumes the next value whatever its type.
func skipValue(dec *json.Decoder) error {
	var discard json.RawMessage
	if err := dec.Decode(&discard); err != nil {
		return errMalformedRPC
	}
	return nil
}

// expectEOF reports errAmbiguousRPC unless only whitespace follows the value
// dec has read.
func expectEOF(dec *json.Decoder) error {
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errAmbiguousRPC
	}
	return nil
}

// maxScope returns the more-privileged of two required scopes, ordered
// scopeWrite > scopeRead > "" (no requirement). It folds a batch's per-element
// requirements into the single scope the whole request must satisfy.
func maxScope(a, b string) string {
	if a == scopeWrite || b == scopeWrite {
		return scopeWrite
	}
	if a == scopeRead || b == scopeRead {
		return scopeRead
	}
	return ""
}
