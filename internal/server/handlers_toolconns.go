package server

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// registerToolConns adds tool connections' routes. The gate has already checked
// that a browser session asks (admitToolConn).
func (s *Server) registerToolConns(mux *http.ServeMux) {
	mux.HandleFunc("GET "+toolConnsPath, s.handleListToolConns)
	mux.HandleFunc("POST "+toolConnsPath+"/{server}/check", s.handleCheckToolConn)
	mux.HandleFunc("DELETE "+toolConnsPath+"/{server}", s.handleDisconnectTool)
	mux.HandleFunc("POST "+toolSignInPrefix+"{server}/connect", s.handleConnectTool)
	mux.HandleFunc("GET "+toolconn.CallbackPath("{server}"), s.handleToolCallback)
}

// toolConnResponse is one listed server and where the caller stands with it.
type toolConnResponse struct {
	Name string `json:"name"`
	Host string `json:"host"`
	// State is one of toolconn's: no_sign_in, connected, disconnected, reconnect.
	State       toolconn.State `json:"state"`
	ConnectedAt time.Time      `json:"connected_at,omitzero"`
}

type toolConnsResponse struct {
	// NeedsSignIn is set when this browser signed in before the hub had tool
	// servers, or lost its key: connecting takes a new sign-in to the hub first.
	NeedsSignIn bool               `json:"needs_sign_in"`
	Servers     []toolConnResponse `json:"servers"`
}

// handleListToolConns serves GET /api/tool-connections. It contacts no server.
func (s *Server) handleListToolConns(w http.ResponseWriter, r *http.Request) {
	caller := s.toolCaller(r)
	statuses, err := s.tools.List(caller)
	if err != nil {
		writeToolError(w, err)
		return
	}
	out := toolConnsResponse{NeedsSignIn: !caller.Key.Valid(), Servers: make([]toolConnResponse, 0, len(statuses))}
	for _, st := range statuses {
		out.Servers = append(out.Servers, toolConnResponse{
			Name: st.Server.Name, Host: st.Server.Host(), State: st.State, ConnectedAt: st.ConnectedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

type toolCheckResponse struct {
	Listed int `json:"listed"`
	Usable int `json:"usable"`
}

// handleCheckToolConn serves POST /api/tool-connections/{server}/check: how many
// of the tools the operator listed the server has and marks as only reading. A
// POST because it makes the hub contact the server.
func (s *Server) handleCheckToolConn(w http.ResponseWriter, r *http.Request) {
	found, err := s.tools.CheckTools(r.Context(), s.toolCaller(r), r.PathValue("server"))
	if err != nil {
		writeToolError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toolCheckResponse{Listed: found.Listed, Usable: len(found.Usable)})
}

// handleDisconnectTool serves DELETE /api/tool-connections/{server}. Not being
// connected is not an error.
func (s *Server) handleDisconnectTool(w http.ResponseWriter, r *http.Request) {
	if err := s.tools.Disconnect(s.toolCaller(r), r.PathValue("server")); err != nil {
		writeToolError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleConnectTool serves POST /tool-connections/{server}/connect: the page's
// form, which sends the browser on to sign in at the server. Like minting a
// device token, script can't start it unseen: it takes a navigation.
func (s *Server) handleConnectTool(w http.ResponseWriter, r *http.Request) {
	if !oidc.IsTopLevelNavigation(r) {
		http.Error(w, "forbidden: connect from the Devices & access page", http.StatusForbidden)
		return
	}
	name := r.PathValue("server")
	// The canvas whose page asked for it, if one did, to come back to.
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	id := r.PostFormValue("canvas")
	if canvas.ValidateID(id) != nil {
		id = ""
	}
	to, err := s.tools.Connect(r.Context(), s.toolCaller(r), name, id)
	if err != nil {
		backToTools(w, r, name, id, err)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// handleToolCallback serves GET /tool-connections/{server}/callback, where the
// server's authorization server sends the browser back to. Its query holds a
// code, so it always answers with a redirect to a page without one.
func (s *Server) handleToolCallback(w http.ResponseWriter, r *http.Request) {
	if !oidc.IsTopLevelNavigation(r) {
		http.Error(w, "forbidden: this address only finishes a sign-in", http.StatusForbidden)
		return
	}
	name := r.PathValue("server")
	id, err := s.tools.Callback(r.Context(), s.toolCaller(r), name, r.URL.Query())
	backToTools(w, r, name, id, err)
}

// backToTools returns the browser to canvas id, or without one to Devices &
// access, with how a sign-in went as one of a few words those pages know.
func backToTools(w http.ResponseWriter, r *http.Request, server, id string, err error) {
	result := "failed"
	switch {
	case err == nil:
		result = "connected"
	case errors.Is(err, toolconn.ErrUnknown):
		http.NotFound(w, r)
		return
	case errors.Is(err, toolconn.ErrDenied):
		result = "denied"
	case errors.Is(err, toolconn.ErrFlow), errors.Is(err, toolconn.ErrEnded):
		result = "expired"
	case errors.Is(err, toolconn.ErrNoKey):
		result = "sign-in"
	}
	q := url.Values{"tool": {server}, "result": {result}}
	to := "/tokens?" + q.Encode() + "#tool-connections"
	if id != "" {
		to = "/c/" + id + "/?" + q.Encode()
	}
	http.Redirect(w, r, to, http.StatusSeeOther) //nolint:gosec // a fixed path on this hub, or one under a validated id
}

// writeToolError answers with one of toolconn's texts, all of which are safe to
// show.
func writeToolError(w http.ResponseWriter, err error) {
	var fault *toolconn.Fault
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, toolconn.ErrUnknown):
		status = http.StatusNotFound
	case errors.Is(err, toolconn.ErrNoKey), errors.Is(err, toolconn.ErrNotConnected),
		errors.Is(err, toolconn.ErrReconnect), errors.Is(err, toolconn.ErrEnded):
		status = http.StatusConflict
	case errors.Is(err, toolconn.ErrBusy):
		status = http.StatusTooManyRequests
	case errors.Is(err, toolconn.ErrStore):
		status = http.StatusServiceUnavailable
	case errors.As(err, &fault), errors.Is(err, toolconn.ErrNoAccess):
		status = http.StatusBadGateway
	default:
		err = errors.New("internal error")
	}
	writeJSONError(w, status, err.Error())
}
