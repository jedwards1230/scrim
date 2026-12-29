// Command fakeidp runs oidctest's fake OpenID Connect provider as a standalone
// process, for scripts/e2e.sh: an OIDC hub refuses to start without a live
// issuer, and the e2e suite drives the real binary rather than Go tests.
//
// It signs every authorization request in as one person without asking, so it is
// a test fixture and nothing else. It is never part of a release build.
//
// With --tools it also runs a remote MCP server that has its own login system,
// for the tool connections tests, and an address that takes a JSON body to change
// who signs in next, at both, and whether that server is there at all.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jedwards1230/scrim/internal/oidc/oidctest"
	"github.com/jedwards1230/scrim/internal/toolconn/toolconntest"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address")
	subject := flag.String("subject", "user-abc", "the sub claim every issued ID token carries")
	email := flag.String("email", "user@example.com", "the email claim every issued ID token carries")
	emailVerified := flag.Bool("email-verified", false, "issue email_verified=true, so a sign-in binds the address to the account")
	tools := flag.String("tools", "", "also run an MCP server with these read-only tools, comma-separated, and print \"tools <url> <issuer> <control url>\"")
	flag.Parse()

	idp, err := oidctest.Start(*addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakeidp:", err)
		os.Exit(1)
	}
	idp.Subject, idp.Email = *subject, *email
	if *emailVerified {
		idp.EmailVerified = true
	}
	fmt.Println(idp.Issuer())
	if *tools != "" {
		site := toolconntest.Start(strings.Split(*tools, ",")...)
		defer site.Close()
		site.Set(func(k *toolconntest.Knobs) { k.Person = *subject })
		control := httptest.NewServer(controls(idp, site))
		defer control.Close()
		fmt.Println("tools", site.URL(), site.Issuer(), control.URL)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	idp.Close()
}

// controls changes the next sign-in and the tool server between two steps of a
// test. Nothing signs in while it does.
func controls(idp *oidctest.IdP, site *toolconntest.Site) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var to struct {
			Subject, Email, Name string
			Down                 bool
		}
		if err := json.NewDecoder(r.Body).Decode(&to); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		idp.Subject, idp.Email, idp.Name = to.Subject, to.Email, to.Name
		site.Set(func(k *toolconntest.Knobs) {
			k.Person = to.Subject
			k.Serve = nil
			if to.Down {
				k.Serve = func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }
			}
		})
	}
}
