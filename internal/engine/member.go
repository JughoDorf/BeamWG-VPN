package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/ctrl"
	"github.com/jughodorf/beamwg-vpn/internal/invite"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/signal"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// startMember joins the network if necessary and brings the tunnel up.
func (e *Engine) startMember() error {
	now := time.Now()
	e.mu.Lock()
	hub := newPeer(e.cfg.HubKey)
	hub.isHub = true
	hub.name = e.cfg.HubName
	hub.ip = e.cfg.HubIP
	hub.kind = KindPC
	for _, s := range e.cfg.HubEndpoints {
		if ap, err := netip.ParseAddrPort(s); err == nil && !slices.Contains(hub.dirCands, ap) {
			hub.dirCands = append(hub.dirCands, ap)
		}
	}
	if e.inv != nil {
		for _, ap := range e.inv.Endpoints {
			if !slices.Contains(hub.dirCands, ap) {
				hub.dirCands = append(hub.dirCands, ap)
			}
		}
	}
	e.hub = hub
	e.peers[hub.key] = hub
	joined := e.cfg.Joined
	e.lostAt = now
	e.mu.Unlock()

	// A DNS name (KeenDNS, DuckDNS...) is resolved before joining and
	// then periodically: dynamic addresses change.
	e.resolveHubHost()
	e.goFn(e.resolveHubHostLoop)

	if !joined {
		if err := e.doJoin(); err != nil {
			return err
		}
	}
	if e.opts.CheckPrefix != nil {
		if err := e.opts.CheckPrefix(e.cfg.ID, e.cfg.Prefix); err != nil {
			return err
		}
	}
	e.setState(StateConnecting)
	if err := e.setupTunnel(); err != nil {
		return err
	}
	e.mu.Lock()
	e.hub.ip = e.cfg.HubIP
	e.hub.punchUntil = time.Now().Add(punchWindow)
	e.mu.Unlock()
	e.updateRouter()
	e.goFn(e.dirSync)
	e.goFn(e.reporter)
	e.kick()
	return nil
}

func (e *Engine) candStringsLocked() []string {
	out := make([]string, 0, len(e.cands))
	for _, c := range e.cands {
		out = append(out, c.String())
	}
	return out
}

func (e *Engine) joinMsgLocked() *ctrl.Msg {
	return &ctrl.Msg{
		Type:  ctrl.TypeJoin,
		Name:  e.opts.Profile(),
		OS:    osName(),
		Ver:   e.opts.Version,
		Cands: e.candStringsLocked(),
	}
}

// doJoin asks the hub to admit this node, directly and through the
// signaling service, until it answers.
func (e *Engine) doJoin() error {
	e.setState(StateJoining)
	start := time.Now()
	t := time.NewTicker(1500 * time.Millisecond)
	defer t.Stop()
	send := func() {
		e.mu.Lock()
		m := e.joinMsgLocked()
		targets := e.hub.candidates()
		e.mu.Unlock()
		for _, ep := range targets {
			e.sendCtrl(m, ep)
		}
	}
	send()
	for {
		select {
		case <-e.ctx.Done():
			return e.ctx.Err()
		case r := <-e.joinCh:
			switch r.m.Type {
			case ctrl.TypeWait:
				e.setState(StateWaiting)
			case ctrl.TypeDeny:
				reason := r.m.Reason
				if reason == "" {
					reason = "запрос отклонён"
				}
				return fmt.Errorf("создатель сети отказал в подключении: %s", reason)
			case ctrl.TypeJoined:
				if err := e.applyJoinInfo(r.m.Net, r.src); err != nil {
					e.logf("bad join reply: %v", err)
					continue
				}
				return nil
			}
		case <-t.C:
			send()
			e.mu.Lock()
			if e.sig != nil && e.sigCancel == nil && time.Since(start) > 3*time.Second {
				e.startMemberSignalLocked()
			}
			e.mu.Unlock()
		}
	}
}

func (e *Engine) applyJoinInfo(info *ctrl.JoinInfo, src netip.AddrPort) error {
	if info == nil {
		return errors.New("no network parameters")
	}
	prefix, err := netip.ParsePrefix(info.Prefix)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(info.IP)
	if err != nil || !prefix.Contains(addr) {
		return fmt.Errorf("bad address %q", info.IP)
	}
	hubIP, err := netip.ParseAddr(info.HubIP)
	if err != nil || !prefix.Contains(hubIP) {
		return fmt.Errorf("bad hub address %q", info.HubIP)
	}
	if hk, err := wgkey.Parse(info.HubKey); err != nil || hk != e.cfg.HubKey {
		return errors.New("hub key mismatch")
	}
	if err := info.Obf.Validate(); err != nil {
		return err
	}
	mtu := info.MTU
	if mtu < 576 || mtu > 1500 {
		mtu = netconf.DefaultMTU
	}
	now := time.Now()
	e.mu.Lock()
	if info.Name != "" {
		e.cfg.Name = info.Name
	}
	e.cfg.Prefix = prefix.Masked()
	e.cfg.Address = addr
	e.cfg.HubIP = hubIP
	e.cfg.MTU = mtu
	e.cfg.Obf = info.Obf
	e.cfg.HubName = info.HubName
	e.cfg.Joined = true
	if info.Signal != "" && e.cfg.Signal == "" {
		e.cfg.Signal = info.Signal
	}
	if info.HubHost != "" && invite.ValidHost(info.HubHost) {
		e.cfg.HubHost = info.HubHost
	}
	e.hub.ip = hubIP
	e.hub.name = info.HubName
	e.mergeHubCandsLocked(info.HubCands)
	if src.IsValid() {
		e.hub.endpoint = src
		e.hub.direct = true
		e.hub.lastPong = now
		e.rememberHubEndpointLocked(src)
		e.stopMemberSignalLocked()
	}
	e.mu.Unlock()
	e.save()
	e.logf("joined network %q as %s (hub %s)", info.Name, addr, hubIP)
	e.opts.Notify(Event{Type: EventJoined, Network: e.cfg.ID})
	return nil
}

func (e *Engine) mergeHubCandsLocked(cands []string) {
	for _, s := range cands {
		ap, err := netip.ParseAddrPort(s)
		if err != nil || slices.Contains(e.hub.dirCands, ap) {
			continue
		}
		e.hub.dirCands = append(e.hub.dirCands, ap)
	}
	if len(e.hub.dirCands) > maxCands {
		e.hub.dirCands = e.hub.dirCands[len(e.hub.dirCands)-maxCands:]
	}
}

func (e *Engine) rememberHubEndpointLocked(ap netip.AddrPort) {
	s := ap.String()
	if len(e.cfg.HubEndpoints) > 0 && e.cfg.HubEndpoints[0] == s {
		return
	}
	eps := []string{s}
	for _, x := range e.cfg.HubEndpoints {
		if x != s && len(eps) < 8 {
			eps = append(eps, x)
		}
	}
	e.cfg.HubEndpoints = eps
	go e.save()
}

func (e *Engine) memberHandleJoinReply(m *ctrl.Msg, src netip.AddrPort, viaSignal bool) {
	from, err := wgkey.Parse(m.From)
	if err != nil || from != e.cfg.HubKey {
		return
	}
	if viaSignal {
		src = netip.AddrPort{}
	}
	e.mu.Lock()
	joined := e.cfg.Joined
	e.mu.Unlock()
	if !joined {
		select {
		case e.joinCh <- joinReply{m: m, src: src}:
		default:
		}
		return
	}
	now := time.Now()
	switch m.Type {
	case ctrl.TypeDeny:
		e.mu.Lock()
		e.removed = true
		e.stopMemberSignalLocked()
		e.mu.Unlock()
		e.fail(errors.New("создатель сети удалил этот компьютер из сети"))
	case ctrl.TypeJoined:
		e.mu.Lock()
		if m.Net != nil {
			e.mergeHubCandsLocked(m.Net.HubCands)
		}
		if src.IsValid() {
			e.confirmHubPathLocked(src, now)
		} else if !e.hub.direct {
			e.hub.punchUntil = now.Add(punchWindow)
			e.hub.nextProbe = now
		}
		e.mu.Unlock()
	}
}

// confirmHubPathLocked records that the hub answered from ep.
func (e *Engine) confirmHubPathLocked(ep netip.AddrPort, now time.Time) {
	h := e.hub
	h.lastPong = now
	was := h.direct
	if !was || (h.endpoint != ep && better(ep, h.endpoint)) {
		h.direct = true
		h.endpoint = ep
		e.ipcSet(fmt.Sprintf("public_key=%s\nendpoint=%s\npersistent_keepalive_interval=0\npersistent_keepalive_interval=%d\n", h.key.Hex(), ep, netconf.Keepalive))
		e.rememberHubEndpointLocked(ep)
	}
	if !was {
		e.logf("hub reachable at %s", ep)
		e.lostAt = time.Time{}
		e.stopMemberSignalLocked()
		e.kick()
		go e.notifyStatus()
	}
}

func (e *Engine) tickHubLocked(now time.Time) {
	h := e.hub
	if h == nil || e.removed {
		return
	}
	if h.direct {
		if now.Sub(h.lastPing) >= keepaliveProbe {
			e.pingLocked(h, h.endpoint, now)
		}
		if now.Sub(h.lastPong) > pathTimeout {
			h.direct = false
			e.lostAt = now
			h.punchUntil = now.Add(punchWindow)
			h.nextProbe = now
			e.logf("hub stopped answering, reconnecting")
			go e.setState(StateConnecting)
		}
		return
	}
	if now.Before(h.nextProbe) {
		return
	}
	m := e.joinMsgLocked()
	for _, c := range h.candidates() {
		e.sendCtrl(m, c)
		e.pingLocked(h, c, now)
	}
	if now.Before(h.punchUntil) {
		h.nextProbe = now.Add(2 * time.Second)
	} else {
		h.nextProbe = now.Add(10 * time.Second)
	}
	if e.sig != nil && e.sigCancel == nil && !e.lostAt.IsZero() && now.Sub(e.lostAt) > 5*time.Second {
		e.startMemberSignalLocked()
	}
}

// memberTopic is the mailbox where the hub answers a member.
func memberTopic(keys netconf.Keys, k wgkey.Key) string {
	sum := sha256.Sum256(append([]byte(keys.Topic), k[:]...))
	return keys.Topic[:12] + "m" + hex.EncodeToString(sum[:10])
}

func encodeB64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func decodeB64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func (e *Engine) encodeSignal(m *ctrl.Msg) string {
	m.From = e.myKey.String()
	m.TS = time.Now().UnixMilli()
	m.Boot = e.boot
	b, _ := json.Marshal(m)
	return encodeB64(ctrl.Seal(e.keys.Signal, b))
}

func (e *Engine) decodeSignal(data string) *ctrl.Msg {
	raw, err := decodeB64(data)
	if err != nil {
		return nil
	}
	plain, err := ctrl.Open(e.keys.Signal, raw)
	if err != nil {
		return nil
	}
	var m ctrl.Msg
	if json.Unmarshal(plain, &m) != nil {
		return nil
	}
	if d := time.Since(time.UnixMilli(m.TS)); d > 10*time.Minute || d < -ctrl.MaxClockSkew {
		return nil
	}
	return &m
}

// startMemberSignalLocked publishes join requests to the hub's mailbox and
// listens for the answer until the hub becomes reachable.
func (e *Engine) startMemberSignalLocked() {
	ctx, cancel := context.WithCancel(e.ctx)
	e.sigCancel = cancel
	sig := e.sig
	e.logf("hub not reachable directly, using signaling via %s", sig.Name())
	mine := memberTopic(e.keys, e.myKey)
	e.goFn(func() {
		signal.Subscribe(ctx, sig, mine, time.Now().Add(-time.Minute), 4*time.Second, e.logf, func(msg signal.Message) {
			if m := e.decodeSignal(msg.Data); m != nil {
				select {
				case e.ctrlCh <- ctrlIn{m: m, signal: true}:
				default:
				}
			}
		})
	})
	e.goFn(func() {
		for {
			e.mu.Lock()
			data := e.encodeSignal(e.joinMsgLocked())
			e.mu.Unlock()
			pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
			if err := sig.Publish(pctx, e.keys.Topic, data); err != nil && ctx.Err() == nil {
				e.logf("signaling publish: %v", err)
			}
			pcancel()
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Second):
			}
		}
	})
}

func (e *Engine) stopMemberSignalLocked() {
	if e.sigCancel != nil {
		e.sigCancel()
		e.sigCancel = nil
	}
}

func (e *Engine) hubURL(path string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return "http://" + netip.AddrPortFrom(e.cfg.HubIP, netconf.APIPort).String() + path
}

func (e *Engine) hubReachable() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hub != nil && e.hub.direct
}

// dirSync long-polls the hub's member directory through the tunnel.
func (e *Engine) dirSync() {
	client := &http.Client{Timeout: 45 * time.Second}
	var since uint64
	for e.ctx.Err() == nil {
		if !e.hubReachable() {
			if !sleepCtx(e.ctx, time.Second) {
				return
			}
			continue
		}
		req, _ := http.NewRequestWithContext(e.ctx, http.MethodGet, e.hubURL(fmt.Sprintf("/v1/dir?since=%d&wait=25", since)), nil)
		resp, err := client.Do(req)
		if err != nil {
			e.debugf("directory sync: %v", err)
			if !sleepCtx(e.ctx, 2*time.Second) {
				return
			}
			continue
		}
		var d Directory
		err = json.NewDecoder(resp.Body).Decode(&d)
		resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden {
			e.logf("hub does not know this member")
			if !sleepCtx(e.ctx, 10*time.Second) {
				return
			}
			continue
		}
		if err != nil || resp.StatusCode != http.StatusOK {
			if !sleepCtx(e.ctx, 2*time.Second) {
				return
			}
			continue
		}
		since = d.Version
		e.debugf("directory v%d: %d members", d.Version, len(d.Members))
		e.applyDirectory(&d)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// applyDirectory reconciles the peers with the hub's directory.
func (e *Engine) applyDirectory(d *Directory) {
	now := time.Now()
	e.mu.Lock()
	seen := map[wgkey.Key]bool{e.cfg.HubKey: true}
	for _, ent := range d.Members {
		k, err := wgkey.Parse(ent.Key)
		if err != nil || k == e.myKey {
			continue
		}
		ip, _ := netip.ParseAddr(ent.IP)
		if ent.Hub {
			e.hub.name = ent.Name
			e.cfg.HubName = ent.Name
			e.mergeHubCandsLocked(ent.Cands)
			continue
		}
		seen[k] = true
		p := e.peers[k]
		isNew := p == nil
		if isNew {
			p = newPeer(k)
			e.peers[k] = p
		}
		p.name, p.ip, p.kind, p.os, p.online = ent.Name, ip, ent.Kind, ent.OS, ent.Online
		if p.kind != KindPC {
			continue
		}
		if isNew {
			e.installPeerLocked(p)
		}
		var cands []netip.AddrPort
		if ap, err := netip.ParseAddrPort(ent.Observed); err == nil {
			cands = append(cands, ap)
		}
		for _, s := range ent.Cands {
			if ap, err := netip.ParseAddrPort(s); err == nil && !slices.Contains(cands, ap) {
				cands = append(cands, ap)
			}
		}
		if !slices.Equal(cands, p.dirCands) {
			// The hub saw the member at a new address: it restarted or its
			// NAT mapping changed. Unless our direct path already follows
			// it, fall back to the hub at once and punch again.
			moved := len(p.dirCands) > 0 && len(cands) > 0 && cands[0] != p.dirCands[0] && cands[0] != p.endpoint
			e.debugf("%s candidates %v -> %v (moved %v)", p.name, p.dirCands, cands, moved)
			p.dirCands = cands
			if moved && p.direct {
				e.dropDirectLocked(p, "peer moved to "+cands[0].String())
			}
			if !p.direct || moved {
				p.punchUntil = now.Add(punchWindow)
				p.nextProbe = now
			}
		}
	}
	for k, p := range e.peers {
		if !seen[k] {
			e.dropDirectLocked(p, "left the network")
			if p.kind == KindPC {
				e.ipcSet(fmt.Sprintf("public_key=%s\nremove=true\n", k.Hex()))
			}
			delete(e.peers, k)
		}
	}
	if d.Name != "" && d.Name != e.cfg.Name {
		e.cfg.Name = d.Name
		go e.save()
	}
	e.mu.Unlock()
	e.updateRouter()
	e.notifyStatus()
}

type report struct {
	Cands   []string `json:"cands"`
	Name    string   `json:"name"`
	OS      string   `json:"os"`
	Version string   `json:"version"`
}

// reporter tells the hub about our candidate endpoints and name.
func (e *Engine) reporter() {
	client := &http.Client{Timeout: 10 * time.Second}
	var last []byte
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-e.kickCh:
		case <-t.C:
			last = nil
		}
		for e.ctx.Err() == nil {
			if !e.hubReachable() {
				if !sleepCtx(e.ctx, 2*time.Second) {
					return
				}
				continue
			}
			e.mu.Lock()
			body, _ := json.Marshal(report{Cands: e.candStringsLocked(), Name: e.opts.Profile(), OS: osName(), Version: e.opts.Version})
			e.mu.Unlock()
			if bytes.Equal(body, last) {
				break
			}
			req, _ := http.NewRequestWithContext(e.ctx, http.MethodPost, e.hubURL("/v1/report"), bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					last = body
					break
				}
			}
			if !sleepCtx(e.ctx, 3*time.Second) {
				return
			}
		}
	}
}

// Leave tells the hub that this node leaves the network (best effort).
func (e *Engine) Leave() {
	if e.cfg.Role != RoleMember {
		return
	}
	// Give a reconnecting link a moment.
	for i := 0; i < 20 && !e.hubReachable(); i++ {
		time.Sleep(250 * time.Millisecond)
	}
	if !e.hubReachable() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, e.hubURL("/v1/leave"), nil)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

// hubHostRefresh is how often the hub's DNS name is resolved again.
const hubHostRefresh = 2 * time.Minute

func (e *Engine) resolveHubHostLoop() {
	t := time.NewTicker(hubHostRefresh)
	defer t.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
			e.resolveHubHost()
		}
	}
}

// resolveHubHost looks up the hub's DNS name and puts the addresses first
// among the hub candidates.
func (e *Engine) resolveHubHost() {
	e.mu.Lock()
	hostport := e.cfg.HubHost
	e.mu.Unlock()
	if hostport == "" {
		return
	}
	host, portStr, err := net.SplitHostPort(hostport)
	if err != nil {
		return
	}
	port, _ := strconv.Atoi(portStr)
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		e.logf("cannot resolve %s: %v", host, err)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.hub == nil {
		return
	}
	var front []netip.AddrPort
	for _, ip := range ips {
		ap := netip.AddrPortFrom(ip.Unmap(), uint16(port))
		if !slices.Contains(front, ap) {
			front = append(front, ap)
		}
	}
	changed := false
	for _, ap := range front {
		if !slices.Contains(e.hub.dirCands, ap) {
			changed = true
		}
	}
	rest := slices.DeleteFunc(slices.Clone(e.hub.dirCands), func(c netip.AddrPort) bool { return slices.Contains(front, c) })
	e.hub.dirCands = append(front, rest...)
	if len(e.hub.dirCands) > maxCands {
		e.hub.dirCands = e.hub.dirCands[:maxCands]
	}
	if changed {
		e.debugf("%s resolves to %v", host, front)
		e.hub.nextProbe = time.Now()
	}
}
