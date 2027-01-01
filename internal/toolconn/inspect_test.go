package toolconn

import (
	"errors"
	"net/http"
	"testing"
)

func TestInspect(t *testing.T) {
	type site struct {
		status      int
		contentType string
		issuers     []string // nil: it publishes no resource metadata
		issuer      map[string]any
		metadata    int // the status of the resource metadata, if not as above
		issuerDown  int // and of the issuer's
	}
	with := func(field string, value any) map[string]any {
		doc := personalIssuerDocument()
		doc[field] = value
		return doc
	}
	named := []string{personalTestIssuer}
	signIn := Inspection{Auth: "oauth", Issuer: personalTestIssuer}
	byHand := signIn
	byHand.NeedsClientID = true
	weak := signIn
	weak.Problem = "its issuer does not support PKCE with S256"
	for name, tc := range map[string]struct {
		site  site
		want  Inspection
		fault string
	}{
		"OAuth":                      {site: site{status: 401, issuers: named, issuer: personalIssuerDocument()}, want: signIn},
		"OAuth behind a login page":  {site: site{status: 401, contentType: "text/html", issuers: named, issuer: personalIssuerDocument()}, want: signIn},
		"OAuth without a challenge":  {site: site{status: 400, issuers: named, issuer: personalIssuerDocument()}, want: signIn},
		"no client registration":     {site: site{status: 401, issuers: named, issuer: with("registration_endpoint", "")}, want: byHand},
		"registration elsewhere":     {site: site{status: 401, issuers: named, issuer: with("registration_endpoint", "https://other.example.com/register")}, want: byHand},
		"the second issuer will do":  {site: site{status: 401, issuers: []string{"https://weak.example.com", personalTestIssuer}, issuer: personalIssuerDocument()}, want: signIn},
		"the first isn't public":     {site: site{status: 401, issuers: []string{"http://localhost/login", personalTestIssuer}, issuer: personalIssuerDocument()}, want: signIn},
		"one lacks, one is down":     {site: site{status: 401, issuers: []string{"https://weak.example.com", "https://down.example.com"}}, fault: "it could not be reached or did not answer as expected"},
		"too many issuers":           {site: site{status: 401, issuers: []string{"https://a.example.com", "https://b.example.com", "https://c.example.com", "https://d.example.com", "https://e.example.com"}}, fault: "it names too many issuers to try them all"},
		"an issuer's limit":          {site: site{status: 401, issuers: named, issuerDown: 429}, fault: "its issuer publishes no metadata"},
		"metadata is down":           {site: site{status: 400, metadata: 503}, fault: "it does not describe its sign-in in a way the hub can use"},
		"metadata has a limit":       {site: site{status: 400, metadata: 429}, fault: "it does not describe its sign-in in a way the hub can use"},
		"no sign-in":                 {site: site{status: 200}, want: Inspection{Auth: "none"}},
		"no sign-in, needs a start":  {site: site{status: 400}, want: Inspection{Auth: "none"}},
		"undescribed sign-in":        {site: site{status: 401}, fault: "it does not describe its sign-in for this address"},
		"no issuer":                  {site: site{status: 401, issuers: []string{}}, fault: "it does not say where to sign in"},
		"an issuer that can't do it": {site: site{status: 401, issuers: named, issuer: with("code_challenge_methods_supported", []string{"plain"})}, want: weak},
		"an issuer that is down":     {site: site{status: 401, issuers: []string{"https://down.example.com"}}, fault: "it could not be reached or did not answer as expected"},
		"a web page":                 {site: site{status: 200, contentType: "text/html; charset=utf-8"}, fault: "there is no MCP server at this address"},
		"nothing":                    {site: site{status: 404}, fault: "there is no MCP server at this address"},
		"an outage with a page":      {site: site{status: 503, contentType: "text/html"}, fault: "it turned the hub's request away"},
		"an outage":                  {site: site{status: 503}, fault: "it turned the hub's request away"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, alice := oneSite(t)
			h.cfg.AllowPersonalServers = true
			h.start()
			before := h.disk()
			h.m.personalTransport = personalTestHTTP(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Error("the hub sent a login")
				}
				if r.URL.Host == "down.example.com" {
					return nil, errors.New("connection refused")
				}
				if r.URL.Host == "weak.example.com" {
					return personalResponse(t, http.StatusOK, map[string]any{"issuer": "https://weak.example.com",
						"authorization_endpoint": "https://weak.example.com/a", "token_endpoint": "https://weak.example.com/t"}), nil
				}
				switch r.URL.Path {
				case "/mcp":
					resp := personalResponse(t, tc.site.status, nil)
					if tc.site.contentType != "" {
						resp.Header.Set("Content-Type", tc.site.contentType)
					}
					return resp, nil
				case "/.well-known/oauth-protected-resource/mcp":
					if tc.site.metadata != 0 {
						return personalResponse(t, tc.site.metadata, nil), nil
					}
					if tc.site.issuers == nil {
						break
					}
					return personalResponse(t, http.StatusOK, map[string]any{"resource": personalTestResource, "authorization_servers": tc.site.issuers}), nil
				case personalIssuerPath:
					if tc.site.issuerDown != 0 {
						return personalResponse(t, tc.site.issuerDown, nil), nil
					}
					return personalResponse(t, http.StatusOK, tc.site.issuer), nil
				case "/register":
					t.Error("looking registered a client")
				}
				return personalResponse(t, http.StatusNotFound, nil), nil
			})
			got, err := h.m.Inspect(t.Context(), alice, personalTestResource)
			if tc.fault != "" {
				wantFault(t, err, tc.fault)
			} else if err != nil || got != tc.want {
				t.Errorf("found %+v, %v; want %+v", got, err, tc.want)
			}
			if len(h.m.Available(alice.Subject)) != 1 || h.disk() != before || len(h.m.ops) != 0 {
				t.Error("looking left something behind")
			}
			if len(h.reports) != 0 {
				t.Errorf("a person's address reached the log: %v", h.reports)
			}
		})
	}
}

func TestInspectIsRefused(t *testing.T) {
	h, _, alice := oneSite(t)
	asked := 0
	look := func(c Caller, address string) error {
		h.m.personalTransport = personalTestHTTP(func(*http.Request) (*http.Response, error) {
			asked++
			return personalResponse(t, http.StatusOK, nil), nil
		})
		_, err := h.m.Inspect(t.Context(), c, address)
		return err
	}
	wantErr(t, look(alice, personalTestResource), ErrNoAccess) // not on this hub
	h.cfg.AllowPersonalServers = true
	h.start()
	for _, address := range []string{
		"", "mcp.example.com/mcp", "http://mcp.example.com/mcp", "https://127.0.0.1/mcp", "https://10.0.0.1/mcp", "https://[::1]/mcp",
		"https://localhost/mcp", "https://printer/mcp", "https://mcp.example.com:8443/mcp", "https://me:secret@mcp.example.com/mcp",
		"https://mcp.example.com/mcp?key=secret",
	} {
		if wantErr(t, look(alice, address), ErrInvalid); asked != 0 {
			t.Fatalf("the hub contacted %q", address)
		}
	}
	stale := alice
	stale.SettingsToken = "stale"
	wantErr(t, look(stale, personalTestResource), ErrSettingsChanged)
	h.signOut(alice.Session)
	wantErr(t, look(alice, personalTestResource), ErrEnded)
	if asked != 0 {
		t.Error("the hub contacted a server for somebody it refused")
	}
}

func TestInspectSharesTheLimitOfChecks(t *testing.T) {
	h, _, alice := oneSite(t)
	h.cfg.AllowPersonalServers = true
	h.start()
	inside, release := make(chan struct{}), make(chan struct{})
	h.m.personalTransport = personalTestHTTP(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/mcp" {
			return personalResponse(t, http.StatusNotFound, nil), nil
		}
		inside <- struct{}{}
		<-release
		return personalResponse(t, http.StatusOK, nil), nil
	})
	done := make(chan error)
	for range maxAccountChecks {
		go func() {
			_, err := h.m.Inspect(t.Context(), alice, personalTestResource)
			done <- err
		}()
		<-inside
	}
	_, err := h.m.Inspect(t.Context(), alice, personalTestResource)
	wantErr(t, err, ErrBusy)
	close(release)
	for range maxAccountChecks {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}
