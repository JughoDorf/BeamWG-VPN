package engine

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/ctrl"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// Path management timing.
const (
	punchWindow       = 30 * time.Second // intensive probing after a change
	punchInterval     = time.Second
	idleProbeInterval = 40 * time.Second // plus jitter; lets stale NAT state expire
	keepaliveProbe    = 5 * time.Second
	pathTimeout       = 16 * time.Second
	onlineWindow      = 3 * time.Minute // WireGuard handshake age for "online"
	maxCands          = 10
)

type pingRec struct {
	dst  netip.AddrPort
	sent time.Time
}

// peer is the runtime state of another node.
type peer struct {
	key   wgkey.Key
	name  string
	ip    netip.Addr
	kind  MemberKind
	os    string
	isHub bool

	// Candidate endpoints: advertised by the peer, observed by the hub and
	// learned from incoming probes (peer reflexive).
	dirCands  []netip.AddrPort
	reflCands []netip.AddrPort

	// Direct path (member <-> member, member -> hub).
	direct      bool
	endpoint    netip.AddrPort
	lastPing    time.Time
	lastPong    time.Time // any probe answer
	epPong      time.Time // last answer from endpoint
	rtt         time.Duration
	punchUntil  time.Time
	nextProbe   time.Time
	directSince time.Time
	// Where the peer's own probes came from most recently.
	pingFrom   netip.AddrPort
	pingFromAt time.Time
	// boot identifies the peer's process run (see ctrl.Msg.Boot).
	boot  uint32
	pings map[uint64]pingRec

	// Values reported by the hub's directory (member side).
	online bool

	// WireGuard statistics.
	wgEndpoint netip.AddrPort
	handshake  time.Time
	rx, tx     uint64
	rxAt       time.Time // when rx last grew

	// Hub side: candidates reported by the member itself.
	reported []netip.AddrPort
	version  string
}

func newPeer(k wgkey.Key) *peer {
	return &peer{key: k, pings: map[uint64]pingRec{}}
}

func (p *peer) candidates() []netip.AddrPort {
	out := make([]netip.AddrPort, 0, len(p.reflCands)+len(p.dirCands))
	for _, c := range append(slices.Clone(p.reflCands), p.dirCands...) {
		if c.IsValid() && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if len(out) > maxCands {
		out = out[:maxCands]
	}
	return out
}

func (p *peer) addReflexive(c netip.AddrPort) bool {
	if !c.IsValid() || slices.Contains(p.reflCands, c) || slices.Contains(p.dirCands, c) {
		return false
	}
	p.reflCands = append([]netip.AddrPort{c}, p.reflCands...)
	if len(p.reflCands) > 4 {
		p.reflCands = p.reflCands[:4]
	}
	return true
}

// better reports whether a newly validated endpoint should replace the
// current one: LAN paths beat public ones.
func better(nw, cur netip.AddrPort) bool {
	if !cur.IsValid() {
		return true
	}
	return nw.Addr().IsPrivate() && !cur.Addr().IsPrivate()
}

// pingLocked sends a probe; the caller holds e.mu.
func (e *Engine) pingLocked(p *peer, dst netip.AddrPort, now time.Time) {
	tx := ctrl.NewTX()
	p.pings[tx] = pingRec{dst: dst, sent: now}
	p.lastPing = now
	m := &ctrl.Msg{Type: ctrl.TypePing, TX: tx}
	e.sendCtrl(m, dst)
}

func (e *Engine) handlePing(m *ctrl.Msg, src netip.AddrPort) {
	key, err := wgkey.Parse(m.From)
	if err != nil {
		return
	}
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	// Only answer known nodes: a removed member must notice that the hub
	// no longer talks to it.
	p := e.peers[key]
	if p == nil || p.kind == KindPhone {
		return
	}
	e.sendCtrl(&ctrl.Msg{Type: ctrl.TypePong, TX: m.TX, Obs: src.String()}, src)
	e.notePeerBootLocked(p, m.Boot, src, now)
	p.addReflexive(src)
	p.pingFrom, p.pingFromAt = src, now
	// Triggered check: the peer reached us from src, so probing src back
	// most likely succeeds (its NAT has a mapping towards us now). If we
	// use another address for it, it probably restarted or moved.
	if !p.direct || src != p.endpoint {
		e.pingLocked(p, src, now)
		if p.punchUntil.Before(now.Add(10 * time.Second)) {
			p.punchUntil = now.Add(10 * time.Second)
		}
	}
}

func (e *Engine) handlePong(m *ctrl.Msg, src netip.AddrPort) {
	key, err := wgkey.Parse(m.From)
	if err != nil {
		return
	}
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.peers[key]
	if p == nil {
		return
	}
	rec, ok := p.pings[m.TX]
	if !ok {
		return
	}
	delete(p.pings, m.TX)
	e.notePeerBootLocked(p, m.Boot, src, now)
	p.lastPong = now
	p.rtt = now.Sub(rec.sent)
	if obs, err := netip.ParseAddrPort(m.Obs); err == nil {
		e.noteObservedLocked(obs)
	}
	switch {
	case p.isHub:
		e.confirmHubPathLocked(src, now)
	case e.cfg.Role == RoleHub:
		// The hub never relays through anyone; WireGuard roaming keeps
		// the endpoint current. Seed it if WireGuard has nothing yet.
		p.direct = true
		if !p.wgEndpoint.IsValid() || now.Sub(p.handshake) > onlineWindow {
			// Members always initiate towards the hub; just tell
			// WireGuard where the member is.
			e.ipcSet(fmt.Sprintf("public_key=%s\nendpoint=%s\n", p.key.Hex(), src))
		}
	case p.direct && src == p.endpoint:
		p.epPong = now
	case !p.direct || better(src, p.endpoint) || now.Sub(p.epPong) > 2*keepaliveProbe ||
		(src == p.pingFrom && now.Sub(p.pingFromAt) < 5*time.Second):
		// New path, a LAN shortcut, the old endpoint went silent, or the
		// peer itself talks to us from src now (it restarted or its NAT
		// mapping changed).
		wasDirect := p.direct
		p.direct = true
		p.endpoint = src
		p.epPong = now
		e.setDirectLocked(p)
		if !wasDirect {
			e.logf("direct P2P path to %s (%s) via %s, rtt %v", p.name, p.ip, src, p.rtt.Round(time.Millisecond))
		} else {
			e.logf("direct path to %s (%s) moved to %s", p.name, p.ip, src)
		}
		go e.notifyStatus()
	}
}

// notePeerBootLocked notices that a peer restarted. The restarted side
// always handshakes afresh, which replaces the keys on our side too; but if
// we are the side that initiates, WireGuard would keep encrypting with the
// session keys of the peer's previous run until its own timeouts expire
// (about 15 s), so we renew the session at once. The responder must not
// touch the peer: that could destroy the fresh session the other side has
// just established.
func (e *Engine) notePeerBootLocked(p *peer, boot uint32, src netip.AddrPort, now time.Time) {
	if boot == 0 || boot == p.boot {
		return
	}
	restarted := p.boot != 0
	p.boot = boot
	if !restarted {
		return
	}
	switch {
	case p.isHub:
		// Members always initiate towards the hub.
		e.logf("the hub restarted, renewing the session")
		ep := p.endpoint
		if !ep.IsValid() {
			ep = src
		}
		e.ipcSet(fmt.Sprintf("public_key=%s\nremove=true\npublic_key=%s\nendpoint=%s\nallowed_ip=%s\npersistent_keepalive_interval=%d\n",
			p.key.Hex(), p.key.Hex(), ep, e.cfg.Prefix.Masked(), netconf.Keepalive))
	case e.cfg.Role == RoleHub:
		e.debugf("%s (%s) restarted", p.name, p.ip)
	case p.kind == KindPC && e.initiatorFor(p.key):
		e.logf("%s (%s) restarted, renewing the direct session", p.name, p.ip)
		p.direct = false
		p.endpoint = netip.AddrPort{}
		e.ipcSet(fmt.Sprintf("public_key=%s\nremove=true\npublic_key=%s\nreplace_allowed_ips=true\n", p.key.Hex(), p.key.Hex()))
		p.punchUntil = now.Add(punchWindow)
		p.nextProbe = now
	case p.kind == KindPC:
		e.debugf("%s (%s) restarted", p.name, p.ip)
		p.punchUntil = now.Add(punchWindow)
		p.nextProbe = now
	}
}

// noteObservedLocked records the reflexive address a peer saw us at.
func (e *Engine) noteObservedLocked(obs netip.AddrPort) {
	if !obs.IsValid() || slices.Contains(e.cands, obs) || !obs.Addr().Is4() {
		return
	}
	if !slices.Contains(e.reflexive, obs) && len(e.reflexive) < 8 {
		e.reflexive = append(e.reflexive, obs)
		e.cands = append(e.cands, obs)
		e.kick()
	}
}

// initiatorFor reports whether this node starts the WireGuard handshake
// with k. Exactly one side must: when both initiate at the same moment the
// initiations cross, both become responders and the session only comes up
// after WireGuard's 5 second retry.
func (e *Engine) initiatorFor(k wgkey.Key) bool {
	return bytes.Compare(e.myKey[:], k[:]) < 0
}

// setDirectLocked routes p's address over the direct path. Every desktop
// peer already exists in WireGuard (see installPeerLocked), so an incoming
// handshake is always accepted. The initiator gives WireGuard the endpoint
// and sends a handshake at once; the responder learns the endpoint from
// that handshake and never initiates itself.
func (e *Engine) setDirectLocked(p *peer) {
	p.directSince = time.Now()
	if e.initiatorFor(p.key) {
		e.ipcSet(fmt.Sprintf("public_key=%s\nendpoint=%s\npersistent_keepalive_interval=0\npersistent_keepalive_interval=%d\nreplace_allowed_ips=true\nallowed_ip=%s/32\n",
			p.key.Hex(), p.endpoint, netconf.Keepalive, p.ip))
		return
	}
	e.ipcSet(fmt.Sprintf("public_key=%s\nreplace_allowed_ips=true\nallowed_ip=%s/32\n", p.key.Hex(), p.ip))
}

// installPeerLocked creates the WireGuard peer of a desktop member without
// routes, ready to accept a handshake.
func (e *Engine) installPeerLocked(p *peer) {
	e.ipcSet(fmt.Sprintf("public_key=%s\nreplace_allowed_ips=true\n", p.key.Hex()))
}

// dropDirectLocked stops routing over the direct path; traffic falls back
// to the hub. The WireGuard peer stays, without routes.
func (e *Engine) dropDirectLocked(p *peer, why string) {
	if !p.direct {
		return
	}
	p.direct = false
	p.endpoint = netip.AddrPort{}
	e.ipcSet(fmt.Sprintf("public_key=%s\nreplace_allowed_ips=true\npersistent_keepalive_interval=0\n", p.key.Hex()))
	e.logf("direct path to %s (%s) lost (%s), relaying through the hub", p.name, p.ip, why)
	go e.notifyStatus()
}

func (e *Engine) kick() {
	select {
	case e.kickCh <- struct{}{}:
	default:
	}
}

// tick runs every 250 ms and drives probing, keepalives and fallbacks.
func (e *Engine) tick(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.tunnelUp {
		return
	}
	for _, p := range e.peers {
		for tx, r := range p.pings {
			if now.Sub(r.sent) > 15*time.Second {
				delete(p.pings, tx)
			}
		}
		if p.kind == KindPhone || p.isHub {
			continue
		}
		if e.cfg.Role == RoleHub {
			if now.Before(p.punchUntil) && !now.Before(p.nextProbe) {
				for _, c := range p.candidates() {
					e.pingLocked(p, c, now)
				}
				p.nextProbe = now.Add(punchInterval)
			}
			continue
		}
		if p.direct {
			if now.Sub(p.lastPing) >= keepaliveProbe {
				e.pingLocked(p, p.endpoint, now)
				// While re-validating (e.g. after the peer moved) probe
				// the other candidates too.
				if now.Before(p.punchUntil) {
					for _, c := range p.candidates() {
						if c != p.endpoint {
							e.pingLocked(p, c, now)
						}
					}
				}
			}
			switch {
			case now.Sub(p.epPong) > pathTimeout:
				e.dropDirectLocked(p, "no replies")
				p.punchUntil = now.Add(punchWindow)
			case p.handshake.Before(p.directSince.Add(-2*time.Second)) && now.Sub(p.directSince) > 12*time.Second:
				// The probes pass but WireGuard never completed a
				// handshake on this path: do not black-hole traffic.
				e.dropDirectLocked(p, "no WireGuard handshake")
				p.punchUntil = now.Add(punchWindow)
			}
			continue
		}
		if !p.online || now.Before(p.nextProbe) {
			continue
		}
		cands := p.candidates()
		for _, c := range cands {
			e.pingLocked(p, c, now)
		}
		if now.Before(p.punchUntil) {
			p.nextProbe = now.Add(punchInterval)
		} else {
			p.nextProbe = now.Add(idleProbeInterval + time.Duration(rand.Int64N(int64(30*time.Second))))
			e.debugf("no direct path to %s yet (candidates %v), next attempt in %v", p.name, cands, p.nextProbe.Sub(now).Round(time.Second))
		}
	}
	if e.cfg.Role == RoleMember {
		e.tickHubLocked(now)
	}
}
