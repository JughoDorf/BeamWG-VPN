// Package portmap opens the hub's UDP port on the home router with UPnP IGD
// or NAT-PMP so that phones (which cannot punch holes) can reach it, keeps
// the mapping alive and removes it on shutdown.
package portmap

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"net/url"
	"sync"
	"time"

	"github.com/huin/goupnp/dcps/internetgateway2"
	"github.com/huin/goupnp/soap"
	"github.com/jackpal/gateway"
	natpmp "github.com/jackpal/go-nat-pmp"
)

// Mapping is an active port forwarding on the router.
type Mapping struct {
	Method   string         `json:"method"`
	External netip.AddrPort `json:"external"`
	Internal netip.AddrPort `json:"internal"`
	Lease    time.Duration  `json:"lease"`
	Obtained time.Time      `json:"obtained"`

	release func(ctx context.Context) error
	renew   func(ctx context.Context) error
}

// Mapper maintains a mapping for one local UDP port.
type Mapper struct {
	port uint16
	desc string
	logf func(string, ...any)

	// OnChange is called (from the mapper goroutine) when the mapping is
	// obtained, changes or is lost.
	OnChange func(*Mapping)

	mu      sync.Mutex
	cur     *Mapping
	lastErr error
	cancel  context.CancelFunc
	done    chan struct{}

	// discover is replaceable in tests.
	discover func(ctx context.Context) ([]igd, error)
}

// New creates a mapper for the local UDP port.
func New(port uint16, desc string, logf func(string, ...any)) *Mapper {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Mapper{port: port, desc: desc, logf: logf, discover: discoverIGDs}
}

// Start runs the mapper in the background until Close.
func (m *Mapper) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.done = make(chan struct{})
	go m.run(ctx)
}

// Current returns the active mapping, if any, and the last error.
func (m *Mapper) Current() (*Mapping, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur, m.lastErr
}

// Close stops the mapper and deletes the mapping from the router.
func (m *Mapper) Close() {
	if m.cancel == nil {
		return
	}
	m.cancel()
	<-m.done
	m.mu.Lock()
	cur := m.cur
	m.cur = nil
	m.mu.Unlock()
	if cur != nil && cur.release != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := cur.release(ctx); err != nil {
			m.logf("port mapping: release failed: %v", err)
		} else {
			m.logf("port mapping: released %s (%s)", cur.External, cur.Method)
		}
	}
}

func (m *Mapper) set(cur *Mapping, err error) {
	m.mu.Lock()
	changed := (cur == nil) != (m.cur == nil) || (cur != nil && m.cur != nil && cur.External != m.cur.External)
	m.cur, m.lastErr = cur, err
	m.mu.Unlock()
	if changed && m.OnChange != nil {
		m.OnChange(cur)
	}
}

func (m *Mapper) run(ctx context.Context) {
	defer close(m.done)
	retry := 30 * time.Second
	for {
		cur, _ := m.Current()
		var err error
		if cur != nil && cur.renew != nil {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = cur.renew(rctx)
			cancel()
			if err != nil {
				m.logf("port mapping: renewal failed: %v", err)
				cur = nil
			} else {
				cur.Obtained = time.Now()
			}
		}
		if cur == nil {
			actx, cancel := context.WithTimeout(ctx, 15*time.Second)
			cur, err = m.obtain(actx)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				m.logf("port mapping: %v", err)
			} else {
				m.logf("port mapping: %s -> %s via %s", cur.External, cur.Internal, cur.Method)
			}
		}
		m.set(cur, err)

		wait := retry
		if cur != nil {
			wait = cur.Lease / 2
			if wait <= 0 || wait > 20*time.Minute {
				wait = 20 * time.Minute
			}
			retry = 30 * time.Second
		} else if retry < 10*time.Minute {
			retry *= 2
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (m *Mapper) obtain(ctx context.Context) (*Mapping, error) {
	var errs []error
	igds, err := m.discover(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("UPnP: %w", err))
	}
	for _, g := range igds {
		mp, err := mapUPnP(ctx, g, m.port, m.desc)
		if err == nil {
			return mp, nil
		}
		errs = append(errs, fmt.Errorf("UPnP: %w", err))
	}
	if len(igds) == 0 && err == nil {
		errs = append(errs, errors.New("UPnP: no Internet gateway device found"))
	}
	mp, err := mapPMP(ctx, m.port)
	if err == nil {
		return mp, nil
	}
	errs = append(errs, fmt.Errorf("NAT-PMP: %w", err))
	return nil, errors.Join(errs...)
}

// igd abstracts the three UPnP WAN connection service flavours.
type igd interface {
	AddPortMappingCtx(ctx context.Context, remoteHost string, extPort uint16, proto string, intPort uint16, intClient string, enabled bool, desc string, lease uint32) error
	DeletePortMappingCtx(ctx context.Context, remoteHost string, extPort uint16, proto string) error
	GetExternalIPAddressCtx(ctx context.Context) (string, error)
	LocalAddr() net.IP
}

func discoverIGDs(ctx context.Context) ([]igd, error) {
	type result struct {
		list []igd
		err  error
	}
	ch := make(chan result, 3)
	go func() {
		cs, _, err := internetgateway2.NewWANIPConnection2ClientsCtx(ctx)
		var out []igd
		for _, c := range cs {
			out = append(out, c)
		}
		ch <- result{out, err}
	}()
	go func() {
		cs, _, err := internetgateway2.NewWANIPConnection1ClientsCtx(ctx)
		var out []igd
		for _, c := range cs {
			out = append(out, c)
		}
		ch <- result{out, err}
	}()
	go func() {
		cs, _, err := internetgateway2.NewWANPPPConnection1ClientsCtx(ctx)
		var out []igd
		for _, c := range cs {
			out = append(out, c)
		}
		ch <- result{out, err}
	}()
	var all []igd
	var errs []error
	for i := 0; i < 3; i++ {
		r := <-ch
		all = append(all, r.list...)
		if r.err != nil {
			errs = append(errs, r.err)
		}
	}
	if len(all) > 0 {
		return all, nil
	}
	return nil, errors.Join(errs...)
}

// withLocal overrides the LAN address of an IGD client.
type withLocal struct {
	igd
	local net.IP
}

func (w withLocal) LocalAddr() net.IP { return w.local }

// clientsByURL builds IGD clients from a known device description URL
// (bypassing SSDP discovery).
func clientsByURL(ctx context.Context, loc *url.URL) ([]igd, error) {
	host := loc.Hostname()
	port := loc.Port()
	if port == "" {
		port = "80"
	}
	c, err := net.Dial("udp4", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	local := c.LocalAddr().(*net.UDPAddr).IP
	c.Close()
	var out []igd
	c1, err1 := internetgateway2.NewWANIPConnection1ClientsByURLCtx(ctx, loc)
	for _, c := range c1 {
		out = append(out, withLocal{c, local})
	}
	c2, err2 := internetgateway2.NewWANPPPConnection1ClientsByURLCtx(ctx, loc)
	for _, c := range c2 {
		out = append(out, withLocal{c, local})
	}
	if len(out) == 0 {
		return nil, errors.Join(err1, err2)
	}
	return out, nil
}

func upnpErrorCode(err error) int {
	var f *soap.SOAPFaultError
	if errors.As(err, &f) {
		return f.Detail.UPnPError.Errorcode
	}
	return 0
}

const upnpLease = 3600

func mapUPnP(ctx context.Context, g igd, port uint16, desc string) (*Mapping, error) {
	local := g.LocalAddr()
	lip, ok := netip.AddrFromSlice(local)
	if !ok || !lip.Unmap().Is4() {
		return nil, errors.New("cannot determine the LAN address facing the router")
	}
	lip = lip.Unmap()
	extStr, err := g.GetExternalIPAddressCtx(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetExternalIPAddress: %w", err)
	}
	ext, err := netip.ParseAddr(extStr)
	if err != nil {
		return nil, fmt.Errorf("router reported an invalid external address %q", extStr)
	}
	candidates := []uint16{port}
	for i := 0; i < 4; i++ {
		candidates = append(candidates, uint16(20000+rand.IntN(40000)))
	}
	var lastErr error
	for _, extPort := range candidates {
		lease := uint32(upnpLease)
		err := g.AddPortMappingCtx(ctx, "", extPort, "UDP", port, lip.String(), true, desc, lease)
		if code := upnpErrorCode(err); code == 725 {
			// OnlyPermanentLeasesSupported
			lease = 0
			err = g.AddPortMappingCtx(ctx, "", extPort, "UDP", port, lip.String(), true, desc, lease)
		}
		if err == nil {
			ep := extPort
			l := lease
			mp := &Mapping{
				Method:   "UPnP",
				External: netip.AddrPortFrom(ext, ep),
				Internal: netip.AddrPortFrom(lip, port),
				Lease:    time.Duration(lease) * time.Second,
				Obtained: time.Now(),
			}
			mp.release = func(ctx context.Context) error { return g.DeletePortMappingCtx(ctx, "", ep, "UDP") }
			mp.renew = func(ctx context.Context) error {
				return g.AddPortMappingCtx(ctx, "", ep, "UDP", port, lip.String(), true, desc, l)
			}
			return mp, nil
		}
		lastErr = err
		if code := upnpErrorCode(err); code != 718 && code != 724 && code != 727 {
			// Anything but a port conflict will not improve with another port.
			break
		}
	}
	return nil, fmt.Errorf("AddPortMapping: %w", lastErr)
}

const pmpLease = 2 * time.Hour

func mapPMP(ctx context.Context, port uint16) (*Mapping, error) {
	gw, err := gateway.DiscoverGateway()
	if err != nil {
		return nil, fmt.Errorf("default gateway: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 2*time.Second {
		return nil, context.DeadlineExceeded
	}
	client := natpmp.NewClientWithTimeout(gw, 3*time.Second)
	addr, err := client.GetExternalAddress()
	if err != nil {
		return nil, err
	}
	res, err := client.AddPortMapping("udp", int(port), int(port), int(pmpLease.Seconds()))
	if err != nil {
		return nil, err
	}
	var lip netip.Addr
	if local, err := gateway.DiscoverInterface(); err == nil {
		lip, _ = netip.AddrFromSlice(local.To4())
	}
	ext := res.MappedExternalPort
	mp := &Mapping{
		Method:   "NAT-PMP",
		External: netip.AddrPortFrom(netip.AddrFrom4(addr.ExternalIPAddress), ext),
		Internal: netip.AddrPortFrom(lip, port),
		Lease:    time.Duration(res.PortMappingLifetimeInSeconds) * time.Second,
		Obtained: time.Now(),
	}
	mp.release = func(context.Context) error {
		_, err := client.AddPortMapping("udp", int(port), 0, 0)
		return err
	}
	mp.renew = func(context.Context) error {
		r, err := client.AddPortMapping("udp", int(port), int(ext), int(pmpLease.Seconds()))
		if err == nil && r.MappedExternalPort != ext {
			return fmt.Errorf("router moved the mapping to port %d", r.MappedExternalPort)
		}
		return err
	}
	return mp, nil
}
