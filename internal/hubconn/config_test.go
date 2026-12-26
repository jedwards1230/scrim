package hubconn

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const testToken = "connection-secret-0123456789"

// entry is a valid connection, with overrides applied; a nil override removes
// the field.
func entry(overrides map[string]any) map[string]any {
	e := map[string]any{
		"canvas":    "notes",
		"owner":     "alice@example.com",
		"name":      "parts",
		"base_url":  "http://parts.example.com:8080",
		"token_env": "CONN_TOKEN",
		"allow":     []any{map[string]any{"method": "GET", "path": "/v1/items/{id}"}},
	}
	for k, v := range overrides {
		if v == nil {
			delete(e, k)
		} else {
			e[k] = v
		}
	}
	return e
}

func loadEntries(t *testing.T, entries ...map[string]any) (*Set, error) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"connections": entries})
	if err != nil {
		t.Fatal(err)
	}
	return loadText(t, string(data))
}

func loadText(t *testing.T, text string) (*Set, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "connections.json")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(file)
}

func anyOwner(string) bool { return true }

// mustConnect loads one connection and returns it.
func mustConnect(t *testing.T, overrides map[string]any) *Connection {
	t.Helper()
	t.Setenv("CONN_TOKEN", testToken)
	set, err := loadEntries(t, entry(overrides))
	if err != nil {
		t.Fatal(err)
	}
	return set.conns[0]
}

func TestLoadDefaultsAndLimits(t *testing.T) {
	c := mustConnect(t, nil)
	if c.timeout != DefaultTimeout || c.maxReq != DefaultMaxRequestBytes || c.maxResp != DefaultMaxResponseBytes {
		t.Errorf("defaults = %v, %d, %d", c.timeout, c.maxReq, c.maxResp)
	}
	c = mustConnect(t, map[string]any{"timeout": "5s", "max_request_bytes": 10, "max_response_bytes": 20, "owner": " Alice@Example.com "})
	if c.timeout != 5*time.Second || c.maxReq != 10 || c.maxResp != 20 || c.owner != "alice@example.com" {
		t.Errorf("configured = %v, %d, %d, %q", c.timeout, c.maxReq, c.maxResp, c.owner)
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c = mustConnect(t, map[string]any{"token_env": nil, "token_file": file}); c.token != testToken {
		t.Error("token_file was not read, or kept its newline")
	}
}

// TestLoadRefuses covers what a hub must not start with. Each error names the
// entry and the field, and never repeats the token or the service's address.
func TestLoadRefuses(t *testing.T) {
	t.Setenv("CONN_TOKEN", testToken)
	t.Setenv("CONN_SPLIT", testToken+"\r\nX-Evil: 1")
	t.Setenv("CONN_EMPTY", " ")
	allow := func(method, path string) map[string]any {
		return map[string]any{"allow": []any{map[string]any{"method": method, "path": path}}}
	}
	for name, c := range map[string]struct {
		overrides map[string]any
		want      string
	}{
		"canvas traversal":       {map[string]any{"canvas": "../notes"}, "canvas:"},
		"no owner":               {map[string]any{"owner": nil}, "owner:"},
		"admin as owner":         {map[string]any{"owner": "admin"}, "owner:"},
		"owner without a domain": {map[string]any{"owner": "alice@"}, "owner:"},
		"name with a slash":      {map[string]any{"name": "a/b"}, "name:"},
		"upper-case name":        {map[string]any{"name": "Parts"}, "name:"},
		"relative base":          {map[string]any{"base_url": "/v1"}, "base_url:"},
		"other scheme":           {map[string]any{"base_url": "file:///etc/passwd"}, "base_url:"},
		"credentials in base":    {map[string]any{"base_url": "http://user:hunter2@parts.example.com"}, "base_url:"},
		"query in base":          {map[string]any{"base_url": "http://parts.example.com/?a=b"}, "base_url:"},
		"fragment in base":       {map[string]any{"base_url": "http://parts.example.com/#x"}, "base_url:"},
		"dot segment in base":    {map[string]any{"base_url": "http://parts.example.com/a/../b"}, "base_url:"},
		"encoded base":           {map[string]any{"base_url": "http://parts.example.com/a%2Fb"}, "base_url:"},
		"no token source":        {map[string]any{"token_env": nil}, "exactly one"},
		"two token sources":      {map[string]any{"token_file": "/dev/null"}, "exactly one"},
		"unset token variable":   {map[string]any{"token_env": "CONN_UNSET"}, "token_env:"},
		"blank token":            {map[string]any{"token_env": "CONN_EMPTY"}, "token_env:"},
		"token splits a header":  {map[string]any{"token_env": "CONN_SPLIT"}, "token_env:"},
		"missing token file":     {map[string]any{"token_env": nil, "token_file": "/nonexistent/x"}, "token_file:"},
		"no allow":               {map[string]any{"allow": nil}, "allow:"},
		"empty allow":            {map[string]any{"allow": []any{}}, "allow:"},
		"DELETE":                 {allow("DELETE", "/v1"), "allow[0]: method:"},
		"any method":             {allow("*", "/v1"), "allow[0]: method:"},
		"lower-case method":      {allow("get", "/v1"), "allow[0]: method:"},
		"relative allow":         {allow("GET", "v1"), "allow[0]: path:"},
		"root allow":             {allow("GET", "/"), "allow[0]: path:"},
		"wildcard":               {allow("GET", "/v1/*"), "allow[0]: path:"},
		"rest parameter":         {allow("GET", "/v1/{rest...}"), "allow[0]: path:"},
		"partial parameter":      {allow("GET", "/v1/item-{id}"), "allow[0]: path:"},
		"dot segment":            {allow("GET", "/v1/../x"), "allow[0]: path:"},
		"encoded allow":          {allow("GET", "/v1/%2e%2e"), "allow[0]: path:"},
		"trailing slash":         {allow("GET", "/v1/"), "allow[0]: path:"},
		"query in allow":         {allow("GET", "/v1?x=1"), "allow[0]: path:"},
		"timeout not a duration": {map[string]any{"timeout": "soon"}, "timeout:"},
		"timeout zero":           {map[string]any{"timeout": "0s"}, "timeout:"},
		"timeout too long":       {map[string]any{"timeout": "10m"}, "timeout:"},
		"zero request size":      {map[string]any{"max_request_bytes": 0}, "max_request_bytes:"},
		"response size over cap": {map[string]any{"max_response_bytes": MaxMaxResponseBytes + 1}, "max_response_bytes:"},
		"unknown field":          {map[string]any{"token": "inline"}, "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadEntries(t, entry(c.overrides))
			if err == nil {
				t.Fatal("loaded, want an error")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %q, want it to name %q", err, c.want)
			}
			for _, private := range []string{testToken, "parts.example.com", "hunter2", "alice"} {
				if strings.Contains(err.Error(), private) {
					t.Errorf("error %q repeats %q", err, private)
				}
			}
		})
	}
}

func TestLoadRefusesOtherDocuments(t *testing.T) {
	t.Setenv("CONN_TOKEN", testToken)
	one, err := json.Marshal(entry(nil))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"empty file":      "",
		"not JSON":        "connections: []",
		"no key":          "{}",
		"null":            `{"connections":null}`,
		"trailing data":   `{"connections":[]} {"connections":[]}`,
		"same name twice": `{"connections":[` + string(one) + `,` + string(one) + `]}`,
		"too large":       `{"connections":[]}` + strings.Repeat(" ", maxFileBytes),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadText(t, text); err == nil {
				t.Error("loaded, want an error")
			}
		})
	}
	set, err := loadText(t, `{"connections":[]}`)
	if err != nil || set.Any() {
		t.Errorf("an empty list = %v, %v; want no connections and no error", set.Any(), err)
	}
}

// TestLoadFileErrorsNameNoPath: a file that can't be used is reported by its
// reason, which the operator needs, and not by where it is.
func TestLoadFileErrorsNameNoPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private-place")
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(locked, []byte(`{"connections":[]}`), 0o000); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		file   string
		reason error
	}{
		"missing":     {filepath.Join(dir, "absent"), fs.ErrNotExist},
		"unreadable":  {locked, fs.ErrPermission},
		"a directory": {dir, syscall.EISDIR}, // opens, then fails to read
	} {
		t.Run(name, func(t *testing.T) {
			if c.reason == fs.ErrPermission && os.Geteuid() == 0 {
				t.Skip("root can read it")
			}
			_, err := Load(c.file)
			if !errors.Is(err, c.reason) {
				t.Fatalf("error = %v, want %v", err, c.reason)
			}
			if text := fmt.Sprintf("%v %+v", err, err); strings.Contains(text, "private-place") {
				t.Errorf("error %q names the file's path", text)
			}
		})
	}
}

// TestSetScopesToCanvasAndOwner: a connection is visible only under its own
// canvas and only while the caller accepts its configured owner.
func TestSetScopesToCanvasAndOwner(t *testing.T) {
	t.Setenv("CONN_TOKEN", testToken)
	set, err := loadEntries(t, entry(nil), entry(map[string]any{"name": "tools"}), entry(map[string]any{"canvas": "other", "owner": "bob@example.com"}))
	if err != nil {
		t.Fatal(err)
	}
	is := func(want string) func(string) bool { return func(a string) bool { return a == want } }
	if got := set.Names("notes", is("alice@example.com")); strings.Join(got, ",") != "parts,tools" {
		t.Errorf("alice's names on notes = %v", got)
	}
	if got := set.Names("notes", is("bob@example.com")); got == nil || len(got) != 0 {
		t.Errorf("bob's names on notes = %#v, want an empty list", got)
	}
	if set.Find("other", "tools", anyOwner) != nil {
		t.Error("notes' connection was found on another canvas")
	}
	if set.Find("other", "parts", is("alice@example.com")) != nil {
		t.Error("bob's connection was found for alice")
	}
	if set.Find("notes", "parts", is("alice@example.com")) == nil {
		t.Error("alice's own connection was not found")
	}
	if !set.UsesToken("x", testToken) || set.UsesToken("x", "") {
		t.Error("UsesToken doesn't match exactly the configured token")
	}
	var none *Set
	if none.Any() || none.UsesToken("") || len(none.Names("notes", anyOwner)) != 0 || none.Find("notes", "parts", anyOwner) != nil {
		t.Error("a nil Set has something in it")
	}
}

func TestAllows(t *testing.T) {
	c := mustConnect(t, map[string]any{"allow": []any{
		map[string]any{"method": "GET", "path": "/v1/items/{id}"},
		map[string]any{"method": "POST", "path": "/v1/items/{id}/reserve"},
	}})
	for _, ok := range []struct{ method, path string }{
		{"GET", "/v1/items/42"}, {"GET", "/v1/items/a.b-c_d~e"}, {"GET", "/v1/items/..."}, {"POST", "/v1/items/42/reserve"},
	} {
		if !c.Allows(ok.method, ok.path) {
			t.Errorf("%s %s refused, want allowed", ok.method, ok.path)
		}
	}
	for _, no := range []struct{ method, path string }{
		{"POST", "/v1/items/42"}, {"GET", "/v1/items/42/reserve"}, {"HEAD", "/v1/items/42"}, {"get", "/v1/items/42"},
		{"GET", "/v1/items"}, {"GET", "/v1/items/"}, {"GET", "/v1/items/42/"}, {"GET", "/v1/items/42/x"},
		{"GET", "/V1/items/42"}, {"GET", "v1/items/42"}, {"GET", "//v1/items/42"}, {"GET", "/v1//items/42"},
		{"GET", "/v1/items/."}, {"GET", "/v1/items/.."}, {"GET", "/v1/items/%2e%2e"}, {"GET", "/v1/items/a%2Fb"},
		{"GET", `/v1/items/a\b`}, {"GET", "/v1/items/a%5cb"}, {"GET", "/v1/items/a;b"}, {"GET", "/v1/items/a?b=c"},
		{"GET", "/v1/items/a#b"}, {"GET", "/v1/items/a b"}, {"GET", "/v1/items/a\r\nX: y"}, {"GET", "/v1/items/a\x00"},
		{"GET", "/v1/items/é"}, {"GET", "/v1/items/{id}"}, {"GET", "/v1/items/" + strings.Repeat("a", MaxPathBytes)}, {"GET", ""},
	} {
		if c.Allows(no.method, no.path) {
			t.Errorf("%s %q allowed, want refused", no.method, no.path)
		}
	}
}
