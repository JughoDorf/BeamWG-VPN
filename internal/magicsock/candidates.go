package magicsock

import (
	"net"
	"net/netip"
	"sort"
)

// LocalAddrs returns the unicast addresses of the host's active interfaces
// that can serve as LAN candidates for peers. Loopback, link-local and
// addresses inside the excluded prefixes (the virtual networks themselves)
// are skipped. IPv4 addresses come first.
func LocalAddrs(exclude []netip.Prefix) []netip.Addr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			if !usable(ip) || excluded(ip, exclude) {
				continue
			}
			out = append(out, ip)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Is4() && !out[j].Is4() })
	return out
}

func usable(ip netip.Addr) bool {
	if !ip.IsValid() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if ip.Is6() && !ip.IsGlobalUnicast() {
		return false
	}
	return true
}

func excluded(ip netip.Addr, exclude []netip.Prefix) bool {
	for _, p := range exclude {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// IsPublic reports whether ip is a globally routable address (not private,
// CGNAT, loopback or link-local).
func IsPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if ip.Is4() && cgnat.Contains(ip) {
		return false
	}
	return true
}

// IsCGNAT reports whether ip belongs to the carrier-grade NAT range 100.64.0.0/10.
func IsCGNAT(ip netip.Addr) bool { return cgnat.Contains(ip.Unmap()) }

var cgnat = netip.MustParsePrefix("100.64.0.0/10")
