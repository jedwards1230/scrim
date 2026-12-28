package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/jedwards1230/scrim/internal/credstore"
)

// settingsPathEnv overrides where the CLI keeps its settings, for tests. An
// empty file there means no settings.
const settingsPathEnv = "SCRIM_CONFIG_FILE"

// settings is this person's scrim settings: <user config dir>/scrim/config.json.
type settings struct {
	// PublishHub is the hub canvases go to by default; "" keeps them local.
	PublishHub string `json:"publish_hub,omitempty"`
}

func settingsPath() (string, error) {
	if p := os.Getenv(settingsPathEnv); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locating the user config dir: %w", err)
	}
	return filepath.Join(dir, "scrim", "config.json"), nil
}

func loadSettings() (settings, error) {
	var s settings
	path, err := settingsPath()
	if err != nil {
		return s, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: the person's own settings file
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("reading scrim's settings: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return settings{}, fmt.Errorf("reading scrim's settings from %s: %w", path, err)
	}
	return s, nil
}

func saveSettings(s settings) error {
	path, err := settingsPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("saving scrim's settings: %w", err)
	}
	if err := writeFileAtomic(path, append(data, '\n')); err != nil {
		return fmt.Errorf("saving scrim's settings: %w", err)
	}
	return nil
}

// publishHub is the hub canvases go to by default, or "" for this machine. When
// a hub is set but this machine has no login for it, that is an error: a page
// meant for the hub must never quietly end up local.
func publishHub() (string, error) {
	s, err := loadSettings()
	if err != nil || s.PublishHub == "" {
		return "", err
	}
	// The file may have been edited by hand.
	hub, err := credstore.NormalizeHubURL(s.PublishHub)
	if err != nil {
		return "", fmt.Errorf("scrim's publish setting: %w; set it again with scrim config set publish hub, or scrim config set publish local", err)
	}
	store, err := openCredStore()
	if err != nil {
		return "", err
	}
	_, ok, err := store.Get(hub)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("scrim is set to publish to %s, but this machine isn't logged in there; "+
			"run scrim login --hub %s, or scrim config set publish local to keep canvases on this machine", hub, hub)
	}
	return hub, nil
}

const configUsage = "usage: scrim config [set publish hub [--hub URL] | set publish local]"

// cmdConfig implements `scrim config`, which prints the settings, and `scrim
// config set publish hub|local`.
func cmdConfig(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("config", stderr)
	hubFlag := fs.String("hub", "", "with set publish hub: the hub to publish to (default: the only hub with a stored login)")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	pos := fs.Args()
	if len(pos) == 0 && *hubFlag == "" {
		s, err := loadSettings()
		if err != nil {
			errOut(stderr, err)
			return 1
		}
		if s.PublishHub == "" {
			outln(stdout, "publish: local")
			return 0
		}
		outln(stdout, "publish: hub", s.PublishHub)
		if _, err := publishHub(); err != nil {
			errOut(stderr, err)
			return 1
		}
		return 0
	}
	if len(pos) != 3 || pos[0] != "set" || pos[1] != "publish" || (pos[2] != "hub" && pos[2] != "local") || (pos[2] == "local" && *hubFlag != "") {
		return usageError(stderr, configUsage)
	}

	// Written without reading the old file, so this also repairs a broken one.
	if pos[2] == "local" {
		if err := saveSettings(settings{}); err != nil {
			errOut(stderr, err)
			return 1
		}
		outln(stdout, "New canvases stay on this machine. Agents already connected to scrim mcp switch when they reconnect.")
		return 0
	}
	hub, _, err := storedLogin(*hubFlag)
	if err == nil {
		err = saveSettings(settings{PublishHub: hub})
	}
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	outf(stdout, "New canvases go to %s: scrim add, post, push and link, and scrim mcp when started without --hub or --http.\n", hub)
	outln(stdout, "Agents already connected to scrim mcp switch when they reconnect. To undo: scrim config set publish local")
	return 0
}

// storedLogin is the login stored for the hub at to, or for the only hub logged
// in to when to is empty. The MCP push tool uses it too, which is why it ignores
// SCRIM_PUSH_TOKEN: there an agent picks the URL, and that token isn't tied to
// one.
func storedLogin(to string) (hub, token string, err error) {
	store, err := openCredStore()
	if err != nil {
		return "", "", err
	}
	hub, err = pickStoredHub(store, to)
	if err != nil {
		return "", "", err
	}
	cred, ok, err := store.Get(hub)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", fmt.Errorf("not logged in to %s; run scrim login --hub %s", hub, hub)
	}
	return hub, cred.Token, nil
}

// publishTarget settles where a verb sends a canvas: --to, else the publish
// setting unless local is set. "" means this machine.
func publishTarget(to string, local bool) (string, error) {
	if to != "" || local {
		return to, nil
	}
	return publishHub()
}

// forgottenPublishHub reports whether hub, just logged out of, is still where
// canvases go by default.
func forgottenPublishHub(hub string) bool {
	s, err := loadSettings()
	if err != nil || s.PublishHub == "" {
		return false
	}
	set, err := credstore.NormalizeHubURL(s.PublishHub)
	return err == nil && set == hub
}
