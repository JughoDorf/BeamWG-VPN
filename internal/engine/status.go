package engine

import (
	"errors"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/chat"
	"github.com/jughodorf/beamwg-vpn/internal/invite"
	"github.com/jughodorf/beamwg-vpn/internal/magicsock"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/portmap"
	"github.com/jughodorf/beamwg-vpn/internal/signal"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// Paths of a member as seen from this node.
const (
	PathSelf    = "self"
	PathDirect  = "direct"  // direct (P2P) tunnel
	PathRelay   = "relay"   // through the hub
	PathOffline = "offline" // not connected
)

// MemberStatus describes one node for the UI.
type MemberStatus struct {
	Key           string     `json:"key"`
	Name          string     `json:"name"`
	IP            string     `json:"ip"`
	Kind          MemberKind `json:"kind"`
	OS            string     `json:"os,omitempty"`
	Self          bool       `json:"self,omitempty"`
	Hub           bool       `json:"hub,omitempty"`
	Online        bool       `json:"online"`
	Path          string     `json:"path"`
	Endpoint      string     `json:"endpoint,omitempty"`
	RTTMs         float64    `json:"rtt_ms,omitempty"`
	LastHandshake int64      `json:"last_handshake,omitempty"`
	Rx            uint64     `json:"rx,omitempty"`
	Tx            uint64     `json:"tx,omitempty"`
	ChatOnline    bool       `json:"chat_online,omitempty"`
}

// RouterStats summarises the broadcast relay and hub routing.
type RouterStats struct {
	BroadcastsRelayed uint64 `json:"broadcasts_relayed"`
	RelayReceived     uint64 `json:"relay_received"`
	Forwarded         uint64 `json:"forwarded"`
}

// Status is a snapshot of a network for the UI.
type Status struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Role             Role                `json:"role"`
	State            string              `json:"state"`
	Error            string              `json:"error,omitempty"`
	Enabled          bool                `json:"enabled"`
	Address          string              `json:"address,omitempty"`
	Prefix           string              `json:"prefix,omitempty"`
	HubIP            string              `json:"hub_ip,omitempty"`
	Port             uint16              `json:"port,omitempty"`
	PublicEndpoint   string              `json:"public_endpoint,omitempty"`
	EndpointSource   string              `json:"endpoint_source,omitempty"`
	EndpointWarning  string              `json:"endpoint_warning,omitempty"`
	EndpointOverride string              `json:"endpoint_override,omitempty"`
	PortMapping      *portmap.Mapping    `json:"port_mapping,omitempty"`
	PortMappingError string              `json:"port_mapping_error,omitempty"`
	PortMappingOff   bool                `json:"port_mapping_off,omitempty"`
	NAT              string              `json:"nat,omitempty"`
	Candidates       []string            `json:"candidates,omitempty"`
	Obfuscation      netconf.Obfuscation `json:"obfuscation"`
	MTU              int                 `json:"mtu"`
	Relay            bool                `json:"relay"`
	RequireApproval  bool                `json:"require_approval,omitempty"`
	Signal           string              `json:"signal,omitempty"`
	Members          []MemberStatus      `json:"members"`
	Pending          []PendingJoin       `json:"pending,omitempty"`
	Stats            RouterStats         `json:"stats"`
}

// Status returns a snapshot of the network.
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	cs := e.chat.Load()
	chatOnline := func(ip netip.Addr) bool { return cs != nil && ip.IsValid() && cs.Online(ip) }
	st := Status{
		ID: e.cfg.ID, Name: e.cfg.Name, Role: e.cfg.Role, State: e.state, Error: e.errMsg,
		Enabled: e.cfg.Enabled, MTU: e.cfg.MTU, Obfuscation: e.cfg.Obf, Relay: e.cfg.Relay,
		RequireApproval: e.cfg.RequireApproval, Signal: e.cfg.Signal, NAT: e.natType,
		Candidates: e.candStringsLocked(), EndpointOverride: e.cfg.EndpointOverride,
		PortMappingOff: e.cfg.NoPortMapping,
	}
	if e.cfg.Prefix.IsValid() {
		st.Prefix = e.cfg.Prefix.String()
		st.Address = e.cfg.Address.String()
	}
	if e.sock != nil && e.state != StateStopped {
		st.Port = e.sock.Port()
	}
	if r := e.rtr.Load(); r != nil {
		st.Stats = RouterStats{
			BroadcastsRelayed: r.Stats.BroadcastsRelayed.Load(),
			RelayReceived:     r.Stats.RelayReceived.Load(),
			Forwarded:         r.Stats.Forwarded.Load(),
		}
	}
	self := MemberStatus{Key: e.myKey.String(), Name: e.opts.Profile(), IP: st.Address, Kind: KindPC,
		OS: osName(), Self: true, Online: e.state == StateOnline, Path: PathSelf, Hub: e.cfg.Role == RoleHub}
	st.Members = append(st.Members, self)

	peerStatus := func(p *peer, ms *MemberStatus) {
		if p == nil {
			return
		}
		ms.Rx, ms.Tx = p.rx, p.tx
		if !p.handshake.IsZero() {
			ms.LastHandshake = p.handshake.Unix()
		}
		if p.rtt > 0 && now.Sub(p.lastPong) < pathTimeout {
			ms.RTTMs = float64(p.rtt.Microseconds()) / 1000
		}
		if p.endpoint.IsValid() {
			ms.Endpoint = p.endpoint.String()
		} else if p.wgEndpoint.IsValid() {
			ms.Endpoint = p.wgEndpoint.String()
		}
	}

	if e.cfg.Role == RoleHub {
		st.HubIP = st.Address
		if st.Port != 0 {
			st.PublicEndpoint, st.EndpointSource, st.EndpointWarning = e.publicEndpointLocked()
		}
		if m := e.mapper.Load(); m != nil {
			mp, err := m.Current()
			st.PortMapping = mp
			if mp == nil && err != nil {
				st.PortMappingError = err.Error()
			}
		}
		for _, m := range e.cfg.Members {
			p := e.peers[m.Key]
			ms := MemberStatus{Key: m.Key.String(), Name: m.Name, IP: m.IP.String(), Kind: m.Kind, OS: m.OS, Path: PathOffline}
			if p != nil && p.online {
				ms.Online = true
				ms.Path = PathDirect
			}
			peerStatus(p, &ms)
			ms.ChatOnline = chatOnline(m.IP)
			st.Members = append(st.Members, ms)
		}
		for _, pj := range e.pending {
			st.Pending = append(st.Pending, *pj)
		}
		sort.Slice(st.Pending, func(i, j int) bool { return st.Pending[i].Since.Before(st.Pending[j].Since) })
	} else {
		if e.cfg.HubIP.IsValid() {
			st.HubIP = e.cfg.HubIP.String()
		}
		if h := e.hub; h != nil {
			ms := MemberStatus{Key: h.key.String(), Name: h.name, IP: st.HubIP, Kind: KindPC, Hub: true, Path: PathOffline}
			if h.direct {
				ms.Online = true
				ms.Path = PathDirect
			}
			if ms.Name == "" {
				ms.Name = "Создатель сети"
			}
			peerStatus(h, &ms)
			ms.ChatOnline = chatOnline(e.cfg.HubIP)
			st.Members = append(st.Members, ms)
		}
		hubUp := e.hub != nil && e.hub.direct
		for _, p := range e.peers {
			if p.isHub {
				continue
			}
			ms := MemberStatus{Key: p.key.String(), Name: p.name, IP: p.ip.String(), Kind: p.kind, OS: p.os, Path: PathOffline}
			switch {
			case p.direct:
				ms.Online, ms.Path = true, PathDirect
			case p.online && hubUp:
				ms.Online, ms.Path = true, PathRelay
			}
			peerStatus(p, &ms)
			ms.ChatOnline = chatOnline(p.ip)
			st.Members = append(st.Members, ms)
		}
	}
	rest := st.Members[1:]
	sort.SliceStable(rest, func(i, j int) bool {
		if rest[i].Hub != rest[j].Hub {
			return rest[i].Hub
		}
		a, _ := netip.ParseAddr(rest[i].IP)
		b, _ := netip.ParseAddr(rest[j].IP)
		return a.Less(b)
	})
	return st
}

// Invite returns an invitation link for desktop computers.
func (e *Engine) Invite() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	inv := invite.Invite{NetworkID: e.cfg.ID, Name: e.cfg.Name, Secret: e.cfg.Secret}
	var eps []netip.AddrPort
	add := func(a netip.AddrPort) {
		if a.IsValid() && len(eps) < 6 && !contains(eps, a) {
			eps = append(eps, a)
		}
	}
	if e.cfg.Role == RoleHub {
		inv.HubKey = e.myKey
		// With a DNS name (KeenDNS etc.) the link carries the name instead
		// of the public IP address; LAN addresses are kept for players on
		// the same local network.
		inv.Host = e.hubHostLocked()
		for _, pass := range []bool{true, false} {
			for _, c := range e.cands {
				if c.Addr().Is4() != pass {
					continue
				}
				if inv.Host != "" && magicsock.IsPublic(c.Addr()) {
					continue
				}
				add(c)
			}
		}
	} else {
		inv.Host = e.cfg.HubHost
		if !e.cfg.Joined {
			return "", errors.New("not joined yet")
		}
		inv.HubKey = e.cfg.HubKey
		if e.hub != nil && e.hub.direct {
			add(e.hub.endpoint)
		}
		for _, s := range e.cfg.HubEndpoints {
			if a, err := netip.ParseAddrPort(s); err == nil {
				add(a)
			}
		}
	}
	inv.Endpoints = eps
	if e.cfg.Signal != "" && e.cfg.Signal != signal.DefaultURL {
		inv.Signal = e.cfg.Signal
	}
	return inv.String(), nil
}

// hubHostLocked returns the manually set external address when it is a DNS
// name (not an IP address), with the port.
func (e *Engine) hubHostLocked() string {
	ov := e.cfg.EndpointOverride
	if ov == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(ov)
	if err != nil {
		return ""
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	if !invite.ValidHost(ov) {
		return ""
	}
	return ov
}

func contains(list []netip.AddrPort, a netip.AddrPort) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

// Settings that can be changed while the network runs.
type Settings struct {
	Name             *string `json:"name,omitempty"`
	Relay            *bool   `json:"relay,omitempty"`
	RequireApproval  *bool   `json:"require_approval,omitempty"`
	EndpointOverride *string `json:"endpoint_override,omitempty"`
	PortMapping      *bool   `json:"port_mapping,omitempty"`
	Enabled          *bool   `json:"enabled,omitempty"`
}

// Apply changes settings of a (possibly stopped) network.
func (e *Engine) Apply(s Settings) error {
	e.mu.Lock()
	hub := e.cfg.Role == RoleHub
	if s.Name != nil {
		n := cleanName(*s.Name)
		if n == "?" {
			e.mu.Unlock()
			return errors.New("empty name")
		}
		e.cfg.Name = n
		if hub {
			e.bumpDirLocked()
		}
	}
	if s.Relay != nil {
		e.cfg.Relay = *s.Relay
	}
	if s.Enabled != nil {
		e.cfg.Enabled = *s.Enabled
	}
	if s.RequireApproval != nil {
		if !hub {
			e.mu.Unlock()
			return errors.New("only the owner can change this")
		}
		e.cfg.RequireApproval = *s.RequireApproval
	}
	if s.EndpointOverride != nil {
		if !hub {
			e.mu.Unlock()
			return errors.New("only the owner can change this")
		}
		v := strings.TrimSpace(*s.EndpointOverride)
		if v != "" && !strings.Contains(v, ":") {
			if e.sock != nil {
				v = v + ":" + strconv.Itoa(int(e.sock.Port()))
			} else if e.cfg.ListenPort != 0 {
				v = v + ":" + strconv.Itoa(int(e.cfg.ListenPort))
			}
		}
		e.cfg.EndpointOverride = v
	}
	restartMapper := false
	if s.PortMapping != nil && hub {
		off := !*s.PortMapping
		restartMapper = off != e.cfg.NoPortMapping
		e.cfg.NoPortMapping = off
	}
	running := e.ctx != nil && e.state != StateStopped && e.tunnelUp
	e.mu.Unlock()
	if s.Relay != nil {
		e.updateRouter()
	}
	if restartMapper && running {
		if m := e.mapper.Swap(nil); m != nil {
			m.Close()
			e.mu.Lock()
			e.mapping = nil
			e.recomputeCandsLocked()
			e.mu.Unlock()
		}
		if s.PortMapping != nil && *s.PortMapping {
			e.startMapper()
		}
	}
	e.save()
	e.notifyStatus()
	return nil
}

// ChatSend sends a chat message (to everyone when to is invalid).
func (e *Engine) ChatSend(text string, to netip.Addr) (chat.Message, error) {
	cs := e.chat.Load()
	if cs == nil {
		return chat.Message{}, errors.New("network is not connected")
	}
	return cs.Send(text, to)
}

// ChatHistory returns the chat messages.
func (e *Engine) ChatHistory() []chat.Message {
	if cs := e.chat.Load(); cs != nil {
		return cs.History()
	}
	return nil
}

// ProfileChanged propagates a new computer name.
func (e *Engine) ProfileChanged() {
	if cs := e.chat.Load(); cs != nil {
		cs.Announce()
	}
	if e.cfg.Role == RoleHub {
		e.bumpDir()
	} else {
		e.kick()
	}
	e.notifyStatus()
}

// PublicKey returns this node's key in the network.
func (e *Engine) PublicKey() wgkey.Key { return e.myKey }
