// Package invite encodes and decodes network invitation links of the form
//
//	beamwg://join?net=ID&pubkey=KEY&key=SECRET&name=NAME&ep=IP:PORT,...
//
// The link carries everything a desktop client needs to reach the network
// creator (the hub): the network identifier, the hub's AmneziaWG public key,
// the shared network secret and the hub's last known endpoints.
package invite

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// Scheme is the custom URL scheme registered by the installer.
const Scheme = "beamwg"

// Invite is the decoded content of an invitation link.
type Invite struct {
	NetworkID string
	Name      string
	HubKey    wgkey.Key
	Secret    netconf.Secret
	// Endpoints are candidate public/LAN addresses of the hub, best first.
	Endpoints []netip.AddrPort
	// Host is a DNS name of the hub with the port (e.g. a KeenDNS or other
	// dynamic DNS name), resolved by the joining node. With a host the
	// link does not need to carry the hub's public IP address.
	Host string
	// Signal optionally overrides the rendezvous service URL.
	Signal string
}

// String renders the invite as a beamwg:// link.
func (inv Invite) String() string {
	q := url.Values{}
	q.Set("net", inv.NetworkID)
	q.Set("pubkey", inv.HubKey.URLString())
	q.Set("key", inv.Secret.String())
	if inv.Name != "" {
		q.Set("name", inv.Name)
	}
	if len(inv.Endpoints) > 0 {
		eps := make([]string, 0, len(inv.Endpoints))
		for _, ep := range inv.Endpoints {
			eps = append(eps, ep.String())
		}
		q.Set("ep", strings.Join(eps, ","))
	}
	if inv.Host != "" {
		q.Set("host", inv.Host)
	}
	if inv.Signal != "" {
		q.Set("sig", inv.Signal)
	}
	// Keep a stable, readable parameter order.
	var b strings.Builder
	b.WriteString(Scheme + "://join?")
	first := true
	for _, k := range []string{"net", "name", "pubkey", "key", "ep", "host", "sig"} {
		v := q.Get(k)
		if v == "" {
			continue
		}
		if !first {
			b.WriteByte('&')
		}
		first = false
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(v))
	}
	return b.String()
}

// Parse decodes an invitation. It accepts the full link, the link with an
// alternative scheme (e.g. myvpn://) and a bare query string.
func Parse(s string) (Invite, error) {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "\"'<>")
	if s == "" {
		return Invite{}, errors.New("empty invitation link")
	}
	query := s
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return Invite{}, fmt.Errorf("malformed invitation link: %w", err)
		}
		// beamwg://join?... puts "join" in Host; beamwg:///join?... in Path.
		if action := strings.Trim(strings.ToLower(u.Host+u.Path), "/"); action != "join" {
			return Invite{}, errors.New("not an invitation link")
		}
		query = u.RawQuery
	} else if i := strings.Index(s, "?"); i >= 0 {
		query = s[i+1:]
	}
	q, err := url.ParseQuery(query)
	if err != nil {
		return Invite{}, fmt.Errorf("malformed invitation link: %w", err)
	}
	var inv Invite
	inv.NetworkID = strings.ToLower(q.Get("net"))
	if !netconf.ValidNetworkID(inv.NetworkID) {
		return Invite{}, errors.New("invitation link has no valid network id")
	}
	inv.HubKey, err = wgkey.Parse(q.Get("pubkey"))
	if err != nil {
		return Invite{}, fmt.Errorf("invitation link: %w", err)
	}
	inv.Secret, err = netconf.ParseSecret(q.Get("key"))
	if err != nil {
		return Invite{}, fmt.Errorf("invitation link: %w", err)
	}
	inv.Name = q.Get("name")
	if len(inv.Name) > 64 {
		inv.Name = inv.Name[:64]
	}
	for _, e := range strings.Split(q.Get("ep"), ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		ap, err := netip.ParseAddrPort(e)
		if err != nil {
			return Invite{}, fmt.Errorf("invitation link: bad endpoint %q", e)
		}
		inv.Endpoints = append(inv.Endpoints, ap)
	}
	if h := strings.TrimSpace(q.Get("host")); h != "" {
		if !ValidHost(h) {
			return Invite{}, fmt.Errorf("invitation link: bad host %q", h)
		}
		inv.Host = h
	}
	if sig := strings.TrimSpace(q.Get("sig")); sig != "" {
		if !validSignal(sig) {
			return Invite{}, errors.New("invitation link: bad signaling URL")
		}
		inv.Signal = sig
	}
	return inv, nil
}

// validSignal accepts the signaling service URLs understood by package
// signal: [ntfy+|firebase+|supabase+]http(s)://host/..., or "none".
func validSignal(s string) bool {
	if s == "none" || s == "off" {
		return true
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	kind, scheme, ok := strings.Cut(u.Scheme, "+")
	if !ok {
		kind, scheme = "ntfy", u.Scheme
	}
	return (kind == "ntfy" || kind == "firebase" || kind == "supabase") && (scheme == "http" || scheme == "https")
}

// ValidHost checks a "name:port" address with a DNS name (or IP) host.
func ValidHost(s string) bool {
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" || len(host) > 253 {
		return false
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}
