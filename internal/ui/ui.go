// Package ui hosts the graphical interface: a web page served on the
// loopback interface, shown in a native WebView2 window with a tray icon on
// Windows and in the default browser elsewhere.
package ui

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/api"
)

// Options of the UI process.
type Options struct {
	// Hidden starts in the tray without opening the window (autostart).
	Hidden bool
	// NoBrowser only prints the address (non-Windows).
	NoBrowser bool
	// Link is an invitation to show once the window opens.
	Link string
}

// Main runs the user interface and returns the process exit code.
func Main(args []string) int {
	var opts Options
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	fs.BoolVar(&opts.Hidden, "hidden", false, "start minimized to the tray")
	fs.BoolVar(&opts.NoBrowser, "no-browser", false, "do not open a browser")
	fs.SetOutput(io.Discard)
	var rest []string
	for _, a := range args {
		if strings.Contains(a, "://") {
			opts.Link = a
		} else {
			rest = append(rest, a)
		}
	}
	if err := fs.Parse(rest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	// Hand over to a running instance if there is one.
	if forwardToRunning(instanceMessage{Link: opts.Link, Show: !opts.Hidden}) {
		return 0
	}
	ln, err := listenInstance()
	if err != nil {
		fmt.Fprintln(os.Stderr, "BeamWG UI:", err)
	}
	client := api.NewClient("")
	sh := newShell()
	srv, err := newServer(client, sh.hooks())
	if err != nil {
		fmt.Fprintln(os.Stderr, "BeamWG UI:", err)
		return 1
	}
	if opts.Link != "" {
		srv.addLink(opts.Link)
	}
	go srv.serve()
	if ln != nil {
		go acceptInstances(ln, func(m instanceMessage) {
			if m.Link != "" {
				srv.addLink(m.Link)
			}
			if m.Show || m.Link != "" {
				sh.show(srv.URL())
			}
		})
	}
	// Networks paused by a previous "Exit" come back with the UI.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Post(ctx, "/api/resume", nil, nil)
	}()
	return sh.run(srv.URL(), opts, func() {
		// On exit: stop the networks unless the user wants them to keep
		// running in the background (this also releases the router ports).
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var st struct {
			Settings struct {
				KeepRunning bool `json:"keep_running"`
			} `json:"settings"`
		}
		if client.Get(ctx, "/api/state", &st) == nil && !st.Settings.KeepRunning {
			_ = client.Post(ctx, "/api/suspend", nil, nil)
		}
		if ln != nil {
			ln.Close()
		}
	})
}

type instanceMessage struct {
	Link string `json:"link,omitempty"`
	Show bool   `json:"show,omitempty"`
}

func forwardToRunning(m instanceMessage) bool {
	beforeForward()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := dialInstance(ctx)
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if err := json.NewEncoder(c).Encode(m); err != nil {
		return false
	}
	var ack struct{ OK bool }
	return json.NewDecoder(c).Decode(&ack) == nil && ack.OK
}

func acceptInstances(ln net.Listener, fn func(instanceMessage)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			var m instanceMessage
			if json.NewDecoder(io.LimitReader(c, 8192)).Decode(&m) != nil {
				return
			}
			json.NewEncoder(c).Encode(map[string]bool{"OK": true})
			fn(m)
		}()
	}
}
