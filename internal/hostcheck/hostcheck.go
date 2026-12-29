// Package hostcheck decides whether a request without credentials was made to
// this server by a name that is its own. A web page can point its own domain at
// a private address (DNS rebinding) and then read the server's answers as same
// origin; the browser still sends the page's domain as Host, so a server that
// authenticates nobody has to look at it.
package hostcheck

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
)

// MDNSHost is the name the local daemon advertises on the network.
const MDNSHost = "scrim.local"

// Hosts is the set of names a server answers to, besides IP addresses and
// localhost, which no other site can hold.
type Hosts map[string]bool

// New returns the machine's own hostname, MDNSHost and extra.
func New(extra []string) Hosts {
	h := Hosts{MDNSHost: true}
	if name, err := os.Hostname(); err == nil {
		if name = clean(name); name != "" {
			h[name] = true
			short, _, _ := strings.Cut(name, ".")
			h[short] = true
			h[short+".local"] = true
		}
	}
	for _, name := range extra {
		if name = clean(name); name != "" {
			h[name] = true
		}
	}
	return h
}

func clean(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

// Allows reports whether hostport, a request's Host header, names this server.
func (h Hosts) Allows(hostport string) bool {
	name := hostport
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		name = host
	} else {
		name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	}
	name = clean(name)
	if _, err := netip.ParseAddr(name); err == nil {
		return true
	}
	return name == "localhost" || h[name]
}

// Refused is the answer to a request whose Host is not allowed. The name is not
// repeated, and flag tells the operator how to add it.
func Refused(w http.ResponseWriter, flag string) {
	http.Error(w, "forbidden: this server does not answer to that hostname; use its IP address, or start it with "+flag+" NAME", http.StatusForbidden)
}
