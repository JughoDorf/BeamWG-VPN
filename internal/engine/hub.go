package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jughodorf/beamwg-vpn/internal/ctrl"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/portmap"
	"github.com/jughodorf/beamwg-vpn/internal/signal"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// PendingJoin is a join request waiting for the owner's approval.
type PendingJoin struct {
	Key   string    `json:"key"`
	Name  string    `json:"name"`
	OS    string    `json:"os"`
	Since time.Time `json:"since"`
}

// DirEntry describes one node in the hub's directory.
type DirEntry struct {
	Key      string     `json:"key"`
	Name     string     `json:"name"`
	IP       string     `json:"ip"`
	Kind     MemberKind `json:"kind"`
	OS       string     `json:"os,omitempty"`
	Cands    []string   `json:"cands,omitempty"`
	Observed string     `json:"observed,omitempty"`
	Online   bool       `json:"online"`
	Hub      bool       `json:"hub,omitempty"`
}

// Directory is the member list served by the hub inside the tunnel.
type Directory struct {
	Version uint64     `json:"version"`
	Network string     `json:"network"`
	Name    string     `json:"name"`
	Members []DirEntry `json:"members"`
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 48 {
		s = string([]rune(s)[:48])
	}
	if s == "" {
		s = "?"
	}
	return s
}

func (e *Engine) startHub() error {
	e.mu.Lock()
	for _, m := range e.cfg.Members {
		p := e.ensurePeerLocked(m)
		if ap, err := netip.ParseAddrPort(m.Endpoint); err == nil {
			p.dirCands = []netip.AddrPort{ap}
		}
	}
	e.mu.Unlock()
	if err := e.setupTunnel(); err != nil {
		return err
	}
	if !e.cfg.NoPortMapping {
		e.startMapper()
	}
	e.startHubAPI()
	if e.sig != nil {
		e.goFn(e.hubSignal)
	}
	e.setState(StateOnline)
	return nil
}

func (e *Engine) startMapper() {
	m := portmap.New(e.sock.Port(), "BeamWG "+e.cfg.ID, e.logf)
	m.OnChange = func(mp *portmap.Mapping) {
		e.mu.Lock()
		e.mapping = mp
		changed := e.recomputeCandsLocked()
		if changed {
			e.bumpDirLocked()
		}
		e.mu.Unlock()
		e.notifyStatus()
	}
	e.mapper.Store(m)
	m.Start()
}

func (e *Engine) ensurePeerLocked(m *Member) *peer {
	p := e.peers[m.Key]
	if p == nil {
		p = newPeer(m.Key)
		e.peers[m.Key] = p
	}
	p.name, p.ip, p.kind, p.os = m.Name, m.IP, m.Kind, m.OS
	return p
}

func (e *Engine) bumpDirLocked() {
	e.dirVer++
	close(e.dirCh)
	e.dirCh = make(chan struct{})
}

func (e *Engine) bumpDir() {
	e.mu.Lock()
	e.bumpDirLocked()
	e.mu.Unlock()
}

func (e *Engine) joinInfoLocked(m *Member) *ctrl.JoinInfo {
	return &ctrl.JoinInfo{
		ID:       e.cfg.ID,
		Name:     e.cfg.Name,
		Prefix:   e.cfg.Prefix.String(),
		IP:       m.IP.String(),
		HubIP:    e.cfg.Address.String(),
		HubKey:   e.myKey.String(),
		MTU:      e.cfg.MTU,
		Obf:      e.cfg.Obf,
		HubCands: e.candStringsLocked(),
		Signal:   e.cfg.Signal,
		HubName:  e.opts.Profile(),
		HubHost:  e.hubHostLocked(),
	}
}

// hubHandleJoin admits a node (or re-admits a known member).
func (e *Engine) hubHandleJoin(m *ctrl.Msg, src netip.AddrPort, viaSignal bool) {
	key, err := wgkey.Parse(m.From)
	if err != nil || key == e.myKey {
		return
	}
	if viaSignal {
		src = netip.AddrPort{}
	}
	reply := func(r *ctrl.Msg) {
		if viaSignal {
			if e.sig == nil {
				return
			}
			data := e.encodeSignal(r)
			topic := memberTopic(e.keys, key)
			go func() {
				ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
				defer cancel()
				if err := e.sig.Publish(ctx, topic, data); err != nil {
					e.logf("signaling reply: %v", err)
				}
			}()
			return
		}
		e.sendCtrl(r, src)
	}
	now := time.Now()
	var cands []netip.AddrPort
	for _, s := range m.Cands {
		if ap, err := netip.ParseAddrPort(s); err == nil && len(cands) < maxCands {
			cands = append(cands, ap)
		}
	}

	e.mu.Lock()
	if e.cfg.banned(key) || now.Sub(e.rejected[key]) < 10*time.Minute {
		e.mu.Unlock()
		reply(&ctrl.Msg{Type: ctrl.TypeDeny, Reason: "доступ запрещён создателем сети"})
		return
	}
	mem := e.cfg.member(key)
	isNew := mem == nil
	if isNew {
		if e.cfg.RequireApproval && !e.approvedLocked(key) {
			pj, known := e.pending[key]
			if !known {
				pj = &PendingJoin{Key: key.String(), Name: cleanName(m.Name), OS: m.OS, Since: now}
				e.pending[key] = pj
			}
			e.mu.Unlock()
			if !known {
				e.logf("join request from %s awaits approval", pj.Name)
				e.opts.Notify(Event{Type: EventJoinReq, Network: e.cfg.ID, Data: *pj})
				e.notifyStatus()
			}
			reply(&ctrl.Msg{Type: ctrl.TypeWait})
			return
		}
		ip, err := netconf.AllocateAddr(e.cfg.Prefix, e.cfg.usedAddrs())
		if err != nil {
			e.mu.Unlock()
			reply(&ctrl.Msg{Type: ctrl.TypeDeny, Reason: "в сети нет свободных адресов"})
			return
		}
		mem = &Member{Key: key, Name: cleanName(m.Name), IP: ip, Kind: KindPC, OS: m.OS, Added: now}
		e.cfg.Members = append(e.cfg.Members, mem)
		delete(e.pending, key)
		delete(e.approved, key)
	} else if mem.Kind != KindPC {
		e.mu.Unlock()
		return
	}
	save := isNew
	if n := cleanName(m.Name); n != mem.Name && m.Name != "" {
		mem.Name = n
		save = true
	}
	if m.OS != "" {
		mem.OS = m.OS
	}
	if src.IsValid() {
		mem.Endpoint = src.String()
	}
	p := e.ensurePeerLocked(mem)
	e.notePeerBootLocked(p, m.Boot, src, now)
	if len(cands) > 0 {
		p.reported = cands
	}
	if viaSignal {
		// Punch towards the member while it punches towards us.
		p.dirCands = cands
		p.punchUntil = now.Add(40 * time.Second)
		p.nextProbe = now
	}
	info := e.joinInfoLocked(mem)
	e.bumpDirLocked()
	// The member initiates the handshake (and keeps its NAT mapping alive
	// with keepalives); the hub never initiates, which avoids crossing
	// handshakes.
	uapi := fmt.Sprintf("public_key=%s\nreplace_allowed_ips=true\nallowed_ip=%s/32\n", key.Hex(), mem.IP)
	if src.IsValid() {
		uapi += fmt.Sprintf("endpoint=%s\n", src)
	}
	e.mu.Unlock()

	e.ipcSet(uapi)
	if isNew {
		e.updateRouter()
		e.logf("%s joined as %s", mem.Name, mem.IP)
		e.notifyStatus()
	}
	if save {
		e.save()
	}
	reply(&ctrl.Msg{Type: ctrl.TypeJoined, Net: info})
}

func (e *Engine) approvedLocked(k wgkey.Key) bool {
	if e.approved == nil {
		return false
	}
	return e.approved[k]
}

// Approve admits a pending node; it is accepted on its next attempt.
func (e *Engine) Approve(k wgkey.Key) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.pending[k]; !ok {
		return errors.New("no such request")
	}
	if e.approved == nil {
		e.approved = map[wgkey.Key]bool{}
	}
	e.approved[k] = true
	delete(e.pending, k)
	go e.notifyStatus()
	return nil
}

// Reject refuses a pending node for ten minutes.
func (e *Engine) Reject(k wgkey.Key) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.pending[k]; !ok {
		return errors.New("no such request")
	}
	delete(e.pending, k)
	e.rejected[k] = time.Now()
	go e.notifyStatus()
	return nil
}

// RemoveMember removes a member (PC or phone). With ban the node cannot
// rejoin with the same key.
func (e *Engine) RemoveMember(k wgkey.Key, ban bool) error {
	if e.cfg.Role != RoleHub {
		return errors.New("only the network owner can remove members")
	}
	e.mu.Lock()
	idx := slices.IndexFunc(e.cfg.Members, func(m *Member) bool { return m.Key == k })
	if idx < 0 {
		e.mu.Unlock()
		return errors.New("no such member")
	}
	m := e.cfg.Members[idx]
	e.cfg.Members = slices.Delete(e.cfg.Members, idx, idx+1)
	delete(e.peers, k)
	if ban && !e.cfg.banned(k) {
		e.cfg.Banned = append(e.cfg.Banned, k)
	}
	e.bumpDirLocked()
	e.mu.Unlock()
	e.ipcSet(fmt.Sprintf("public_key=%s\nremove=true\n", k.Hex()))
	e.updateRouter()
	e.save()
	e.logf("removed %s (%s)", m.Name, m.IP)
	e.notifyStatus()
	return nil
}

func (e *Engine) callerMember(r *http.Request) *Member {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.cfg.memberByIP(ap.Addr().Unmap())
	if m == nil || m.Kind != KindPC {
		return nil
	}
	return m
}

func (e *Engine) startHubAPI() {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/dir", e.apiDir)
	mux.HandleFunc("/v1/report", e.apiReport)
	mux.HandleFunc("/v1/leave", e.apiLeave)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	e.api.Store(srv)
	addr := netip.AddrPortFrom(e.cfg.Address, netconf.APIPort).String()
	e.goFn(func() {
		for attempt := 0; e.ctx.Err() == nil; attempt++ {
			ln, err := net.Listen("tcp4", addr)
			if err != nil {
				if attempt%40 == 0 {
					e.logf("hub API: %v (retrying)", err)
				}
				if !sleepCtx(e.ctx, 500*time.Millisecond) {
					return
				}
				continue
			}
			e.logf("hub API listening on %s", addr)
			if err := srv.Serve(ln); errors.Is(err, http.ErrServerClosed) {
				return
			}
			if !sleepCtx(e.ctx, time.Second) {
				return
			}
		}
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (e *Engine) directoryLocked() *Directory {
	d := &Directory{Version: e.dirVer, Network: e.cfg.ID, Name: e.cfg.Name}
	d.Members = append(d.Members, DirEntry{
		Key: e.myKey.String(), Name: e.opts.Profile(), IP: e.cfg.Address.String(), Kind: KindPC,
		OS: osName(), Online: true, Hub: true, Cands: e.candStringsLocked(),
	})
	for _, m := range e.cfg.Members {
		ent := DirEntry{Key: m.Key.String(), Name: m.Name, IP: m.IP.String(), Kind: m.Kind, OS: m.OS}
		if p := e.peers[m.Key]; p != nil {
			ent.Online = p.online
			if m.Kind == KindPC {
				if p.wgEndpoint.IsValid() {
					ent.Observed = p.wgEndpoint.String()
				}
				for _, c := range p.reported {
					ent.Cands = append(ent.Cands, c.String())
				}
			}
		}
		d.Members = append(d.Members, ent)
	}
	return d
}

func (e *Engine) apiDir(w http.ResponseWriter, r *http.Request) {
	if e.callerMember(r) == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	since, _ := strconv.ParseUint(r.URL.Query().Get("since"), 10, 64)
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	wait = max(0, min(wait, 30))
	timeout := time.NewTimer(time.Duration(wait) * time.Second)
	defer timeout.Stop()
	for {
		e.mu.Lock()
		ch := e.dirCh
		var d *Directory
		if e.dirVer != since || wait == 0 {
			d = e.directoryLocked()
		}
		e.mu.Unlock()
		if d != nil {
			writeJSON(w, d)
			return
		}
		select {
		case <-ch:
		case <-timeout.C:
			wait = 0
		case <-r.Context().Done():
			return
		case <-e.ctx.Done():
			return
		}
	}
}

func (e *Engine) apiReport(w http.ResponseWriter, r *http.Request) {
	m := e.callerMember(r)
	if m == nil || r.Method != http.MethodPost {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var rep report
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&rep); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var cands []netip.AddrPort
	for _, s := range rep.Cands {
		if ap, err := netip.ParseAddrPort(s); err == nil && len(cands) < maxCands {
			cands = append(cands, ap)
		}
	}
	e.mu.Lock()
	changed := false
	save := false
	if n := cleanName(rep.Name); rep.Name != "" && n != m.Name {
		m.Name = n
		changed, save = true, true
	}
	if rep.OS != "" && rep.OS != m.OS {
		m.OS = rep.OS
		changed = true
	}
	p := e.ensurePeerLocked(m)
	p.version = rep.Version
	if !slices.Equal(p.reported, cands) {
		p.reported = cands
		changed = true
	}
	if changed {
		e.bumpDirLocked()
	}
	e.debugf("report from %s: %v (changed %v)", m.Name, cands, changed)
	e.mu.Unlock()
	if save {
		e.save()
	}
	if changed {
		e.notifyStatus()
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (e *Engine) apiLeave(w http.ResponseWriter, r *http.Request) {
	m := e.callerMember(r)
	if m == nil || r.Method != http.MethodPost {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
	go e.RemoveMember(m.Key, false)
}

// hubSignal answers join requests arriving through the signaling service.
func (e *Engine) hubSignal() {
	e.logf("listening for join requests via %s", e.sig.Name())
	signal.Subscribe(e.ctx, e.sig, e.keys.Topic, time.Now().Add(-5*time.Minute), 5*time.Second, e.logf, func(msg signal.Message) {
		m := e.decodeSignal(msg.Data)
		if m == nil || m.Type != ctrl.TypeJoin {
			return
		}
		select {
		case e.ctrlCh <- ctrlIn{m: m, signal: true}:
		default:
		}
	})
}

// pollWG refreshes WireGuard statistics and derived online states.
func (e *Engine) pollWG() {
	dev := e.dev.Load()
	if dev == nil {
		return
	}
	s, err := dev.IpcGet()
	if err != nil {
		return
	}
	stats := parseIpcGet(s)
	now := time.Now()
	e.mu.Lock()
	changed, save := false, false
	for k, st := range stats {
		p := e.peers[k]
		if p == nil {
			continue
		}
		if st.Rx > p.rx {
			p.rxAt = now
		}
		p.rx, p.tx, p.handshake = st.Rx, st.Tx, st.Handshake
		if e.cfg.Role != RoleHub {
			p.wgEndpoint = st.Endpoint
			// Follow WireGuard roaming: the peer reached us from a new
			// address with a valid handshake.
			if p.direct && !p.isHub && st.Endpoint.IsValid() && st.Endpoint != p.endpoint &&
				now.Sub(st.Handshake) < 10*time.Second {
				e.logf("direct path to %s (%s) roamed to %s", p.name, p.ip, st.Endpoint)
				p.endpoint = st.Endpoint
				p.epPong = now
			}
			continue
		}
		if st.Endpoint.IsValid() && st.Endpoint != p.wgEndpoint {
			e.debugf("%s is now at %s", p.name, st.Endpoint)
			p.wgEndpoint = st.Endpoint
			changed = true
			if m := e.cfg.member(k); m != nil && m.Endpoint != st.Endpoint.String() {
				m.Endpoint = st.Endpoint.String()
				save = true
			}
		}
		// Keepalives arrive every 25 s; handshakes only every ~2 minutes.
		online := (!st.Handshake.IsZero() && now.Sub(st.Handshake) < onlineWindow) ||
			(!p.rxAt.IsZero() && now.Sub(p.rxAt) < time.Minute)
		if online != p.online {
			p.online = online
			changed = true
			if online {
				e.logf("%s (%s) connected from %s", p.name, p.ip, st.Endpoint)
			} else {
				e.logf("%s (%s) disconnected (last handshake %s ago)", p.name, p.ip, now.Sub(st.Handshake).Round(time.Second))
			}
		}
	}
	newState := ""
	if e.cfg.Role == RoleMember && !e.removed && e.hub != nil {
		h := e.hub
		if h.direct && !h.handshake.IsZero() && now.Sub(h.handshake) < onlineWindow {
			newState = StateOnline
		} else {
			newState = StateConnecting
		}
	}
	if changed && e.cfg.Role == RoleHub {
		e.bumpDirLocked()
	}
	save = save && now.Sub(e.lastSave) > time.Minute
	e.mu.Unlock()
	if newState != "" {
		e.setState(newState)
	}
	if changed {
		e.notifyStatus()
	}
	if save {
		e.save()
	}
}
