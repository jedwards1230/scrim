package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/config"
	"github.com/jedwards1230/scrim/internal/pushclient"
)

// cmdPush implements `scrim push <id> --to URL [--token TOKEN] [--expected-version VERSION | --watch]`: it
// tars a LOCAL canvas directory and POSTs it to a hub's push endpoint (see
// internal/server's hub mode). It never talks to a local scrim daemon at
// all -- the canvas directory and its metadata are read straight off disk
// via --dir/SCRIM_DIR, exactly like `scrim path`/`scrim snap` do, so a push
// works whether or not anything is currently serving that canvas locally.
//
// The token is, in order: --token, SCRIM_PUSH_TOKEN, then the login `scrim
// login` stored for this hub (resolveHubToken), with a stderr warning when an
// explicit one shadows a stored login.
//
// It NEVER launches a browser: this is a background/scripted client
// operation, not something a human is expected to watch happen.
func cmdPush(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("push", stderr)
	dirFlag := fs.String("dir", config.FromEnv().Dir, "directory for the LOCAL canvas being pushed (env SCRIM_DIR)")
	to := fs.String("to", "", "the hub's base URL, e.g. http://127.0.0.1:7788; required unless scrim config set publish hub chose one")
	token := fs.String("token", "", "hub bearer token; overrides SCRIM_PUSH_TOKEN and the stored login. Without it the token is "+
		"SCRIM_PUSH_TOKEN if set, else the login `scrim login --hub URL` stored for this hub. The token decides who OWNS the pushed canvas: "+
		"use your own device (scrim login, or one minted on the hub's Devices & access page, <hub>/tokens) so the canvas belongs to you. "+
		"The hub's admin push token makes the canvas owned by \"admin\", which on a hub with sign-in no signed-in person can see")
	expected := fs.String("expected-version", "", "unquoted destination version you reviewed (required with Editor grants; one-shot only)")
	watch := fs.Bool("watch", false, "watch the local canvas directory and re-push on every change, until interrupted")

	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	pos := fs.Args()
	if len(pos) != 1 {
		return usageError(stderr, "usage: scrim push <id> --to URL [--token TOKEN] [--expected-version VERSION | --watch]")
	}
	id := pos[0]
	if err := canvas.ValidateID(id); err != nil {
		errOut(stderr, err)
		return 2
	}
	fromSetting := *to == ""
	if fromSetting {
		hub, err := publishHub()
		if err != nil {
			errOut(stderr, err)
			return 1
		}
		if hub == "" {
			return usageError(stderr, "usage: scrim push <id> --to URL [--token TOKEN] [--expected-version VERSION | --watch] (--to is required, or run scrim config set publish hub)")
		}
		*to = hub
	}
	if *watch && *expected != "" {
		return usageError(stderr, "--expected-version cannot be combined with --watch; re-read the hub version before each guarded push")
	}
	tokenSet := false
	fs.Visit(func(f *flag.Flag) { tokenSet = tokenSet || f.Name == "token" })
	tok, err := resolveHubToken(*to, *token, tokenSet, ambientToken(*to, fromSetting && !tokenSet, stderr), stderr)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	if tok.token == "" {
		errOut(stderr, fmt.Errorf("no token for %s: run `scrim login --hub %s` to push as yourself, or pass --token / set %s", *to, *to, hubTokenEnv))
		return 1
	}

	cfg := config.Config{Dir: config.ResolveDir(*dirFlag)}
	canvasDir := canvas.Dir(cfg.CanvasesDir(), id)
	if fi, err := os.Stat(canvasDir); err != nil || !fi.IsDir() {
		errOut(stderr, fmt.Errorf("canvas %q not found at %s", id, canvasDir))
		return 1
	}
	info, err := canvas.Get(cfg.CanvasesDir(), cfg.MetaDir(), id)
	if err != nil {
		errOut(stderr, err)
		return 1
	}

	// Establish the signal-cancellable context up front so BOTH the initial
	// one-shot push and any --watch re-pushes honor SIGINT/SIGTERM: an
	// in-flight push aborts promptly on Ctrl-C rather than running out its
	// own request timeout.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// reported is the last ownership report printed, so --watch repeats it
	// only when it changes rather than on every re-push.
	var reported string
	pushOnce := func(ctx context.Context) error {
		data, err := pushclient.Pack(canvasDir)
		if err != nil {
			return err
		}
		res, err := pushclient.Push(ctx, *to, id, tok.token, info.Title, info.Description, info.Icon, data, *expected)
		if err != nil {
			return err
		}
		// stdout stays exactly the URL line, so `url=$(scrim push ...)` keeps
		// working; who owns the canvas and who can see it go to stderr.
		outln(stdout, res.URL)
		reported = reportOwnership(stderr, *to, res, reported)
		return nil
	}

	if err := pushOnce(ctx); err != nil {
		errOut(stderr, err)
		return 1
	}
	if !*watch {
		return 0
	}

	var stopped bool
	if err := pushclient.Watch(ctx, canvasDir, func() {
		if err := pushOnce(ctx); err != nil {
			errOut(stderr, err)
			if errors.Is(err, pushclient.ErrVersionRequired) {
				stopped = true
				cancel()
			}
		}
	}); err != nil {
		errOut(stderr, err)
		return 1
	}
	if stopped {
		return 1
	}
	return 0
}

// reportOwnership writes who owns a just-pushed canvas and who can see it to
// stderr, plus a warning when no signed-in person can see it at all (an
// admin-token push to a hub that enforces visibility). It returns the report it
// printed; given the same report as last, it prints nothing, so a --watch loop
// does not repeat itself on every re-push. A hub that predates ownership
// reporting sends neither field, and nothing is printed.
func reportOwnership(stderr io.Writer, hubURL string, res pushclient.Result, last string) string {
	if res.Owner == "" || res.Visibility == nil {
		return last
	}
	report := "owner: " + res.Owner + "\nvisible to: " + res.Visibility.Summary + "\n"
	if res.Visibility.Unreachable() {
		report += "warning: " + apiclient.AdminOwnedWarning(hubURL) + "\n"
	}
	if report == last {
		return last
	}
	outf(stderr, "%s", report)
	return report
}
