//go:build !unix

package transport

import (
	"context"
	"errors"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
)

// Without unix sockets there is no master connection to share and nowhere
// to serve client tools. Siphon's own client still dials for the Go
// drivers.
const (
	programSupported    = false
	toolSocketSupported = false
)

var errToolSocketUnsupported = errors.New("tool sockets need unix sockets, which this platform's client tools cannot use")

func openProgram(context.Context, *toolkit.Runtime, Options, string, engine.SSHRoute, engine.Address) (engine.Hop, error) {
	return nil, ErrNoSSHProgram
}
