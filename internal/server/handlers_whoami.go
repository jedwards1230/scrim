package server

import (
	"net/http"
)

// whoamiPath answers "who is this bearer?" (GET) for `scrim whoami` and for
// `scrim login --token-stdin`, which checks a pasted token before storing it.
const whoamiPath = "/api/whoami"

// deviceLogoutPath is where a device revokes ITSELF (POST), for `scrim
// logout`. It takes no id: the only device it can name is the one presenting
// the token, so a device can never revoke another this way.
const deviceLogoutPath = "/api/logout"

// whoamiAccount is the person a device belongs to.
type whoamiAccount struct {
	Email   string `json:"email"`
	Subject string `json:"subject,omitempty"`
}

// whoamiResponse describes the bearer making the request. Kind is "device"
// (with Account and Device) or "admin" (the hub's admin push token, which is
// no person's and no device).
type whoamiResponse struct {
	Kind    string         `json:"kind"`
	HubMode HubMode        `json:"hub_mode"`
	Account *whoamiAccount `json:"account,omitempty"`
	Device  *tokenResponse `json:"device,omitempty"`
}

// isBearerSelfPath reports whether r is one of the two routes that describe or
// revoke the presenting bearer itself. The gate serves them on the bearer
// plane only, on Open and Accounts hubs alike (see withHubGate).
func isBearerSelfPath(r *http.Request) bool {
	return (r.Method == http.MethodGet && r.URL.Path == whoamiPath) ||
		(r.Method == http.MethodPost && r.URL.Path == deviceLogoutPath)
}

// handleWhoami serves GET /api/whoami (hub only). The gate admits only a
// device bearer or the bare admin push token here.
func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if d := deviceFrom(r.Context()); d != nil {
		meta := s.toTokenResponse(*d)
		// The account the device acts as (#208), when it acts as one.
		subject := claimsFrom(r.Context()).Account
		if subject == "" {
			subject = d.OwnerSubject
		}
		writeJSON(w, http.StatusOK, whoamiResponse{
			Kind:    "device",
			HubMode: s.HubMode(),
			Account: &whoamiAccount{Email: d.OwnerEmail, Subject: subject},
			Device:  &meta,
		})
		return
	}
	if claimsFrom(r.Context()).Admin {
		writeJSON(w, http.StatusOK, whoamiResponse{Kind: "admin", HubMode: s.HubMode()})
		return
	}
	writeJSONError(w, http.StatusUnauthorized, "whoami needs a device token")
}

// handleDeviceLogout serves POST /api/logout (hub only): the presenting device
// revokes itself. Revocation takes effect at once, so the token that made this
// call authenticates nothing afterwards.
func (s *Server) handleDeviceLogout(w http.ResponseWriter, r *http.Request) {
	d := deviceFrom(r.Context())
	if d == nil {
		if claimsFrom(r.Context()).Admin {
			writeJSONError(w, http.StatusBadRequest, "the admin push token is not a device; there is nothing to log out")
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "logout needs a device token")
		return
	}
	ok, err := s.devices.Revoke(d.ID, d.OwnerEmail)
	if err != nil {
		writeDeviceStoreError(w, s.devices, "revoking device failed")
		return
	}
	if !ok {
		writeJSONError(w, http.StatusNotFound, "device not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
