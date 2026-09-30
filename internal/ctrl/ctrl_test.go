package ctrl

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
)

func TestSealOpen(t *testing.T) {
	keys := netconf.DeriveKeys(netconf.NewSecret())
	box := NewBox(keys.Ctrl, keys.CtrlMagic)
	m := &Msg{Type: TypeJoin, From: "abc", Name: "PC", Cands: []string{"1.2.3.4:5"}}
	pkt, err := box.Seal(m)
	if err != nil {
		t.Fatal(err)
	}
	if binary.LittleEndian.Uint32(pkt) != keys.CtrlMagic || !box.Match(pkt) {
		t.Fatal("magic missing")
	}
	if bytes.Contains(pkt, []byte("PC")) {
		t.Fatal("plaintext leaked")
	}
	got, err := box.Open(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != TypeJoin || got.Name != "PC" || got.Cands[0] != "1.2.3.4:5" {
		t.Fatalf("got %+v", got)
	}

	// Tampering is detected.
	bad := append([]byte(nil), pkt...)
	bad[len(bad)-1] ^= 1
	if _, err := box.Open(bad); err == nil {
		t.Fatal("tampered packet accepted")
	}
	// A different network cannot read it.
	other := netconf.DeriveKeys(netconf.NewSecret())
	if _, err := NewBox(other.Ctrl, keys.CtrlMagic).Open(pkt); err == nil {
		t.Fatal("foreign key accepted")
	}
	// Stale messages are rejected.
	old, _ := box.Seal(&Msg{Type: TypePing, TS: time.Now().Add(-time.Hour).UnixMilli()})
	if _, err := box.Open(old); err != ErrStale {
		t.Fatalf("expected ErrStale, got %v", err)
	}
}

func TestRawSeal(t *testing.T) {
	var k [32]byte
	k[0] = 1
	s := Seal(k, []byte("hello"))
	p, err := Open(k, s)
	if err != nil || string(p) != "hello" {
		t.Fatal(err)
	}
	k[0] = 2
	if _, err := Open(k, s); err == nil {
		t.Fatal("wrong key accepted")
	}
	if _, err := Open(k, s[:10]); err == nil {
		t.Fatal("short input accepted")
	}
}
