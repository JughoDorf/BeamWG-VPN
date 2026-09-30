// Package stun implements the small subset of STUN (RFC 5389) needed to
// discover the public (server reflexive) address of a UDP socket: binding
// requests, binding responses with (XOR-)MAPPED-ADDRESS and a tiny server.
package stun

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
)

const (
	magicCookie     = 0x2112A442
	headerLen       = 20
	bindingRequest  = 0x0001
	bindingSuccess  = 0x0101
	attrMappedAddr  = 0x0001
	attrXorMapped   = 0x0020
	attrXorMappedV2 = 0x8020 // pre-RFC servers
	attrSoftware    = 0x8022
	familyIPv4      = 0x01
	familyIPv6      = 0x02
)

// TxID is a STUN transaction identifier.
type TxID [12]byte

// NewTxID returns a random transaction identifier.
func NewTxID() TxID {
	var t TxID
	if _, err := rand.Read(t[:]); err != nil {
		panic(err)
	}
	return t
}

// Request builds a binding request.
func Request(tx TxID) []byte {
	b := make([]byte, headerLen)
	binary.BigEndian.PutUint16(b[0:], bindingRequest)
	binary.BigEndian.PutUint16(b[2:], 0)
	binary.BigEndian.PutUint32(b[4:], magicCookie)
	copy(b[8:], tx[:])
	return b
}

// Is reports whether b looks like a STUN message. It is cheap and is used to
// demultiplex STUN from other traffic on a shared socket.
func Is(b []byte) bool {
	if len(b) < headerLen || b[0]&0xC0 != 0 {
		return false
	}
	if binary.BigEndian.Uint32(b[4:]) != magicCookie {
		return false
	}
	return int(binary.BigEndian.Uint16(b[2:]))+headerLen == len(b)
}

// Transaction returns the transaction id of a STUN message.
func Transaction(b []byte) (TxID, bool) {
	var t TxID
	if !Is(b) {
		return t, false
	}
	copy(t[:], b[8:20])
	return t, true
}

// IsBindingRequest reports whether b is a binding request.
func IsBindingRequest(b []byte) bool {
	return Is(b) && binary.BigEndian.Uint16(b[0:]) == bindingRequest
}

// ErrMalformed is returned for responses that cannot be parsed.
var ErrMalformed = errors.New("stun: malformed message")

// ParseResponse extracts the reflexive address from a binding success response.
func ParseResponse(b []byte) (TxID, netip.AddrPort, error) {
	var tx TxID
	if !Is(b) {
		return tx, netip.AddrPort{}, ErrMalformed
	}
	if binary.BigEndian.Uint16(b[0:]) != bindingSuccess {
		return tx, netip.AddrPort{}, errors.New("stun: not a binding success response")
	}
	copy(tx[:], b[8:20])
	var mapped, xored netip.AddrPort
	attrs := b[headerLen:]
	for len(attrs) >= 4 {
		typ := binary.BigEndian.Uint16(attrs[0:])
		l := int(binary.BigEndian.Uint16(attrs[2:]))
		if 4+l > len(attrs) {
			return tx, netip.AddrPort{}, ErrMalformed
		}
		val := attrs[4 : 4+l]
		switch typ {
		case attrXorMapped, attrXorMappedV2:
			if ap, ok := parseAddr(val, true, b[4:20]); ok {
				xored = ap
			}
		case attrMappedAddr:
			if ap, ok := parseAddr(val, false, nil); ok {
				mapped = ap
			}
		}
		pad := (4 - l%4) % 4
		if 4+l+pad > len(attrs) {
			break
		}
		attrs = attrs[4+l+pad:]
	}
	switch {
	case xored.IsValid():
		return tx, xored, nil
	case mapped.IsValid():
		return tx, mapped, nil
	}
	return tx, netip.AddrPort{}, errors.New("stun: response without mapped address")
}

func parseAddr(v []byte, xor bool, cookieTx []byte) (netip.AddrPort, bool) {
	if len(v) < 4 {
		return netip.AddrPort{}, false
	}
	port := binary.BigEndian.Uint16(v[2:])
	if xor {
		port ^= uint16(magicCookie >> 16)
	}
	switch v[1] {
	case familyIPv4:
		if len(v) < 8 {
			return netip.AddrPort{}, false
		}
		var a [4]byte
		copy(a[:], v[4:8])
		if xor {
			for i := range a {
				a[i] ^= cookieTx[i]
			}
		}
		return netip.AddrPortFrom(netip.AddrFrom4(a), port), true
	case familyIPv6:
		if len(v) < 20 {
			return netip.AddrPort{}, false
		}
		var a [16]byte
		copy(a[:], v[4:20])
		if xor {
			for i := range a {
				a[i] ^= cookieTx[i]
			}
		}
		return netip.AddrPortFrom(netip.AddrFrom16(a), port), true
	}
	return netip.AddrPort{}, false
}

// Response builds a binding success response carrying addr.
func Response(tx TxID, addr netip.AddrPort) []byte {
	ip := addr.Addr().Unmap()
	alen := 4
	fam := byte(familyIPv4)
	if ip.Is6() {
		alen = 16
		fam = familyIPv6
	}
	sw := []byte("beamwg")
	swPad := (4 - len(sw)%4) % 4
	body := 4 + 4 + alen + 4 + len(sw) + swPad
	b := make([]byte, headerLen+body)
	binary.BigEndian.PutUint16(b[0:], bindingSuccess)
	binary.BigEndian.PutUint16(b[2:], uint16(body))
	binary.BigEndian.PutUint32(b[4:], magicCookie)
	copy(b[8:], tx[:])
	p := b[headerLen:]
	binary.BigEndian.PutUint16(p[0:], attrXorMapped)
	binary.BigEndian.PutUint16(p[2:], uint16(4+alen))
	p[5] = fam
	binary.BigEndian.PutUint16(p[6:], addr.Port()^uint16(magicCookie>>16))
	raw := ip.AsSlice()
	for i := range raw {
		raw[i] ^= b[4+i]
	}
	copy(p[8:], raw)
	p = p[8+alen:]
	binary.BigEndian.PutUint16(p[0:], attrSoftware)
	binary.BigEndian.PutUint16(p[2:], uint16(len(sw)))
	copy(p[4:], sw)
	return b
}

// Serve answers binding requests on pc until ctx is cancelled or pc fails.
func Serve(ctx context.Context, pc net.PacketConn) error {
	go func() {
		<-ctx.Done()
		pc.Close()
	}()
	buf := make([]byte, 1500)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		if !IsBindingRequest(buf[:n]) {
			continue
		}
		ua, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		tx, _ := Transaction(buf[:n])
		_, _ = pc.WriteTo(Response(tx, ua.AddrPort()), addr)
	}
}
