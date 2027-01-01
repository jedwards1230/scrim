// Package toolconn connects people to remote MCP servers that a hub's operator
// listed, each person with a login of their own at that server.
//
// A login is a grant: what the server's authorization server issued for one
// person, in one browser session, for one listed server. It is kept on disk only
// encrypted, under a key made from two halves that are never in the same place:
// a secret the operator gives the hub, and a random value that exists only in a
// cookie of that browser (seal.go). So neither the disk, nor the hub's secret,
// nor both together open one.
//
// Everything that uses or changes a grant goes through a Manager. The package
// logs nothing itself: what went wrong is reported as an error whose text is
// fixed in this package (Fault), never text from a server.
package toolconn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	maxConfigBytes = 1 << 20
	maxServers     = 50
	maxTools       = 200
	// minSecretBytes is what the hub's half of the key must be at least, so that
	// it can't be guessed from a disk and a cookie.
	minSecretBytes = 32
	// authNone marks a server that needs no sign-in.
	authNone = "none"
)

// Server is one remote MCP server the operator listed.
type Server struct {
	// Name is what people, routes and logs call it.
	Name string `json:"name"`
	// URL is its MCP endpoint, over streamable HTTP. A login is only ever sent
	// to exactly this address.
	URL string `json:"url"`
	// Tools is the operator's allowlist of tools that only read, and that
	// therefore run without a confirmation.
	Tools []string `json:"tools,omitempty"`
	// DiscoverTools also permits any other tool that the person has discovered
	// and enabled. Each call to one of those needs a separate confirmation.
	DiscoverTools bool `json:"discover_tools,omitempty"`
	// Personal selects the restricted public network transport. It cannot be set
	// through the operator configuration.
	Personal bool `json:"-"`
	// Auth is "none" for a server with no sign-in. Otherwise the client below is
	// registered at Issuer, the one authorization server its logins may come from.
	Auth             string `json:"auth,omitempty"`
	Issuer           string `json:"issuer,omitempty"`
	ClientID         string `json:"client_id,omitempty"`
	ClientSecretFile string `json:"client_secret_file,omitempty"`

	clientSecret string
	origin       string
	issuerOrigin string
	epoch        string // a new identity each time a personal connector is added
}

// SignIn reports whether a person needs a login of their own to use s.
func (s *Server) SignIn() bool { return s.Auth != authNone }

// confirms reports whether each call to a tool needs the person's confirmation:
// any tool but the ones the operator listed.
func (s *Server) confirms(tool string) bool {
	return s.DiscoverTools && !slices.Contains(s.Tools, tool)
}

// Host is the host s runs on, for people to recognize it by.
func (s *Server) Host() string {
	u, err := url.Parse(s.URL)
	if err != nil {
		return ""
	}
	return u.Host
}

// Config is what the operator set up.
type Config struct {
	Servers              []Server
	AllowPersonalServers bool
	// Secret is the hub's half of the key every grant is encrypted under.
	Secret []byte `json:"-"`
}

// Summary is a line for the hub's startup output.
func (c *Config) Summary() string {
	if len(c.Servers) == 0 && c.AllowPersonalServers {
		return "Tool connections: accounts can add their own servers."
	}
	names := make([]string, len(c.Servers))
	for i := range c.Servers {
		names[i] = c.Servers[i].Name
	}
	return "Tool connections: people can connect their own login to " + strings.Join(names, ", ") + "."
}

// Load reads the server list and the hub's secret. An error names what to fix
// and never a value from either file, except a server's name.
func Load(serversFile, secretFile string) (*Config, error) {
	if serversFile == "" {
		return nil, errors.New("the tool secret is set, but there is no list of tool servers")
	}
	if secretFile == "" {
		return nil, errors.New("a list of tool servers needs a tool secret file too")
	}
	secret, err := readSecret(secretFile)
	if err != nil {
		return nil, fmt.Errorf("tool secret file: %w", err)
	}
	if len(secret) < minSecretBytes {
		return nil, fmt.Errorf("the tool secret must be at least %d characters", minSecretBytes)
	}
	cfg, err := readServers(serversFile)
	if err != nil {
		return nil, fmt.Errorf("tool servers file: %w", err)
	}
	cfg.Secret = []byte(secret)
	return cfg, nil
}

func readServers(path string) (*Config, error) {
	data, err := readBounded(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		Servers              []Server `json:"servers"`
		AllowPersonalServers bool     `json:"allow_personal_servers,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("not a valid server list: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("not a valid server list: there is text after it")
	}
	if len(file.Servers) == 0 && !file.AllowPersonalServers || len(file.Servers) > maxServers {
		return nil, fmt.Errorf("list between 1 and %d servers, or allow personal servers", maxServers)
	}
	seen := map[string]bool{}
	for i := range file.Servers {
		s := &file.Servers[i]
		if !serverName.MatchString(s.Name) {
			return nil, fmt.Errorf("server %d: a name is 1 to 40 lowercase letters, digits and hyphens", i+1)
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("server %q is listed twice", s.Name)
		}
		seen[s.Name] = true
		if err := s.complete(); err != nil {
			return nil, fmt.Errorf("server %q: %w", s.Name, err)
		}
	}
	return &Config{Servers: file.Servers, AllowPersonalServers: file.AllowPersonalServers}, nil
}

var serverName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// complete checks s and fills in what is derived from it.
func (s *Server) complete() error {
	u, err := endpoint(s.URL)
	if err != nil {
		return fmt.Errorf("url: %w", err)
	}
	s.origin = originOf(u)
	if len(s.Tools) > maxTools || len(s.Tools) == 0 && !s.DiscoverTools {
		return fmt.Errorf("list between 1 and %d tools, or use discover_tools", maxTools)
	}
	tools := map[string]bool{}
	for _, t := range s.Tools {
		if t == "" || tools[t] {
			return errors.New("a tool's name is empty or listed twice")
		}
		tools[t] = true
	}
	switch s.Auth {
	case authNone:
		if s.Issuer != "" || s.ClientID != "" || s.ClientSecretFile != "" {
			return errors.New(`auth "none" takes no issuer, client_id or client_secret_file`)
		}
		return nil
	case "":
	default:
		return errors.New(`auth can only be "none", or left out`)
	}
	if s.ClientID == "" && !s.Personal {
		return errors.New("client_id is required: register scrim at the server's authorization server")
	}
	// Client credentials belong to the authorization server that issued them. If
	// the MCP server alone said where they go, whoever controls it could have them
	// sent to itself.
	issuer, err := endpoint(s.Issuer)
	if err != nil {
		return fmt.Errorf("issuer: %w", err)
	}
	s.issuerOrigin = originOf(issuer)
	if s.ClientSecretFile != "" {
		if s.clientSecret, err = readSecret(s.ClientSecretFile); err != nil {
			return fmt.Errorf("client_secret_file: %w", err)
		}
	}
	return nil
}

// endpoint parses an address the hub may send a credential to: HTTPS, or plain
// HTTP to this machine itself.
func endpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Host == "" || u.Hostname() == "":
		return nil, errors.New("an absolute address is required")
	case u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, errors.New("it must have no user, query or fragment")
	case u.String() != raw:
		return nil, errors.New("write it in its plain form")
	case u.Scheme == "https", u.Scheme == "http" && isLoopback(u.Hostname()):
		return u, nil
	default:
		return nil, errors.New("it must use https")
	}
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// originOf is u's scheme, host and port, in one spelling.
func originOf(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the operator names this file
	if err != nil {
		return nil, errors.New("it can't be read")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, errors.New("it can't be read")
	}
	if len(data) > maxConfigBytes {
		return nil, errors.New("it is too large")
	}
	return data, nil
}

func readSecret(path string) (string, error) {
	data, err := readBounded(path)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", errors.New("it is empty")
	}
	return secret, nil
}
