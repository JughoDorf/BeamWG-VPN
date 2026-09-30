//go:build !windows

package ui

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
)

// shell shows the interface in the default browser.
type shell struct {
	quit chan struct{}
}

func newShell() *shell { return &shell{quit: make(chan struct{})} }

func beforeForward() {}

func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}

func (s *shell) hooks() Hooks {
	return Hooks{
		Quit: func() {
			select {
			case <-s.quit:
			default:
				close(s.quit)
			}
		},
		OpenURL: openBrowser,
	}
}

func (s *shell) show(u string) {
	_ = openBrowser(u)
}

func (s *shell) run(u string, opts Options, onExit func()) int {
	fmt.Println("BeamWG: интерфейс доступен по адресу", u)
	if !opts.NoBrowser && !opts.Hidden {
		if err := openBrowser(u); err != nil {
			fmt.Println("Откройте адрес в браузере вручную.")
		}
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sig:
	case <-s.quit:
	}
	onExit()
	return 0
}
