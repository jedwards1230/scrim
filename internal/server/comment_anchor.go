package server

import (
	_ "embed"
	"encoding/json"
	"io/fs"
	"regexp"
	"strings"
	"unicode"
)

//go:embed assets/frame-review.js
var frameReviewScript string

type reviewFrameKey struct{}

// A structural selector names an element only on the root message's version.
// No page text, form values, query parameters or frame tokens are collected.
type commentAnchor struct {
	Page     string `json:"page"`
	Selector string `json:"selector"`
}

var anchorStep = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}:nth-of-type\([1-9][0-9]{0,4}\)$`)

func validAnchorPage(page string) bool {
	name := strings.TrimSuffix(page, "/")
	return page == "" || (len(page) <= 1024 && name != "." && fs.ValidPath(name) &&
		!strings.ContainsRune(name, '\\') && strings.IndexFunc(name, unicode.IsControl) == -1)
}

func (a commentAnchor) valid() bool {
	steps, ok := strings.CutPrefix(a.Selector, "body > ")
	if !ok || len(a.Selector) > 1536 || !validAnchorPage(a.Page) {
		return false
	}
	depth := 0
	for step := range strings.SplitSeq(steps, " > ") {
		depth++
		if depth > 24 || !anchorStep.MatchString(step) {
			return false
		}
	}
	return true
}

func injectElementReview(html []byte, page, revision string) []byte {
	// json.Marshal escapes <, > and & inside the script, including in paths.
	args, _ := json.Marshal([2]string{page, revision})
	script := strings.Replace(frameReviewScript, "__SCRIM_REVIEW_CONTEXT__", string(args), 1)
	return injectBeforeBodyEnd(html, []byte("<script>\n"+script+"</script>\n"))
}
