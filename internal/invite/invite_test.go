package invite

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

func sample() Invite {
	return Invite{
		NetworkID: netconf.NewNetworkID(),
		Name:      "Игровая сеть & co",
		HubKey:    wgkey.MustNewPrivate().Public(),
		Secret:    netconf.NewSecret(),
		Endpoints: []netip.AddrPort{
			netip.MustParseAddrPort("203.0.113.7:51820"),
			netip.MustParseAddrPort("192.168.1.10:51820"),
		},
	}
}

func TestRoundTrip(t *testing.T) {
	inv := sample()
	link := inv.String()
	if !strings.HasPrefix(link, "beamwg://join?net="+inv.NetworkID+"&") {
		t.Fatalf("unexpected link %s", link)
	}
	if !strings.Contains(link, "pubkey=") {
		t.Fatal("link lacks pubkey")
	}
	got, err := Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	if got.NetworkID != inv.NetworkID || got.Name != inv.Name || got.HubKey != inv.HubKey ||
		got.Secret != inv.Secret || len(got.Endpoints) != 2 || got.Endpoints[1] != inv.Endpoints[1] {
		t.Fatalf("mismatch:\n%+v\n%+v", got, inv)
	}
}

func TestParseVariants(t *testing.T) {
	inv := sample()
	link := inv.String()
	query := link[strings.Index(link, "?")+1:]
	variants := []string{
		link,
		"  " + link + "\n",
		"<" + link + ">",
		"myvpn://join?" + query,
		"beamwg:///join?" + query,
		"?" + query,
		query,
	}
	for _, v := range variants {
		got, err := Parse(v)
		if err != nil {
			t.Errorf("%q: %v", v, err)
			continue
		}
		if got.NetworkID != inv.NetworkID || got.HubKey != inv.HubKey {
			t.Errorf("%q: wrong content", v)
		}
	}
	// Standard base64 keys (with + and /) are accepted when escaped.
	std := strings.Replace(link, "pubkey="+inv.HubKey.URLString(), "pubkey="+strings.NewReplacer("+", "%2B", "/", "%2F", "=", "%3D").Replace(inv.HubKey.String()), 1)
	if got, err := Parse(std); err != nil || got.HubKey != inv.HubKey {
		t.Errorf("std base64 key: %v", err)
	}
}

func TestSignalURLs(t *testing.T) {
	for _, sig := range []string{
		"none",
		"https://ntfy.sh",
		"http://203.0.113.10:8080",
		"ntfy+https://ntfy.example.org",
		"ntfy+http://10.0.0.1:8080",
		"firebase+https://beamwg-demo-default-rtdb.firebaseio.com",
		"supabase+https://abcd.supabase.co?key=anon.jwt.token",
	} {
		inv := sample()
		inv.Signal = sig
		got, err := Parse(inv.String())
		if err != nil {
			t.Errorf("%s: %v", sig, err)
			continue
		}
		if got.Signal != sig {
			t.Errorf("%s: parsed as %q", sig, got.Signal)
		}
	}
}

func TestHost(t *testing.T) {
	inv := sample()
	inv.Host = "myhome.keenetic.pro:41000"
	got, err := Parse(inv.String())
	if err != nil || got.Host != inv.Host {
		t.Fatalf("host round trip: %q %v", got.Host, err)
	}
	for _, bad := range []string{"myhome.keenetic.pro", "bad_name.com:1", "x.com:0", "x.com:70000", "-a.com:5"} {
		inv.Host = bad
		if _, err := Parse(inv.String()); err == nil {
			t.Errorf("accepted host %q", bad)
		}
	}
}

func TestParseErrors(t *testing.T) {
	inv := sample()
	cases := []string{
		"",
		"https://example.com/",
		"beamwg://leave?net=" + inv.NetworkID,
		"beamwg://join?net=" + inv.NetworkID,
		"beamwg://join?net=bad!&pubkey=" + inv.HubKey.URLString() + "&key=" + inv.Secret.String(),
		"beamwg://join?net=" + inv.NetworkID + "&pubkey=abc&key=" + inv.Secret.String(),
		"beamwg://join?net=" + inv.NetworkID + "&pubkey=" + inv.HubKey.URLString() + "&key=" + inv.Secret.String() + "&ep=nonsense",
		"beamwg://join?net=" + inv.NetworkID + "&pubkey=" + inv.HubKey.URLString() + "&key=" + inv.Secret.String() + "&sig=ftp://x",
		"beamwg://join?net=" + inv.NetworkID + "&pubkey=" + inv.HubKey.URLString() + "&key=" + inv.Secret.String() + "&sig=mqtt+https://x",
		"beamwg://join?net=" + inv.NetworkID + "&pubkey=" + inv.HubKey.URLString() + "&key=" + inv.Secret.String() + "&sig=https://",
	}
	for _, c := range cases {
		if _, err := Parse(c); err == nil {
			t.Errorf("accepted %q", c)
		}
	}
}
