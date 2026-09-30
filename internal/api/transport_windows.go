//go:build windows

package api

import (
	"context"
	"net"
	"os"

	"github.com/Microsoft/go-winio"
)

// DefaultAddr is the named pipe of the service.
func DefaultAddr() string {
	if v := os.Getenv("BEAMWG_PIPE"); v != "" {
		return v
	}
	return `\\.\pipe\BeamWG`
}

// pipeSDDL grants full access to SYSTEM and administrators and read/write
// access to interactively logged-on users (the UI runs without elevation).
const pipeSDDL = "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GRGW;;;IU)"

// Listen creates the service pipe.
func Listen(addr string) (net.Listener, error) {
	return winio.ListenPipe(addr, &winio.PipeConfig{
		SecurityDescriptor: pipeSDDL,
		InputBufferSize:    64 << 10,
		OutputBufferSize:   64 << 10,
	})
}

// Dial connects to the service.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, addr)
}
