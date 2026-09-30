//go:build !windows

package daemon

import (
	"context"
	"errors"
)

// ServiceName is the service name.
const ServiceName = "beamwg"

var errNotWindows = errors.New("only available on Windows; use systemd (see packaging/linux/beamwg.service)")

// IsService reports whether the process runs under the Windows SCM.
func IsService() bool { return false }

// RunService is Windows only.
func RunService(run func(ctx context.Context) error) error { return errNotWindows }

// InstallService is Windows only.
func InstallService(exe string) error { return errNotWindows }

// UninstallService is Windows only.
func UninstallService() error { return errNotWindows }

// StartService is Windows only.
func StartService(exe string) error { return errNotWindows }

// StopService is Windows only.
func StopService() error { return errNotWindows }

// InstallDriver is Windows only.
func InstallDriver() error { return errNotWindows }

// UninstallDriver is Windows only.
func UninstallDriver() error { return errNotWindows }
