// Package netconf contains the static description of a BeamWG virtual network:
// identifiers, secrets and the keys derived from them, AmneziaWG obfuscation
// parameters, subnet selection and address allocation.
package netconf

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"strings"
)

// Well-known values shared by every member of a network.
const (
	// DefaultMTU of the virtual interface. 1280 leaves room for the
	// AmneziaWG overhead even on mobile networks with reduced path MTU.
	DefaultMTU = 1280

	// ChatPort is the UDP port (inside the tunnel) used for presence
	// broadcasts and chat messages.
	ChatPort = 47801

	// RelayPort is a virtual UDP port used to encapsulate relayed
	// broadcast packets between BeamWG desktop peers. Packets addressed to
	// it never reach the operating system.
	RelayPort = 47802

	// APIPort is the TCP port on the hub's virtual address serving the
	// in-tunnel coordination API (member directory, endpoint reports).
	APIPort = 47810

	// Keepalive is the persistent keepalive interval (seconds) for peers
	// that are behind NAT.
	Keepalive = 25
)

// Obfuscation holds the AmneziaWG 1.0 obfuscation parameters of a network.
// S1, S2 and H1-H4 must be identical on every member; Jc/Jmin/Jmax only
// affect the junk packets a node sends before a handshake.
type Obfuscation struct {
	Jc   int    `json:"jc"`
	Jmin int    `json:"jmin"`
	Jmax int    `json:"jmax"`
	S1   int    `json:"s1"`
	S2   int    `json:"s2"`
	H1   uint32 `json:"h1"`
	H2   uint32 `json:"h2"`
	H3   uint32 `json:"h3"`
	H4   uint32 `json:"h4"`
}

// Sizes of the WireGuard handshake messages, used for the S1/S2 constraint.
const (
	wgInitSize     = 148
	wgResponseSize = 92
	maxJunk        = 1280
)

func randInt(min, max int) int {
	if max <= min {
		return min
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max-min+1)))
	if err != nil {
		panic(err)
	}
	return min + int(n.Int64())
}

// GenerateObfuscation returns a fresh random set of parameters within the
// ranges recommended by the AmneziaWG documentation.
func GenerateObfuscation() Obfuscation {
	o := Obfuscation{
		Jc:   randInt(3, 8),
		Jmin: randInt(30, 60),
	}
	o.Jmax = o.Jmin + randInt(20, 200)
	o.S1 = randInt(15, 150)
	for {
		o.S2 = randInt(15, 150)
		if o.S1+wgInitSize-wgResponseSize != o.S2 {
			break
		}
	}
	seen := map[uint32]bool{}
	hs := make([]uint32, 0, 4)
	for len(hs) < 4 {
		h := uint32(randInt(5, 1<<31-1))
		if !seen[h] {
			seen[h] = true
			hs = append(hs, h)
		}
	}
	o.H1, o.H2, o.H3, o.H4 = hs[0], hs[1], hs[2], hs[3]
	return o
}

// Validate checks the constraints required for interoperability with the
// official AmneziaWG clients.
func (o Obfuscation) Validate() error {
	switch {
	case o.Jc < 1 || o.Jc > 128:
		return fmt.Errorf("Jc must be within 1..128, got %d", o.Jc)
	case o.Jmin < 1 || o.Jmin > o.Jmax:
		return fmt.Errorf("Jmin must be within 1..Jmax, got %d", o.Jmin)
	case o.Jmax > maxJunk:
		return fmt.Errorf("Jmax must not exceed %d, got %d", maxJunk, o.Jmax)
	case o.S1 < 0 || o.S1 > maxJunk-wgInitSize:
		return fmt.Errorf("S1 out of range: %d", o.S1)
	case o.S2 < 0 || o.S2 > maxJunk-wgResponseSize:
		return fmt.Errorf("S2 out of range: %d", o.S2)
	case o.S1+wgInitSize == o.S2+wgResponseSize:
		return errors.New("S1+56 must differ from S2")
	}
	hs := []uint32{o.H1, o.H2, o.H3, o.H4}
	for i, a := range hs {
		if a < 5 {
			return fmt.Errorf("H%d must be at least 5", i+1)
		}
		for _, b := range hs[i+1:] {
			if a == b {
				return errors.New("H1-H4 must be distinct")
			}
		}
	}
	return nil
}

// Headers returns H1..H4.
func (o Obfuscation) Headers() [4]uint32 { return [4]uint32{o.H1, o.H2, o.H3, o.H4} }

// UAPI returns the device-level lines of the WireGuard configuration
// protocol understood by amneziawg-go.
func (o Obfuscation) UAPI() string {
	return fmt.Sprintf("jc=%d\njmin=%d\njmax=%d\ns1=%d\ns2=%d\nh1=%d\nh2=%d\nh3=%d\nh4=%d\n",
		o.Jc, o.Jmin, o.Jmax, o.S1, o.S2, o.H1, o.H2, o.H3, o.H4)
}

// ConfLines returns the [Interface] lines of an awg-quick configuration.
func (o Obfuscation) ConfLines() []string {
	return []string{
		fmt.Sprintf("Jc = %d", o.Jc),
		fmt.Sprintf("Jmin = %d", o.Jmin),
		fmt.Sprintf("Jmax = %d", o.Jmax),
		fmt.Sprintf("S1 = %d", o.S1),
		fmt.Sprintf("S2 = %d", o.S2),
		fmt.Sprintf("H1 = %d", o.H1),
		fmt.Sprintf("H2 = %d", o.H2),
		fmt.Sprintf("H3 = %d", o.H3),
		fmt.Sprintf("H4 = %d", o.H4),
	}
}

// idAlphabet is Crockford's base32 alphabet in lowercase (no i, l, o, u).
const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

var idEncoding = base32.NewEncoding(idAlphabet).WithPadding(base32.NoPadding)

// NewNetworkID returns a random 10 character identifier (50 bits).
func NewNetworkID() string {
	var b [10]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return idEncoding.EncodeToString(b[:])[:10]
}

// ValidNetworkID reports whether s looks like a network identifier.
func ValidNetworkID(s string) bool {
	if len(s) < 6 || len(s) > 32 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune(idAlphabet, c) {
			return false
		}
	}
	return true
}

// Secret is the shared network secret distributed through invite links.
// Every key used outside of WireGuard itself is derived from it.
type Secret [32]byte

// NewSecret generates a random secret.
func NewSecret() Secret {
	var s Secret
	if _, err := rand.Read(s[:]); err != nil {
		panic(err)
	}
	return s
}

// String returns the unpadded URL-safe base64 form.
func (s Secret) String() string { return base64.RawURLEncoding.EncodeToString(s[:]) }

// IsZero reports whether the secret is unset.
func (s Secret) IsZero() bool { return s == Secret{} }

// ParseSecret parses the URL-safe base64 form (padding optional).
func ParseSecret(str string) (Secret, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(str), "="))
	if err != nil {
		return Secret{}, fmt.Errorf("invalid network secret: %w", err)
	}
	if len(b) != len(Secret{}) {
		return Secret{}, errors.New("invalid network secret length")
	}
	var s Secret
	copy(s[:], b)
	return s, nil
}

// MarshalText implements encoding.TextMarshaler.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (s *Secret) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*s = Secret{}
		return nil
	}
	v, err := ParseSecret(string(b))
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// Keys are derived from a network Secret.
type Keys struct {
	// Ctrl encrypts control packets exchanged on the AmneziaWG UDP socket
	// (join requests, hole punching probes).
	Ctrl [32]byte
	// CtrlMagic is the 32-bit header that marks control packets, chosen so
	// that control traffic looks like yet another AmneziaWG message type.
	CtrlMagic uint32
	// Signal encrypts messages placed on the rendezvous (signaling) service.
	Signal [32]byte
	// Topic is the rendezvous mailbox name, unguessable without the secret.
	Topic string
}

func derive(secret Secret, info string, n int) []byte {
	b, err := hkdf.Key(sha256.New, secret[:], nil, "beamwg/v1/"+info, n)
	if err != nil {
		panic(err)
	}
	return b
}

// DeriveKeys derives the per-network keys from the secret alone, so that a
// joining node can compute them from the invitation link. The network
// creator makes sure the AmneziaWG headers never equal CtrlMagic (see
// GenerateObfuscationFor).
func DeriveKeys(secret Secret) Keys {
	var k Keys
	copy(k.Ctrl[:], derive(secret, "ctrl", 32))
	copy(k.Signal[:], derive(secret, "signal", 32))
	k.CtrlMagic = binary.LittleEndian.Uint32(derive(secret, "ctrl-magic", 4))
	if k.CtrlMagic < 5 {
		k.CtrlMagic += 5
	}
	k.Topic = "bwg" + idEncoding.EncodeToString(derive(secret, "topic", 20))
	return k
}

// GenerateObfuscationFor generates obfuscation parameters whose headers do
// not collide with the control packet marker of the network.
func GenerateObfuscationFor(secret Secret) Obfuscation {
	magic := DeriveKeys(secret).CtrlMagic
	for {
		o := GenerateObfuscation()
		if o.H1 != magic && o.H2 != magic && o.H3 != magic && o.H4 != magic {
			return o
		}
	}
}

// SubnetBase is the address block BeamWG networks are carved from.
var SubnetBase = netip.MustParsePrefix("10.144.0.0/16")

// RandomSubnet picks a random /24 inside SubnetBase that does not overlap
// with any of the taken prefixes.
func RandomSubnet(taken []netip.Prefix) (netip.Prefix, error) {
	base := SubnetBase.Addr().As4()
	start := randInt(0, 255)
	for i := 0; i < 256; i++ {
		third := byte((start + i) % 256)
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{base[0], base[1], third, 0}), 24)
		if !overlapsAny(p, taken) {
			return p, nil
		}
	}
	return netip.Prefix{}, errors.New("no free subnet left in " + SubnetBase.String())
}

func overlapsAny(p netip.Prefix, list []netip.Prefix) bool {
	for _, q := range list {
		if q.IsValid() && p.Overlaps(q) {
			return true
		}
	}
	return false
}

// Overlaps reports whether p overlaps with any prefix in list.
func Overlaps(p netip.Prefix, list []netip.Prefix) bool { return overlapsAny(p, list) }

// HostAddr returns the n-th host address of an IPv4 prefix.
func HostAddr(p netip.Prefix, n int) netip.Addr {
	a := p.Masked().Addr().As4()
	v := binary.BigEndian.Uint32(a[:]) + uint32(n)
	binary.BigEndian.PutUint32(a[:], v)
	return netip.AddrFrom4(a)
}

// HubAddr is the address of the network creator (".1").
func HubAddr(p netip.Prefix) netip.Addr { return HostAddr(p, 1) }

// BroadcastAddr returns the directed broadcast address of an IPv4 prefix.
func BroadcastAddr(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	v := binary.BigEndian.Uint32(a[:]) | (1<<(32-p.Bits()) - 1)
	binary.BigEndian.PutUint32(a[:], v)
	return netip.AddrFrom4(a)
}

// AllocateAddr returns the lowest free host address in p starting from ".2",
// skipping the used ones.
func AllocateAddr(p netip.Prefix, used map[netip.Addr]bool) (netip.Addr, error) {
	if !p.Addr().Is4() {
		return netip.Addr{}, errors.New("only IPv4 subnets are supported")
	}
	hosts := 1<<(32-p.Bits()) - 2
	for n := 2; n <= hosts; n++ {
		a := HostAddr(p, n)
		if !used[a] {
			return a, nil
		}
	}
	return netip.Addr{}, errors.New("the network is full")
}

// ValidateSubnet checks that p is usable as a network subnet.
func ValidateSubnet(p netip.Prefix) error {
	if !p.IsValid() || !p.Addr().Is4() {
		return errors.New("subnet must be an IPv4 prefix")
	}
	if p.Bits() < 16 || p.Bits() > 29 {
		return errors.New("subnet size must be between /16 and /29")
	}
	if !p.Addr().IsPrivate() {
		return errors.New("subnet must be a private (RFC 1918) range")
	}
	if p.Masked() != p {
		return fmt.Errorf("subnet has host bits set, did you mean %s?", p.Masked())
	}
	return nil
}
