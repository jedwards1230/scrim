package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jedwards1230/scrim/internal/apiclient"
)

// cmdLink implements `scrim link [<id>]`. It self-starts the daemon and
// prints the URL for a canvas (or the dashboard, with no id), using the
// exact same resolution logic as cmdOpen (resolveAndPrintURLs) -- but link
// is permanently print-only: no flag or environment variable can ever make
// it launch a browser. It's the verb agents (and scrim's agent skill) should reach for by default, since open's browser auto-launch is
// opt-in specifically for a human operator asking for it -- an agent should
// never be the one flipping that switch on someone else's machine.
//
// With `scrim config set publish hub` it prints the hub's URL, unless --local.
func cmdLink(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("link", stderr)
	cf := registerCommonFlags(fs)
	local := fs.Bool("local", false, "print this machine's URL, whatever scrim config says")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	pos := fs.Args()
	if len(pos) > 1 {
		return usageError(stderr, "usage: scrim link [<id>] [--local]")
	}

	id := ""
	if len(pos) == 1 {
		id = pos[0]
	}

	hub, err := publishTarget("", *local)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	if hub != "" {
		if err := linkHub(hub, id, stdout, stderr); err != nil {
			errOut(stderr, err)
			return 1
		}
		return 0
	}

	cfg := cf.toConfig()
	_, code, ok := resolveAndPrintURLs(cfg, id, stdout, stderr)
	if !ok {
		return code
	}
	return 0
}

// linkHub prints a canvas's URL on hub. It checks the canvas is there first: one
// that was never pushed would otherwise get a URL that opens nothing.
func linkHub(hub, id string, stdout, stderr io.Writer) error {
	if id != "" {
		tok, err := resolveHubToken(hub, "", false, ambientToken(hub, true, stderr), stderr)
		if err != nil {
			return err
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		canvases, err := apiclient.NewHub(hub, tok.token).ListCanvases(ctx)
		if err != nil {
			return fmt.Errorf("looking up canvas %s on %s: %w", id, hub, err)
		}
		found := false
		for _, c := range canvases {
			found = found || c.ID == id
		}
		if !found {
			return fmt.Errorf("canvas %s isn't on %s, or you can't see it; publish it with scrim push %s, or use scrim link --local %s for this machine's copy", id, hub, id, id)
		}
	}
	outln(stdout, hubCanvasURL(hub, id))
	return nil
}
