package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/jedwards1230/scrim/internal/apiclient"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/daemon"
	"github.com/jedwards1230/scrim/internal/filepost"
	"github.com/jedwards1230/scrim/internal/pushclient"
)

const (
	// maxPostBytes is the largest file `scrim post` takes: what a hub accepts
	// for a whole canvas (server.maxPushBytes).
	maxPostBytes = 50 * 1024 * 1024
	// stdinName is what content from stdin is called without --name.
	stdinName = "stdin.txt"
)

const postUsage = "usage: scrim post <file|-> [--name N] [--title T] [--id ID] [--local | --to URL [--token TOKEN] [--expected-version VERSION]]"

// postRequest is one file to post.
type postRequest struct {
	id      string
	name    string
	title   string // "" keeps an existing canvas's title
	content []byte
	// expected is the hub version the caller reviewed, "" for none.
	expected string
}

// cmdPost implements `scrim post <file|->`: it puts one file in a canvas of its
// own, which then opens as that file's rendered page, and prints the canvas's
// URL. With --to the canvas is made on a hub, with the same tokens as `scrim
// push`, and nothing is kept locally.
//
// Posting the same file again updates the same canvas, and open tabs reload.
// See postTarget for how the id is chosen and filepost.CheckUpdate for when an
// existing canvas is refused. It never launches a browser.
func cmdPost(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFlagSet("post", stderr)
	cf := registerCommonFlags(fs)
	name := fs.String("name", "", "file name to show and to pick the language by (default: the file's own; "+stdinName+" for -)")
	title := fs.String("title", "", "canvas title (default: the file name, or the title it already has)")
	id := fs.String("id", "", "canvas id (default: derived from the file name and path, so the same file updates the same canvas)")
	to := fs.String("to", "", "post to the hub at this base URL instead of the local daemon (default: the hub scrim config set publish hub chose, if any)")
	local := fs.Bool("local", false, "post to the local daemon, whatever scrim config says")
	token := fs.String("token", "", "hub bearer token for --to; overrides SCRIM_PUSH_TOKEN and the stored login (see `scrim push --help`)")
	expected := fs.String("expected-version", "", "with --to: unquoted version of the hub canvas you reviewed (required to update one that has Editor grants)")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	pos := fs.Args()
	if len(pos) != 1 || pos[0] == "" {
		return usageError(stderr, postUsage)
	}
	if *local && *to != "" {
		return usageError(stderr, postUsage+" (--local and --to exclude each other)")
	}
	fromSetting := *to == ""
	hub, err := publishTarget(*to, *local)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	*to = hub
	tokenSet := false
	fs.Visit(func(f *flag.Flag) { tokenSet = tokenSet || f.Name == "token" })
	if tokenSet && *to == "" {
		return usageError(stderr, postUsage+" (--token needs --to)")
	}

	if *expected != "" && *to == "" {
		return usageError(stderr, postUsage+" (--expected-version needs --to)")
	}

	req, err := postTarget(pos[0], *name, *id)
	if err != nil {
		errOut(stderr, err)
		return 2
	}
	req.title, req.expected = *title, *expected

	// Read before catching signals, so Ctrl-C still ends a wait on stdin.
	if req.content, err = readPost(pos[0], stdin); err != nil {
		errOut(stderr, err)
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if *to == "" {
		err = postLocal(ctx, cf, req, stdout)
	} else {
		var tok hubToken
		if tok, err = resolveHubToken(*to, *token, tokenSet, ambientToken(*to, fromSetting && !tokenSet, stderr), stderr); err == nil {
			if tok.token == "" {
				err = fmt.Errorf("no token for %s: run `scrim login --hub %s` to post as yourself, or pass --token / set %s", *to, *to, hubTokenEnv)
			} else {
				err = postHub(ctx, *to, tok.token, req, stdout, stderr)
			}
		}
	}
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	return 0
}

// postTarget settles a post's file name and canvas id. Without an explicit id:
//
//   - a regular file gets one from its name plus a hash of this host and its
//     absolute path;
//   - stdin with a --name gets one from that name plus the host and working
//     directory, so a repeated `make 2>&1 | scrim post - --name make.log`
//     keeps updating one page;
//   - anything else (unnamed stdin, a pipe) is new each time.
func postTarget(arg, name, id string) (postRequest, error) {
	source := ""
	if arg == "-" {
		if name != "" {
			source = name
		} else {
			name = stdinName
		}
	} else {
		fi, err := os.Stat(arg)
		if err != nil {
			return postRequest{}, err
		}
		if fi.IsDir() {
			return postRequest{}, fmt.Errorf("%s is a directory; scrim post takes one file (use scrim push for a whole canvas)", arg)
		}
		if fi.Mode().IsRegular() {
			source = arg
		}
		if name == "" {
			name = filepath.Base(arg)
		}
	}
	if err := filepost.CheckName(name); err != nil {
		return postRequest{}, fmt.Errorf("%w (see --name)", err)
	}
	if id == "" {
		var err error
		if source == "" {
			id, err = filepost.NewID(name)
		} else {
			var abs, host string
			if abs, err = filepath.Abs(source); err == nil {
				host, err = os.Hostname()
			}
			id = filepost.StableID(name, host+"\x00"+abs)
		}
		if err != nil {
			return postRequest{}, err
		}
	}
	if err := canvas.ValidateID(id); err != nil {
		return postRequest{}, err
	}
	return postRequest{id: id, name: name}, nil
}

func readPost(arg string, stdin io.Reader) ([]byte, error) {
	r := stdin
	if arg != "-" {
		f, err := os.Open(arg) //nolint:gosec // the file the user asked to post
		if err != nil {
			return nil, err
		}
		defer f.Close() //nolint:errcheck // read-only handle, close error not actionable
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, maxPostBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", arg, err)
	}
	if len(data) > maxPostBytes {
		return nil, fmt.Errorf("%s is over the %d MiB limit for one post", arg, maxPostBytes/(1024*1024))
	}
	return data, nil
}

// postLocal posts to the local daemon, starting it if needed.
func postLocal(ctx context.Context, cf *commonFlags, req postRequest, stdout io.Writer) error {
	cfg := cf.toConfig()
	st, err := daemon.Ensure(cfg)
	if err != nil {
		return err
	}
	client := apiclient.NewWithToken(fmt.Sprintf("http://%s:%d", st.Host, st.Port), st.Token)

	release, err := filepost.Lock(ctx, cfg.Dir)
	if err != nil {
		return err
	}
	defer release()
	title, desc, icon := req.title, "", ""
	if canvas.Exists(cfg.CanvasesDir(), req.id) {
		files, err := canvas.Files(cfg.CanvasesDir(), req.id)
		if err != nil {
			return err
		}
		names := make([]string, len(files))
		for i, f := range files {
			names[i] = f.Path
		}
		if err := filepost.CheckUpdate(req.id, req.name, names); err != nil {
			return err
		}
		info, err := canvas.Get(cfg.CanvasesDir(), cfg.MetaDir(), req.id)
		if err != nil {
			return err
		}
		// Creating it again replaces all three, so carry over what was there.
		desc, icon = info.Description, info.Icon
		if title == "" {
			title = info.Title
		}
	}
	if title == "" {
		title = req.name
	}
	info, err := client.CreateCanvas(ctx, req.id, title, desc, icon)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(info.Dir, req.name), req.content); err != nil {
		return fmt.Errorf("writing the file into canvas %s: %w", req.id, err)
	}
	printURLLines(stdout, urlLines(st.Host, info.URL))
	return nil
}

// writeFileAtomic replaces target in one step, so an open tab reloads once and
// never sees half a file. The temp file's leading dot keeps it from being
// served.
func writeFileAtomic(target string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".scrim-post-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // already renamed away on success
	_, err = tmp.Write(content)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil { //nolint:gosec // same mode as any canvas file
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// postHub posts to a hub in one request, so there is nothing to clean up when
// it fails. The hub decides who may post, whether that needs a reviewed
// version, and whether the canvas holds something else. This client looks
// nothing up first: the answer could be out of date by the time the post
// arrives, and some hubs let a device write that may not read.
func postHub(ctx context.Context, hubURL, token string, req postRequest, stdout, stderr io.Writer) error {
	res, err := pushclient.Post(ctx, hubURL, req.id, token, req.name, req.content, req.title, req.expected)
	if err != nil {
		return fmt.Errorf("posting %s to canvas %s: %w", req.name, req.id, err)
	}
	outln(stdout, res.URL)
	reportOwnership(stderr, hubURL, res, "")
	return nil
}
