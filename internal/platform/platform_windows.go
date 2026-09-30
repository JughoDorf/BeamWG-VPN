//go:build windows

package platform

import (
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/tun"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

const interfacePrefix = "BeamWG-"

func init() {
	// Shown as the adapter description in Windows.
	tun.WintunTunnelType = "BeamWG"
}

// CreateTUN creates the Wintun adapter for a network. wintun.dll must be
// located next to the executable; the first adapter creation installs the
// Wintun driver if needed (requires administrator rights).
func CreateTUN(networkID string, mtu int) (tun.Device, error) {
	g := adapterGUID(networkID)
	guid := &windows.GUID{
		Data1: uint32(g[0])<<24 | uint32(g[1])<<16 | uint32(g[2])<<8 | uint32(g[3]),
		Data2: uint16(g[4])<<8 | uint16(g[5]),
		Data3: uint16(g[6])<<8 | uint16(g[7]),
	}
	copy(guid.Data4[:], g[8:])
	name := InterfaceName(networkID)
	var dev tun.Device
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		dev, err = tun.CreateTUNWithRequestedGUID(name, guid, mtu)
		if err == nil {
			return dev, nil
		}
		// Wintun may still be tearing down the previous instance.
		time.Sleep(time.Second)
	}
	return nil, fmt.Errorf("create Wintun adapter %s: %w", name, err)
}

func luidOf(dev tun.Device) (winipcfg.LUID, error) {
	nt, ok := dev.(*tun.NativeTun)
	if !ok {
		return 0, errors.New("not a Wintun device")
	}
	return winipcfg.LUID(nt.LUID()), nil
}

// ConfigureInterface assigns the address, MTU and metric of the adapter.
func ConfigureInterface(dev tun.Device, opt InterfaceOptions) error {
	luid, err := luidOf(dev)
	if err != nil {
		return err
	}
	addrs := []netip.Prefix{opt.Address}
	err = luid.SetIPAddressesForFamily(windows.AF_INET, addrs)
	if errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) {
		cleanupStaleAddresses(addrs, opt.Logf)
		err = luid.SetIPAddressesForFamily(windows.AF_INET, addrs)
	}
	if err != nil {
		return fmt.Errorf("set address: %w", err)
	}
	for _, family := range []winipcfg.AddressFamily{windows.AF_INET, windows.AF_INET6} {
		ipif, err := luid.IPInterface(family)
		if err != nil {
			if family == windows.AF_INET6 {
				continue // IPv6 may be disabled on the host
			}
			return err
		}
		ipif.RouterDiscoveryBehavior = winipcfg.RouterDiscoveryDisabled
		ipif.DadTransmits = 0
		ipif.ManagedAddressConfigurationSupported = false
		ipif.OtherStatefulConfigurationSupported = false
		if family == windows.AF_INET {
			ipif.NLMTU = uint32(opt.MTU)
			if opt.GameMode {
				ipif.UseAutomaticMetric = false
				ipif.Metric = 1
			}
		}
		if err := ipif.Set(); err != nil && family == windows.AF_INET {
			return fmt.Errorf("set MTU/metric: %w", err)
		}
	}
	_ = luid.SetDNS(windows.AF_INET, nil, nil)
	if opt.PrivateProfile {
		go setPrivateProfile(luid, opt.Logf)
	}
	go allowPing(opt.Address.Masked(), opt.Logf)
	return nil
}

// HiddenCommand prepares a console tool to run without flashing a window.
// cmdLine is the complete argument string: netsh has its own quoting rules
// (program="C:\Program Files\...") that exec's argument escaping breaks.
func HiddenCommand(name, cmdLine string) *exec.Cmd {
	cmd := exec.Command(name)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
		CmdLine:       name + " " + cmdLine,
	}
	return cmd
}

// allowPing adds an inbound firewall rule for ICMP echo requests from the
// network's subnet. Windows blocks ping by default, and ping is the first
// thing people try in a new virtual network. Removed on uninstall.
func allowPing(subnet netip.Prefix, logf func(string, ...any)) {
	name := "BeamWG-ping-" + subnet.String()
	if HiddenCommand("netsh.exe", "advfirewall firewall show rule name="+name).Run() == nil {
		return // already there
	}
	out, err := HiddenCommand("netsh.exe", "advfirewall firewall add rule name="+name+
		" dir=in action=allow protocol=icmpv4:8,any remoteip="+subnet.String()+" enable=yes profile=any").CombinedOutput()
	if logf != nil {
		if err != nil {
			logf("firewall rule for ping from %s: %v %s", subnet, err, strings.TrimSpace(string(out)))
		} else {
			logf("firewall: ping allowed from %s", subnet)
		}
	}
}

func cleanupStaleAddresses(addresses []netip.Prefix, logf func(string, ...any)) {
	want := map[netip.Addr]bool{}
	for _, a := range addresses {
		want[a.Addr()] = true
	}
	ifaces, err := winipcfg.GetAdaptersAddresses(windows.AF_INET, winipcfg.GAAFlagDefault)
	if err != nil {
		return
	}
	for _, iface := range ifaces {
		if iface.OperStatus == winipcfg.IfOperStatusUp {
			continue
		}
		for a := iface.FirstUnicastAddress; a != nil; a = a.Next {
			if ip, _ := netip.AddrFromSlice(a.Address.IP()); want[ip.Unmap()] {
				p := netip.PrefixFrom(ip.Unmap(), int(a.OnLinkPrefixLength))
				if logf != nil {
					logf("removing stale address %s from %s", p, iface.FriendlyName())
				}
				_ = iface.LUID.DeleteIPAddress(p)
			}
		}
	}
}

// setPrivateProfile switches the network category of the adapter to
// Private. Windows only creates the connection profile a few seconds after
// the adapter comes up, so the command is retried.
func setPrivateProfile(luid winipcfg.LUID, logf func(string, ...any)) {
	row, err := luid.Interface()
	if err != nil {
		return
	}
	idx := strconv.Itoa(int(row.InterfaceIndex))
	script := "Set-NetConnectionProfile -InterfaceIndex " + idx + " -NetworkCategory Private -ErrorAction Stop"
	var lastErr string
	for i := 0; i < 20; i++ {
		time.Sleep(2 * time.Second)
		cmd := HiddenCommand("powershell.exe", `-NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "`+script+`"`)
		out, err := cmd.CombinedOutput()
		if err == nil {
			if logf != nil {
				logf("network profile of interface %s set to Private", idx)
			}
			return
		}
		lastErr = strings.TrimSpace(string(out))
	}
	if logf != nil {
		logf("could not set network profile to Private: %s", lastErr)
	}
}

// Supported reports whether virtual adapters can be created on this OS.
func Supported() bool { return true }
