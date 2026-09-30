package netconf

import (
	"net/netip"
	"strings"
	"testing"
)

func TestGenerateObfuscationValid(t *testing.T) {
	for i := 0; i < 2000; i++ {
		o := GenerateObfuscation()
		if err := o.Validate(); err != nil {
			t.Fatalf("generated invalid params %+v: %v", o, err)
		}
		if o.Jmax > 300 {
			t.Fatalf("junk packets unexpectedly large: %+v", o)
		}
	}
}

func TestObfuscationValidate(t *testing.T) {
	good := Obfuscation{Jc: 4, Jmin: 40, Jmax: 70, S1: 20, S2: 30, H1: 5, H2: 6, H3: 7, H4: 8}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []func(*Obfuscation){
		func(o *Obfuscation) { o.Jc = 0 },
		func(o *Obfuscation) { o.Jmin = 80 },
		func(o *Obfuscation) { o.Jmax = 2000 },
		func(o *Obfuscation) { o.S2 = o.S1 + 56 },
		func(o *Obfuscation) { o.H3 = o.H1 },
		func(o *Obfuscation) { o.H2 = 2 },
	}
	for i, mut := range bad {
		o := good
		mut(&o)
		if o.Validate() == nil {
			t.Errorf("case %d: expected error for %+v", i, o)
		}
	}
}

func TestUAPIAndConf(t *testing.T) {
	o := Obfuscation{Jc: 4, Jmin: 40, Jmax: 70, S1: 20, S2: 30, H1: 5, H2: 6, H3: 7, H4: 8}
	want := "jc=4\njmin=40\njmax=70\ns1=20\ns2=30\nh1=5\nh2=6\nh3=7\nh4=8\n"
	if got := o.UAPI(); got != want {
		t.Fatalf("UAPI:\n%s\nwant:\n%s", got, want)
	}
	conf := strings.Join(o.ConfLines(), "\n")
	for _, s := range []string{"Jc = 4", "Jmin = 40", "Jmax = 70", "S1 = 20", "S2 = 30", "H1 = 5", "H4 = 8"} {
		if !strings.Contains(conf, s) {
			t.Errorf("conf lacks %q", s)
		}
	}
}

func TestNetworkID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewNetworkID()
		if len(id) != 10 || !ValidNetworkID(id) {
			t.Fatalf("bad id %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	if ValidNetworkID("ABC") || ValidNetworkID("hello world") || ValidNetworkID("iloveu1234") {
		t.Fatal("accepted invalid id")
	}
}

func TestSecretRoundTrip(t *testing.T) {
	s := NewSecret()
	p, err := ParseSecret(s.String())
	if err != nil || p != s {
		t.Fatalf("round trip failed: %v", err)
	}
	if _, err := ParseSecret("short"); err == nil {
		t.Fatal("accepted short secret")
	}
	var u Secret
	if err := u.UnmarshalText([]byte(s.String() + "=")); err != nil || u != s {
		t.Fatalf("padded form rejected: %v", err)
	}
}

func TestDeriveKeys(t *testing.T) {
	s := NewSecret()
	k1 := DeriveKeys(s)
	k2 := DeriveKeys(s)
	if k1 != k2 {
		t.Fatal("derivation is not deterministic")
	}
	if k1.Ctrl == k1.Signal {
		t.Fatal("ctrl and signal keys must differ")
	}
	if k1.CtrlMagic < 5 {
		t.Fatal("control magic collides with WireGuard message types")
	}
	if !strings.HasPrefix(k1.Topic, "bwg") || len(k1.Topic) != 35 {
		t.Fatalf("unexpected topic %q", k1.Topic)
	}
	other := DeriveKeys(NewSecret())
	if other.Ctrl == k1.Ctrl || other.Topic == k1.Topic {
		t.Fatal("different secrets produced identical keys")
	}
	o := GenerateObfuscationFor(s)
	for _, h := range o.Headers() {
		if h == k1.CtrlMagic {
			t.Fatal("header equals the control magic")
		}
	}
}

func TestSubnets(t *testing.T) {
	p, err := RandomSubnet(nil)
	if err != nil || p.Bits() != 24 || !SubnetBase.Contains(p.Addr()) {
		t.Fatalf("bad subnet %v %v", p, err)
	}
	var taken []netip.Prefix
	for i := 0; i < 256; i++ {
		p, err := RandomSubnet(taken)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		if Overlaps(p, taken) {
			t.Fatalf("overlap: %v", p)
		}
		taken = append(taken, p)
	}
	if _, err := RandomSubnet(taken); err == nil {
		t.Fatal("expected exhaustion error")
	}
}

func TestAddresses(t *testing.T) {
	p := netip.MustParsePrefix("10.144.7.0/24")
	if HubAddr(p).String() != "10.144.7.1" {
		t.Fatal(HubAddr(p))
	}
	if BroadcastAddr(p).String() != "10.144.7.255" {
		t.Fatal(BroadcastAddr(p))
	}
	used := map[netip.Addr]bool{netip.MustParseAddr("10.144.7.2"): true}
	a, err := AllocateAddr(p, used)
	if err != nil || a.String() != "10.144.7.3" {
		t.Fatal(a, err)
	}
	small := netip.MustParsePrefix("10.144.7.0/30")
	a, err = AllocateAddr(small, nil)
	if err != nil || a.String() != "10.144.7.2" {
		t.Fatal(a, err)
	}
	if _, err := AllocateAddr(small, map[netip.Addr]bool{a: true}); err == nil {
		t.Fatal("expected full network")
	}
	if ValidateSubnet(netip.MustParsePrefix("10.144.7.0/24")) != nil {
		t.Fatal("valid subnet rejected")
	}
	for _, s := range []string{"8.8.8.0/24", "10.144.7.5/24", "10.0.0.0/8", "10.1.1.0/30"} {
		if ValidateSubnet(netip.MustParsePrefix(s)) == nil {
			t.Errorf("accepted %s", s)
		}
	}
}
