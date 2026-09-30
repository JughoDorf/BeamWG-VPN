//go:build !windows

package daemon

import "os"

// secureDir creates the state directory readable only by its owner.
func secureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}
