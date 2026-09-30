package daemon

import (
	"testing"

	"github.com/jughodorf/beamwg-vpn/internal/logring"
)

// Closing the application pauses the networks; the pause must survive a
// restart of the service (reboot) until the application is opened again.
func TestSuspendSurvivesRestart(t *testing.T) {
	if !canSecureDir() {
		t.Skip("the state directory is restricted to administrators; run elevated")
	}
	dir := t.TempDir()
	d, err := New(dir, logring.New(100))
	if err != nil {
		t.Fatal(err)
	}
	if d.suspended {
		t.Fatal("new state is suspended")
	}
	d.Suspend()

	d2, err := New(dir, logring.New(100))
	if err != nil {
		t.Fatal(err)
	}
	if !d2.suspended {
		t.Fatal("suspension lost after restart")
	}
	d2.Resume()

	d3, err := New(dir, logring.New(100))
	if err != nil {
		t.Fatal(err)
	}
	if d3.suspended {
		t.Fatal("resume not persisted")
	}
}
