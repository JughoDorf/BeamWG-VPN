//go:build windows

package ui

import (
	"context"
	"net"
	"os"
	"strings"

	"github.com/Microsoft/go-winio"
)

// instancePipe is per user so that every logged-on user gets their own UI.
func instancePipe() string {
	u := os.Getenv("USERNAME")
	u = strings.Map(func(r rune) rune {
		if r == '\\' || r == '/' || r == ':' {
			return '_'
		}
		return r
	}, u)
	return `\\.\pipe\BeamWG-UI-` + u
}

func dialInstance(ctx context.Context) (net.Conn, error) {
	return winio.DialPipeContext(ctx, instancePipe())
}

func listenInstance() (net.Listener, error) {
	// The default security descriptor grants access to the creator only.
	return winio.ListenPipe(instancePipe(), nil)
}
