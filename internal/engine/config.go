// Package engine runs one BeamWG virtual network: the AmneziaWG device, the
// virtual adapter, NAT traversal, the hub coordination protocol, phones,
// broadcast relay and chat.
//
// Topology: the creator of a network is the hub. Every desktop member keeps
// a tunnel to the hub and tries to open direct (hole punched) tunnels to the
// other desktop members; traffic falls back to the hub when that fails.
// Phones use stock AmneziaWG clients and only talk to the hub, which routes
// their traffic in-process.
package engine

import (
	"net/netip"
	"slices"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// Role of the local node in a network.
type Role string

// Roles.
const (
	RoleHub    Role = "hub"
	RoleMember Role = "member"
)

// MemberKind distinguishes desktop members from phones.
type MemberKind string

// Member kinds.
const (
	KindPC    MemberKind = "pc"
	KindPhone MemberKind = "phone"
)

// Member is a network member as recorded by the hub.
type Member struct {
	Key   wgkey.Key  `json:"key"`
	Name  string     `json:"name"`
	IP    netip.Addr `json:"ip"`
	Kind  MemberKind `json:"kind"`
	OS    string     `json:"os,omitempty"`
	Added time.Time  `json:"added"`
	// PhoneKey keeps a phone's private key so its QR code can be shown
	// again later. The hub state is only readable by administrators.
	PhoneKey *wgkey.Key `json:"phone_key,omitempty"`
	// Endpoint is the last public endpoint the hub saw for the member.
	Endpoint string `json:"endpoint,omitempty"`
}

// NetworkConfig is the persistent description of a network on this node.
type NetworkConfig struct {
	ID         string              `json:"id"`
	Name       string              `json:"name"`
	Role       Role                `json:"role"`
	Secret     netconf.Secret      `json:"secret"`
	PrivateKey wgkey.Key           `json:"private_key"`
	Prefix     netip.Prefix        `json:"prefix,omitzero"`
	Address    netip.Addr          `json:"address,omitzero"`
	MTU        int                 `json:"mtu,omitempty"`
	Obf        netconf.Obfuscation `json:"obfuscation"`
	ListenPort uint16              `json:"listen_port,omitempty"`
	Signal     string              `json:"signal,omitempty"`
	// Enabled networks are connected automatically when the service starts.
	Enabled bool `json:"enabled"`
	// Relay enables the game broadcast relay.
	Relay   bool      `json:"relay"`
	Created time.Time `json:"created"`

	// Member side.
	HubKey       wgkey.Key  `json:"hub_key"`
	HubIP        netip.Addr `json:"hub_ip,omitzero"`
	HubName      string     `json:"hub_name,omitempty"`
	HubEndpoints []string   `json:"hub_endpoints,omitempty"`
	// HubHost is the hub's DNS name with port (dynamic DNS such as
	// KeenDNS), resolved periodically.
	HubHost string `json:"hub_host,omitempty"`
	Joined  bool   `json:"joined,omitempty"`

	// Hub side.
	Members          []*Member   `json:"members,omitempty"`
	Banned           []wgkey.Key `json:"banned,omitempty"`
	RequireApproval  bool        `json:"require_approval,omitempty"`
	EndpointOverride string      `json:"endpoint_override,omitempty"`
	NoPortMapping    bool        `json:"no_port_mapping,omitempty"`
}

// Clone returns a deep copy.
func (c *NetworkConfig) Clone() NetworkConfig {
	out := *c
	out.HubEndpoints = slices.Clone(c.HubEndpoints)
	out.Banned = slices.Clone(c.Banned)
	out.Members = make([]*Member, len(c.Members))
	for i, m := range c.Members {
		cp := *m
		if m.PhoneKey != nil {
			k := *m.PhoneKey
			cp.PhoneKey = &k
		}
		out.Members[i] = &cp
	}
	return out
}

func (c *NetworkConfig) member(k wgkey.Key) *Member {
	for _, m := range c.Members {
		if m.Key == k {
			return m
		}
	}
	return nil
}

func (c *NetworkConfig) memberByIP(ip netip.Addr) *Member {
	for _, m := range c.Members {
		if m.IP == ip {
			return m
		}
	}
	return nil
}

func (c *NetworkConfig) usedAddrs() map[netip.Addr]bool {
	used := map[netip.Addr]bool{netconf.HubAddr(c.Prefix): true, c.Address: true}
	for _, m := range c.Members {
		used[m.IP] = true
	}
	return used
}

func (c *NetworkConfig) banned(k wgkey.Key) bool { return slices.Contains(c.Banned, k) }

// Keys returns the keys derived from the network secret.
func (c *NetworkConfig) Keys() netconf.Keys { return netconf.DeriveKeys(c.Secret) }

// PublicKey returns the node's public key in this network.
func (c *NetworkConfig) PublicKey() wgkey.Key { return c.PrivateKey.Public() }
