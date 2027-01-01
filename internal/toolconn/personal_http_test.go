package toolconn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"
)

func TestPersonalURLRequiresPublicHTTPS(t *testing.T) {
	for _, raw := range []string{
		"https://mcp.example.com/mcp", "https://mcp.example.com:443/mcp",
		"https://8.8.4.4/mcp", "https://[2606:4700::1111]:443/mcp",
	} {
		u, err := url.Parse(raw)
		if err != nil || checkPersonalURL(u) != nil {
			t.Errorf("rejected valid URL %q", raw)
		}
	}
	for _, raw := range []string{
		"http://mcp.example.com/mcp", "https://mcp.example.com:444/mcp", "https://mcp.example.com:/mcp",
		"https://mcp.example.com./mcp", "https://user@mcp.example.com/mcp", "https://mcp.example.com/mcp#fragment",
		"https://localhost/mcp", "https://server.local/mcp", "https://metadata.google.internal/mcp",
		"https://0x7f.1/mcp", "https://127.000.000.001/mcp", "https://127.0.0.1/mcp", "https://[::1]/mcp",
		"https://169.254.169.254/mcp", "https://100.64.0.5/mcp", "https://10.1.0.4/mcp",
		"https://0.1.2.3/mcp", "https://240.0.0.1/mcp", "https://198.18.0.1/mcp", "https://192.0.2.1/mcp",
		"https://[::ffff:8.8.8.8]/mcp", "https://[::ffff:127.0.0.1]/mcp", "https://[64:ff9b::7f00:1]/mcp",
		"https://[64:ff9b:1::10]/mcp", "https://[2002:a9fe:a9fe::]/mcp", "https://[2001:0::dead]/mcp",
		"https://[fd00::1]/mcp", "https://[fec0::1]/mcp", "https://[fe80::1%25zone]/mcp", "https://[2001:db8::1]/mcp",
	} {
		u, err := url.Parse(raw)
		if err == nil && checkPersonalURL(u) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestPersonalDialRechecksAllAnswersBeforeConnecting(t *testing.T) {
	for _, blocked := range []string{"127.0.0.1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "fd00::1", "2002:7f00:1::"} {
		t.Run(blocked, func(t *testing.T) {
			lookups, dials := 0, 0
			d := publicDialer{
				lookup: func(_ context.Context, network, host string) ([]netip.Addr, error) {
					if network != "ip" || host != "mcp.example.com." {
						t.Fatalf("lookup %q %q, want an absolute lookup of all addresses", network, host)
					}
					lookups++
					ips := []netip.Addr{netip.MustParseAddr("::ffff:8.8.8.8")}
					if lookups > 1 {
						ips = append(ips, netip.MustParseAddr(blocked))
					}
					return ips, nil
				},
				dial: func(_ context.Context, network, address string) (net.Conn, error) {
					dials++
					if network != "tcp" || address != "8.8.8.8:443" {
						t.Fatalf("dial %q %q, want a public literal", network, address)
					}
					client, peer := net.Pipe()
					_ = peer.Close()
					return client, nil
				},
			}
			conn, err := d.dialContext(t.Context(), "tcp", "mcp.example.com:443")
			if err != nil {
				t.Fatalf("first dial: %v", err)
			}
			_ = conn.Close()
			if conn, err := d.dialContext(t.Context(), "tcp", "mcp.example.com:443"); !errors.Is(err, errPublicEndpoint) {
				if conn != nil {
					_ = conn.Close()
				}
				t.Errorf("second dial = %v, want refusal", err)
			}
			if lookups != 2 || dials != 1 {
				t.Errorf("lookups = %d, dials = %d, want 2 and 1", lookups, dials)
			}
		})
	}
}

func TestPersonalDialLeavesTimeForValidatedFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	budget, _ := ctx.Deadline()
	d := publicDialer{
		lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("2606:4700::1111"), netip.MustParseAddr("8.8.8.8")}, nil
		},
		dial: func(attempt context.Context, _, address string) (net.Conn, error) {
			deadline, _ := attempt.Deadline()
			switch address {
			case "[2606:4700::1111]:443":
				if !deadline.Before(budget) {
					t.Error("the first address consumed the whole dial budget")
				}
				return nil, context.DeadlineExceeded
			case "8.8.8.8:443":
				if !deadline.Equal(budget) || attempt.Err() != nil {
					t.Fatal("the final validated address did not get the time left")
				}
				client, peer := net.Pipe()
				_ = peer.Close()
				return client, nil
			default:
				t.Fatalf("dialed unvalidated address %q", address)
				return nil, errPublicEndpoint
			}
		},
	}
	conn, err := d.dialContext(ctx, "tcp", "mcp.example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func TestPersonalHTTPSAuthenticatesOriginalHostAfterDialingLiteral(t *testing.T) {
	const host = "mcp.example.com"
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host || r.TLS.ServerName != host {
			t.Errorf("HTTP host = %q, TLS host = %q, want %q", r.Host, r.TLS.ServerName, host)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer site.Close()
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	p := newPersonalTransport().(personalHTTP)
	roots := x509.NewCertPool()
	roots.AddCert(site.Certificate())
	p.transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	p.transport.DialContext = (publicDialer{
		lookup: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("2606:4700::1111")}, nil
		},
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "[2606:4700::1111]:443" {
				t.Errorf("dial got %q, want the validated literal", address)
				return nil, errPublicEndpoint
			}
			return (&net.Dialer{}).DialContext(ctx, network, site.Listener.Addr().String())
		},
	}).dialContext
	client := &http.Client{Transport: p}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
}
