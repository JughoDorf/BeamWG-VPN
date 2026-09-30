package router

import (
	"encoding/binary"
	"net/netip"
)

// IPv4 protocol numbers used by the router.
const (
	protoICMP = 1
	protoUDP  = 17
)

// ipv4 is a lightweight view over an IPv4 packet.
type ipv4 []byte

// parseIPv4 validates the fixed header and returns the packet trimmed to its
// total length.
func parseIPv4(b []byte) (ipv4, bool) {
	if len(b) < 20 || b[0]>>4 != 4 {
		return nil, false
	}
	ihl := int(b[0]&0x0f) * 4
	total := int(binary.BigEndian.Uint16(b[2:]))
	if ihl < 20 || total < ihl || total > len(b) {
		return nil, false
	}
	return ipv4(b[:total]), true
}

func (p ipv4) ihl() int          { return int(p[0]&0x0f) * 4 }
func (p ipv4) proto() byte       { return p[9] }
func (p ipv4) src() netip.Addr   { return netip.AddrFrom4([4]byte(p[12:16])) }
func (p ipv4) dst() netip.Addr   { return netip.AddrFrom4([4]byte(p[16:20])) }
func (p ipv4) payload() []byte   { return p[p.ihl():] }
func (p ipv4) fragOffset() int   { return int(binary.BigEndian.Uint16(p[6:]) & 0x1fff) }
func (p ipv4) isFirstFrag() bool { return p.fragOffset() == 0 }

// udpPorts returns the ports of a UDP packet (only valid for the first fragment).
func (p ipv4) udpPorts() (src, dst uint16, ok bool) {
	if p.proto() != protoUDP || !p.isFirstFrag() {
		return 0, 0, false
	}
	pl := p.payload()
	if len(pl) < 8 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(pl[0:]), binary.BigEndian.Uint16(pl[2:]), true
}

// checksum computes the Internet checksum of b with an initial partial sum.
func checksum(b []byte, initial uint32) uint16 {
	sum := initial
	for len(b) >= 2 {
		sum += uint32(b[0])<<8 | uint32(b[1])
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// setIPv4Checksum recomputes the header checksum.
func (p ipv4) setIPv4Checksum() {
	p[10], p[11] = 0, 0
	binary.BigEndian.PutUint16(p[10:], checksum(p[:p.ihl()], 0))
}

// csumAdjust incrementally updates a checksum field (RFC 1624) for a 32-bit
// value changing from old to new.
func csumAdjust(field []byte, old, new [4]byte) {
	c := uint32(^binary.BigEndian.Uint16(field))
	for i := 0; i < 4; i += 2 {
		c += uint32(^(uint16(old[i])<<8 | uint16(old[i+1])))
		c += uint32(uint16(new[i])<<8 | uint16(new[i+1]))
	}
	for c>>16 != 0 {
		c = c&0xffff + c>>16
	}
	binary.BigEndian.PutUint16(field, ^uint16(c))
}

// rewriteDst changes the destination address in place, fixing the IPv4 and
// (for the first fragment of a UDP datagram) the UDP checksums.
func (p ipv4) rewriteDst(dst netip.Addr) {
	old := [4]byte(p[16:20])
	nw := dst.As4()
	if old == nw {
		return
	}
	copy(p[16:20], nw[:])
	p.setIPv4Checksum()
	if p.proto() == protoUDP && p.isFirstFrag() {
		pl := p.payload()
		if len(pl) >= 8 && (pl[6] != 0 || pl[7] != 0) {
			csumAdjust(pl[6:8], old, nw)
			if pl[6] == 0 && pl[7] == 0 {
				// A computed checksum of zero is transmitted as all ones.
				pl[6], pl[7] = 0xff, 0xff
			}
		}
	}
}

// udpChecksum computes the UDP checksum over the pseudo header.
func udpChecksum(src, dst netip.Addr, udp []byte) uint16 {
	s, d := src.As4(), dst.As4()
	var sum uint32
	sum += uint32(s[0])<<8 | uint32(s[1])
	sum += uint32(s[2])<<8 | uint32(s[3])
	sum += uint32(d[0])<<8 | uint32(d[1])
	sum += uint32(d[2])<<8 | uint32(d[3])
	sum += protoUDP
	sum += uint32(len(udp))
	c := checksum(udp, sum)
	if c == 0 {
		c = 0xffff
	}
	return c
}

// buildUDP writes an IPv4/UDP packet into buf and returns it.
func buildUDP(buf []byte, src, dst netip.Addr, sport, dport uint16, id uint16, payload ...[]byte) []byte {
	plen := 0
	for _, p := range payload {
		plen += len(p)
	}
	total := 20 + 8 + plen
	if cap(buf) < total {
		buf = make([]byte, total)
	}
	b := buf[:total]
	b[0] = 0x45
	b[1] = 0
	binary.BigEndian.PutUint16(b[2:], uint16(total))
	binary.BigEndian.PutUint16(b[4:], id)
	b[6], b[7] = 0, 0
	b[8] = 64
	b[9] = protoUDP
	s, d := src.As4(), dst.As4()
	copy(b[12:16], s[:])
	copy(b[16:20], d[:])
	ipv4(b).setIPv4Checksum()
	u := b[20:]
	binary.BigEndian.PutUint16(u[0:], sport)
	binary.BigEndian.PutUint16(u[2:], dport)
	binary.BigEndian.PutUint16(u[4:], uint16(8+plen))
	u[6], u[7] = 0, 0
	off := 8
	for _, p := range payload {
		off += copy(u[off:], p)
	}
	binary.BigEndian.PutUint16(u[6:], udpChecksum(src, dst, u))
	return b
}
