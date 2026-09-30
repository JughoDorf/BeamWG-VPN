package magicsock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/conn"
	"github.com/amnezia-vpn/amneziawg-go/device"
	"github.com/amnezia-vpn/amneziawg-go/tun/tuntest"

	"github.com/jughodorf/beamwg-vpn/internal/ctrl"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/stun"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

func loopback(port uint16) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)
}

func TestSTUN(t *testing.T) {
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go stun.Serve(ctx, srv)

	c, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	got, err := c.STUN(ctx, srv.LocalAddr().(*net.UDPAddr).AddrPort())
	if err != nil {
		t.Fatal(err)
	}
	if got != loopback(c.Port()) {
		t.Fatalf("reflexive %v, want %v", got, loopback(c.Port()))
	}
	if c.RxSTUN.Load() != 1 {
		t.Fatal("STUN counter not updated")
	}
}

func TestCtrlAndBindDemux(t *testing.T) {
	a, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	keys := netconf.DeriveKeys(netconf.NewSecret())
	box := ctrl.NewBox(keys.Ctrl, keys.CtrlMagic)
	got := make(chan *ctrl.Msg, 1)
	b.SetCtrlHandler(keys.CtrlMagic, func(pkt []byte, src netip.AddrPort) bool {
		m, err := box.Open(pkt)
		if err != nil {
			return false
		}
		if src != loopback(a.Port()) {
			t.Errorf("wrong source %v", src)
		}
		got <- m
		return true
	})

	bind := b.Bind()
	fns, port, err := bind.Open(0)
	if err != nil || port != b.Port() || len(fns) != 1 {
		t.Fatalf("open: %v %v %v", fns, port, err)
	}
	if _, _, err := bind.Open(0); !errors.Is(err, conn.ErrBindAlreadyOpen) {
		t.Fatalf("second open: %v", err)
	}

	// A control packet goes to the handler.
	pkt, _ := box.Seal(&ctrl.Msg{Type: ctrl.TypePing, TX: 7})
	if err := a.WriteTo(pkt, loopback(b.Port())); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m.TX != 7 {
			t.Fatalf("got %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("control packet not delivered")
	}

	// A packet with the magic but invalid content and a regular packet both
	// reach the WireGuard receive function.
	fake := append([]byte(nil), pkt...)
	fake[len(fake)-1] ^= 0xff
	for _, p := range [][]byte{fake, []byte("wireguard-data")} {
		if err := a.WriteTo(p, loopback(b.Port())); err != nil {
			t.Fatal(err)
		}
	}
	bufs := make([][]byte, 4)
	for i := range bufs {
		bufs[i] = make([]byte, 2048)
	}
	sizes := make([]int, 4)
	eps := make([]conn.Endpoint, 4)
	var received [][]byte
	deadline := time.Now().Add(2 * time.Second)
	for len(received) < 2 && time.Now().Before(deadline) {
		n, err := fns[0](bufs, sizes, eps)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			received = append(received, append([]byte(nil), bufs[i][:sizes[i]]...))
			if eps[i].DstToString() != loopback(a.Port()).String() {
				t.Fatalf("endpoint %s", eps[i].DstToString())
			}
		}
	}
	if len(received) != 2 || !bytes.Equal(received[0], fake) || string(received[1]) != "wireguard-data" {
		t.Fatalf("received %q", received)
	}

	// After Close the receive function reports net.ErrClosed, and the bind
	// can be reopened.
	done := make(chan error, 1)
	go func() {
		_, err := fns[0](bufs, sizes, eps)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	bind.Close()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("receive after close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("receive did not unblock")
	}
	if _, _, err := bind.Open(b.Port()); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := bind.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := bind.Open(b.Port() + 1); err == nil {
		t.Fatal("rebinding to another port must fail")
	}
}

// awgPair is two real AmneziaWG devices connected over two shared sockets.
type awgPair struct {
	obf  netconf.Obfuscation
	a, b *awgNode
}

type awgNode struct {
	c    *Conn
	tun  *tuntest.ChannelTUN
	dev  *device.Device
	key  wgkey.Key
	addr netip.Addr
}

func newAWGPair(t *testing.T, subnet byte) *awgPair {
	return newAWGPairWith(t, subnet, nil)
}

func newAWGPairWith(t *testing.T, subnet byte, mut func(*netconf.Obfuscation)) *awgPair {
	t.Helper()
	p := &awgPair{obf: netconf.GenerateObfuscation()}
	if mut != nil {
		mut(&p.obf)
	}
	mk := func(host byte) *awgNode {
		c, err := Listen(0)
		if err != nil {
			t.Fatal(err)
		}
		ip := netip.AddrFrom4([4]byte{10, 144, subnet, host})
		n := &awgNode{c: c, tun: tuntest.NewChannelTUN(), key: wgkey.MustNewPrivate(), addr: ip}
		n.dev = device.NewDevice(n.tun.TUN(), c.Bind(), device.NewLogger(logLevel, ip.String()+" "))
		t.Cleanup(func() {
			n.dev.Close()
			n.c.Close()
		})
		return n
	}
	p.a, p.b = mk(1), mk(2)
	obf := ""
	if p.obf != (netconf.Obfuscation{}) {
		obf = p.obf.UAPI()
	}
	for _, n := range []*awgNode{p.a, p.b} {
		if err := n.dev.IpcSet(fmt.Sprintf("private_key=%s\n%s", n.key.Hex(), obf)); err != nil {
			t.Fatal(err)
		}
		if err := n.dev.Up(); err != nil {
			t.Fatal(err)
		}
	}
	p.connect(t)
	return p
}

// connect (re)creates the peers the way the engine does: the responder b
// has the peer installed before a initiates; a knows b's endpoint, b learns
// a's endpoint from the handshake (both sides initiating at once would make
// the handshakes cross).
func (p *awgPair) connect(t *testing.T) {
	t.Helper()
	if err := p.b.dev.IpcSet(fmt.Sprintf("public_key=%s\nremove=true\npublic_key=%s\nallowed_ip=%s/32\n",
		p.a.key.Public().Hex(), p.a.key.Public().Hex(), p.a.addr)); err != nil {
		t.Fatal(err)
	}
	if err := p.a.dev.IpcSet(fmt.Sprintf("public_key=%s\nremove=true\npublic_key=%s\nendpoint=%s\nallowed_ip=%s/32\npersistent_keepalive_interval=1\n",
		p.b.key.Public().Hex(), p.b.key.Public().Hex(), loopback(p.b.c.Port()), p.b.addr)); err != nil {
		t.Fatal(err)
	}
}

func (p *awgPair) tryPing() bool {
	msg := tuntest.Ping(p.b.addr, p.a.addr)
	p.a.tun.Outbound <- msg
	select {
	case <-p.b.tun.Inbound:
		return true
	case <-time.After(3 * time.Second):
		return false
	}
}

func (p *awgPair) ping(t *testing.T) {
	t.Helper()
	msg := tuntest.Ping(p.b.addr, p.a.addr)
	p.a.tun.Outbound <- msg
	select {
	case got := <-p.b.tun.Inbound:
		if !bytes.Equal(got, msg) {
			t.Fatal("payload mismatch")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("packet did not traverse the tunnel %s", p.a.addr)
	}
}

// TestAmneziaWGOverMagicsock runs two real AmneziaWG devices with
// obfuscation enabled over two shared sockets and checks that traffic flows.
func TestAmneziaWGOverMagicsock(t *testing.T) {
	p := newAWGPair(t, 1)
	for i := 0; i < 3; i++ {
		p.ping(t)
	}
	if p.a.c.RxWG.Load() == 0 || p.b.c.RxWG.Load() == 0 {
		t.Fatal("no WireGuard packets counted")
	}
	st, _ := p.a.dev.IpcGet()
	if !bytes.Contains([]byte(st), []byte(fmt.Sprintf("h1=%d", p.obf.H1))) {
		t.Fatalf("obfuscation not applied:\n%s", st)
	}
}

// TestSeveralNetworksInOneProcess guards against AmneziaWG implementations
// that keep the obfuscation parameters in global state: every network has
// its own parameters and all of them must keep working side by side.
func TestSeveralNetworksInOneProcess(t *testing.T) {
	first := newAWGPair(t, 2)
	first.ping(t)
	second := newAWGPair(t, 3)
	second.ping(t)
	// The first pair must still work after the second one was configured,
	// including new handshakes on fresh peers.
	first.connect(t)
	second.connect(t)
	first.ping(t)
	second.ping(t)
}

var logLevel = device.LogLevelError
