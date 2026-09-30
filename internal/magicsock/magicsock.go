// Package magicsock provides the UDP socket shared by AmneziaWG, STUN and the
// BeamWG control protocol.
//
// NAT hole punching only works if the public address discovered via STUN and
// the probes sent to peers use exactly the same socket (the same NAT mapping)
// as the tunnel itself. Conn therefore owns the socket, answers STUN and
// control packets itself and hands everything else to the AmneziaWG device
// through a conn.Bind implementation.
package magicsock

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/conn"

	"github.com/jughodorf/beamwg-vpn/internal/stun"
)

// CtrlHandler receives packets that carry the control magic. It must not
// block and returns false if the packet turned out not to be a valid control
// packet (it is then passed to AmneziaWG).
type CtrlHandler func(pkt []byte, src netip.AddrPort) bool

type ctrlHook struct {
	magic   uint32
	handler CtrlHandler
}

type packet struct {
	data []byte
	src  netip.AddrPort
}

type session struct{ done chan struct{} }

// Conn is a dual-stack UDP socket multiplexing AmneziaWG, STUN and control traffic.
type Conn struct {
	pc4, pc6 *net.UDPConn
	port     uint16

	ctrl atomic.Pointer[ctrlHook]
	sess atomic.Pointer[session]
	wgCh chan packet

	stunMu      sync.Mutex
	stunWaiters map[stun.TxID]chan netip.AddrPort

	closeOnce sync.Once
	closed    chan struct{}
	readers   sync.WaitGroup

	// Counters for diagnostics.
	RxWG, RxCtrl, RxSTUN, RxDropped, TxPackets atomic.Uint64
}

// Listen opens the socket on port (0 picks a random port). IPv6 is used
// when available.
func Listen(port uint16) (*Conn, error) {
	pc4, err := net.ListenUDP("udp4", &net.UDPAddr{Port: int(port)})
	if err != nil {
		return nil, err
	}
	actual := uint16(pc4.LocalAddr().(*net.UDPAddr).Port)
	c := &Conn{
		pc4:         pc4,
		port:        actual,
		wgCh:        make(chan packet, 1024),
		stunWaiters: map[stun.TxID]chan netip.AddrPort{},
		closed:      make(chan struct{}),
	}
	if pc6, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified, Port: int(actual)}); err == nil {
		c.pc6 = pc6
	}
	for _, pc := range []*net.UDPConn{c.pc4, c.pc6} {
		if pc == nil {
			continue
		}
		_ = pc.SetReadBuffer(4 << 20)
		_ = pc.SetWriteBuffer(4 << 20)
		c.readers.Add(1)
		go c.readLoop(pc)
	}
	return c, nil
}

// Port returns the local UDP port.
func (c *Conn) Port() uint16 { return c.port }

// HasIPv6 reports whether an IPv6 socket is open.
func (c *Conn) HasIPv6() bool { return c.pc6 != nil }

// SetCtrlHandler installs (or, with a nil handler, removes) the control
// packet hook for the given magic.
func (c *Conn) SetCtrlHandler(magic uint32, h CtrlHandler) {
	if h == nil {
		c.ctrl.Store(nil)
		return
	}
	c.ctrl.Store(&ctrlHook{magic: magic, handler: h})
}

// Close closes the sockets. The Bind returned by Bind stops working.
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.pc4.Close()
		if c.pc6 != nil {
			c.pc6.Close()
		}
	})
	c.readers.Wait()
	return nil
}

func (c *Conn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, 2048); return &b }}

func getBuf(n int) []byte {
	if n > 2048 {
		return make([]byte, n)
	}
	return (*bufPool.Get().(*[]byte))[:n]
}

func putBuf(b []byte) {
	if cap(b) != 2048 {
		return
	}
	b = b[:cap(b)]
	bufPool.Put(&b)
}

func (c *Conn) readLoop(pc *net.UDPConn) {
	defer c.readers.Done()
	buf := make([]byte, 65535)
	for {
		n, src, err := pc.ReadFromUDPAddrPort(buf)
		if err != nil {
			if c.isClosed() || errors.Is(err, net.ErrClosed) {
				return
			}
			// Transient errors (e.g. ICMP-triggered resets) must not kill the
			// socket; back off briefly to avoid spinning.
			time.Sleep(10 * time.Millisecond)
			continue
		}
		c.dispatch(buf[:n], netip.AddrPortFrom(src.Addr().Unmap(), src.Port()))
	}
}

func (c *Conn) dispatch(pkt []byte, src netip.AddrPort) {
	if stun.Is(pkt) {
		if tx, ok := stun.Transaction(pkt); ok && c.deliverSTUN(tx, pkt) {
			c.RxSTUN.Add(1)
			return
		}
	}
	if h := c.ctrl.Load(); h != nil && len(pkt) >= 4 && binary.LittleEndian.Uint32(pkt) == h.magic {
		cp := make([]byte, len(pkt))
		copy(cp, pkt)
		if h.handler(cp, src) {
			c.RxCtrl.Add(1)
			return
		}
	}
	if c.sess.Load() == nil {
		c.RxDropped.Add(1)
		return
	}
	b := getBuf(len(pkt))
	copy(b, pkt)
	select {
	case c.wgCh <- packet{data: b, src: src}:
		c.RxWG.Add(1)
	default:
		putBuf(b)
		c.RxDropped.Add(1)
	}
}

// WriteTo sends a raw datagram (control or STUN) from the shared socket.
func (c *Conn) WriteTo(b []byte, dst netip.AddrPort) error {
	addr := dst.Addr().Unmap()
	dst = netip.AddrPortFrom(addr, dst.Port())
	c.TxPackets.Add(1)
	if addr.Is4() {
		_, err := c.pc4.WriteToUDPAddrPort(b, dst)
		return err
	}
	if c.pc6 == nil {
		return errors.New("magicsock: IPv6 is not available")
	}
	_, err := c.pc6.WriteToUDPAddrPort(b, dst)
	return err
}

func (c *Conn) deliverSTUN(tx stun.TxID, pkt []byte) bool {
	c.stunMu.Lock()
	ch, ok := c.stunWaiters[tx]
	c.stunMu.Unlock()
	if !ok {
		return false
	}
	_, addr, err := stun.ParseResponse(pkt)
	if err != nil {
		return true
	}
	select {
	case ch <- addr:
	default:
	}
	return true
}

// STUN performs a binding request against server through the shared socket
// and returns the reflexive address, retransmitting until ctx expires.
func (c *Conn) STUN(ctx context.Context, server netip.AddrPort) (netip.AddrPort, error) {
	tx := stun.NewTxID()
	ch := make(chan netip.AddrPort, 1)
	c.stunMu.Lock()
	c.stunWaiters[tx] = ch
	c.stunMu.Unlock()
	defer func() {
		c.stunMu.Lock()
		delete(c.stunWaiters, tx)
		c.stunMu.Unlock()
	}()
	req := stun.Request(tx)
	delay := 300 * time.Millisecond
	for {
		if err := c.WriteTo(req, server); err != nil {
			return netip.AddrPort{}, err
		}
		t := time.NewTimer(delay)
		select {
		case addr := <-ch:
			t.Stop()
			return addr, nil
		case <-ctx.Done():
			t.Stop()
			return netip.AddrPort{}, fmt.Errorf("stun %s: %w", server, ctx.Err())
		case <-c.closed:
			t.Stop()
			return netip.AddrPort{}, net.ErrClosed
		case <-t.C:
			if delay < 2*time.Second {
				delay *= 2
			}
		}
	}
}

// Bind returns the conn.Bind used by the AmneziaWG device.
func (c *Conn) Bind() conn.Bind { return &bind{c: c} }

type bind struct{ c *Conn }

func (b *bind) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	c := b.c
	if c.isClosed() {
		return nil, 0, net.ErrClosed
	}
	if port != 0 && port != c.port {
		return nil, 0, fmt.Errorf("magicsock: socket is bound to port %d, cannot move to %d", c.port, port)
	}
	s := &session{done: make(chan struct{})}
	if !c.sess.CompareAndSwap(nil, s) {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	return []conn.ReceiveFunc{c.receiveFunc(s)}, c.port, nil
}

func (c *Conn) receiveFunc(s *session) conn.ReceiveFunc {
	return func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		var p packet
		select {
		case p = <-c.wgCh:
		case <-s.done:
			return 0, net.ErrClosed
		case <-c.closed:
			return 0, net.ErrClosed
		}
		n := 0
		for {
			sizes[n] = copy(bufs[n], p.data)
			eps[n] = &Endpoint{AP: p.src}
			putBuf(p.data)
			n++
			if n == len(bufs) {
				return n, nil
			}
			select {
			case p = <-c.wgCh:
			default:
				return n, nil
			}
		}
	}
}

func (b *bind) Close() error {
	if s := b.c.sess.Swap(nil); s != nil {
		close(s.done)
	}
	return nil
}

func (b *bind) SetMark(uint32) error { return nil }

func (b *bind) Send(bufs [][]byte, ep conn.Endpoint) error {
	e, ok := ep.(*Endpoint)
	if !ok {
		return conn.ErrWrongEndpointType
	}
	for _, buf := range bufs {
		if err := b.c.WriteTo(buf, e.AP); err != nil {
			return err
		}
	}
	return nil
}

func (b *bind) ParseEndpoint(s string) (conn.Endpoint, error) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return &Endpoint{AP: netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())}, nil
}

func (b *bind) BatchSize() int { return 32 }

// Endpoint is the conn.Endpoint implementation of the shared socket.
type Endpoint struct{ AP netip.AddrPort }

func (e *Endpoint) ClearSrc()           {}
func (e *Endpoint) SrcToString() string { return "" }
func (e *Endpoint) DstToString() string { return e.AP.String() }
func (e *Endpoint) DstToBytes() []byte {
	b, _ := e.AP.MarshalBinary()
	return b
}
func (e *Endpoint) DstIP() netip.Addr { return e.AP.Addr() }
func (e *Endpoint) SrcIP() netip.Addr { return netip.Addr{} }
