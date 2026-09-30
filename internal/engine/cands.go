package engine

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/magicsock"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
)

// NAT classifications shown in the UI.
const (
	NATUnknown   = "unknown"
	NATOpen      = "open"      // public address, no NAT
	NATCone      = "cone"      // endpoint independent mapping: hole punching works
	NATSymmetric = "symmetric" // per-destination mapping: direct paths are unlikely
)

// candidateLoop periodically refreshes the node's candidate endpoints.
func (e *Engine) candidateLoop() {
	for {
		e.refreshCandidates()
		e.mu.Lock()
		ok := len(e.reflexive) > 0
		e.mu.Unlock()
		wait := 5 * time.Minute
		if !ok {
			wait = 45 * time.Second
		}
		if !sleepCtx(e.ctx, wait) {
			return
		}
	}
}

// refreshCandidates lists the LAN addresses (published immediately) and
// queries the STUN servers through the shared socket.
func (e *Engine) refreshCandidates() {
	port := e.sock.Port()
	exclude := []netip.Prefix{netconf.SubnetBase}
	e.mu.Lock()
	if e.cfg.Prefix.IsValid() {
		exclude = append(exclude, e.cfg.Prefix)
	}
	e.mu.Unlock()
	local := magicsock.LocalAddrs(exclude)
	var lan []netip.AddrPort
	for _, ip := range local {
		lan = append(lan, netip.AddrPortFrom(ip, port))
	}
	e.mu.Lock()
	e.lan = lan
	changed := e.recomputeCandsLocked()
	e.mu.Unlock()
	if changed {
		e.kick()
	}

	ctx, cancel := context.WithTimeout(e.ctx, 6*time.Second)
	defer cancel()
	var mu sync.Mutex
	var found []netip.AddrPort
	var wg sync.WaitGroup
	for _, s := range e.opts.STUNServers {
		host, portStr, err := net.SplitHostPort(s)
		if err != nil {
			continue
		}
		sport, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil {
			continue
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			e.debugf("STUN %s: %v", s, err)
			continue
		}
		var have4, have6 bool
		for _, ip := range ips {
			ip = ip.Unmap()
			if ip.Is4() && have4 || ip.Is6() && (have6 || !e.sock.HasIPv6()) {
				continue
			}
			have4 = have4 || ip.Is4()
			have6 = have6 || ip.Is6()
			wg.Add(1)
			go func(srv netip.AddrPort) {
				defer wg.Done()
				a, err := e.sock.STUN(ctx, srv)
				if err != nil {
					e.debugf("STUN %s: %v", srv, err)
					return
				}
				mu.Lock()
				found = append(found, a)
				mu.Unlock()
			}(netip.AddrPortFrom(ip, uint16(sport)))
		}
	}
	wg.Wait()
	if e.ctx.Err() != nil {
		return
	}

	var refl []netip.AddrPort
	ports := map[uint16]bool{}
	nat := NATUnknown
	for _, a := range found {
		if !slices.Contains(refl, a) {
			refl = append(refl, a)
		}
		if a.Addr().Is4() {
			ports[a.Port()] = true
			if slices.Contains(local, a.Addr()) {
				nat = NATOpen
			}
		}
	}
	if nat != NATOpen && len(ports) > 0 {
		nat = NATCone
		if len(ports) > 1 {
			nat = NATSymmetric
		}
	}
	// IPv4 first: it is what most peers can use.
	slices.SortStableFunc(refl, func(a, b netip.AddrPort) int {
		switch {
		case a.Addr().Is4() && !b.Addr().Is4():
			return -1
		case !a.Addr().Is4() && b.Addr().Is4():
			return 1
		}
		return 0
	})

	e.mu.Lock()
	old := e.natType
	if len(refl) > 0 {
		// Keep the previous results when STUN fails temporarily.
		e.reflexive = refl
		e.natType = nat
	} else if len(e.reflexive) == 0 {
		e.natType = NATUnknown
	}
	changed = e.recomputeCandsLocked() || old != e.natType
	if changed && e.cfg.Role == RoleHub {
		e.bumpDirLocked()
	}
	e.mu.Unlock()
	if changed {
		e.logf("candidates: %v (NAT: %s)", e.CandidateStrings(), e.Status().NAT)
		e.kick()
		e.notifyStatus()
	}
}

// recomputeCandsLocked orders the candidates: router mapping, reflexive,
// LAN. It reports whether they changed.
func (e *Engine) recomputeCandsLocked() bool {
	var c []netip.AddrPort
	if e.mapping != nil && e.mapping.External.IsValid() {
		c = append(c, e.mapping.External)
	}
	for _, list := range [][]netip.AddrPort{e.reflexive, e.lan} {
		for _, a := range list {
			if !slices.Contains(c, a) {
				c = append(c, a)
			}
		}
	}
	if slices.Equal(c, e.cands) {
		return false
	}
	e.cands = c
	return true
}

// CandidateStrings returns the node's candidate endpoints.
func (e *Engine) CandidateStrings() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.candStringsLocked()
}
