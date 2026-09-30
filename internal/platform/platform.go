// Package platform contains the operating system specific parts of BeamWG:
// creating the virtual adapter (Wintun on Windows, /dev/net/tun on Linux) and
// assigning its address.
package platform

import (
	"crypto/sha256"
	"net/netip"
	"strings"
)

// InterfaceOptions tune the virtual adapter.
type InterfaceOptions struct {
	// Address is the node's address with the network prefix length.
	Address netip.Prefix
	MTU     int
	// GameMode gives the adapter the lowest interface metric so that
	// applications that broadcast to 255.255.255.255 or use multicast
	// without choosing an interface send through the virtual network
	// (the classic "Radmin VPN metric" trick). Windows only.
	GameMode bool
	// PrivateProfile asks Windows to classify the network as Private so
	// that firewall rules for local networks apply. Windows only.
	PrivateProfile bool
	// Logf receives diagnostic messages.
	Logf func(format string, args ...any)
}

// InterfaceName returns the adapter name used for a network.
func InterfaceName(networkID string) string {
	id := strings.ToLower(networkID)
	if len(id) > 8 {
		id = id[:8]
	}
	return interfacePrefix + id
}

// adapterGUID derives a stable GUID for the network's adapter so that
// Windows keeps its network profile (Private/Public) across restarts.
func adapterGUID(networkID string) [16]byte {
	sum := sha256.Sum256([]byte("beamwg adapter " + networkID))
	var g [16]byte
	copy(g[:], sum[:16])
	g[6] = (g[6] & 0x0f) | 0x40 // version 4 layout
	g[8] = (g[8] & 0x3f) | 0x80
	return g
}
