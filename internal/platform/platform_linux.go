//go:build linux

package platform

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/amnezia-vpn/amneziawg-go/tun"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
)

const interfacePrefix = "bwg-"

// CreateTUN creates the virtual adapter for a network.
func CreateTUN(networkID string, mtu int) (tun.Device, error) {
	name := InterfaceName(networkID)
	// A stale interface from a crashed run would make creation fail.
	_ = exec.Command("ip", "link", "del", "dev", name).Run()
	dev, err := tun.CreateTUN(name, mtu)
	if err != nil {
		return nil, fmt.Errorf("create TUN %s: %w (is /dev/net/tun available and are we root?)", name, err)
	}
	return dev, nil
}

func ip(args ...string) error {
	out, err := exec.Command("ip", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ip %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ConfigureInterface assigns the address and brings the adapter up.
func ConfigureInterface(dev tun.Device, opt InterfaceOptions) error {
	name, err := dev.Name()
	if err != nil {
		return err
	}
	bcast := netconf.BroadcastAddr(opt.Address.Masked())
	if err := ip("addr", "replace", opt.Address.String(), "broadcast", bcast.String(), "dev", name); err != nil {
		return err
	}
	if err := ip("link", "set", "dev", name, "mtu", strconv.Itoa(opt.MTU), "up"); err != nil {
		return err
	}
	return nil
}

// Supported reports whether virtual adapters can be created on this OS.
func Supported() bool { return true }
