package pushclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// SetExpectedVersion sends a single strong entity tag, never a list or wildcard.
func SetExpectedVersion(req *http.Request, version string) error {
	if version == "" {
		return nil
	}
	for _, c := range version {
		if c <= ' ' || c == '"' || c == 127 {
			return fmt.Errorf("expected an unquoted canvas version from list_files or read_file")
		}
	}
	req.Header.Set("If-Match", `"`+version+`"`)
	return nil
}

// Version returns the opaque canvas version, or empty for a legacy hub.
func Version(resp *http.Response) string {
	tag := resp.Header.Get("ETag")
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return ""
	}
	return tag[1 : len(tag)-1]
}

// ErrVersionRequired also tells a running watch to stop publishing: the
// destination was shared for editing while this client was watching.
var ErrVersionRequired = errors.New("canvas version required (428): review the destination with list_files or read_file and use its version as expected_version (--expected-version on scrim push and scrim post); watch cannot overwrite a shared editing session")

// VersionConflict distinguishes stale or unguarded writes from ordinary edit conflicts.
func VersionConflict(resp *http.Response, body []byte) error {
	if resp.StatusCode == http.StatusPreconditionRequired {
		return ErrVersionRequired
	}
	if resp.StatusCode != http.StatusConflict {
		return nil
	}
	current := Version(resp)
	expected := strings.Trim(resp.Request.Header.Get("If-Match"), `"`)
	if expected == "" || expected == current {
		return nil
	}
	var detail struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(body, &detail)
	where := ""
	if detail.Path != "" {
		where = fmt.Sprintf(" for %q", detail.Path)
	}
	if current == "" {
		return fmt.Errorf("canvas conflict (409)%s: %s; re-read the destination before retrying", where, strings.TrimSpace(string(body)))
	}
	return fmt.Errorf("canvas version conflict (409)%s: current version %s; re-read the canvas with list_files or read_file, reconcile changes and retry with the updated version", where, current)
}
