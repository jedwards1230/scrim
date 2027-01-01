package server

import (
	"github.com/jedwards1230/scrim/internal/account"
	"github.com/jedwards1230/scrim/internal/agentconn"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/principal"
	"github.com/jedwards1230/scrim/internal/session"
	"github.com/jedwards1230/scrim/internal/toolconn"
)

// hubFiles are the files a hub keeps directly in its meta directory, beside
// each canvas's <id>.json. NewHub reserves them (canvas.ReserveFiles), so none
// of their names can be a canvas's, on every hub: a store that is off today can
// be turned on later. A new store there is added here, unless no canvas id can
// spell its file name, like pinLedgerFile (TestHubFilesAreReserved).
var hubFiles = []string{
	account.FileName,
	agentconn.FileName,
	device.FileName,
	principal.FileName,
	session.FileName,
	toolconn.FileName,
	toolconn.RegistryFileName,
}

// reservedNameFailure is what a migration says of a canvas directory with a
// reserved name, which it leaves alone.
const reservedNameFailure = "the canvas's name is reserved for one of the hub's own files; left unchanged"
