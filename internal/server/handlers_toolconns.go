package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// registerToolConns adds tool connections' routes. The gate has already checked
// that a browser session asks (admitToolConn).
func (s *Server) registerToolConns(mux *http.ServeMux) {
	mux.HandleFunc("GET "+toolConnsPath, s.handleListToolConns)
	mux.HandleFunc("POST "+toolConnsPath, s.handleAddToolServer)
	mux.HandleFunc("POST "+toolConnsPath+"/inspect", s.handleInspectToolServer)
	mux.HandleFunc("DELETE "+toolConnsPath+"/{server}/registry", s.handleRemoveToolServer)
	mux.HandleFunc("POST "+toolConnsPath+"/{server}/restore", s.handleRestoreToolServer)
	mux.HandleFunc("PUT "+toolConnsPath+"/{server}/tools", s.handleSetToolMode)
	mux.HandleFunc("POST "+toolConnsPath+"/{server}/check", s.handleCheckToolConn)
	mux.HandleFunc("DELETE "+toolConnsPath+"/{server}", s.handleDisconnectTool)
	mux.HandleFunc("POST "+toolSignInPrefix+"{server}/connect", s.handleConnectTool)
	mux.HandleFunc("GET "+toolconn.CallbackPath("{server}"), s.handleToolCallback)
}

const toolSettingsHeader = "X-Scrim-Settings"

// toolConnResponse is one listed server and where the caller stands with it.
type toolConnResponse struct {
	Name string `json:"name"`
	Host string `json:"host"`
	URL  string `json:"url"`
	// State is one of toolconn's: no_sign_in, connected, disconnected, reconnect.
	State       toolconn.State           `json:"state"`
	ConnectedAt time.Time                `json:"connected_at,omitzero"`
	Personal    bool                     `json:"personal"`
	Tools       []toolconn.AvailableTool `json:"tools"`
	// Modes are the settings of the two groups of tools.
	Modes         toolconn.Modes `json:"modes"`
	SettingsToken string         `json:"settings_token"`
}

type toolConnsResponse struct {
	// NeedsSignIn is set when this browser signed in before the hub had tool
	// servers, or lost its key: connecting takes a new sign-in to the hub first.
	NeedsSignIn   bool                `json:"needs_sign_in"`
	Servers       []toolConnResponse  `json:"servers"`
	Dismissed     []dismissedToolConn `json:"dismissed"`
	CallbackURI   string              `json:"callback_uri_template"`
	AllowPersonal bool                `json:"allow_personal_servers"`
	SettingsToken string              `json:"settings_token"`
}

type dismissedToolConn struct {
	Name          string `json:"name"`
	SettingsToken string `json:"settings_token"`
}

// handleListToolConns serves GET /api/tool-connections. It contacts no server.
func (s *Server) handleListToolConns(w http.ResponseWriter, r *http.Request) {
	caller := s.toolCaller(r)
	statuses, err := s.tools.List(caller)
	if err != nil {
		writeToolError(w, err)
		return
	}
	dismissed, err := s.tools.DismissedDefaults(caller)
	if err != nil {
		writeToolError(w, err)
		return
	}
	out := toolConnsResponse{
		NeedsSignIn:   !caller.Key.Valid(),
		Servers:       make([]toolConnResponse, 0, len(statuses)),
		Dismissed:     make([]dismissedToolConn, 0, len(dismissed)),
		CallbackURI:   s.tools.CallbackURI("SCRIM-SERVER-NAME"),
		AllowPersonal: s.tools.PersonalServersEnabled(),
		SettingsToken: s.tools.SettingsToken(caller, ""),
	}
	for name, token := range dismissed {
		out.Dismissed = append(out.Dismissed, dismissedToolConn{Name: name, SettingsToken: token})
	}
	slices.SortFunc(out.Dismissed, func(a, b dismissedToolConn) int { return strings.Compare(a.Name, b.Name) })
	for _, st := range statuses {
		out.Servers = append(out.Servers, toolConnResponse{
			Name: st.Server.Name, Host: st.Server.Host(), URL: st.Server.URL, State: st.State, ConnectedAt: st.ConnectedAt,
			Personal: st.Personal, Tools: st.Tools, Modes: st.Modes, SettingsToken: st.SettingsToken,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

type toolCheckResponse struct {
	Listed int                      `json:"listed"`
	Usable int                      `json:"usable"`
	Tools  []toolconn.AvailableTool `json:"tools"`
}

func (s *Server) toolSettingsCaller(w http.ResponseWriter, r *http.Request) (toolconn.Caller, bool) {
	tokens := r.Header.Values(toolSettingsHeader)
	if len(tokens) != 1 || tokens[0] == "" {
		writeJSONError(w, http.StatusBadRequest, "reload Devices & access before changing tool connections")
		return toolconn.Caller{}, false
	}
	caller := s.toolCaller(r)
	caller.SettingsToken = tokens[0]
	return caller, true
}

func (s *Server) handleAddToolServer(w http.ResponseWriter, r *http.Request) {
	if !s.tools.PersonalServersEnabled() {
		writeJSONError(w, http.StatusForbidden, "this hub does not allow personal servers")
		return
	}
	caller, ok := s.toolSettingsCaller(w, r)
	if !ok {
		return
	}
	var spec toolconn.PersonalServer
	if !readToolJSON(w, r, &spec) {
		return
	}
	toolMutation(w, s.tools.AddServer(caller, spec))
}

// handleInspectToolServer finds out how people sign in at an address somebody
// means to add. It uses POST because it makes the hub contact that address.
func (s *Server) handleInspectToolServer(w http.ResponseWriter, r *http.Request) {
	if !s.tools.PersonalServersEnabled() {
		writeJSONError(w, http.StatusForbidden, "this hub does not allow personal servers")
		return
	}
	caller, ok := s.toolSettingsCaller(w, r)
	if !ok {
		return
	}
	var ask struct {
		URL string `json:"url"`
	}
	if !readToolJSON(w, r, &ask) {
		return
	}
	found, err := s.tools.Inspect(r.Context(), caller, ask.URL)
	if err != nil {
		writeToolError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, found)
}

func (s *Server) handleRemoveToolServer(w http.ResponseWriter, r *http.Request) {
	if caller, ok := s.toolSettingsCaller(w, r); ok {
		toolMutation(w, s.tools.RemoveServer(caller, r.PathValue("server")))
	}
}

func (s *Server) handleRestoreToolServer(w http.ResponseWriter, r *http.Request) {
	if caller, ok := s.toolSettingsCaller(w, r); ok {
		toolMutation(w, s.tools.RestoreDefault(caller, r.PathValue("server")))
	}
}

// handleSetToolMode serves PUT /api/tool-connections/{server}/tools: what
// happens when a page uses one tool, or a group of them.
func (s *Server) handleSetToolMode(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.toolSettingsCaller(w, r)
	if !ok {
		return
	}
	var change struct {
		Tool  string `json:"tool"`
		Group string `json:"group"`
		// Mode is "" to have a tool follow its group again.
		Mode *toolconn.Mode `json:"mode"`
	}
	if !readToolJSON(w, r, &change) {
		return
	}
	server, err := r.PathValue("server"), toolconn.ErrInvalid
	switch {
	case change.Mode == nil || (change.Tool == "") == (change.Group == ""):
	case change.Tool != "":
		err = s.tools.SetToolMode(caller, server, change.Tool, *change.Mode)
	case change.Group == "read" || change.Group == "write":
		err = s.tools.SetGroupMode(caller, server, change.Group == "read", *change.Mode)
	}
	toolMutation(w, err)
}

func readToolJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		writeToolError(w, toolconn.ErrInvalid)
		return false
	}
	return true
}

func toolMutation(w http.ResponseWriter, err error) {
	if err != nil {
		writeToolError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleCheckToolConn refreshes the browser's catalog. It uses POST because
// it makes the hub contact the selected server.
func (s *Server) handleCheckToolConn(w http.ResponseWriter, r *http.Request) {
	found, err := s.tools.CheckTools(r.Context(), s.toolCaller(r), r.PathValue("server"))
	if err != nil {
		writeToolError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toolCheckResponse{Listed: found.Listed, Usable: len(found.Usable), Tools: found.Tools})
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
	// No fragment: the page goes to the result itself, and a browser that goes
	// to a fragment later takes the keyboard's place away again.
	to := "/tokens?" + q.Encode()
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
	case errors.Is(err, toolconn.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, toolconn.ErrConflict), errors.Is(err, toolconn.ErrSettingsChanged):
		status = http.StatusConflict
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
