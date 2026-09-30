package stun

import (
	"context"
	"encoding/hex"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	for _, s := range []string{"203.0.113.9:40000", "[2001:db8::7]:1234"} {
		addr := netip.MustParseAddrPort(s)
		tx := NewTxID()
		req := Request(tx)
		if !Is(req) || !IsBindingRequest(req) {
			t.Fatal("request not recognised")
		}
		resp := Response(tx, addr)
		if !Is(resp) || IsBindingRequest(resp) {
			t.Fatal("response not recognised")
		}
		gotTx, got, err := ParseResponse(resp)
		if err != nil || gotTx != tx || got != addr {
			t.Fatalf("got %v %v %v, want %v", gotTx, got, err, addr)
		}
	}
}

// Sample response from RFC 5769 section 2.2 (IPv4 XOR-MAPPED-ADDRESS
// 192.0.2.1:32853), including MESSAGE-INTEGRITY and FINGERPRINT attributes.
func TestRFC5769Vector(t *testing.T) {
	const vec = "0101003c2112a442b7e7a701bc34d686fa87dfae" +
		"8022000b7465737420766563746f7220" +
		"002000080001a147e112a643" +
		"000800142b91f599fd9e90c38c7489f92af9ba53f06be7d7" +
		"80280004c07d4c96"
	b, err := hex.DecodeString(vec)
	if err != nil {
		t.Fatal(err)
	}
	_, addr, err := ParseResponse(b)
	if err != nil {
		t.Fatal(err)
	}
	if addr != netip.MustParseAddrPort("192.0.2.1:32853") {
		t.Fatalf("got %v", addr)
	}
}

func TestIsRejectsGarbage(t *testing.T) {
	for _, b := range [][]byte{nil, make([]byte, 19), make([]byte, 20), {0xC0, 1, 0, 0, 0x21, 0x12, 0xA4, 0x42, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}} {
		if Is(b) {
			t.Errorf("accepted %x", b)
		}
	}
}

func TestServe(t *testing.T) {
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, srv)
	cl, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	tx := NewTxID()
	if _, err := cl.WriteTo(Request(tx), srv.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	cl.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1500)
	n, err := cl.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	gotTx, addr, err := ParseResponse(buf[:n])
	if err != nil || gotTx != tx {
		t.Fatal(err)
	}
	if addr != cl.LocalAddr().(*net.UDPAddr).AddrPort() {
		t.Fatalf("reflexive %v, local %v", addr, cl.LocalAddr())
	}
}
