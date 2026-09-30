package router

import (
	"bytes"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/tun"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
)

// fakeTUN is an in-memory OS device.
type fakeTUN struct {
	toRead  chan []byte
	mu      sync.Mutex
	written [][]byte
	events  chan tun.Event
	closed  chan struct{}
	once    sync.Once
}

func newFakeTUN() *fakeTUN {
	return &fakeTUN{toRead: make(chan []byte, 16), events: make(chan tun.Event, 1), closed: make(chan struct{})}
}

func (f *fakeTUN) File() *os.File { return nil }
func (f *fakeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case p := <-f.toRead:
		sizes[0] = copy(bufs[0][offset:], p)
		return 1, nil
	case <-f.closed:
		return 0, os.ErrClosed
	}
}
func (f *fakeTUN) Write(bufs [][]byte, offset int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range bufs {
		f.written = append(f.written, append([]byte(nil), b[offset:]...))
	}
	return len(bufs), nil
}
func (f *fakeTUN) MTU() (int, error)        { return 1280, nil }
func (f *fakeTUN) Name() (string, error)    { return "fake", nil }
func (f *fakeTUN) Events() <-chan tun.Event { return f.events }
func (f *fakeTUN) BatchSize() int           { return 1 }
func (f *fakeTUN) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}
func (f *fakeTUN) takeWritten() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.written
	f.written = nil
	return w
}

var (
	prefix = netip.MustParsePrefix("10.144.1.0/24")
	hub    = netip.MustParseAddr("10.144.1.1")
	pcA    = netip.MustParseAddr("10.144.1.2")
	pcB    = netip.MustParseAddr("10.144.1.3")
	phone  = netip.MustParseAddr("10.144.1.5")
	bcast  = netip.MustParseAddr("10.144.1.255")
	limBc  = netip.MustParseAddr("255.255.255.255")
)

func peersExcept(self netip.Addr) []Peer {
	all := []Peer{{hub, Desktop}, {pcA, Desktop}, {pcB, Desktop}, {phone, Phone}}
	var out []Peer
	for _, p := range all {
		if p.IP != self {
			out = append(out, p)
		}
	}
	return out
}

func newWrapper(t *testing.T, self netip.Addr) (*Wrapper, *fakeTUN) {
	t.Helper()
	f := newFakeTUN()
	w := New(f, Config{Self: self, Prefix: prefix, Hub: hub, IsHub: self == hub, Peers: peersExcept(self), Relay: true, DenyPorts: DefaultDenyPorts})
	t.Cleanup(func() { w.Close() })
	return w, f
}

// readN reads exactly n packets queued for AmneziaWG.
func readN(t *testing.T, w *Wrapper, n int) [][]byte {
	t.Helper()
	var out [][]byte
	bufs := [][]byte{make([]byte, 4096), make([]byte, 4096)}
	sizes := make([]int, 2)
	for len(out) < n {
		done := make(chan int, 1)
		go func() {
			k, _ := w.Read(bufs, sizes, 16)
			done <- k
		}()
		select {
		case k := <-done:
			for i := 0; i < k; i++ {
				out = append(out, append([]byte(nil), bufs[i][16:16+sizes[i]]...))
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("got %d packets, want %d", len(out), n)
		}
	}
	return out
}

func expectNothingQueued(t *testing.T, w *Wrapper) {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	if len(w.out) != 0 {
		t.Fatalf("unexpected %d queued packets", len(w.out))
	}
}

func dstOf(p []byte) netip.Addr { v, _ := parseIPv4(p); return v.dst() }
func srcOf(p []byte) netip.Addr { v, _ := parseIPv4(p); return v.src() }

func writeFromPeer(w *Wrapper, pkt []byte) {
	buf := make([]byte, 16+len(pkt), 16+len(pkt)+64)
	copy(buf[16:], pkt)
	w.Write([][]byte{buf}, 16)
}

func TestUnicastPassThrough(t *testing.T) {
	w, f := newWrapper(t, pcA)
	pkt := BuildUDP(pcA, pcB, 1000, 2000, []byte("hi"))
	f.toRead <- pkt
	got := readN(t, w, 1)
	if !bytes.Equal(got[0], pkt) {
		t.Fatal("unicast packet modified")
	}
}

func TestLocalBroadcastRelay(t *testing.T) {
	w, f := newWrapper(t, pcA)
	orig := BuildUDP(pcA, bcast, 4445, 4445, []byte("MOTD game server"))
	f.toRead <- orig
	got := readN(t, w, 3)
	expectNothingQueued(t, w)

	seen := map[netip.Addr][]byte{}
	for _, p := range got {
		seen[dstOf(p)] = p
		if !ValidUDPChecksum(p) {
			t.Errorf("bad checksum in copy to %v", dstOf(p))
		}
	}
	for _, d := range []netip.Addr{hub, pcB} {
		p := seen[d]
		if p == nil {
			t.Fatalf("no copy for desktop %v", d)
		}
		if srcOf(p) != pcA {
			t.Fatal("outer source must be the sender")
		}
		if !bytes.Contains(p, orig) || !bytes.Contains(p, relayMagic[:]) {
			t.Fatal("desktop copy is not encapsulated")
		}
	}
	ph := seen[phone]
	if ph == nil {
		t.Fatal("no copy for phone")
	}
	if !bytes.Contains(ph, []byte("MOTD game server")) || len(ph) != len(orig) || srcOf(ph) != pcA {
		t.Fatal("phone copy must be the original packet re-addressed")
	}
	if w.Stats.BroadcastsRelayed.Load() != 1 || w.Stats.RelayCopies.Load() != 3 {
		t.Fatal("stats not updated")
	}

	// Limited broadcast and multicast are relayed too.
	f.toRead <- BuildUDP(pcA, limBc, 1, 2, []byte("x"))
	readN(t, w, 3)
	f.toRead <- BuildUDP(pcA, netip.MustParseAddr("224.0.2.60"), 4445, 4445, []byte("[MOTD]x[/MOTD]"))
	readN(t, w, 3)
}

func TestRelayFilters(t *testing.T) {
	w, f := newWrapper(t, pcA)
	// Denied discovery protocols are not relayed.
	f.toRead <- BuildUDP(pcA, netip.MustParseAddr("224.0.0.251"), 5353, 5353, []byte("mdns"))
	expectNothingQueued(t, w)
	// Presence broadcasts are not sent to phones.
	f.toRead <- BuildUDP(pcA, bcast, netconf.ChatPort, netconf.ChatPort, []byte("hello"))
	got := readN(t, w, 2)
	for _, p := range got {
		if dstOf(p) == phone {
			t.Fatal("chat broadcast sent to phone")
		}
	}
	expectNothingQueued(t, w)
	// Relay disabled.
	cfg := w.Config()
	cfg.Relay = false
	w.Update(cfg)
	f.toRead <- BuildUDP(pcA, bcast, 4445, 4445, []byte("x"))
	expectNothingQueued(t, w)
}

func TestDecapsulation(t *testing.T) {
	w, f := newWrapper(t, pcB)
	orig := BuildUDP(pcA, bcast, 4445, 4445, []byte("game"))
	writeFromPeer(w, Encapsulate(pcA, pcB, orig))
	got := f.takeWritten()
	if len(got) != 1 || !bytes.Equal(got[0], orig) {
		t.Fatalf("expected original broadcast, got %x", got)
	}
	// Relayed by the hub on behalf of a phone.
	fromPhone := BuildUDP(phone, bcast, 19132, 19132, []byte("mcpe"))
	writeFromPeer(w, Encapsulate(hub, pcB, fromPhone))
	got = f.takeWritten()
	if len(got) != 1 || !bytes.Equal(got[0], fromPhone) {
		t.Fatal("hub relay not unwrapped")
	}
	// Presence broadcasts are re-addressed to the local chat socket.
	hello := BuildUDP(pcA, bcast, netconf.ChatPort, netconf.ChatPort, []byte(`{"t":"hello"}`))
	writeFromPeer(w, Encapsulate(pcA, pcB, hello))
	got = f.takeWritten()
	if len(got) != 1 || dstOf(got[0]) != pcB || !ValidUDPChecksum(got[0]) {
		t.Fatal("presence broadcast not delivered to self")
	}
	// Spoofing another member's source or injecting unicast is refused
	// (the packet is left as an ordinary datagram to the relay port).
	spoof := Encapsulate(pcA, pcB, BuildUDP(phone, bcast, 1, 2, []byte("x")))
	writeFromPeer(w, spoof)
	unicast := Encapsulate(pcA, pcB, BuildUDP(pcA, netip.MustParseAddr("127.0.0.1"), 1, 2, []byte("x")))
	writeFromPeer(w, unicast)
	for _, p := range f.takeWritten() {
		if dstOf(p) != pcB {
			t.Fatal("injected packet delivered")
		}
	}
}

func TestHubForwarding(t *testing.T) {
	w, f := newWrapper(t, hub)
	// Towards a desktop peer the packet is wrapped with the hub as source.
	pkt := BuildUDP(phone, pcB, 5000, 6000, []byte("to pc"))
	writeFromPeer(w, pkt)
	if len(f.takeWritten()) != 0 {
		t.Fatal("forwarded packet leaked to the hub OS")
	}
	got := readN(t, w, 1)
	if dstOf(got[0]) != pcB || srcOf(got[0]) != hub || !bytes.Contains(got[0], pkt) || !ValidUDPChecksum(got[0]) {
		t.Fatal("packet to a desktop peer must be encapsulated by the hub")
	}
	// Towards a phone it is forwarded unchanged.
	back := BuildUDP(pcB, phone, 6000, 5000, []byte("to phone"))
	writeFromPeer(w, back)
	got = readN(t, w, 1)
	if !bytes.Equal(got[0], back) {
		t.Fatal("packet to a phone must be forwarded as is")
	}
	// Unknown destinations are dropped.
	writeFromPeer(w, BuildUDP(phone, netip.MustParseAddr("10.144.1.77"), 1, 2, nil))
	expectNothingQueued(t, w)
	// Packets for the hub itself reach its OS.
	writeFromPeer(w, BuildUDP(phone, hub, 1, 2, []byte("me")))
	if len(f.takeWritten()) != 1 {
		t.Fatal("local packet not delivered")
	}
}

func TestMemberUnwrapsHubTraffic(t *testing.T) {
	w, f := newWrapper(t, pcB)
	// Unicast routed by the hub.
	uni := BuildUDP(phone, pcB, 5000, 6000, []byte("via hub"))
	writeFromPeer(w, Encapsulate(hub, pcB, uni))
	if got := f.takeWritten(); len(got) != 1 || !bytes.Equal(got[0], uni) {
		t.Fatalf("hub-routed unicast not unwrapped: %x", got)
	}
	// A member's wrapped broadcast routed (and wrapped again) by the hub.
	bc := BuildUDP(pcA, bcast, 4445, 4445, []byte("game"))
	writeFromPeer(w, Encapsulate(hub, pcB, Encapsulate(pcA, pcB, bc)))
	if got := f.takeWritten(); len(got) != 1 || !bytes.Equal(got[0], bc) {
		t.Fatal("double encapsulation not unwrapped")
	}
	// Only the hub may inject unicast.
	writeFromPeer(w, Encapsulate(pcA, pcB, BuildUDP(pcA, pcB, 1, 2, []byte("x"))))
	for _, p := range f.takeWritten() {
		if v, _ := parseIPv4(p); v.proto() == protoUDP {
			if _, dp, _ := v.udpPorts(); dp != netconf.RelayPort {
				t.Fatal("unicast injected by a non-hub peer")
			}
		}
	}
}

func TestHubRelaysPhoneBroadcast(t *testing.T) {
	w, f := newWrapper(t, hub)
	pkt := BuildUDP(phone, bcast, 19132, 19132, []byte("mcpe ping"))
	writeFromPeer(w, pkt)
	if got := f.takeWritten(); len(got) != 1 || !bytes.Equal(got[0], pkt) {
		t.Fatal("phone broadcast not delivered to hub OS")
	}
	got := readN(t, w, 2)
	expectNothingQueued(t, w)
	for _, p := range got {
		d := dstOf(p)
		if d != pcA && d != pcB {
			t.Fatalf("unexpected copy to %v", d)
		}
		if srcOf(p) != hub {
			t.Fatal("hub relays must use the hub as outer source")
		}
	}
}

func TestMemberDropsTransit(t *testing.T) {
	w, f := newWrapper(t, pcA)
	writeFromPeer(w, BuildUDP(pcB, phone, 1, 2, nil))
	expectNothingQueued(t, w)
	if len(f.takeWritten()) != 0 {
		t.Fatal("transit packet delivered on a member")
	}
}

func TestChecksumHelpers(t *testing.T) {
	p := BuildUDP(pcA, bcast, 1234, 4321, []byte("payload with odd len"))
	if !ValidUDPChecksum(p) {
		t.Fatal("fresh packet invalid")
	}
	v, _ := parseIPv4(p)
	v.rewriteDst(phone)
	if !ValidUDPChecksum(p) || dstOf(p) != phone {
		t.Fatal("incremental update broke the checksum")
	}
}

func TestRateLimit(t *testing.T) {
	r := rateLimiter{rate: 10, burst: 5}
	n := 0
	for i := 0; i < 100; i++ {
		if r.allow() {
			n++
		}
	}
	if n != 5 {
		t.Fatalf("allowed %d, want burst of 5", n)
	}
}
