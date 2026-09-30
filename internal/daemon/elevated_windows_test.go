//go:build windows

package daemon

import "golang.org/x/sys/windows"

// canSecureDir reports whether the test may create a state directory: it is
// restricted to SYSTEM and Administrators, so the test needs elevation.
func canSecureDir() bool { return windows.GetCurrentProcessToken().IsElevated() }
