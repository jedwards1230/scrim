// Package toolconntest is a made-up MCP server with a made-up authorization
// server of its own, for tests. They behave as the MCP authorization
// specification says unless a test sets one of the knobs that break it.
package toolconntest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ClientID and ClientSecret are scrim's registration at every Site. The secret
// has characters that HTTP Basic needs encoded.
const (
	ClientID     = "scrim-tools"
	ClientSecret = "tool-client:secret%/+" //nolint:gosec // G101: made up, for tests
)

// Request is one that reached a Site.
type Request struct {
	Method, Path, Authorization string
	Form                        url.Values
}

// Site is an MCP server at /mcp and its authorization server at /login, on
// separate ports.
type Site struct {
	tools, login *httptest.Server
	mcp          http.Handler

	mu       sync.Mutex
	requests []Request
	codes    map[string]grant
	access   map[string]grant
	refresh  map[string]grant
	knobs    Knobs
}

type grant struct {
	person, challenge, redirect, resource string
	family                                string
}

// Knobs change how a Site behaves. The zero value is a well-behaved one.
type Knobs struct {
	// Person is who signs in at the authorization server next.
	Person string
	// Metadata edits, or replaces, a JSON document before it is served; name is
	// "resource" or "issuer".
	Metadata func(name string, doc map[string]any)
	// Challenge replaces the WWW-Authenticate header; "-" leaves it out.
	Challenge string
	// Iss replaces `iss` in callbacks; "-" leaves it out.
	Iss string
	// Lifetime is expires_in, 300 if zero.
	Lifetime int
	// AccessToken replaces the tokens issued.
	AccessToken func(resource string) string
	// NoRefresh leaves refresh tokens out.
	NoRefresh bool
	// Token, if set, answers the token endpoint after a grant was used up.
	Token func(w http.ResponseWriter, form url.Values) (answered bool)
	// Tool runs in every MCP request with a valid login.
	Tool func(ctx context.Context)
	// Answer, if set, is what a tool answers person with. By default a tool says
	// who asked, for what and how.
	Answer func(ctx context.Context, person, tool string, arguments json.RawMessage) (*mcp.CallToolResult, error)
	// Serve, if set, may answer any request first.
	Serve func(w http.ResponseWriter, r *http.Request) (answered bool)
	// Tools, if set, are the tools instead, and whether each is marked as only
	// reading.
	Tools map[string]bool
	// NoSignIn serves the tools to anyone.
	NoSignIn bool
}

// Start starts a Site with these read-only tools, one that writes called
// "write", and a read-only one named after whoever's login the request had, so a
// test sees whose it was. Close it when done.
func Start(readOnly ...string) *Site { return StartAt("127.0.0.1:0", "127.0.0.1:0", readOnly...) }

// PersonTool is the name of the tool that only person's login lists.
func PersonTool(person string) string { return "login-of-" + person }

type personKey struct{}

// StartAt is Start at given addresses, for a fixture process.
func StartAt(toolsAddr, loginAddr string, readOnly ...string) *Site {
	s := &Site{codes: map[string]grant{}, access: map[string]grant{}, refresh: map[string]grant{}}
	add := func(server *mcp.Server, person, name string, readOnly bool) {
		server.AddTool(&mcp.Tool{
			Name: name, InputSchema: map[string]any{"type": "object"},
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly},
		}, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if answer := s.current().Answer; answer != nil {
				return answer(ctx, person, name, r.Params.Arguments)
			}
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: name + " for " + person}},
				StructuredContent: map[string]any{"person": person, "tool": name, "arguments": r.Params.Arguments},
			}, nil
		})
	}
	s.mcp = mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		server := mcp.NewServer(&mcp.Implementation{Name: "toolconntest", Version: "1"}, nil)
		person, _ := r.Context().Value(personKey{}).(string)
		if tools := s.current().Tools; tools != nil {
			for name, readOnly := range tools {
				add(server, person, name, readOnly)
			}
			return server
		}
		for _, name := range readOnly {
			add(server, person, name, true)
		}
		add(server, person, "write", false)
		if person != "" {
			add(server, person, PersonTool(person), true)
		}
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	s.login = listen(loginAddr, s.record(s.serveLogin))
	s.tools = listen(toolsAddr, s.record(s.serveTools))
	return s
}

func listen(addr string, h http.HandlerFunc) *httptest.Server {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		panic("toolconntest: " + err.Error())
	}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}}
	srv.Start()
	return srv
}

// Close stops both servers.
func (s *Site) Close() {
	for _, srv := range []*httptest.Server{s.tools, s.login} {
		srv.CloseClientConnections()
		srv.Close()
	}
}

// URL is the MCP server's address.
func (s *Site) URL() string { return s.tools.URL + "/mcp" }

// Issuer is the authorization server's.
func (s *Site) Issuer() string { return s.login.URL + "/login" }

// Set changes the knobs.
func (s *Site) Set(change func(*Knobs)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.knobs)
}

func (s *Site) current() Knobs {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.knobs
}

// Requests returns what reached the Site at a path that ends so.
func (s *Site) Requests(suffix string) []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.requests), func(r Request) bool { return !strings.HasSuffix(r.Path, suffix) })
}

// PersonOf is whose login an access or refresh token still is, or "".
func (s *Site) PersonOf(token string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.access[token].person + s.refresh[token].person
}

// ExpireAccess makes the server refuse every access token issued so far.
func (s *Site) ExpireAccess() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
}

// EndLogins ends every login at the authorization server.
func (s *Site) EndLogins() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.access)
	clear(s.refresh)
}

func (s *Site) record(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		seen := Request{Method: r.Method, Path: r.URL.Path, Authorization: r.Header.Get("Authorization")}
		if r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" {
			_ = r.ParseForm()
			seen.Form = r.PostForm
		} else {
			seen.Form = r.URL.Query()
		}
		s.mu.Lock()
		s.requests = append(s.requests, seen)
		serve := s.knobs.Serve
		s.mu.Unlock()
		if serve != nil && serve(w, r) {
			return
		}
		next(w, r)
	}
}

func (s *Site) serveTools(w http.ResponseWriter, r *http.Request) {
	k := s.current()
	if r.URL.Path == "/.well-known/oauth-protected-resource/mcp" {
		s.document(w, "resource", map[string]any{
			"resource": s.URL(), "authorization_servers": []string{s.Issuer()},
			"scopes_supported": []string{"tools.read", "offline_access"},
		})
		return
	}
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	if !k.NoSignIn {
		s.mu.Lock()
		g, ok := s.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		s.mu.Unlock()
		if !ok || g.resource != s.URL() {
			challenge := k.Challenge
			if challenge == "" {
				challenge = `Bearer resource_metadata="` + s.tools.URL + `/.well-known/oauth-protected-resource/mcp", scope="tools.read offline_access"`
			}
			if challenge != "-" {
				w.Header().Set("WWW-Authenticate", challenge)
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), personKey{}, g.person))
	}
	if k.Tool != nil {
		// A request's context only ends with its client once its body was read.
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		k.Tool(r.Context())
	}
	s.mcp.ServeHTTP(w, r)
}

func (s *Site) serveLogin(w http.ResponseWriter, r *http.Request) {
	base := s.Issuer()
	switch r.URL.Path {
	case "/.well-known/oauth-authorization-server/login":
		s.document(w, "issuer", map[string]any{
			"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token",
			"revocation_endpoint": base + "/revoke", "jwks_uri": base + "/keys",
			"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
			"scopes_supported": []string{"tools.read", "offline_access"},
			"authorization_response_iss_parameter_supported": true,
		})
	case "/login/authorize":
		s.authorize(w, r)
	case "/login/token":
		s.token(w, r)
	case "/login/revoke":
		if !s.isClient(w, r) {
			return
		}
		s.mu.Lock()
		family := s.refresh[r.PostForm.Get("token")].family + s.access[r.PostForm.Get("token")].family
		over := func(_ string, g grant) bool { return family != "" && g.family == family }
		for _, of := range []map[string]grant{s.access, s.refresh} {
			for t, g := range of {
				if over(t, g) {
					delete(of, t)
				}
			}
		}
		s.mu.Unlock()
	default:
		http.NotFound(w, r)
	}
}

func (s *Site) document(w http.ResponseWriter, name string, doc map[string]any) {
	if edit := s.current().Metadata; edit != nil {
		edit(name, doc)
	}
	answer(w, http.StatusOK, doc)
}

// authorize signs the set person in at once and sends the browser back.
func (s *Site) authorize(w http.ResponseWriter, r *http.Request) {
	q, k := r.URL.Query(), s.current()
	if q.Get("client_id") != ClientID || q.Get("code_challenge_method") != "S256" || q.Get("response_type") != "code" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := random("code")
	s.mu.Lock()
	s.codes[code] = grant{person: k.Person, challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), resource: q.Get("resource"), family: random("family")}
	s.mu.Unlock()
	back := url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {s.Issuer()}}
	switch k.Iss {
	case "":
	case "-":
		back.Del("iss")
	default:
		back.Set("iss", k.Iss)
	}
	http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound) //nolint:gosec // G710: a test fixture that knows no clients to check against
}

func (s *Site) isClient(w http.ResponseWriter, r *http.Request) bool {
	id, secret, basic := r.BasicAuth()
	id, _ = url.QueryUnescape(id)
	secret, _ = url.QueryUnescape(secret)
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != ClientID || secret != ClientSecret {
		answer(w, http.StatusUnauthorized, map[string]any{"error": "invalid_client"})
		return false
	}
	return true
}

func (s *Site) token(w http.ResponseWriter, r *http.Request) {
	if !s.isClient(w, r) {
		return
	}
	k, form := s.current(), r.PostForm
	s.mu.Lock()
	var g grant
	var ok bool
	switch form.Get("grant_type") {
	case "authorization_code":
		g, ok = s.codes[form.Get("code")]
		delete(s.codes, form.Get("code"))
		sum := sha256.Sum256([]byte(form.Get("code_verifier")))
		ok = ok && g.redirect == form.Get("redirect_uri") && g.challenge == base64.RawURLEncoding.EncodeToString(sum[:])
	case "refresh_token":
		// Every refresh token works once.
		g, ok = s.refresh[form.Get("refresh_token")]
		delete(s.refresh, form.Get("refresh_token"))
	}
	ok = ok && g.resource == form.Get("resource")
	access, refresh := random("access"), random("refresh")
	if k.AccessToken != nil {
		access = k.AccessToken(g.resource)
	}
	if ok {
		s.access[access] = g
		if !k.NoRefresh {
			s.refresh[refresh] = g
		}
	}
	s.mu.Unlock()
	if !ok {
		answer(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		return
	}
	if k.Token != nil && k.Token(w, form) {
		return
	}
	doc := map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 300}
	if k.Lifetime != 0 {
		doc["expires_in"] = k.Lifetime
	}
	if !k.NoRefresh {
		doc["refresh_token"] = refresh
	}
	answer(w, http.StatusOK, doc)
}

func answer(w http.ResponseWriter, status int, doc any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(doc)
}

// Canary is in every code and token a Site issues, so a test can look for one
// where none belongs.
const Canary = "canary-tool-secret"

func random(kind string) string { return Canary + "-" + kind + "-" + rand.Text() }

// SignIn does what a person's browser does at the authorization server: it goes
// to address and returns where it was sent back to.
func SignIn(address string) (*url.URL, error) {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(address)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.Location()
}
