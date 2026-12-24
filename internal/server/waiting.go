package server

import (
	"bytes"
	_ "embed"
)

//go:embed templates/waiting.html.tmpl
var waitingTemplateSrc string

// waitingPage stands in for the content of a canvas that has no files yet (see
// servable.waiting). It names no canvas and no path: it is the same bytes for
// everyone, before the live-reload script is injected.
var waitingPage = func() []byte {
	var buf bytes.Buffer
	if err := mustPageTemplate("waiting", waitingTemplateSrc).Execute(&buf, nil); err != nil {
		panic(err) // embedded and static, so a failure is a build defect
	}
	return buf.Bytes()
}()
