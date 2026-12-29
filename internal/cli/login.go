package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jedwards1230/scrim/internal/credstore"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/loginclient"
)

// loginTimeout bounds how long `scrim login` waits for the browser sign-in.
const loginTimeout = 5 * time.Minute

// stdin is where --token-stdin reads from; a variable so tests can feed it.
var stdin io.Reader = os.Stdin

// cmdLogin implements `scrim login --hub URL [--name NAME] [--no-browser]
// [--token-stdin] [--keep-old]`: it makes this machine a device of the person signing in,
// and stores that device's token for the hub (see internal/credstore).
//
// Two ways in. By default it runs the browser flow: a loopback listener plus
// PKCE, the hub's confirmation page, a fresh sign-in at the hub's identity
// provider, and a code exchanged for the device token (internal/loginclient).
// --token-stdin is for SSH and other headless sessions: it reads a token minted
// on the hub's Devices & access page from stdin and checks it with the hub
// before storing it.
func cmdLogin(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("login", stderr)
	hubURL := fs.String("hub", "", "REQUIRED: the hub's base URL, e.g. https://scrim.example")
	name := fs.String("name", "", "name for this device on the hub's Devices page (default: \"<hostname> scrim cli\")")
	noBrowser := fs.Bool("no-browser", false, "print the sign-in URL instead of opening a browser")
	tokenStdin := fs.Bool("token-stdin", false, "read a device token minted on the hub's Devices & access page from stdin instead of signing in through a browser (for SSH and headless sessions)")
	keepOld := fs.Bool("keep-old", false, "keep the device of this machine's earlier login to the hub active instead of revoking it")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	if fs.NArg() != 0 || *hubURL == "" {
		return usageError(stderr, "usage: scrim login --hub URL [--name NAME] [--no-browser] [--token-stdin] [--keep-old]")
	}
	hub, err := credstore.NormalizeHubURL(*hubURL)
	if err != nil {
		errOut(stderr, err)
		return 2
	}
	if hubBearerInsecure(hub) {
		warn(stderr, "the hub URL is plain http to a non-loopback host; the device token will travel unencrypted. Prefer https")
	}
	store, err := openCredStore()
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	// Refuse up front on a store that cannot be written (a loosened file
	// mode, a directory it cannot create or write), before the person signs
	// in and a device is minted for a credential that could not be kept.
	if err := store.CheckWritable(); err != nil {
		errOut(stderr, err)
		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var cred credstore.Credential
	if *tokenStdin {
		cred, err = loginWithStdinToken(ctx, hub)
	} else {
		cred, err = loginWithBrowser(ctx, hub, deviceName(*name), *noBrowser, stderr)
	}
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	old, replaced, err := store.Put(hub, cred)
	if err != nil {
		errOut(stderr, fmt.Errorf("signed in, but storing the credential failed: %w", err))
		discardDevice(ctx, hub, cred, *tokenStdin, stderr)
		return 1
	}

	outf(stdout, "Logged in to %s as %s (device %q).\n", hub, printable(cred.Account), cred.DeviceName)
	if !cred.DeviceExpiry.IsZero() {
		outf(stdout, "The device stops working if unused for 90 days, and by %s at the latest.\n", cred.DeviceExpiry.Local().Format("2006-01-02"))
	}
	outf(stdout, "Credential stored in %s.\n", store.Path())
	if s, err := loadSettings(); err == nil && s.PublishHub == "" {
		outf(stdout, "To send new canvases to this hub by default: scrim config set publish hub --hub %s\n", hub)
	}
	if replaced {
		retireOldDevice(ctx, hub, old, cred, *keepOld, stderr)
	}
	if os.Getenv(hubTokenEnv) != "" {
		warn(stderr, hubTokenEnv+" is set in this shell and takes precedence over the stored login; unset it to push as yourself")
	}
	return 0
}

// revokeTimeout bounds revoking a device a login leaves behind. It runs after
// the login itself is settled, so an unreachable hub must not hold that up.
const revokeTimeout = 10 * time.Second

// revoke ends the device token belongs to, even if ctx was cancelled (Ctrl-C).
func revoke(ctx context.Context, hub, token string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	err := loginclient.Logout(ctx, hub, token)
	if errors.Is(err, loginclient.ErrUnauthorized) {
		return nil // already revoked or expired
	}
	return err
}

// retireOldDevice deals with the device whose credential a login just replaced.
// Nothing has its token any more, so one that an earlier browser login made is
// revoked. A token the person supplied may be in use elsewhere, and an entry
// from an older scrim doesn't say which it was, so those only get a note. The
// login has succeeded either way.
func retireOldDevice(ctx context.Context, hub string, old, cred credstore.Credential, keep bool, stderr io.Writer) {
	if old.Token == cred.Token || (old.DeviceID != "" && old.DeviceID == cred.DeviceID) {
		return
	}
	if keep || old.Source != credstore.SourceBrowser {
		outf(stderr, "note: this replaced an earlier login (device %q), which is still active on the hub; revoke it at %s/tokens if nothing else uses it\n", old.DeviceName, hub)
		return
	}
	if err := revoke(ctx, hub, old.Token); err != nil {
		warn(stderr, fmt.Sprintf("could not revoke this machine's earlier login (%v). It is still active on the hub: revoke device %q at %s/tokens", err, old.DeviceName, hub))
		return
	}
	outf(stderr, "Revoked this machine's earlier login (device %q). Restart any scrim mcp that was already running, so it uses the new one.\n", old.DeviceName)
}

// discardDevice deals with a device that was signed in but could not be
// stored, so it does not linger on the hub with no way to log it out. A
// device this login minted is revoked on the hub; failing that, the person is
// told which device to revoke from the Devices page. A --token-stdin token
// came from the person, who may still be using it elsewhere, so it is left
// alone.
func discardDevice(ctx context.Context, hub string, cred credstore.Credential, fromStdin bool, stderr io.Writer) {
	if fromStdin {
		return
	}
	if err := revoke(ctx, hub, cred.Token); err == nil {
		outf(stderr, "The device %q this login created has been revoked on the hub; nothing was left behind.\n", cred.DeviceName)
		return
	}
	warn(stderr, fmt.Sprintf("the device %q this login created is still active on the hub; revoke it at %s/tokens", cred.DeviceName, hub))
}

// deviceName is the device's name on the hub: the --name flag, or this
// machine's hostname plus "scrim cli".
func deviceName(flagVal string) string {
	if n := strings.TrimSpace(flagVal); n != "" {
		return n
	}
	const kind = "scrim cli"
	host, err := os.Hostname()
	if err != nil || host == "" {
		return kind
	}
	if name, err := device.CleanName(host + " " + kind); err == nil {
		return name
	}
	return kind
}

// loginWithBrowser runs the loopback + PKCE flow.
func loginWithBrowser(ctx context.Context, hub, name string, noBrowser bool, stderr io.Writer) (credstore.Credential, error) {
	flow, err := loginclient.Begin(hub, name)
	if err != nil {
		return credstore.Credential{}, err
	}
	defer func() { _ = flow.Close() }()

	outf(stderr, "To sign in, open this URL in a browser on this computer:\n\n  %s\n\n", flow.AuthURL())
	if !noBrowser {
		if err := launchBrowser(flow.AuthURL()); err != nil {
			outf(stderr, "notice: could not open a browser automatically (%v); open the URL above\n", err)
		}
	}
	outf(stderr, "Waiting for the sign-in to finish (Ctrl-C to cancel)...\n")

	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	login, err := flow.Wait(ctx)
	if err != nil {
		return credstore.Credential{}, err
	}
	cred := credstore.Credential{
		Token:      login.Token,
		DeviceID:   login.Device.ID,
		DeviceName: login.Device.Name,
		Account:    login.Account.Email,
		Subject:    login.Account.Subject,
		Source:     credstore.SourceBrowser,
		LoggedInAt: time.Now().UTC(),
	}
	if login.Device.ExpiresAt != nil {
		cred.DeviceExpiry = *login.Device.ExpiresAt
	}
	return cred, nil
}

// loginWithStdinToken reads a token from stdin and has the hub vouch for it
// before it is stored: a mistyped or revoked token is refused here rather than
// on the first push, and the admin push token -- no person's device -- is
// refused outright.
func loginWithStdinToken(ctx context.Context, hub string) (credstore.Credential, error) {
	line, err := bufio.NewReader(io.LimitReader(stdin, 64*1024)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return credstore.Credential{}, fmt.Errorf("reading the token from stdin: %w", err)
	}
	token := strings.TrimSpace(line)
	if token == "" {
		return credstore.Credential{}, errors.New("no token on stdin; mint one on the hub's Devices & access page (<hub>/tokens) and pipe it in")
	}
	id, err := loginclient.Whoami(ctx, hub, token)
	if err != nil {
		return credstore.Credential{}, fmt.Errorf("checking the token with %s: %w", hub, err)
	}
	if id.Kind != "device" || id.Account == nil || id.Device == nil {
		return credstore.Credential{}, errors.New("that is the hub's admin push token, not a device token; scrim login stores device tokens only (mint one at <hub>/tokens)")
	}
	cred := credstore.Credential{
		Token:      token,
		DeviceID:   id.Device.ID,
		DeviceName: id.Device.Name,
		Account:    id.Account.Email,
		Subject:    id.Account.Subject,
		LoggedInAt: time.Now().UTC(),
	}
	if id.Device.ExpiresAt != nil {
		cred.DeviceExpiry = *id.Device.ExpiresAt
	}
	return cred, nil
}

// pickStoredHub resolves the hub a verb with an optional --hub acts on: --hub when given,
// otherwise the only hub with a stored login.
func pickStoredHub(store *credstore.Store, flagVal string) (string, error) {
	if flagVal != "" {
		return credstore.NormalizeHubURL(flagVal)
	}
	hubs, err := store.Hubs()
	if err != nil {
		return "", err
	}
	switch len(hubs) {
	case 0:
		return "", errors.New("not logged in to any hub; run scrim login --hub URL")
	case 1:
		return hubs[0], nil
	default:
		return "", fmt.Errorf("logged in to %d hubs (%s); pick one with --hub", len(hubs), strings.Join(hubs, ", "))
	}
}

// pickHubToken resolves the hub a verb acts on (pickStoredHub) and the token
// this machine sends there: SCRIM_PUSH_TOKEN if set, else the stored login.
func pickHubToken(store *credstore.Store, hubFlag string, stderr io.Writer) (string, hubToken, error) {
	hub, err := pickStoredHub(store, hubFlag)
	if err != nil {
		return "", hubToken{}, err
	}
	tok, err := resolveHubToken(hub, "", false, os.Getenv(hubTokenEnv), stderr)
	if err != nil {
		return "", hubToken{}, err
	}
	if tok.token == "" {
		return "", hubToken{}, fmt.Errorf("not logged in to %s; run scrim login --hub %s", hub, hub)
	}
	return hub, tok, nil
}

// tokenRefused says what to do about a token the hub answered 401 to.
func tokenRefused(hub string, source tokenSource) error {
	if source == sourceStore {
		return fmt.Errorf("the hub no longer accepts this machine's login (revoked or expired); run scrim login --hub %s", hub)
	}
	return fmt.Errorf("the hub does not accept the %s token", hubTokenEnv)
}

// cmdLogout implements `scrim logout [--hub URL]`: revoke this machine's
// device on the hub where the hub can be reached, and remove the stored
// credential whether or not it could. The output says which happened, since a
// device the hub never heard about stays usable by anyone holding its token
// until it expires or is revoked from the Devices page.
func cmdLogout(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("logout", stderr)
	hubURL := fs.String("hub", "", "the hub to log out of (default: the only hub with a stored login)")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	if fs.NArg() != 0 {
		return usageError(stderr, "usage: scrim logout [--hub URL]")
	}
	store, err := openCredStore()
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	hub, err := pickStoredHub(store, *hubURL)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	cred, ok, err := store.Get(hub)
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	if !ok {
		errOut(stderr, fmt.Errorf("not logged in to %s", hub))
		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	remoteErr := loginclient.Logout(ctx, hub, cred.Token)

	if _, err := store.Delete(hub, cred.Token); err != nil {
		errOut(stderr, fmt.Errorf("removing the stored credential: %w", err))
		return 1
	}
	switch {
	case remoteErr == nil:
		outf(stdout, "Logged out of %s: device %q revoked on the hub and removed from this machine.\n", hub, cred.DeviceName)
	case errors.Is(remoteErr, loginclient.ErrUnauthorized):
		outf(stdout, "Logged out of %s: removed from this machine. The hub already refused the token (revoked or expired), so there was nothing to revoke there.\n", hub)
	default:
		outf(stdout, "Logged out of %s locally: the credential was removed from this machine.\n", hub)
		warn(stderr, fmt.Sprintf("could not revoke the device on the hub (%v). It is still active there: revoke %q at %s/tokens", remoteErr, cred.DeviceName, hub))
	}
	if forgottenPublishHub(hub) {
		warn(stderr, fmt.Sprintf("scrim is still set to publish to %s, so add, post, link and scrim mcp fail until you log in again; "+
			"to keep canvases on this machine instead: scrim config set publish local", hub))
	}
	return 0
}

// cmdWhoami implements `scrim whoami [--hub URL]`: which hub, which account,
// which device, and when it expires -- as the hub sees the token this machine
// would push with (SCRIM_PUSH_TOKEN if set, else the stored login).
func cmdWhoami(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("whoami", stderr)
	hubURL := fs.String("hub", "", "the hub to ask (default: the only hub with a stored login)")
	if err := parseArgs(fs, args); err != nil {
		return exitForParseErr(err)
	}
	if fs.NArg() != 0 {
		return usageError(stderr, "usage: scrim whoami [--hub URL]")
	}
	store, err := openCredStore()
	if err != nil {
		errOut(stderr, err)
		return 1
	}
	hub, tok, err := pickHubToken(store, *hubURL, stderr)
	if err != nil {
		errOut(stderr, err)
		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	id, err := loginclient.Whoami(ctx, hub, tok.token)
	if errors.Is(err, loginclient.ErrUnauthorized) {
		errOut(stderr, tokenRefused(hub, tok.source))
		return 1
	}
	if err != nil {
		errOut(stderr, err)
		if tok.source == sourceStore {
			printStoredLogin(stdout, store, hub)
		}
		return 1
	}

	outf(stdout, "hub:     %s (%s)\n", hub, id.HubMode)
	if id.Kind != "device" || id.Account == nil || id.Device == nil {
		outf(stdout, "token:   the hub's admin push token (no person, no device) from %s\n", tok.source)
		return 0
	}
	account := id.Account.Email
	if id.Account.Subject != "" {
		account += " (sub " + id.Account.Subject + ")"
	}
	outf(stdout, "account: %s\n", printable(account))
	outf(stdout, "device:  %s (id %s)\n", printable(id.Device.Name), printable(id.Device.ID))
	if id.Device.ExpiresAt != nil {
		outf(stdout, "expires: %s\n", id.Device.ExpiresAt.Local().Format(time.RFC3339))
	}
	outf(stdout, "source:  %s\n", sourceLabel(tok.source))
	return 0
}

// printStoredLogin shows what `scrim login` recorded for hub, for when the hub
// cannot be asked: it is what the login was, not what the hub says now.
func printStoredLogin(stdout io.Writer, store *credstore.Store, hub string) {
	cred, ok, err := store.Get(hub)
	if err != nil || !ok {
		return
	}
	outf(stdout, "hub:     %s (unreachable; showing the stored login, not the hub's current view)\n", hub)
	outf(stdout, "account: %s\n", printable(cred.Account))
	outf(stdout, "device:  %s (id %s)\n", printable(cred.DeviceName), printable(cred.DeviceID))
	if !cred.DeviceExpiry.IsZero() {
		outf(stdout, "expires: by %s at the latest\n", cred.DeviceExpiry.Local().Format(time.RFC3339))
	}
}

// sourceLabel says where a token came from in words.
func sourceLabel(s tokenSource) string {
	switch s {
	case sourceEnv:
		return hubTokenEnv
	case sourceStore:
		return "stored login (scrim login)"
	default:
		return "flag"
	}
}
