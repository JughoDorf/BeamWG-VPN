package engine

import (
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/tun"

	"github.com/jughodorf/beamwg-vpn/internal/invite"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/platform"
	"github.com/jughodorf/beamwg-vpn/internal/portmap"
	"github.com/jughodorf/beamwg-vpn/internal/signal"
)

// nullTUN is a virtual adapter that never produces packets and drops
// everything written to it.
type nullTUN struct {
	closed chan struct{}
	once   sync.Once
	events chan tun.Event
}

func newNullTUN() *nullTUN {
	t := &nullTUN{closed: make(chan struct{}), events: make(chan tun.Event, 1)}
	t.events <- tun.EventUp
	return t
}
func (t *nullTUN) File() *os.File { return nil }
func (t *nullTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	<-t.closed
	return 0, os.ErrClosed
}
func (t *nullTUN) Write(bufs [][]byte, offset int) (int, error) { return len(bufs), nil }
func (t *nullTUN) MTU() (int, error)                            { return 1280, nil }
func (t *nullTUN) Name() (string, error)                        { return "null", nil }
func (t *nullTUN) Events() <-chan tun.Event                     { return t.events }
func (t *nullTUN) BatchSize() int                               { return 1 }
func (t *nullTUN) Close() error {
	t.once.Do(func() { close(t.closed); close(t.events) })
	return nil
}

func testOptions(t *testing.T, name string) Options {
	return Options{
		Profile:     func() string { return name },
		Version:     "test",
		STUNServers: []string{"127.0.0.1:9"}, // unreachable: no STUN in unit tests
		Logf: func(f string, a ...any) {
			if testing.Verbose() {
				t.Logf(name+": "+f, a...)
			}
		},
		CreateTUN:    func(string, int) (tun.Device, error) { return newNullTUN(), nil },
		ConfigureTUN: func(tun.Device, platform.InterfaceOptions) error { return nil },
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func startHub(t *testing.T, sig string) *Engine {
	t.Helper()
	cfg := NewHubConfig("Test", netip.MustParsePrefix("10.144.77.0/24"), 0)
	cfg.NoPortMapping = true
	cfg.Signal = sig
	hub := New(cfg, testOptions(t, "hub"))
	if err := hub.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Stop)
	waitFor(t, "hub online", 5*time.Second, func() bool { return hub.Status().State == StateOnline })
	return hub
}

// memberFor joins hub with an invitation whose endpoints are replaced by
// eps. The member learns the signaling service from the invitation only.
func memberFor(t *testing.T, hub *Engine, eps []netip.AddrPort, sig string) *Engine {
	t.Helper()
	link, err := hub.Invite()
	if err != nil {
		t.Fatal(err)
	}
	inv, err := invite.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Signal != sig {
		t.Fatalf("invitation names signaling %q, want %q", inv.Signal, sig)
	}
	inv.Endpoints = eps
	m := New(NewMemberConfig(inv), testOptions(t, "member"))
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Stop)
	return m
}

func TestJoinDirect(t *testing.T) {
	hub := startHub(t, "none")
	ep := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), hub.sock.Port())
	m := memberFor(t, hub, []netip.AddrPort{ep}, "none")
	waitFor(t, "member online", 10*time.Second, func() bool { return m.Status().State == StateOnline })
	st := m.Config()
	if !st.Joined || st.Address != netip.MustParseAddr("10.144.77.2") || st.Obf != hub.Config().Obf {
		t.Fatalf("unexpected member config %+v", st)
	}
	hs := hub.Status()
	if len(hs.Members) != 2 || hs.Members[1].Name != "member" {
		t.Fatalf("hub members: %+v", hs.Members)
	}
	waitFor(t, "hub sees member online", 10*time.Second, func() bool { return hub.Status().Members[1].Online })
}

// With a DNS name set as the external address (KeenDNS and the like) the
// invitation carries the name instead of the public address, and the member
// finds the hub by resolving it.
func TestJoinByHostName(t *testing.T) {
	hub := startHub(t, "none")
	name := "localhost"
	if err := hub.Apply(Settings{EndpointOverride: &name}); err != nil {
		t.Fatal(err)
	}
	link, err := hub.Invite()
	if err != nil {
		t.Fatal(err)
	}
	inv, err := invite.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	want := "localhost:" + strconv.Itoa(int(hub.sock.Port()))
	if inv.Host != want {
		t.Fatalf("invitation host %q, want %q (%s)", inv.Host, want, link)
	}
	inv.Endpoints = nil // only the name
	m := New(NewMemberConfig(inv), testOptions(t, "member"))
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Stop)
	waitFor(t, "member online via host name", 15*time.Second, func() bool { return m.Status().State == StateOnline })
	if m.Config().HubHost != want {
		t.Fatalf("member hub host %q", m.Config().HubHost)
	}
}

func TestJoinViaSignaling(t *testing.T) {
	srv := httptest.NewServer(signal.NewServer())
	// Registered before the engines so that it closes after them.
	t.Cleanup(srv.Close)
	sig := "ntfy+" + srv.URL
	hub := startHub(t, sig)
	// The invitation carries no reachable endpoint: the member must use
	// the signaling service and punch through.
	dead := netip.MustParseAddrPort("127.0.0.1:9")
	m := memberFor(t, hub, []netip.AddrPort{dead}, sig)
	waitFor(t, "member online via signaling", 20*time.Second, func() bool { return m.Status().State == StateOnline })
}

func TestApprovalAndRemoval(t *testing.T) {
	hub := startHub(t, "none")
	on := true
	if err := hub.Apply(Settings{RequireApproval: &on}); err != nil {
		t.Fatal(err)
	}
	ep := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), hub.sock.Port())
	m := memberFor(t, hub, []netip.AddrPort{ep}, "none")
	waitFor(t, "waiting state", 10*time.Second, func() bool { return m.Status().State == StateWaiting })
	pend := hub.Status().Pending
	if len(pend) != 1 {
		t.Fatalf("pending: %+v", pend)
	}
	k := m.PublicKey()
	if err := hub.Approve(k); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "member online", 10*time.Second, func() bool { return m.Status().State == StateOnline })
	if err := hub.RemoveMember(k, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "member notices removal", 40*time.Second, func() bool { return m.Status().State == StateError })
	if !strings.Contains(m.Status().Error, "удалил") {
		t.Fatalf("unexpected error %q", m.Status().Error)
	}
}

func TestPhoneConfig(t *testing.T) {
	hub := startHub(t, "none")
	on := "vpn.example.org"
	if err := hub.Apply(Settings{EndpointOverride: &on}); err != nil {
		t.Fatal(err)
	}
	pc, err := hub.AddPhone("Pixel")
	if err != nil {
		t.Fatal(err)
	}
	if pc.IP != "10.144.77.2" || pc.Source != "manual" || !strings.HasPrefix(pc.Endpoint, "vpn.example.org:") {
		t.Fatalf("unexpected phone config %+v", pc)
	}
	obf := hub.Config().Obf
	for _, want := range []string{
		"[Interface]", "Address = 10.144.77.2/24", "MTU = 1280",
		"PublicKey = " + hub.PublicKey().String(), "AllowedIPs = 10.144.77.0/24",
		"Endpoint = " + pc.Endpoint, "PersistentKeepalive = 25",
	} {
		if !strings.Contains(pc.Config, want) {
			t.Errorf("config lacks %q:\n%s", want, pc.Config)
		}
	}
	for _, l := range obf.ConfLines() {
		if !strings.Contains(pc.Config, l) {
			t.Errorf("config lacks %q", l)
		}
	}
	if len(pc.QR) < 100 || string(pc.QR[1:4]) != "PNG" {
		t.Fatal("QR is not a PNG")
	}
	again, err := hub.PhoneConfig(hub.Config().Members[0].Key)
	if err != nil || again.Config != pc.Config {
		t.Fatalf("regenerated config differs: %v", err)
	}
	if hub.Status().Members[1].Kind != KindPhone {
		t.Fatal("phone not listed")
	}
	_ = netconf.DefaultMTU
}

// The router maps the port on its own address, but traffic leaves through
// another one (VPN on the router, provider NAT): phones cannot connect, and
// the user must be told why.
func TestEndpointWarnsWhenExitAddressDiffers(t *testing.T) {
	hub := startHub(t, "none")
	port := hub.sock.Port()
	check := func(refl string) string {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		hub.mapping = &portmap.Mapping{Method: "UPnP", External: netip.MustParseAddrPort("77.82.87.250:" + strconv.Itoa(int(port)))}
		hub.reflexive = []netip.AddrPort{netip.MustParseAddrPort(refl + ":" + strconv.Itoa(int(port)))}
		ep, src, warn := hub.publicEndpointLocked()
		if src != "UPnP" || !strings.HasPrefix(ep, "77.82.87.250:") {
			t.Fatalf("endpoint %s (%s)", ep, src)
		}
		return warn
	}
	if w := check("85.155.125.84"); !strings.Contains(w, "85.155.125.84") || !strings.Contains(w, "VPN") {
		t.Fatalf("no warning for a different exit address: %q", w)
	}
	if w := check("77.82.87.250"); w != "" {
		t.Fatalf("unexpected warning: %q", w)
	}
}
