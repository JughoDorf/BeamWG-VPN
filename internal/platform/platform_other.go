//go:build !linux && !windows

package platform

import (
	"errors"

	"github.com/amnezia-vpn/amneziawg-go/tun"
)

const interfacePrefix = "utun"

var errUnsupported = errors.New("virtual adapters are not supported on this operating system yet")

// CreateTUN is not implemented on this platform.
func CreateTUN(networkID string, mtu int) (tun.Device, error) { return nil, errUnsupported }

// ConfigureInterface is not implemented on this platform.
func ConfigureInterface(dev tun.Device, opt InterfaceOptions) error { return errUnsupported }

// Supported reports whether virtual adapters can be created on this OS.
func Supported() bool { return false }
