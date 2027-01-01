package server

import (
	"net/http"

	"github.com/jedwards1230/scrim/internal/apiclient"
)

// handleConnectedServers exposes the caller's enabled connector catalog to a
// device or agent authenticated by the hub gate. It never contacts a server.
func (s *Server) handleConnectedServers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.tools == nil {
		http.NotFound(w, r)
		return
	}
	servers, err := s.tools.ConnectedServers(claimsFrom(r.Context()).Subject)
	if err != nil {
		writeToolError(w, err)
		return
	}
	out := apiclient.ConnectedServersResponse{Servers: make([]apiclient.ConnectedServer, 0, len(servers))}
	for _, srv := range servers {
		names := srv.Tools
		if names == nil {
			names = []string{}
		}
		out.Servers = append(out.Servers, apiclient.ConnectedServer{
			Name: srv.Name, URL: srv.URL, Transport: srv.Transport, Auth: srv.Auth, Issuer: srv.Issuer, Tools: names,
		})
	}
	writeJSON(w, http.StatusOK, out)
}
