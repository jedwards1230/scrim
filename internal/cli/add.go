package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/daemon"
	"github.com/jedwards1230/scrim/internal/pushclient"
)

// cmdAdd implements `scrim add <id> [--title T] [--desc D] [--icon I]`. It
// self-starts the daemon if needed, then creates the canvas via the control
// API. Leaving --icon unset lets the daemon derive a deterministic default
// glyph (and accent color) from the canvas ID.
//
// With `scrim config set publish hub` it creates the canvas on that hub instead
// (addHub), unless --local.
func cmdAdd(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("add", stderr)
	cf := registerCommonFlags(fs)
	title := fs.String("title", "", "canvas title")
	desc := fs.String("desc", "", "canvas description")
	icon := fs.String("icon", "", "canvas icon (an emoji); derived deterministically from the id when omitted")
	local := fs.Bool("local", false, "keep the canvas on this machine, whatever scrim config says")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	pos := fs.Args()
	if len(pos) != 1 {
		return usageError(stderr, "usage: scrim add <id> [--title T] [--desc D] [--icon I] [--local]")
	}
	id := pos[0]

	cfg := cf.toConfig()
	hub, err := publishTarget("", *local)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	if hub != "" {
		if err := addHub(cfg, hub, id, *title, *desc, *icon, stdout, stderr); err != nil {
			errOut(stderr, err)
			return 1
		}
		return 0
	}

	st, err := daemon.Ensure(cfg)
	if err != nil {
		errOut(stderr, err)
		return 1
	}

	client := apiclient.NewWithToken(fmt.Sprintf("http://%s:%d", st.Host, st.Port), st.Token)
	info, err := client.CreateCanvas(context.Background(), id, *title, *desc, *icon)
	if err != nil {
		errOut(stderr, err)
		return 1
	}

	outln(stdout, info.Dir)
	printURLLines(stdout, urlLines(st.Host, info.URL))
	return 0
}

// addHub creates the canvas on hub, plus a local directory to write its files
// in. It prints that directory and then the hub URL, like a local add. The hub
// goes first, so an id someone else has there leaves nothing behind here.
func addHub(cfg config.Config, hub, id, title, desc, icon string, stdout, stderr io.Writer) error {
	if err := canvas.ValidateID(id); err != nil {
		return err
	}
	tok, err := resolveHubToken(hub, "", false, ambientToken(hub, true, stderr), stderr)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	info, err := apiclient.NewHub(hub, tok.token).CreateCanvas(ctx, id, title, desc, icon)
	if err != nil {
		err = fmt.Errorf("creating canvas %s on %s: %w", id, hub, err)
		if refused := new(apiclient.ErrStatus); !errors.As(err, &refused) {
			err = fmt.Errorf("%w; the hub may have created it anyway, and running the same scrim add again is safe", err)
		}
		return err
	}

	var dir string
	if err = cfg.HardenPermissions(); err == nil {
		dir, err = canvas.Create(cfg.CanvasesDir(), cfg.MetaDir(), id, title, desc, icon, canvas.Ref{})
	}
	if err != nil {
		// Not undone on the hub: the canvas may have been there before.
		return fmt.Errorf("the canvas is on the hub at %s, but its local directory could not be created: %w; fix that and run the same scrim add again", hubCanvasURL(hub, id), err)
	}
	outln(stdout, dir)
	outln(stdout, hubCanvasURL(hub, id))
	reportOwnership(stderr, hub, pushclient.Result{Owner: info.Owner, Visibility: info.Visibility}, "")
	outf(stderr, "Write the page in that directory, then publish it with: scrim push %s\n", id)
	return nil
}

// hubCanvasURL is a canvas's URL on a hub, or the hub's gallery without an id.
func hubCanvasURL(hub, id string) string {
	if id == "" {
		return hub + "/"
	}
	return hub + "/c/" + id + "/"
}
