package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHubToolServersFlags: a hub that can't do tool connections as asked doesn't
// start, whether told by flag or by environment.
func TestHubToolServersFlags(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	servers := write("servers.json", `{"servers":[{"name":"notes","url":"https://notes.example.com/mcp","tools":["search"],"auth":"none"}]}`)
	secret := write("secret", strings.Repeat("s3cr3t", 8))
	for name, c := range map[string]struct {
		args []string
		env  map[string]string
		want string
	}{
		"no secret":       {[]string{"--tool-servers-file", servers}, nil, "tool secret file"},
		"no servers":      {[]string{"--tool-secret-file", secret}, nil, "no list of tool servers"},
		"missing file":    {[]string{"--tool-servers-file", dir + "/none", "--tool-secret-file", secret}, nil, "tool servers file"},
		"open hub":        {[]string{"--tool-servers-file", servers, "--tool-secret-file", secret}, nil, "need people to sign in"},
		"open hub by env": {nil, map[string]string{"SCRIM_TOOL_SERVERS_FILE": servers, "SCRIM_TOOL_SECRET_FILE": secret}, "need people to sign in"},
		"authors alone":   {[]string{"--tool-page-authors", "a@example.com"}, nil, "no list of tool servers"},
		"authors by env":  {nil, map[string]string{"SCRIM_TOOL_PAGE_AUTHORS": "a@example.com"}, "no list of tool servers"},
		"a bad author":    {[]string{"--tool-page-authors", "a@example.com,team"}, nil, "trusted page author 2 is not"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			var out, errb bytes.Buffer
			args := append([]string{"hub", "--data", t.TempDir(), "--port", "0", "--push-token", "p"}, c.args...)
			if code := Run(args, &out, &errb); code != 1 || !strings.Contains(errb.String(), c.want) {
				t.Errorf("exit %d, stderr %q; want 1 and %q", code, errb.String(), c.want)
			}
			if strings.Contains(out.String()+errb.String(), "s3cr3t") {
				t.Error("the secret was printed")
			}
		})
	}
}
