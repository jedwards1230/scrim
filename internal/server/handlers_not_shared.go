package server

import (
	"bytes"
	_ "embed"
	"net/http"

	"github.com/jedwards1230/scrim/internal/identity"
	"github.com/jedwards1230/scrim/internal/oidc"
	"github.com/jedwards1230/scrim/internal/version"
)

//go:embed templates/not-shared.html.tmpl
var notSharedTemplateSrc string

var notSharedTemplate = mustPageTemplate("not-shared", notSharedTemplateSrc)

// notSharedPageData is the render context of the page a signed-in browser
// viewer gets for a canvas it may not see.
//
// It deliberately carries NOTHING about the request or the canvas -- no id, no
// path, no title, no owner. The page must be byte-identical for a canvas that
// does not exist and one that exists but is not shared with the viewer, so the
// only inputs are the viewer's own identity and constants. Adding a
// request-derived field here would turn the page into an existence oracle
// (pinned by TestDenyReadNotSharedPageIsExistenceBlind).
type notSharedPageData struct {
	// Who is the identity the viewer is signed in as -- the email, falling
	// back to the display name and then the IdP subject, so the page can say
	// exactly which account the sender needs to share with.
	Who         string
	Account     accountData
	GalleryPath string
	LogoutPath  string
	Version     string
}

// writeNotSharedPage answers an authenticated browser viewer's read of a canvas
// it may not see with a human-readable 404: who they are signed in as, that the
// canvas does not exist or was not shared with them, and the two ways forward
// (the gallery, or switching account). Status stays 404, exactly as the bare
// response was, so nothing about the authorization outcome changes -- only its
// legibility.
func writeNotSharedPage(w http.ResponseWriter, c identity.Claims) {
	who := c.Email
	if who == "" {
		who = c.Name
	}
	if who == "" {
		// Still the viewer's own identity, so the page stays existence-blind.
		who = c.Subject
	}
	data := notSharedPageData{
		Who:         who,
		Account:     accountFrom(c),
		GalleryPath: "/",
		LogoutPath:  oidc.LogoutPath,
		Version:     version.Short(),
	}
	// Render to a buffer first so a template failure can still answer with a
	// clean 404 rather than a half-written page under a committed status.
	var buf bytes.Buffer
	if err := notSharedTemplate.Execute(&buf, data); err != nil {
		http.Error(w, "404 page not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", shellCSP)
	// Identity-bearing: never let a shared cache serve one viewer's page to
	// another.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write(buf.Bytes())
}
