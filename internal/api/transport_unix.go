//go:build !windows

package api

import (
	"context"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
)

// DefaultAddr is the Unix socket of the service.
func DefaultAddr() string {
	if v := os.Getenv("BEAMWG_SOCKET"); v != "" {
		return v
	}
	return "/run/beamwg/beamwg.sock"
}

// Listen creates the service socket. It is accessible to root and to the
// members of the "beamwg" group, if such a group exists.
func Listen(addr string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(addr), 0o755); err != nil {
		return nil, err
	}
	os.Remove(addr)
	ln, err := net.Listen("unix", addr)
	if err != nil {
		return nil, err
	}
	mode := os.FileMode(0o600)
	if g, err := user.LookupGroup("beamwg"); err == nil {
		if gid, err := strconv.Atoi(g.Gid); err == nil && os.Chown(addr, 0, gid) == nil {
			mode = 0o660
		}
	}
	if err := os.Chmod(addr, mode); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// Dial connects to the service.
func Dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}
