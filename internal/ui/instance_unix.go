//go:build !windows

package ui

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

func instancePath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, fmt.Sprintf("beamwg-ui-%d.sock", os.Getuid()))
}

func dialInstance(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", instancePath())
}

func listenInstance() (net.Listener, error) {
	p := instancePath()
	os.Remove(p)
	ln, err := net.Listen("unix", p)
	if err != nil {
		return nil, err
	}
	os.Chmod(p, 0o600)
	return ln, nil
}
