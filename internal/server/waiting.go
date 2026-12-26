package server

import (
	"bytes"
	_ "embed"

	"github.com/jedwards1230/scrim/internal/fileview"
)

//go:embed templates/waiting.html.tmpl
var waitingTemplateSrc string

var waitingTemplate = mustPageTemplate("waiting", waitingTemplateSrc)

type waitingFile struct{ Name, URL string }

// waitingPage stands in for the content of a canvas that has no page of its own
// (see servable.waiting): "waiting" while it is empty, and otherwise links to
// its files, given as canvas-relative slash paths. The links are relative, so
// inside the shell's frame they keep its frame token. more says the canvas has
// files that aren't in the list.
func waitingPage(files []string, more bool) ([]byte, error) {
	data := struct {
		Files []waitingFile
		More  bool
	}{More: more}
	for _, name := range files {
		u := fileview.RelativeURL(name)
		if !isHTMLFile(name) {
			u += "?" + viewParam
		}
		data.Files = append(data.Files, waitingFile{Name: name, URL: u})
	}
	var buf bytes.Buffer
	if err := waitingTemplate.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
