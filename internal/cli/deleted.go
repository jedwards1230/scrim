package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/grantclient"
)

const (
	deletedUsage = "usage: scrim deleted [--hub URL]"
	restoreUsage = "usage: scrim restore <deleted-id> [--id NEW-ID] [--hub URL]"
)

// cmdDeleted implements `scrim deleted`: the canvases deleted from a hub that can
// still be restored.
func cmdDeleted(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("deleted", stderr)
	hubFlag := hubURLFlag(fs)
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	if fs.NArg() != 0 {
		return usageError(stderr, "%s", deletedUsage)
	}
	return withHub(*hubFlag, stderr, func(ctx context.Context, hub, token string) error {
		list, err := apiclient.NewHub(strings.TrimRight(hub, "/"), token).ListDeleted(ctx)
		if err != nil {
			if es := new(apiclient.ErrStatus); errors.As(err, &es) && es.Code == http.StatusNotFound {
				return errors.New("this hub's version does not keep deleted canvases")
			}
			return hubClientErr(err)
		}
		if len(list) == 0 {
			outln(stdout, "no deleted canvases")
		}
		for _, d := range list {
			outf(stdout, "%s\t%s\t%s\trestorable until %s\n", d.DeletedID, d.ID, cmp.Or(d.Title, "-"), d.RestorableUntil.Local().Format(time.DateTime))
		}
		return nil
	})
}

// cmdRestore implements `scrim restore`. stdout is exactly the canvas's URL.
func cmdRestore(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("restore", stderr)
	hubFlag := hubURLFlag(fs)
	newID := fs.String("id", "", "restore it as this canvas `id`, for when another canvas has its old one (default: the id it had)")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return usageError(stderr, "%s", restoreUsage)
	}
	if *newID != "" {
		if err := canvas.ValidateID(*newID); err != nil {
			errOut(stderr, err)
			return 2
		}
	}
	return withHub(*hubFlag, stderr, func(ctx context.Context, hub, token string) error {
		hub = strings.TrimRight(hub, "/")
		info, err := apiclient.NewHub(hub, token).RestoreDeleted(ctx, fs.Arg(0), *newID)
		if err != nil {
			return hubClientErr(err)
		}
		outf(stdout, "%s/c/%s/\n", hub, info.ID)
		outf(stderr, "Restored %s. Its share links are off; make a new one with: scrim share %s --link --hub %s\n", info.ID, info.ID, hub)
		return nil
	})
}

// hubClientErr says what the hub said, and lets withHub say what to do about a
// token it refused.
func hubClientErr(err error) error {
	es := new(apiclient.ErrStatus)
	if !errors.As(err, &es) {
		return err
	}
	if es.Code == http.StatusUnauthorized {
		return grantclient.ErrUnauthorized
	}
	var body struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(es.Body), &body) == nil && body.Error != "" {
		return errors.New(body.Error)
	}
	return err
}
