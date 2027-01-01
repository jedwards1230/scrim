package toolconn

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

func TestCallbackIsForOneSignIn(t *testing.T) {
	setup := func(t *testing.T) (*hub, Caller, url.Values) {
		h := newHub(t, map[string]*toolconntest.Site{"notes": startSite(t), "tasks": startSite(t)})
		alice := h.signIn("session-a", "alice")
		return h, alice, h.answer(alice, "notes")
	}
	callback := func(h *hub, c Caller, server string, q url.Values) error {
		return h.finish(c, server, q)
	}
	t.Run("used twice", func(t *testing.T) {
		h, alice, q := setup(t)
		if err := callback(h, alice, "notes", q); err != nil {
			t.Fatal(err)
		}
		wantErr(t, callback(h, alice, "notes", q), ErrFlow)
	})
	t.Run("another browser of the same person", func(t *testing.T) {
		h, alice, q := setup(t)
		wantErr(t, callback(h, h.signIn("session-c", "alice"), "notes", q), ErrFlow)
		if err := callback(h, alice, "notes", q); err != nil {
			t.Fatalf("another browser consumed the original callback: %v", err)
		}
	})
	t.Run("another person", func(t *testing.T) {
		h, _, q := setup(t)
		bob := h.signIn("session-b", "bob")
		wantErr(t, callback(h, bob, "notes", q), ErrFlow)
		if h.state(bob, "notes") != StateDisconnected {
			t.Fatal("bob has alice's login")
		}
	})
	t.Run("another person in the same session", func(t *testing.T) {
		h, alice, q := setup(t)
		alice.Subject = "bob"
		wantErr(t, callback(h, alice, "notes", q), ErrFlow)
	})
	t.Run("at another server", func(t *testing.T) {
		h, alice, q := setup(t)
		wantErr(t, callback(h, alice, "tasks", q), ErrFlow)
	})
	t.Run("unknown state", func(t *testing.T) {
		h, alice, q := setup(t)
		q.Set("state", "x")
		wantErr(t, callback(h, alice, "notes", q), ErrFlow)
		q.Del("state")
		wantErr(t, callback(h, alice, "notes", q), ErrFlow)
	})
	t.Run("too late", func(t *testing.T) {
		h, alice, q := setup(t)
		h.m.now = func() time.Time { return time.Now().Add(flowTTL + time.Second) }
		wantErr(t, callback(h, alice, "notes", q), ErrFlow)
	})
	t.Run("two codes", func(t *testing.T) {
		h, alice, q := setup(t)
		q.Add("code", "another")
		wantErr(t, callback(h, alice, "notes", q), ErrFlow)
	})
	t.Run("denied", func(t *testing.T) {
		h, alice, q := setup(t)
		q.Del("code")
		q.Set("error", "access_denied")
		wantErr(t, callback(h, alice, "notes", q), ErrDenied)
	})
	t.Run("no key", func(t *testing.T) {
		h, alice, q := setup(t)
		alice.Key = Key{}
		wantErr(t, callback(h, alice, "notes", q), ErrNoKey)
	})
}

func TestCallbackFromAnotherIssuer(t *testing.T) {
	for name, c := range map[string]struct {
		iss       string
		announced bool
		ok        bool
	}{
		"right":                         {"", true, true},
		"another":                       {"https://evil.example.com", true, false},
		"another, nothing announced":    {"https://evil.example.com", false, false},
		"with a slash":                  {"slash", true, false},
		"left out":                      {"-", true, false},
		"left out, as nothing promised": {"-", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			h, site, alice := oneSite(t)
			if c.iss == "slash" {
				c.iss = site.Issuer() + "/"
			}
			site.Set(func(k *toolconntest.Knobs) {
				k.Iss = c.iss
				k.Metadata = func(_ string, doc map[string]any) {
					if !c.announced {
						delete(doc, "authorization_response_iss_parameter_supported")
					}
				}
			})
			err := h.finish(alice, "notes", h.answer(alice, "notes"))
			if c.ok {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantFault(t, err, "another issuer")
			if len(site.Requests("/token")) != 0 {
				t.Fatal("the code was sent on all the same")
			}
		})
	}
}

func TestOfflineAccessIsNeverAskedFor(t *testing.T) {
	for name, c := range map[string]struct {
		challenge string // of the Site; empty asks for "tools.read offline_access"
		scopes    any
		want      string
	}{
		"in the challenge":     {"", []string{"tools.read"}, "tools.read"},
		"in the metadata":      {"-", []string{"offline_access", "tools.read", "offline_access"}, "tools.read"},
		"inside one entry":     {"-", []string{"tools.read offline_access"}, "tools.read"},
		"nothing else":         {"-", []string{"offline_access"}, ""},
		"nothing asked at all": {"-", nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, site, alice := oneSite(t)
			site.Set(func(k *toolconntest.Knobs) {
				k.Challenge, k.Lifetime = c.challenge, 1
				k.Metadata = func(name string, doc map[string]any) {
					if name == "resource" {
						doc["scopes_supported"] = c.scopes
					}
				}
			})
			h.connect(alice, "notes")
			if err := h.call(alice, "notes"); err != nil { // renews
				t.Fatal(err)
			}
			asked := site.Requests("/authorize")[0].Form
			if got := asked.Get("scope"); got != c.want {
				t.Errorf("asked for %q, want %q", got, c.want)
			}
			for _, r := range site.Requests("") {
				if strings.Contains(r.Form.Encode(), offlineAccess) {
					t.Errorf("%s asked for offline_access", r.Path)
				}
			}
		})
	}
}

// startTrap is a server nothing may ever contact.
func startTrap(t *testing.T) string {
	t.Helper()
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("another host got %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(trap.Close)
	return trap.URL
}

func TestNothingLeavesTheListedHosts(t *testing.T) {
	redirect := func(suffix, to string, status int) func(*toolconntest.Knobs) {
		return func(k *toolconntest.Knobs) {
			k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, suffix) {
					return false
				}
				w.Header().Set("Location", to+r.URL.Path)
				w.WriteHeader(status)
				return true
			}
		}
	}
	metadata := func(document, field string, value any) func(*toolconntest.Knobs) {
		return func(k *toolconntest.Knobs) {
			k.Metadata = func(name string, doc map[string]any) {
				if name == document {
					doc[field] = value
				}
			}
		}
	}
	for name, c := range map[string]struct {
		knob  func(trap string) func(*toolconntest.Knobs)
		fault string
	}{
		"resource metadata redirect": {func(trap string) func(*toolconntest.Knobs) {
			return redirect("oauth-protected-resource/mcp", trap, http.StatusFound)
		}, "another host"},
		"resource metadata elsewhere": {func(trap string) func(*toolconntest.Knobs) {
			return func(k *toolconntest.Knobs) { k.Challenge = `Bearer resource_metadata="` + trap + `/metadata"` }
		}, "another host"},
		"issuer metadata redirect": {func(trap string) func(*toolconntest.Knobs) {
			return redirect("oauth-authorization-server/login", trap, http.StatusFound)
		}, ""}, // the SDK drops the reason
		"first request redirect": {func(trap string) func(*toolconntest.Knobs) {
			return redirect("/mcp", trap, http.StatusTemporaryRedirect)
		}, "redirected"},
		"another issuer": {func(trap string) func(*toolconntest.Knobs) {
			return metadata("resource", "authorization_servers", []string{trap})
		}, "listed issuer"},
		"authorization endpoint": {func(trap string) func(*toolconntest.Knobs) {
			return metadata("issuer", "authorization_endpoint", trap+"/authorize")
		}, "another host"},
		"token endpoint": {func(trap string) func(*toolconntest.Knobs) {
			return metadata("issuer", "token_endpoint", trap+"/token")
		}, "another host"},
		"revocation endpoint": {func(trap string) func(*toolconntest.Knobs) {
			return metadata("issuer", "revocation_endpoint", trap+"/revoke")
		}, "another host"},
		"another issuer name": {func(trap string) func(*toolconntest.Knobs) {
			return metadata("issuer", "issuer", trap)
		}, ""},
		"issuer name with a slash": {func(string) func(*toolconntest.Knobs) {
			return func(k *toolconntest.Knobs) {
				k.Metadata = func(name string, doc map[string]any) {
					if name == "issuer" {
						doc["issuer"] = doc["issuer"].(string) + "/"
					}
				}
			}
		}, "calls itself something else"},
		"another resource": {func(trap string) func(*toolconntest.Knobs) {
			return metadata("resource", "resource", trap)
		}, "does not describe its sign-in"},
		"no PKCE": {func(string) func(*toolconntest.Knobs) {
			return metadata("issuer", "code_challenge_methods_supported", []string{"plain"})
		}, "PKCE"},
	} {
		t.Run("connect: "+name, func(t *testing.T) {
			h, site, alice := oneSite(t)
			site.Set(c.knob(startTrap(t)))
			_, err := h.m.Connect(context.Background(), alice, "notes", "")
			wantFault(t, err, c.fault)
		})
	}
	t.Run("the code", func(t *testing.T) {
		h, site, alice := oneSite(t)
		q := h.answer(alice, "notes")
		site.Set(redirect("/token", startTrap(t), http.StatusTemporaryRedirect))
		wantFault(t, h.finish(alice, "notes", q), "redirected")
	})
	t.Run("a refresh", func(t *testing.T) {
		h, site, alice := oneSite(t)
		h.connect(alice, "notes")
		h.start()
		site.Set(redirect("/token", startTrap(t), http.StatusPermanentRedirect))
		wantFault(t, h.call(alice, "notes"), "redirected")
	})
	t.Run("a call", func(t *testing.T) {
		h, site, alice := oneSite(t)
		h.connect(alice, "notes")
		site.Set(redirect("/mcp", startTrap(t), http.StatusTemporaryRedirect))
		wantFault(t, h.call(alice, "notes"), "redirected")
	})
	t.Run("a call, on the same host", func(t *testing.T) {
		h, site, alice := oneSite(t)
		h.connect(alice, "notes")
		site.Set(redirect("/mcp", strings.TrimSuffix(site.URL(), "/mcp")+"/other", http.StatusTemporaryRedirect))
		wantFault(t, h.call(alice, "notes"), "redirected")
		if len(site.Requests("/other/mcp")) != 0 {
			t.Error("the login followed the redirect")
		}
	})
	t.Run("the login itself", func(t *testing.T) {
		h, site, alice := oneSite(t)
		o, err := h.m.begin(context.Background(), alice.Session, "alice", "notes", callTimeout)
		if err != nil {
			t.Fatal(err)
		}
		defer h.m.finish(o)
		b := &bearer{m: h.m, op: o, srv: &h.m.servers[0], access: "x"}
		for _, to := range []string{startTrap(t) + "/mcp", site.URL() + "/", site.URL() + "?x=1", site.Issuer()} {
			resp, err := b.client().Get(to)
			if err == nil {
				_ = resp.Body.Close()
				t.Errorf("sent to %s", to)
			}
		}
	})
	t.Run("a revocation", func(t *testing.T) {
		h, site, alice := oneSite(t)
		h.connect(alice, "notes")
		site.Set(redirect("/revoke", startTrap(t), http.StatusTemporaryRedirect))
		if err := h.m.Disconnect(alice, "notes"); err != nil {
			t.Fatal(err)
		}
		h.m.work.Wait()
	})
}

func TestOversizedAnswersAreRefused(t *testing.T) {
	// The answer never ends, so only a cap makes the hub stop.
	flood := func(suffix string) func(*toolconntest.Knobs) {
		return func(k *toolconntest.Knobs) {
			k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, suffix) || r.Header.Get("Authorization") == "" && suffix == "/mcp" {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"x":"`)
				block := strings.Repeat("x", 64<<10)
				for r.Context().Err() == nil {
					if _, err := io.WriteString(w, block); err != nil {
						break
					}
				}
				return true
			}
		}
	}
	for _, suffix := range []string{"oauth-protected-resource/mcp", "oauth-authorization-server/login", "/token", "/mcp"} {
		t.Run(suffix, func(t *testing.T) {
			h, site, alice := oneSite(t)
			var q url.Values
			switch suffix {
			case "/token":
				q = h.answer(alice, "notes")
			case "/mcp":
				h.connect(alice, "notes")
			}
			site.Set(flood(suffix))
			started := time.Now()
			var err error
			switch suffix {
			case "/token":
				err = h.finish(alice, "notes", q)
			case "/mcp":
				err = h.call(alice, "notes")
			default:
				_, err = h.m.Connect(context.Background(), alice, "notes", "")
			}
			wantFault(t, err, "")
			if took := time.Since(started); took > 5*time.Second {
				t.Fatalf("read for %s", took)
			}
		})
	}
	// A cut-off answer must fail and not look whole.
	l := &limited{ReadCloser: io.NopCloser(strings.NewReader("12345")), left: 4}
	if data, err := io.ReadAll(l); string(data) != "1234" || err == nil {
		t.Errorf("read %q, %v past the cap", data, err)
	}
	l = &limited{ReadCloser: io.NopCloser(strings.NewReader("1234")), left: 4}
	if data, err := io.ReadAll(l); string(data) != "1234" || err != nil {
		t.Errorf("read %q, %v up to the cap", data, err)
	}
}

func jwt(payload string) string {
	part := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	return part(`{"alg":"RS256"}`) + "." + part(payload) + ".sig"
}

func TestLoginMeantForSomethingElse(t *testing.T) {
	const resource, iss = "https://notes.example.com/mcp", "https://login.example.com"
	m := &Manager{}
	for _, at := range []string{resource, "https://tasks.example.com/mcp", "https://notes.example.com/more/mcp"} {
		s := Server{URL: at, Issuer: iss}
		u, _ := url.Parse(at)
		s.origin = originOf(u)
		m.servers = append(m.servers, s)
	}
	for _, c := range []struct{ access, fault string }{
		{"opaque", ""},
		{"a.b.c", ""},
		{jwt(`{"iss":"` + iss + `","aud":"` + resource + `"}`), ""},
		{jwt(`{"iss":"` + iss + `","aud":["account","` + resource + `"]}`), ""},
		{jwt(`{"aud":"notes-api"}`), ""}, // a name only the server knows
		{jwt(`{}`), ""},
		{jwt(`{"iss":"https://evil.example.com","aud":"` + resource + `"}`), "something else"},
		{jwt(`{"aud":"https://other.example.com/mcp"}`), "something else"},
		{jwt(`{"aud":["https://other.example.com","https://third.example.com"]}`), "something else"},
		// An address nobody listed is the issuer's own business.
		{jwt(`{"aud":["` + resource + `","https://login.example.com/userinfo"]}`), ""},
		{jwt(`{"aud":["` + resource + `","https://tasks.example.com/other"]}`), ""},
		// One that is listed, in any spelling.
		{jwt(`{"aud":["` + resource + `","https://tasks.example.com/mcp"]}`), "another listed server"},
		{jwt(`{"aud":["https://TASKS.example.com:443/mcp/","` + resource + `"]}`), "another listed server"},
		{jwt(`{"aud":["` + resource + `","https://tasks.example.com"]}`), "another listed server"},
		{jwt(`{"aud":"https://tasks.example.com/mcp"}`), "another listed server"},
		// Paths of one gateway.
		{jwt(`{"aud":["` + resource + `","https://notes.example.com/more/mcp","https://notes.example.com"]}`), ""},
	} {
		err := m.checkMeantFor(c.access, resource, &m.servers[0])
		if c.fault != "" {
			wantFault(t, err, c.fault)
		} else if err != nil {
			t.Errorf("%s: %v", c.access, err)
		}
	}

	sites := map[string]*toolconntest.Site{"notes": startSite(t), "tasks": startSite(t)}
	h := newHub(t, sites)
	alice := h.signIn("session-a", "alice")
	for audience, text := range map[string]string{
		`"https://other.example.com/mcp"`:                                 "for something else",
		`["` + sites["notes"].URL() + `","` + sites["tasks"].URL() + `"]`: "for another listed server too",
	} {
		sites["notes"].Set(func(k *toolconntest.Knobs) {
			k.AccessToken = func(string) string { return jwt(`{"aud":` + audience + `}`) }
		})
		wantFault(t, h.finish(alice, "notes", h.answer(alice, "notes")), text)
		if h.sealed() != 0 {
			t.Fatal("it was saved")
		}
	}
}

func TestOperatorLargeAccessTokenConnectsAndRenews(t *testing.T) {
	h, site, alice := oneSite(t)
	setToken := func(claim string) {
		site.Set(func(k *toolconntest.Knobs) {
			k.Lifetime = 1
			k.AccessToken = func(resource string) string {
				return jwt(`{"aud":"` + resource + `","groups":["` + strings.Repeat(claim, maxTokenBytes) + `"]}`)
			}
		})
	}
	setToken("a")
	h.connect(alice, "notes")
	if err := h.call(alice, "notes"); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"b", "c"} {
		h.start()
		setToken(next)
		if err := h.call(alice, "notes"); err != nil {
			t.Fatalf("could not use rotated operator login: %v", err)
		}
	}
	refreshes := 0
	for _, request := range site.Requests("/token") {
		if request.Form.Get("grant_type") == "refresh_token" {
			refreshes++
		}
	}
	if refreshes < 2 {
		t.Fatalf("expected rotating refresh tokens to be used after restart; got %d refreshes", refreshes)
	}
}

// captureStd collects what libraries write to the standard logger.
func captureStd(t *testing.T) *syncBuffer {
	t.Helper()
	b, was := &syncBuffer{}, log.Writer()
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(was) })
	return b
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestTextAfterAnAnswerIsNotLogged: net/http logs what arrives on a connection
// it kept, and a server can make that the credentials it was just sent.
func TestTextAfterAnAnswerIsNotLogged(t *testing.T) {
	for _, suffix := range []string{"/mcp", "/token", "/revoke"} {
		t.Run(suffix, func(t *testing.T) {
			logged := captureStd(t)
			h, site, alice := oneSite(t)
			h.connect(alice, "notes")
			h.start()
			echoed := make(chan struct{}, 10)
			site.Set(func(k *toolconntest.Knobs) {
				k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
					if !strings.HasSuffix(r.URL.Path, suffix) || r.Header.Get("Authorization") == "" {
						return false
					}
					c, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return true
					}
					_, _ = io.WriteString(c, "HTTP/1.1 202 Accepted\r\nContent-Length: 0\r\n\r\n")
					time.Sleep(50 * time.Millisecond) // until the hub is done with it
					_, _ = io.WriteString(c, "you sent "+r.Header.Get("Authorization")+" "+r.PostForm.Encode())
					_ = c.Close()
					echoed <- struct{}{}
					return true
				}
			})
			if suffix == "/revoke" {
				if err := h.m.Disconnect(alice, "notes"); err != nil {
					t.Fatal(err)
				}
			} else if h.call(alice, "notes") == nil {
				t.Fatal("that worked")
			}
			select {
			case <-echoed:
			case <-time.After(5 * time.Second):
				t.Fatal("no request brought credentials, so this shows nothing")
			}
			time.Sleep(50 * time.Millisecond) // until it would be logged
			if got := logged.String(); got != "" {
				t.Errorf("logged %q", got)
			}
		})
	}
}

// TestCanaryNeverShows runs everything that can go wrong at a server that puts
// its secrets into every answer, and looks for them where people and logs look.
func TestCanaryNeverShows(t *testing.T) {
	logged := captureStd(t)
	h, site, alice := oneSite(t)
	var seen []string
	disks := ""
	note := func(err error) {
		if err != nil {
			seen = append(seen, err.Error())
		}
	}
	leaky := func(status int) func(*toolconntest.Knobs) {
		return func(k *toolconntest.Knobs) {
			k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Location", "/"+toolconntest.Canary)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"`+toolconntest.Canary+`","error_description":"`+toolconntest.Canary+
					`","jsonrpc":"2.0","id":1,"message":"`+toolconntest.Canary+`"} `+r.Header.Get("Authorization"))
				return true
			}
		}
	}
	for _, status := range []int{200, 302, 400, 401, 403, 404, 500} {
		site.Set(func(k *toolconntest.Knobs) { k.Serve = nil })
		q := h.answer(alice, "notes")
		site.Set(leaky(status))
		note(h.finish(alice, "notes", q))
		_, err := h.m.Connect(context.Background(), alice, "notes", "")
		note(err)
		q.Set("state", toolconntest.Canary)
		q.Set("error", toolconntest.Canary)
		note(h.finish(alice, "notes", q))
		site.Set(func(k *toolconntest.Knobs) { k.Serve = nil })
		h.connect(alice, "notes")
		disks += h.disk()
		site.Set(leaky(status))
		note(h.call(alice, "notes"))
		h.start()
		note(h.call(alice, "notes"))
		note(h.m.Disconnect(alice, "notes"))
		h.m.work.Wait()
	}
	if len(seen) < 20 {
		t.Fatalf("only %d errors to look at", len(seen))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// The file has to name sessions and people. Errors and logs must not.
	for _, text := range append(append(seen, h.reports...), logged.String()) {
		for _, secret := range []string{toolconntest.Canary, toolconntest.ClientSecret, strings.Repeat("s", 40), "127.0.0.1", "alice", alice.Session} {
			if strings.Contains(text, secret) {
				t.Errorf("%q shows %q", text, secret)
			}
		}
	}
	if strings.Contains(disks, toolconntest.Canary) {
		t.Error("the file shows a token")
	}
}

func TestFlowsAreCapped(t *testing.T) {
	h, _, alice := oneSite(t)
	bob := h.signIn("session-b", "bob")
	first := h.answer(bob, "notes")
	for range maxSessionFlows + 5 {
		h.answer(alice, "notes")
	}
	if got := len(h.m.flows); got != maxSessionFlows+1 {
		t.Fatalf("%d sign-ins under way", got)
	}
	if err := h.finish(bob, "notes", first); err != nil {
		t.Fatalf("somebody else's sign-in was pushed out: %v", err)
	}

	// All sessions together have a cap too, and the oldest goes first.
	for i := range maxFlows - len(h.m.flows) {
		n := strconv.Itoa(i)
		h.m.flows[n] = &flow{place: place{"session-" + n, "notes"}, started: time.Now().Add(time.Duration(i-maxFlows) * time.Millisecond)}
	}
	h.answer(bob, "notes")
	if got := len(h.m.flows); got != maxFlows {
		t.Errorf("%d sign-ins under way, want %d", got, maxFlows)
	}
	if h.m.flows["0"] != nil || h.m.flows["1"] == nil {
		t.Error("the one dropped wasn't the oldest")
	}
}

func TestToolListIsCapped(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	pages := 0
	site.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
			var ask struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if json.Unmarshal(body, &ask) != nil || ask.Method != "tools/list" {
				return false
			}
			// A page of a list that never ends.
			pages++
			tools := make([]map[string]any, 1000)
			for i := range tools {
				tools[i] = map[string]any{"name": "t" + strconv.Itoa(pages*1000+i), "inputSchema": map[string]any{"type": "object"}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": ask.ID, "result": map[string]any{"tools": tools, "nextCursor": strconv.Itoa(pages)},
			})
			return true
		}
	})
	wantFault(t, h.call(alice, "notes"), "too large")
	if want := maxListedTools/1000 + 1; pages != want {
		t.Errorf("read %d pages, want %d", pages, want)
	}
}

func TestForbiddenCallKeepsTheLogin(t *testing.T) {
	h, site, alice := oneSite(t)
	h.connect(alice, "notes")
	site.Set(func(k *toolconntest.Knobs) {
		k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/mcp") {
				return false
			}
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="everything"`)
			w.WriteHeader(http.StatusForbidden)
			return true
		}
	})
	wantErr(t, h.call(alice, "notes"), ErrNoAccess)
	if n := len(site.Requests("/token")); n != 1 {
		t.Errorf("%d token requests, want only the sign-in's", n)
	}
	if got := h.state(alice, "notes"); got != StateConnected {
		t.Errorf("state = %q", got)
	}
}

func TestIssuerMetadata(t *testing.T) {
	issuerDoc := func(site *toolconntest.Site, change func(doc map[string]any)) {
		site.Set(func(k *toolconntest.Knobs) {
			k.Metadata = func(name string, doc map[string]any) {
				if name == "issuer" {
					change(doc)
				}
			}
		})
	}
	for _, endpoint := range []string{"authorization_endpoint", "token_endpoint"} {
		for _, noRevoking := range []bool{false, true} {
			t.Run("no "+endpoint, func(t *testing.T) {
				h, site, alice := oneSite(t)
				issuerDoc(site, func(doc map[string]any) {
					delete(doc, endpoint)
					if noRevoking {
						delete(doc, "revocation_endpoint")
					}
				})
				_, err := h.m.Connect(context.Background(), alice, "notes", "")
				wantFault(t, err, "lacks an authorization or token endpoint")
			})
		}
	}
	t.Run("no revocation endpoint", func(t *testing.T) {
		h, site, alice := oneSite(t)
		issuerDoc(site, func(doc map[string]any) { delete(doc, "revocation_endpoint") })
		h.connect(alice, "notes")
	})
	t.Run("read again for a new sign-in", func(t *testing.T) {
		h, site, alice := oneSite(t)
		h.connect(alice, "notes")
		issuerDoc(site, func(doc map[string]any) { doc["authorization_endpoint"] = site.Issuer() + "/moved" })
		to, err := h.m.Connect(context.Background(), alice, "notes", "")
		if err != nil || !strings.HasPrefix(to, site.Issuer()+"/moved?") {
			t.Errorf("Connect = %q, %v", to, err)
		}
	})
}

// TestResourceMetadataAtTheRoot: a server may describe its sign-in only for its
// host, and a login is then for that.
func TestResourceMetadataAtTheRoot(t *testing.T) {
	h, site, alice := oneSite(t)
	root := strings.TrimSuffix(site.URL(), "/mcp")
	site.Set(func(k *toolconntest.Knobs) {
		k.Challenge = "-"
		k.Serve = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				http.NotFound(w, r)
			case "/.well-known/oauth-protected-resource":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"resource": root, "authorization_servers": []string{site.Issuer()}})
			default:
				return false
			}
			return true
		}
	})
	h.connect(alice, "notes")
	for _, path := range []string{"/authorize", "/token"} {
		if got := site.Requests(path)[0].Form.Get("resource"); got != root {
			t.Errorf("%s had resource %q, want %q", path, got, root)
		}
	}
}

func TestClientAuthentication(t *testing.T) {
	for _, c := range []struct {
		methods any
		inBody  bool
	}{
		{nil, false},
		{[]string{"client_secret_post", "client_secret_basic"}, false},
		{[]string{"client_secret_post"}, true},
	} {
		h, site, alice := oneSite(t)
		site.Set(func(k *toolconntest.Knobs) {
			k.Metadata = func(name string, doc map[string]any) {
				if name == "issuer" && c.methods != nil {
					doc["token_endpoint_auth_methods_supported"] = c.methods
				}
			}
		})
		h.connect(alice, "notes")
		r := site.Requests("/token")[0]
		if got := r.Form.Get("client_secret") == toolconntest.ClientSecret; got != c.inBody {
			t.Errorf("%v: secret in the body = %v", c.methods, got)
		}
		if got := r.Authorization != ""; got == c.inBody {
			t.Errorf("%v: secret in the header = %v", c.methods, got)
		}
	}
}

func TestServerWithNoSignIn(t *testing.T) {
	site := startSite(t)
	site.Set(func(k *toolconntest.Knobs) { k.NoSignIn = true })
	h := newHub(t, map[string]*toolconntest.Site{"notes": site})
	h.m.servers[0].Auth = authNone
	alice := h.signIn("session-a", "alice")
	if got := h.state(alice, "notes"); got != StateOpen {
		t.Fatalf("state = %q", got)
	}
	found, err := h.m.CheckTools(context.Background(), alice, "notes")
	if err != nil || strings.Join(found.Usable, ",") != "search" {
		t.Fatalf("CheckTools = %v, %v", found, err)
	}
	if _, err := h.m.Connect(context.Background(), alice, "notes", ""); err != ErrUnknown { //nolint:errorlint // exactly this
		t.Errorf("Connect = %v", err)
	}
	for _, r := range site.Requests("/mcp") {
		if r.Authorization != "" {
			t.Error("a login was sent")
		}
	}
	h.signOut(alice.Session)
	wantErr(t, h.call(alice, "notes"), ErrEnded)
	site.Set(func(k *toolconntest.Knobs) { k.NoSignIn = false })
	alice = h.signIn("session-a", "alice")
	wantFault(t, h.call(alice, "notes"), "listed without one")
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	secret, short := write("secret", strings.Repeat("s", 32)), write("short", "CANARY-short")
	client := write("client", "CANARY-client")
	const good = `"name":"notes","url":"https://notes.example.com/mcp","tools":["search"],"issuer":"https://login.example.com","client_id":"scrim"`
	list := func(servers ...string) string { return `{"servers":[{` + strings.Join(servers, "},{") + `}]}` }
	for name, content := range map[string]string{
		"plain":       list(good),
		"with secret": list(good + `,"client_secret_file":"` + client + `"`),
		"no sign-in":  list(`"name":"n","url":"https://n.example.com/mcp","tools":["a"],"auth":"none"`),
		"discovery":   list(strings.Replace(good, `["search"]`, `[],"discover_tools":true`, 1)),
		"both":        list(good + `,"discover_tools":true`),
		"loopback":    list(strings.Replace(good, "https://notes.example.com", "http://127.0.0.1:9000", 1)),
	} {
		if _, err := Load(write("list", content), secret); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	replace := func(old, with string) string { return list(strings.Replace(good, old, with, 1)) }
	for name, content := range map[string]string{
		"empty":                 "",
		"no servers":            `{"servers":[]}`,
		"text after":            list(good) + "x",
		"unknown field":         list(good + `,"scopes":["all"]`),
		"twice":                 list(good, good),
		"bad name":              replace(`"notes"`, `"Notes/.."`),
		"plain http":            replace("https://notes", "http://notes"),
		"issuer over http":      replace("https://login", "http://login"),
		"user in url":           replace("https://notes", "https://u:p@notes"),
		"query":                 replace("/mcp", "/mcp?x=1"),
		"fragment":              replace("/mcp", "/mcp#x"),
		"relative":              replace("https://notes.example.com/mcp", "/mcp"),
		"no tools":              replace(`["search"]`, `[]`),
		"same tool twice":       replace(`["search"]`, `["a","a"]`),
		"no client":             replace(`"client_id":"scrim"`, `"client_id":""`),
		"no issuer":             replace(`"https://login.example.com"`, `""`),
		"other auth":            list(good + `,"auth":"oauth"`),
		"none with a client":    list(good + `,"auth":"none"`),
		"secret file missing":   list(good + `,"client_secret_file":"/does/not/exist"`),
		"secret file oversized": list(good + `,"client_secret_file":"` + write("big", strings.Repeat("CANARY", 1<<18)) + `"`),
	} {
		_, err := Load(write("list", content), secret)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s: %v shows a secret", name, err)
		}
	}
	numbered := func(n int, format string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = strings.ReplaceAll(format, "#", strconv.Itoa(i))
		}
		return out
	}
	many := func(servers, tools int) string {
		list := `"tools":[` + strings.Join(numbered(tools, `"t#"`), ",") + `]`
		return `{"servers":[` + strings.Join(numbered(servers, `{"name":"s#","url":"https://notes.example.com/mcp","auth":"none",`+list+`}`), ",") + `]}`
	}
	if _, err := Load(write("list", many(maxServers, maxTools)), secret); err != nil {
		t.Errorf("as many as there may be: %v", err)
	}
	for what, content := range map[string]string{"servers": many(maxServers+1, 1), "tools": many(1, maxTools+1)} {
		if _, err := Load(write("list", content), secret); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("one %s too many: %v", what, err)
		}
	}
	ok := write("list", list(good))
	for name, files := range map[string][2]string{
		"no secret": {ok, ""}, "no list": {"", secret}, "short secret": {ok, short}, "missing secret": {ok, dir + "/none"},
	} {
		if _, err := Load(files[0], files[1]); err == nil || strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
