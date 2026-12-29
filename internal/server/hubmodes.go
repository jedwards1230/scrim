package server

import (
	"fmt"
	"strings"
)

// HubMode names the trust model a hub runs under. A hub runs in exactly one
// of two modes, and every rule that differs between them keys off this one
// value (Server.HubMode) rather than re-deriving it from the OIDC config:
//
//   - HubModeOpen: no accounts. Browser reads are gated by the CIDR allowlist
//     plus the optional read token. With no sign-in, the admin push token
//     is the root write credential: any device token on an Open hub was
//     minted with it (POST /api/tokens, for a named owner).
//   - HubModeAccounts: people sign in through OIDC, every canvas has an
//     owning person, and writes come from that person's device tokens and
//     browser session as well as the admin push token.
//
// Not to be confused with "hub mode" in the sense of NewHub versus New: the
// local daemon is not a hub at all and has no HubMode (Server.HubMode returns
// the empty value).
type HubMode string

const (
	// HubModeOpen is a hub with no accounts (no OIDC configured).
	HubModeOpen HubMode = "open"
	// HubModeAccounts is a hub with OIDC sign-in and per-person ownership.
	HubModeAccounts HubMode = "accounts"
)

// ParseHubMode parses an operator-supplied mode (the --mode flag or
// SCRIM_HUB_MODE), case-insensitively. An empty value is valid and means "not
// set": the mode is then derived from the rest of the config (see
// HubOptions.HubMode).
func ParseHubMode(s string) (HubMode, error) {
	switch m := HubMode(strings.ToLower(strings.TrimSpace(s))); m {
	case "", HubModeOpen, HubModeAccounts:
		return m, nil
	default:
		return "", fmt.Errorf("unknown hub mode %q: want %q or %q", s, HubModeOpen, HubModeAccounts)
	}
}

// HubMode resolves the mode these options describe. The mode follows from the
// config: OIDC configured means Accounts, otherwise Open. An explicit Mode is
// an assertion about that config, not a switch, so it can pin a deployment
// to the mode it expects; one that contradicts the config is an error and
// NewHub refuses to start. This is what stops a dropped issuer setting from
// silently turning an Accounts hub into an Open one.
func (o HubOptions) HubMode() (HubMode, error) {
	derived := HubModeOpen
	if o.OIDC != nil {
		derived = HubModeAccounts
	}
	explicit, err := ParseHubMode(string(o.Mode))
	if err != nil {
		return "", err
	}
	if explicit == "" || explicit == derived {
		return derived, nil
	}
	switch explicit {
	case HubModeOpen:
		return "", fmt.Errorf("hub mode %q contradicts the OIDC configuration: an Open hub has no accounts, so unset the OIDC issuer or use mode %q", HubModeOpen, HubModeAccounts)
	default:
		return "", fmt.Errorf("hub mode %q requires OIDC: set the OIDC issuer (--oidc-issuer), or use mode %q", HubModeAccounts, HubModeOpen)
	}
}

// Summary is a one-line, plain-language description of what the mode gates
// and which credentials exist in it, for the hub's startup output.
func (m HubMode) Summary() string {
	switch m {
	case HubModeOpen:
		return "Open mode: no accounts. Browser reads are gated by the CIDR allowlist (plus the read token, if set); writes take the admin push token, or a device token minted with it."
	case HubModeAccounts:
		return "Accounts mode: people sign in through OIDC and own their canvases. Writes take a device token (scrim login) or a browser session; the admin push token is recovery-only -- it reads, fixes, transfers and migrates, and creates no canvas or device."
	default:
		return ""
	}
}

// HubMode reports the mode this server runs in, or the empty HubMode for the
// local daemon, which is not a hub.
func (s *Server) HubMode() HubMode {
	if s.hubCfg == nil {
		return ""
	}
	return s.hubCfg.mode
}
