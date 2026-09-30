package daemon

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/api"
)

// Serve runs the daemon and its control API until ctx is cancelled, then
// disconnects every network.
func Serve(ctx context.Context, d *Daemon, addr string) error {
	if addr == "" {
		addr = api.DefaultAddr()
	}
	ln, err := api.Listen(addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: d.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	d.logf("control API listening on %s", addr)
	d.Start()
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	srv.Close()
	d.Shutdown()
	d.logs.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}
