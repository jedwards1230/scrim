// Command scrim is a self-starting daemon that serves agent-authored HTML
// canvases with live reload, viewed by a human in a browser. See CLAUDE.md
// for the architecture.
package main

import (
	"fmt"
	"os"
	"runtime/debug"

	"github.com/jedwards1230/scrim/internal/cli"
	"github.com/jedwards1230/scrim/internal/memlimit"
)

func main() {
	if _, err := memlimit.Apply(os.Getenv, debug.SetMemoryLimit); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "scrim: %v\n", err)
	}
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
