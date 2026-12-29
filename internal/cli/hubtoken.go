package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/jedwards1230/scrim/internal/credstore"
)

// credStorePathEnv overrides where the CLI keeps its per-hub logins. Unset,
// the store is credstore.DefaultPath() (under the user config dir). It exists
// for tests and unusual setups; nothing in normal use needs it.
const credStorePathEnv = "SCRIM_CREDENTIALS_FILE" //nolint:gosec // G101: env var name, not a credential

// openCredStore opens the CLI's credential store (see credStorePathEnv).
func openCredStore() (*credstore.Store, error) {
	return credstore.Open(os.Getenv(credStorePathEnv))
}

// tokenSource names where a hub token came from.
type tokenSource string

const (
	sourceFlag  tokenSource = "flag"
	sourceEnv   tokenSource = "env"
	sourceStore tokenSource = "store"
)

// hubToken is a resolved hub credential and where it came from.
type hubToken struct {
	token  string
	source tokenSource
}

// resolveHubToken picks the token a client verb sends to hubURL, in the
// documented precedence: an explicit flag (flagSet, whatever the flag is
// called on that verb), then SCRIM_PUSH_TOKEN (envVal), then the login stored
// for that hub by `scrim login`. Explicit beats ambient beats remembered, so a
// CI job or a Kubernetes Secret that sets the env keeps working exactly as
// before on a machine that also has a login.
//
// When a flag or env token shadows a stored login for the SAME hub it says so
// on stderr: the person may think they are pushing as their logged-in self.
// The store is read for that check too, but a store that cannot be read (a
// loosened file mode, say) only fails the call when the store is the token's
// source; otherwise it is reported and skipped.
//
// A token bound for a plain-http hub on another machine gets a warning.
//
// It returns a zero hubToken with a nil error when nothing resolves; the
// caller decides how to say "log in first".
func resolveHubToken(hubURL, flagVal string, flagSet bool, envVal string, stderr io.Writer) (hubToken, error) {
	tok, err := pickToken(hubURL, flagVal, flagSet, envVal, stderr)
	if err == nil && tok.token != "" && hubBearerInsecure(hubURL) {
		warn(stderr, hubURL+" is plain http to another machine, so the hub login travels unencrypted. Prefer https")
	}
	return tok, err
}

// ambientToken is SCRIM_PUSH_TOKEN for a hub the person named in this command.
// The publish setting is another matter: it was made from a stored login, long
// before, and the variable may be meant for some other hub. It is ignored there,
// which is said if there is one.
func ambientToken(hub string, fromSetting bool, stderr io.Writer) string {
	env := os.Getenv(hubTokenEnv)
	if fromSetting && env != "" {
		outf(stderr, "note: %s is not used for %s, which scrim config set publish chose; the stored login is used instead\n", hubTokenEnv, hub)
		return ""
	}
	return env
}

func pickToken(hubURL, flagVal string, flagSet bool, envVal string, stderr io.Writer) (hubToken, error) {
	var picked hubToken
	switch {
	case flagSet:
		picked = hubToken{token: flagVal, source: sourceFlag}
	case envVal != "":
		picked = hubToken{token: envVal, source: sourceEnv}
	}

	store, err := openCredStore()
	var (
		cred   credstore.Credential
		stored bool
	)
	if err == nil {
		cred, stored, err = store.Get(hubURL)
	}
	if err != nil {
		if picked.source == "" {
			return hubToken{}, err
		}
		warn(stderr, fmt.Sprintf("ignoring the stored login: %v", err))
		return picked, nil
	}

	if picked.source == "" {
		if !stored {
			return hubToken{}, nil
		}
		return hubToken{token: cred.Token, source: sourceStore}, nil
	}
	if stored && cred.Token != picked.token {
		who := cred.Account
		if who == "" {
			who = "your stored login"
		}
		var by string
		if picked.source == sourceFlag {
			by = "the token flag"
		} else {
			by = hubTokenEnv
		}
		warn(stderr, fmt.Sprintf("%s overrides the stored login for %s (%s); unset it to use the login", by, hubURL, who))
	}
	return picked, nil
}
