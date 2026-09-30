// Package router wraps the operating system TUN device used by AmneziaWG and
// adds the features plain WireGuard lacks for LAN gaming:
//
//   - hub forwarding: on the network creator, packets from one peer to
//     another (e.g. a phone talking to a PC) are routed in-process, without
//     relying on OS-level IP forwarding;
//   - broadcast relay: UDP broadcast and multicast packets sent by local
//     applications (LAN game discovery) are copied to every peer as unicast.
//     Desktop peers receive them encapsulated and re-inject the original
//     broadcast into their OS, phones (stock AmneziaWG) receive a unicast
//     copy addressed to them;
//   - delivery of relayed presence broadcasts to the chat socket.
package router

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/tun"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
)

// relayMagic prefixes the payload of encapsulated broadcast packets.
var relayMagic = [4]byte{'B', 'W', 'G', 'R'}

const relayHeader = 20 + 8 + len("BWGR")

// PeerKind distinguishes BeamWG desktop peers from stock AmneziaWG clients.
type PeerKind uint8

const (
	// Desktop runs BeamWG and understands encapsulated broadcasts.
	Desktop PeerKind = iota
	// Phone runs a stock AmneziaWG client.
	Phone
)

// Peer is a member of the network as seen by the router.
type Peer struct {
	IP   netip.Addr
	Kind PeerKind
}

// Config describes the local node's view of the network.
type Config struct {
	Self   netip.Addr
	Prefix netip.Prefix
	Hub    netip.Addr
	IsHub  bool
	Peers  []Peer // everyone except Self
	// Relay enables the broadcast relay.
	Relay bool
	// DenyPorts lists UDP destination ports that are never relayed.
	DenyPorts []uint16
}

type state struct {
	Config
	bcast   netip.Addr
	kinds   map[netip.Addr]PeerKind
	deny    map[uint16]bool
	desktop []netip.Addr
	phones  []netip.Addr
}

// DefaultDenyPorts are chatty OS discovery protocols that are useless (and
// noisy) across the virtual network.
var DefaultDenyPorts = []uint16{
	67, 68, // DHCP
	1900, // SSDP
	3702, // WS-Discovery
	5353, // mDNS
	5355, // LLMNR
}

// Stats counts router activity.
type Stats struct {
	BroadcastsRelayed atomic.Uint64 // local broadcasts copied to peers
	RelayCopies       atomic.Uint64 // individual unicast copies produced
	RelayReceived     atomic.Uint64 // encapsulated broadcasts delivered locally
	Forwarded         atomic.Uint64 // packets routed between peers (hub)
	Dropped           atomic.Uint64
}

// Wrapper is a tun.Device that sits between AmneziaWG and the OS device.
type Wrapper struct {
	inner  tun.Device
	st     atomic.Pointer[state]
	out    chan []byte
	closed chan struct{}
	once   sync.Once
	errMu  sync.Mutex
	err    error
	ipID   atomic.Uint32
	limit  rateLimiter

	Stats Stats
}

// innerOffset is the headroom used when reading from the OS device; Linux
// needs room for the virtio-net header.
const innerOffset = 16

// New wraps inner. The configuration can be changed at any time with Update.
func New(inner tun.Device, cfg Config) *Wrapper {
	w := &Wrapper{
		inner:  inner,
		out:    make(chan []byte, 512),
		closed: make(chan struct{}),
		limit:  rateLimiter{rate: 200, burst: 400},
	}
	w.Update(cfg)
	go w.pump()
	return w
}

// Update replaces the router configuration.
func (w *Wrapper) Update(cfg Config) {
	s := &state{Config: cfg, kinds: map[netip.Addr]PeerKind{}, deny: map[uint16]bool{}}
	if cfg.Prefix.IsValid() {
		s.bcast = netconf.BroadcastAddr(cfg.Prefix)
	}
	for _, p := range cfg.Peers {
		if p.IP == cfg.Self || !p.IP.IsValid() {
			continue
		}
		s.kinds[p.IP] = p.Kind
		if p.Kind == Phone {
			s.phones = append(s.phones, p.IP)
		} else {
			s.desktop = append(s.desktop, p.IP)
		}
	}
	for _, port := range cfg.DenyPorts {
		s.deny[port] = true
	}
	w.st.Store(s)
}

// Config returns the current configuration.
func (w *Wrapper) Config() Config { return w.st.Load().Config }

var bufPool = sync.Pool{New: func() any { b := make([]byte, 2048); return &b }}

func getBuf(n int) []byte {
	if n > 2048 {
		return make([]byte, n)
	}
	return (*bufPool.Get().(*[]byte))[:n]
}

func putBuf(b []byte) {
	if cap(b) == 2048 {
		b = b[:2048]
		bufPool.Put(&b)
	}
}

func (w *Wrapper) enqueue(p []byte) {
	select {
	case w.out <- p:
	case <-w.closed:
		putBuf(p)
	default:
		// Never block the OS read loop or the decryption workers.
		putBuf(p)
		w.Stats.Dropped.Add(1)
	}
}

func (w *Wrapper) setErr(err error) {
	w.errMu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.errMu.Unlock()
}

// pump reads packets written by local applications and queues them for
// AmneziaWG after applying the broadcast relay.
func (w *Wrapper) pump() {
	batch := w.inner.BatchSize()
	bufs := make([][]byte, batch)
	for i := range bufs {
		bufs[i] = make([]byte, innerOffset+65535)
	}
	sizes := make([]int, batch)
	for {
		n, err := w.inner.Read(bufs, sizes, innerOffset)
		for i := 0; i < n; i++ {
			w.fromOS(bufs[i][innerOffset : innerOffset+sizes[i]])
		}
		if err != nil {
			if errors.Is(err, tun.ErrTooManySegments) {
				continue
			}
			w.setErr(err)
			w.Close()
			return
		}
	}
}

func isBroadcast(s *state, dst netip.Addr) bool {
	return dst == netip.AddrFrom4([4]byte{255, 255, 255, 255}) || (s.bcast.IsValid() && dst == s.bcast) || dst.IsMulticast()
}

// fromOS handles a packet produced by the local OS.
func (w *Wrapper) fromOS(pkt []byte) {
	s := w.st.Load()
	p, ok := parseIPv4(pkt)
	if !ok {
		// Not IPv4 (e.g. IPv6 router solicitations): nothing routes it.
		return
	}
	dst := p.dst()
	if isBroadcast(s, dst) {
		if s.Relay {
			w.relay(s, p, s.Self, netip.Addr{})
		}
		return
	}
	b := getBuf(len(p))
	copy(b, p)
	w.enqueue(b)
}

// relay copies a broadcast packet to the peers. except is not sent a copy
// (the originator of a packet relayed by the hub).
func (w *Wrapper) relay(s *state, p ipv4, outerSrc netip.Addr, except netip.Addr) {
	if p.proto() != protoUDP {
		return
	}
	if _, dport, ok := p.udpPorts(); ok && s.deny[dport] {
		return
	}
	if !w.limit.allow() {
		w.Stats.Dropped.Add(1)
		return
	}
	_, dport, _ := p.udpPorts()
	w.Stats.BroadcastsRelayed.Add(1)
	for _, peer := range s.desktop {
		if peer == except || peer == p.src() {
			continue
		}
		b := buildUDP(getBuf(relayHeader+len(p)), outerSrc, peer, netconf.RelayPort, netconf.RelayPort,
			uint16(w.ipID.Add(1)), relayMagic[:], p)
		w.Stats.RelayCopies.Add(1)
		w.enqueue(b)
	}
	if dport == netconf.ChatPort {
		// Phones do not run the BeamWG chat.
		return
	}
	for _, peer := range s.phones {
		if peer == except || peer == p.src() {
			continue
		}
		b := getBuf(len(p))
		copy(b, p)
		ipv4(b).rewriteDst(peer)
		w.Stats.RelayCopies.Add(1)
		w.enqueue(b)
	}
}

// Read implements tun.Device: AmneziaWG reads the next packets to send.
func (w *Wrapper) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	var p []byte
	select {
	case p = <-w.out:
	case <-w.closed:
		w.errMu.Lock()
		err := w.err
		w.errMu.Unlock()
		if err == nil {
			err = os.ErrClosed
		}
		return 0, err
	}
	n := 0
	for {
		sizes[n] = copy(bufs[n][offset:], p)
		putBuf(p)
		n++
		if n == len(bufs) {
			return n, nil
		}
		select {
		case p = <-w.out:
		default:
			return n, nil
		}
	}
}

// Write implements tun.Device: AmneziaWG delivers decrypted packets.
func (w *Wrapper) Write(bufs [][]byte, offset int) (int, error) {
	s := w.st.Load()
	toOS := make([][]byte, 0, len(bufs))
	for _, buf := range bufs {
		if keep := w.toOS(s, buf, offset); keep != nil {
			toOS = append(toOS, keep)
		}
	}
	if len(toOS) > 0 {
		if _, err := w.inner.Write(toOS, offset); err != nil {
			return 0, err
		}
	}
	return len(bufs), nil
}

// toOS decides what to do with a packet received from a peer. It returns the
// buffer to hand to the OS (possibly rewritten in place) or nil.
func (w *Wrapper) toOS(s *state, buf []byte, offset int) []byte {
	p, ok := parseIPv4(buf[offset:])
	if !ok {
		return nil
	}
	dst := p.dst()
	switch {
	case dst == s.Self:
		if inner, ok := w.decap(s, p); ok {
			n := copy(buf[offset:], inner)
			return buf[:offset+n]
		}
		return buf[:offset+len(p)]
	case isBroadcast(s, dst):
		// Raw broadcasts only come from stock clients (phones). The hub
		// passes them on to everybody else.
		if s.IsHub && s.Relay {
			w.relay(s, p, s.Self, p.src())
		}
		return buf[:offset+len(p)]
	case s.IsHub && s.Prefix.Contains(dst):
		kind, known := s.kinds[dst]
		switch {
		case !known:
			w.Stats.Dropped.Add(1)
		case kind == Phone:
			b := getBuf(len(p))
			copy(b, p)
			w.Stats.Forwarded.Add(1)
			w.enqueue(b)
		default:
			// Wrap packets for desktop peers so that they arrive with the
			// hub as source: the receiver's WireGuard accepts them even
			// if it still believes it has a direct path to the sender
			// (AllowedIPs are checked against the source address).
			b := buildUDP(getBuf(relayHeader+len(p)), s.Self, dst, netconf.RelayPort, netconf.RelayPort,
				uint16(w.ipID.Add(1)), relayMagic[:], p)
			w.Stats.Forwarded.Add(1)
			w.enqueue(b)
		}
		return nil
	default:
		w.Stats.Dropped.Add(1)
		return nil
	}
}

// decap unwraps an encapsulated packet addressed to us. Desktop peers wrap
// their broadcasts; the hub wraps everything it routes between desktop
// peers (possibly an already wrapped broadcast). The returned slice aliases p.
func (w *Wrapper) decap(s *state, p ipv4) ([]byte, bool) {
	inner, ok := w.unwrap(s, p, 0)
	if !ok {
		return nil, false
	}
	if _, idport, ok := inner.udpPorts(); ok && idport == netconf.ChatPort && isBroadcast(s, inner.dst()) {
		// Presence broadcasts go straight to the chat socket bound to our
		// own address.
		inner.rewriteDst(s.Self)
	}
	return inner, true
}

func (w *Wrapper) unwrap(s *state, p ipv4, depth int) (ipv4, bool) {
	if depth > 1 {
		return nil, false
	}
	sport, dport, ok := p.udpPorts()
	if !ok || dport != netconf.RelayPort || sport != netconf.RelayPort || p.dst() != s.Self {
		return nil, false
	}
	pl := p.payload()[8:]
	if len(pl) < len(relayMagic) || [4]byte(pl[:4]) != relayMagic {
		return nil, false
	}
	inner, ok := parseIPv4(pl[4:])
	if !ok || !s.Prefix.Contains(inner.src()) {
		return nil, false
	}
	outerSrc := p.src()
	fromHub := outerSrc == s.Hub
	switch dst := inner.dst(); {
	case isBroadcast(s, dst):
		// Only the originator itself or the hub may relay a broadcast.
		if inner.proto() != protoUDP || (inner.src() != outerSrc && !fromHub) {
			return nil, false
		}
		w.Stats.RelayReceived.Add(1)
		return inner, true
	case dst == s.Self && fromHub:
		// Traffic routed by the hub; it may carry another peer's
		// wrapped broadcast.
		if in2, ok := w.unwrap(s, inner, depth+1); ok {
			return in2, true
		}
		return inner, true
	}
	return nil, false
}

// File implements tun.Device.
func (w *Wrapper) File() *os.File { return w.inner.File() }

// MTU implements tun.Device.
func (w *Wrapper) MTU() (int, error) { return w.inner.MTU() }

// Name implements tun.Device.
func (w *Wrapper) Name() (string, error) { return w.inner.Name() }

// Events implements tun.Device.
func (w *Wrapper) Events() <-chan tun.Event { return w.inner.Events() }

// BatchSize implements tun.Device.
func (w *Wrapper) BatchSize() int { return w.inner.BatchSize() }

// Close implements tun.Device.
func (w *Wrapper) Close() error {
	var err error
	w.once.Do(func() {
		close(w.closed)
		err = w.inner.Close()
	})
	return err
}

// Inner returns the wrapped OS device.
func (w *Wrapper) Inner() tun.Device { return w.inner }

// rateLimiter is a small token bucket guarding against broadcast storms.
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func (r *rateLimiter) allow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.last.IsZero() {
		r.tokens = r.burst
	} else {
		r.tokens += now.Sub(r.last).Seconds() * r.rate
		if r.tokens > r.burst {
			r.tokens = r.burst
		}
	}
	r.last = now
	if r.tokens < 1 {
		return false
	}
	r.tokens--
	return true
}

// Encapsulate is exported for tests and diagnostics: it wraps a broadcast
// packet the way desktop peers exchange them.
func Encapsulate(src, dst netip.Addr, pkt []byte) []byte {
	return buildUDP(nil, src, dst, netconf.RelayPort, netconf.RelayPort, 1, relayMagic[:], pkt)
}

// BuildUDP builds an IPv4/UDP packet (used by tests).
func BuildUDP(src, dst netip.Addr, sport, dport uint16, payload []byte) []byte {
	return buildUDP(nil, src, dst, sport, dport, 1, payload)
}

// ValidUDPChecksum reports whether an IPv4/UDP packet has a correct checksum.
func ValidUDPChecksum(pkt []byte) bool {
	p, ok := parseIPv4(pkt)
	if !ok || p.proto() != protoUDP {
		return false
	}
	u := p.payload()
	if len(u) < 8 {
		return false
	}
	if binary.BigEndian.Uint16(u[6:]) == 0 {
		return true
	}
	return checksum(u, pseudo(p.src(), p.dst(), len(u))) == 0 && checksum(p[:p.ihl()], 0) == 0
}

func pseudo(src, dst netip.Addr, n int) uint32 {
	s, d := src.As4(), dst.As4()
	var sum uint32
	sum += uint32(s[0])<<8 | uint32(s[1])
	sum += uint32(s[2])<<8 | uint32(s[3])
	sum += uint32(d[0])<<8 | uint32(d[1])
	sum += uint32(d[2])<<8 | uint32(d[3])
	sum += protoUDP
	sum += uint32(n)
	return sum
}
