package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/grantclient"
)

const (
	shareUsage   = "usage: scrim share <id> (--link | --everyone | --user EMAIL | --group NAME) [--role viewer|commenter|contributor|editor] [--hub URL]"
	grantsUsage  = "usage: scrim grants <id> [--hub URL]"
	unshareUsage = "usage: scrim unshare <id> (--link-id ID | --everyone | --user EMAIL | --group NAME) [--hub URL]"
)

// cmdShare implements `scrim share`: add or update one grant to a canvas on a
// hub. For a link grant stdout is exactly the share URL, so
// `url=$(scrim share <id> --link)` works; the link id, needed to revoke it,
// goes to stderr.
func cmdShare(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("share", stderr)
	role := fs.String("role", "", "viewer, commenter, contributor (user/group only) or editor (default: viewer for a new grant, unchanged for an existing one; links are viewer only). Contributors can write shared records and uploads, not edit the canvas. Editor grants require versioned writes by everyone")
	hubFlag := hubURLFlag(fs)
	link := fs.Bool("link", false, "mint a share link: anyone with the URL can view the canvas. The URL is printed once and cannot be shown again. "+
		"Links only open on a hub with sign-in")
	who := registerGrantee(fs)
	id, code := parseCanvasArg(fs, args, shareUsage, stderr)
	if code >= 0 {
		return code
	}
	kind, target, ok := who.pick(*link, canvas.GrantLink)
	if !ok {
		return usageError(stderr, "%s", shareUsage)
	}

	return withHub(*hubFlag, stderr, func(ctx context.Context, hub, token string) error {
		g, err := grantclient.Create(ctx, hub, token, id, kind, target, *role)
		if err != nil {
			return err
		}
		if kind != canvas.GrantLink {
			outf(stdout, "Shared %s with %s.\n", id, describeGrant(kind, target))
			return nil
		}
		if g.LinkID == "" || g.LinkSecret == "" {
			return errors.New("the hub's answer held no share link")
		}
		outf(stdout, "%s/c/%s/?k=%s\n", strings.TrimRight(hub, "/"), id, g.LinkSecret)
		outf(stderr, "link id: %s\nThis URL is shown only once. To revoke it: scrim unshare %s --link-id=%s --hub %s\n", g.LinkID, id, g.LinkID, hub)
		return nil
	})
}

// cmdGrants implements `scrim grants`: a canvas's owner and who it is shared
// with. Link grants show their public id, never the secret.
func cmdGrants(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("grants", stderr)
	hubFlag := hubURLFlag(fs)
	id, code := parseCanvasArg(fs, args, grantsUsage, stderr)
	if code >= 0 {
		return code
	}
	return withHub(*hubFlag, stderr, func(ctx context.Context, hub, token string) error {
		list, err := grantclient.Get(ctx, hub, token, id)
		if err != nil {
			return err
		}
		outf(stdout, "owner     %s\n", list.Owner)
		for _, g := range list.Grants {
			ref := g.Target
			if g.Kind == canvas.GrantLink {
				ref = g.LinkID
			}
			if g.Pending {
				ref += " (pending: no account has this address yet)"
			}
			if g.Role == "" {
				g.Role = canvas.RoleViewer // pre-role hub
			}
			outf(stdout, "%s  [%s]\n", strings.TrimRight(fmt.Sprintf("%-9s %s", g.Kind, ref), " "), g.Role)
		}
		return nil
	})
}

// cmdUnshare implements `scrim unshare`: remove one grant. A link is named with
// a flag rather than a positional because a link id may start with "-".
func cmdUnshare(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("unshare", stderr)
	hubFlag := hubURLFlag(fs)
	linkID := fs.String("link-id", "", "revoke the share link with this id (scrim grants lists them)")
	who := registerGrantee(fs)
	id, code := parseCanvasArg(fs, args, unshareUsage, stderr)
	if code >= 0 {
		return code
	}
	kind, ref, ok := who.pick(*linkID != "", canvas.GrantLink)
	if !ok {
		return usageError(stderr, "%s", unshareUsage)
	}
	switch kind {
	case canvas.GrantLink:
		ref = *linkID
	case canvas.GrantEveryone:
		ref = canvas.GrantEveryone
	}
	return withHub(*hubFlag, stderr, func(ctx context.Context, hub, token string) error {
		if err := grantclient.Delete(ctx, hub, token, id, kind, ref); err != nil {
			return err
		}
		if kind == canvas.GrantLink {
			outf(stdout, "Revoked share link %s on %s.\n", ref, id)
			return nil
		}
		outf(stdout, "Stopped sharing %s with %s.\n", id, describeGrant(kind, ref))
		return nil
	})
}

// grantee is the "who" flags share and unshare have in common.
type grantee struct {
	everyone *bool
	user     *string
	group    *string
}

func registerGrantee(fs *flag.FlagSet) grantee {
	return grantee{
		everyone: fs.Bool("everyone", false, "everyone who can sign in to the hub"),
		user:     fs.String("user", "", "one person, by email address"),
		group:    fs.String("group", "", "a group, by its name at the identity provider"),
	}
}

// pick returns the one grant the flags name. link is the verb's own link flag.
// It reports false unless exactly one of them was given.
func (g grantee) pick(link bool, linkKind string) (kind, target string, ok bool) {
	n := 0
	if link {
		kind, n = linkKind, n+1
	}
	if *g.everyone {
		kind, n = canvas.GrantEveryone, n+1
	}
	if *g.user != "" {
		kind, target, n = canvas.GrantUser, *g.user, n+1
	}
	if *g.group != "" {
		kind, target, n = canvas.GrantGroup, *g.group, n+1
	}
	return kind, target, n == 1
}

func describeGrant(kind, target string) string {
	if kind == canvas.GrantEveryone {
		return "everyone who can sign in"
	}
	return kind + " " + target
}

func hubURLFlag(fs *flag.FlagSet) *string {
	return fs.String("hub", "", "the hub the canvas is on (default: the only hub with a stored login)")
}

// parseCanvasArg parses args and returns the one positional canvas id. A code
// of 0 or more means stop and exit with it.
func parseCanvasArg(fs *flag.FlagSet, args []string, usage string, stderr io.Writer) (id string, code int) {
	if err := parseArgs(fs, args); err != nil {
		return "", exitForParseErr(err)
	}
	if fs.NArg() != 1 {
		return "", usageError(stderr, "%s", usage)
	}
	id = fs.Arg(0)
	if err := canvas.ValidateID(id); err != nil {
		errOut(stderr, err)
		return "", 2
	}
	return id, -1
}

// withHub resolves the hub and the token this machine uses there, runs fn, and
// turns its error into an exit code.
func withHub(hubFlag string, stderr io.Writer, fn func(ctx context.Context, hub, token string) error) int {
	store, err := openCredStore()
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	hub, tok, err := pickHubToken(store, hubFlag, stderr)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err = fn(ctx, hub, tok.token)
	if errors.Is(err, grantclient.ErrUnauthorized) {
		err = tokenRefused(hub, tok.source)
	}
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	return 0
}
