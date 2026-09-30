//go:build !windows

package daemon

func canSecureDir() bool { return true }
