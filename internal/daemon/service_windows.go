//go:build windows

package daemon

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
	"golang.zx2c4.com/wintun"

	"github.com/jughodorf/beamwg-vpn/internal/platform"
)

// ServiceName is the Windows service name.
const ServiceName = "BeamWG"

type winService struct {
	run func(ctx context.Context) error
}

func (s *winService) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.run(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: 15000}
				cancel()
				select {
				case <-done:
				case <-time.After(20 * time.Second):
				}
				return false, 0
			}
		case err := <-done:
			if err != nil {
				return true, 1
			}
			return false, 0
		}
	}
}

// IsService reports whether the process was started by the service manager.
func IsService() bool {
	ok, _ := svc.IsWindowsService()
	return ok
}

// RunService hands control to the Windows service manager.
func RunService(run func(ctx context.Context) error) error {
	return svc.Run(ServiceName, &winService{run: run})
}

// InstallService registers (or updates) and starts the service.
func InstallService(exe string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	cfg := mgr.Config{
		DisplayName:  "BeamWG VPN",
		Description:  "Виртуальные локальные сети BeamWG (AmneziaWG) для игр и удалённой работы.",
		StartType:    mgr.StartAutomatic,
		ErrorControl: mgr.ErrorNormal,
	}
	s, err := m.OpenService(ServiceName)
	if err == nil {
		_ = stopService(s)
		cur, err := s.Config()
		if err == nil {
			cur.BinaryPathName = `"` + exe + `" service run`
			cur.DisplayName, cur.Description, cur.StartType = cfg.DisplayName, cfg.Description, cfg.StartType
			err = s.UpdateConfig(cur)
		}
		if err != nil {
			s.Close()
			return err
		}
	} else {
		s, err = m.CreateService(ServiceName, exe, cfg, "service", "run")
		if err != nil {
			return err
		}
	}
	defer s.Close()
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 3 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}, 86400)
	return s.Start()
}

func stopService(s *mgr.Service) error {
	st, err := s.Control(svc.Stop)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(25 * time.Second)
	for st.State != svc.Stopped && time.Now().Before(deadline) {
		time.Sleep(300 * time.Millisecond)
		if st, err = s.Query(); err != nil {
			return err
		}
	}
	if st.State != svc.Stopped {
		return errors.New("service did not stop in time")
	}
	return nil
}

// UninstallService stops and deletes the service.
func UninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return nil // not installed
	}
	defer s.Close()
	_ = stopService(s)
	return s.Delete()
}

// ControlService starts or stops the installed service.
func ControlService(start bool) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	if start {
		err := s.Start()
		if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			return nil
		}
		return err
	}
	return stopService(s)
}

// InstallDriver makes sure the Wintun driver is installed by creating and
// removing a temporary adapter (requires administrator rights).
func InstallDriver() error {
	dev, err := platform.CreateTUN("setup0000", 1280)
	if err != nil {
		return err
	}
	return dev.Close()
}

// UninstallDriver removes the Wintun driver if no other application uses it.
func UninstallDriver() error {
	return wintun.Uninstall()
}
