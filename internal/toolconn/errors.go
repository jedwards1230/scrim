package toolconn

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
)

// Why a tool connection can't be used. Each is safe to show and to log.
var (
	// ErrUnknown is a server the operator didn't list, or one with no sign-in
	// where a login was asked for.
	ErrUnknown = errors.New("there is no such tool server")
	// ErrNoKey is a browser without its half of the key: it signed in before the
	// hub had tool servers, or lost the cookie.
	ErrNoKey = errors.New("this browser has to sign in to the hub again first")
	// ErrNotConnected is a server the person has no login for in this browser.
	ErrNotConnected = errors.New("not connected")
	// ErrReconnect is a login that is over, or that this browser can't open.
	ErrReconnect = errors.New("the login ended: connect again")
	// ErrEnded is work that was stopped because the connection, the session or
	// the account ended meanwhile.
	ErrEnded = errors.New("access ended")
	// ErrStore is a grant store the hub can't use.
	ErrStore = errors.New("tool connections are unavailable")
	// ErrBusy is a session that already has the hub doing too much.
	ErrBusy = errors.New("too many requests at once: try again shortly")
	// ErrFlow is a sign-in that can't be finished: it is unknown, used, too old
	// or another browser's.
	ErrFlow = errors.New("this sign-in is no longer valid")
	// ErrDenied is a person who didn't allow the login, or a server that didn't.
	ErrDenied = errors.New("the server did not allow the login")
	// ErrNoAccess is a login the server doesn't allow to use the tool, or that it
	// doesn't show it to.
	ErrNoAccess = errors.New("it does not allow this login to do that")
	// ErrNotReadOnly is a tool its server doesn't mark as only reading.
	ErrNotReadOnly = errors.New("the server does not mark this tool as read-only")
	// ErrConfirmation is a tool call that needs an explicit, one-time approval.
	ErrConfirmation = errors.New("confirm this call to use the tool")
	// ErrInvalid is malformed registry input from a browser.
	ErrInvalid = errors.New("invalid tool server or tool settings")
	// ErrConflict is an alias already in the account or the operator's catalog.
	ErrConflict = errors.New("this tool server name is already in use")
	// ErrSettingsChanged prevents one browser tab from applying an old control.
	ErrSettingsChanged = errors.New("tool connection settings changed: reload the page")
)

// ToolError is a tool that ran and said it failed.
type ToolError struct {
	// Detail is the tool's own text, if it gave any. It isn't in Error, because
	// it can hold what the tool read.
	Detail string
}

func (*ToolError) Error() string { return "the tool reported an error" }

// Fault is a tool server, or its authorization server, that did something the
// hub can't work with or didn't answer. Its text is always one written here.
type Fault struct {
	text string
	// gap marks something a server's issuer lacks, which trying again or other
	// settings don't change.
	gap bool
}

func (f *Fault) Error() string { return f.text }

func fault(text string) error { return &Fault{text: text} }

func gap(text string) error { return &Fault{text: text, gap: true} }

// reasons are the refusals of this package's own HTTP client. They come back
// inside other errors, which can hold addresses and so are never passed on.
var (
	errOffHost  = fault("it pointed to another host")
	errRedirect = fault("it redirected: list its final address")
	errTooLarge = fault("its answer was too large")
	errTimeout  = fault("it did not answer in time")

	// errUndescribed is a server that has nothing where its metadata would be.
	errUndescribed = fault("it does not describe its sign-in for this address")
)

// IsTooLarge and IsTimeout tell two Faults apart from the others.
func IsTooLarge(err error) bool { return errors.Is(err, errTooLarge) }

// IsTimeout is documented with IsTooLarge.
func IsTimeout(err error) bool { return errors.Is(err, errTimeout) }

// reach says why a request failed, without its address or any text a server
// sent.
func reach(err error) error {
	var known *Fault
	var failed *ToolError
	var timeout net.Error
	var cert *tls.CertificateVerificationError
	switch {
	case errors.As(err, &known):
		return known
	case errors.Is(err, ErrNoAccess), errors.Is(err, ErrNotReadOnly), errors.Is(err, ErrConfirmation),
		errors.Is(err, ErrStore), errors.Is(err, ErrEnded), errors.Is(err, ErrBusy):
		return err
	case errors.As(err, &failed):
		return failed
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return errTimeout
	case errors.As(err, &cert):
		return fault("its certificate is not valid")
	default:
		return fault("it could not be reached or did not answer as expected")
	}
}
