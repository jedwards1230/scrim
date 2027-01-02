package server

import (
	"cmp"
	_ "embed"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/version"
)

//go:embed templates/index.html.tmpl
var indexTemplateSrc string

var indexTemplate = mustPageTemplate("index", indexTemplateSrc)

type indexCanvas struct {
	ID          string
	Title       string
	Description string
	Icon        string
	Color       string
	URL         string
	UpdatedAt   string // RFC 3339, for the page script
	UpdatedAgo  string
	SSEClients  int

	Labels        []string
	CanEditLabels bool // an Accounts hub browser session with Edit access

	// The fields below are populated only under OIDC (see handleIndex); on a
	// non-OIDC hub / the default daemon they are all zero, and the template's
	// {{if $.OIDC}} guards mean they render nothing -- keeping that path's
	// output free of any identity chrome.
	Owned      bool   // the viewer owns this canvas
	Role       string // the viewer's role: Owner, Admin, Editor, Contributor, Commenter or Viewer
	Shared     bool   // it has grants (owner/admin only; never leaks who)
	OwnerLabel string // owner email, shown when the canvas is not the viewer's own
	CanManage  bool   // the viewer owns it (or is admin) -> show the Share and Delete menu
}

type indexData struct {
	Canvases      []indexCanvas
	Version       string
	CanManage     bool // at least one card has a Share and Delete menu
	CanEditLabels bool // at least one card can open the label editor
	Hub           bool

	// DeletedKept is how long the hub keeps a deleted canvas, for the question
	// before deleting one; empty when it doesn't. Deleted links to those it has.
	DeletedKept string
	Deleted     bool

	// OIDC is true only on a hub with OIDC active; it gates every identity
	// affordance in the template (account menu, badges, share dialog).
	OIDC bool
	// Account carries the header account menu's identity and actions (Tokens,
	// Log out). Zero when anonymous or non-OIDC, and the template renders the
	// menu only when its Principal is non-empty.
	Account accountData
}

// handleIndex serves the server-rendered dashboard at "/": a card gallery
// listing every canvas with its icon, title, description, last-modified
// time, and a live SSE viewer count. The initial render bakes in the
// viewer count at request time; templates/index.html.tmpl's inline script
// then keeps it live by polling GET /api/canvases on an interval (see that
// file's comment for why polling was chosen over a dashboard-wide SSE
// endpoint).
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	infos, err := canvas.List(s.canvasesDir, s.metaDir)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Under OIDC the gallery shows only canvases this request may see (private
	// by default); on a non-OIDC hub / the default daemon visibleTo is a no-op.
	infos = s.visibleTo(infos, r)

	// Identity chrome is rendered only under OIDC; the default daemon and a
	// non-OIDC hub have no principal and leave data.OIDC false.
	oidcActive := s.oidcAuth != nil
	c := claimsFrom(r.Context())
	data := indexData{Version: version.Short(), Hub: s.isHub(), OIDC: oidcActive}
	labelSession := s.HubMode() == HubModeAccounts && sessionIDFrom(r.Context()) != ""
	timeFormat := time.RFC3339
	if data.Hub {
		timeFormat = time.RFC3339Nano
		slices.SortStableFunc(infos, func(a, b canvas.Info) int { return b.ModTime.Compare(a.ModTime) })
	}
	if oidcActive {
		data.Account = accountFrom(c)
		data.DeletedKept = s.deletedKept()
		data.Deleted = c.Authenticated() && (data.DeletedKept != "" || s.hasDeleted(c))
	}

	for _, info := range infos {
		ic := indexCanvas{
			ID:          info.ID,
			Title:       cmp.Or(info.Title, info.ID),
			Description: info.Description,
			Icon:        info.Icon,
			Color:       info.Color,
			URL:         fmt.Sprintf("/c/%s/", info.ID),
			UpdatedAt:   info.ModTime.UTC().Format(timeFormat),
			UpdatedAgo:  relativeAge(time.Since(info.ModTime)),
			SSEClients:  s.hub.canvasClientCount(info.ID),
		}
		if data.Hub {
			ic.Labels = info.Labels
			ic.CanEditLabels = labelSession && info.MetaErr == nil && c.Can(identity.Edit, ownerOrAdmin(info.Owner), info.Grants)
			data.CanEditLabels = data.CanEditLabels || ic.CanEditLabels
		}
		if oidcActive {
			decorateCanvasIdentity(&ic, info, c)
			data.CanManage = data.CanManage || ic.CanManage
		}
		data.Canvases = append(data.Canvases, ic)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if data.Hub {
		w.Header().Set("Content-Security-Policy", shellCSP)
		w.Header().Set("Cache-Control", "no-store")
	}
	if err := indexTemplate.Execute(w, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// decorateCanvasIdentity fills a gallery card's OIDC-only identity fields from
// the canvas's owner + grants relative to the viewing claims. The
// card is already known visible to the viewer (visibleTo filtered the list), so
// this only says HOW: the viewer's role, and whose it is when it isn't theirs.
//
// It deliberately ships no ACL detail the viewer shouldn't see: whether a
// canvas is shared is said only to those who may share it (its owner, or
// admin) -- the same principals the share dialog already shows the full grant
// list to -- and it never names another grantee.
//
// A canvas whose metadata cannot be read, which only the bare admin token is
// still shown, gets an unknown owner, no role and no menu: its sharing can be
// neither read nor changed until the metadata is repaired.
func decorateCanvasIdentity(ic *indexCanvas, info canvas.Info, c identity.Claims) {
	if info.MetaErr != nil {
		ic.OwnerLabel = unknownOwnerLabel
		return
	}
	ownerRef := ownerOrAdmin(info.Owner)
	ic.CanManage = c.Can(identity.Share, ownerRef, info.Grants) && c.Can(identity.Delete, ownerRef, info.Grants)
	ic.Owned = ic.CanManage && !c.Admin
	// Any grant makes a canvas Shared, as in the share dialog's summary.
	ic.Shared = ic.CanManage && len(info.Grants) > 0
	if !ic.Owned {
		ic.OwnerLabel = ownerRef.Address
	}

	switch role := c.Role(ownerRef, info.Grants); {
	case c.Admin:
		ic.Role = "Admin"
	case role == identity.Owner:
		ic.Role = "Owner"
	case role == identity.Editor:
		ic.Role = "Editor"
	case role == identity.Contributor:
		ic.Role = "Contributor"
	case role == identity.Commenter:
		ic.Role = "Commenter"
	default:
		// Including a link-only viewer, who has no role of their own.
		ic.Role = "Viewer"
	}
}

// unknownOwnerLabel stands in for the owner of a canvas whose metadata cannot
// be read (canvas.Info.MetaErr), on the pages the bare admin token still sees
// it on.
const unknownOwnerLabel = "unknown"
