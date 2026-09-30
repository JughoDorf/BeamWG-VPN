package engine

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/device"
	"github.com/amnezia-vpn/amneziawg-go/tun"

	"github.com/jughodorf/beamwg-vpn/internal/chat"
	"github.com/jughodorf/beamwg-vpn/internal/ctrl"
	"github.com/jughodorf/beamwg-vpn/internal/invite"
	"github.com/jughodorf/beamwg-vpn/internal/magicsock"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/platform"
	"github.com/jughodorf/beamwg-vpn/internal/portmap"
	"github.com/jughodorf/beamwg-vpn/internal/router"
	"github.com/jughodorf/beamwg-vpn/internal/signal"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// Network states reported to the UI.
const (
	StateStarting   = "starting"
	StateJoining    = "joining"
	StateWaiting    = "waiting_approval"
	StateConnecting = "connecting"
	StateOnline     = "online"
	StateError      = "error"
	StateStopped    = "stopped"
)

// Event types.
const (
	EventStatus   = "status"
	EventChat     = "chat"
	EventJoinReq  = "join_request"
	EventPresence = "presence"
	EventJoined   = "joined"
)

// Event is pushed to the service (and from there to the UI).
type Event struct {
	Type    string `json:"type"`
	Network string `json:"network"`
	Data    any    `json:"data,omitempty"`
}

// DefaultSTUN are public STUN servers used to discover reflexive addresses.
var DefaultSTUN = []string{
	"stun.l.google.com:19302",
	"stun1.l.google.com:19302",
	"stun.cloudflare.com:3478",
}

// Options are provided by the service.
type Options struct {
	// Profile returns the current user-visible name of this computer.
	Profile func() string
	Version string
	// STUNServers override DefaultSTUN (host:port).
	STUNServers []string
	// GameMode lowers the adapter metric (see platform.InterfaceOptions).
	GameMode bool
	// PrivateProfile marks the adapter's network as Private on Windows.
	PrivateProfile bool
	// Save persists a changed configuration.
	Save func(NetworkConfig)
	// Notify delivers events.
	Notify func(Event)
	// Logf writes to the service log.
	Logf func(format string, args ...any)
	// HTTPClient is used for the signaling service.
	HTTPClient *http.Client

	// CreateTUN and ConfigureTUN default to the platform package.
	CreateTUN    func(id string, mtu int) (tun.Device, error)
	ConfigureTUN func(dev tun.Device, opt platform.InterfaceOptions) error
	// WGLogLevel is the amneziawg-go log level (device.LogLevel*).
	WGLogLevel int
	// CheckPrefix may reject a subnet assigned by a hub (e.g. because it
	// overlaps another network or the LAN).
	CheckPrefix func(networkID string, p netip.Prefix) error
	// Debug enables verbose logging of the control protocol.
	Debug bool
}

type ctrlIn struct {
	m      *ctrl.Msg
	src    netip.AddrPort
	signal bool
}

type joinReply struct {
	m   *ctrl.Msg
	src netip.AddrPort
}

// Engine runs one network.
type Engine struct {
	opts  Options
	logf  func(string, ...any)
	keys  netconf.Keys
	box   *ctrl.Box
	myKey wgkey.Key
	boot  uint32

	mu     sync.Mutex
	cfg    NetworkConfig
	inv    *invite.Invite
	state  string
	errMsg string

	sock   *magicsock.Conn
	sig    signal.Backend
	rtr    atomic.Pointer[router.Wrapper]
	dev    atomic.Pointer[device.Device]
	chat   atomic.Pointer[chat.Service]
	mapper atomic.Pointer[portmap.Mapper]
	api    atomic.Pointer[http.Server]

	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	stopped chan struct{}

	ctrlCh chan ctrlIn
	joinCh chan joinReply
	kickCh chan struct{} // re-report candidates / refresh

	// Runtime state, guarded by mu.
	peers     map[wgkey.Key]*peer
	hub       *peer            // member side: the hub
	cands     []netip.AddrPort // own candidates, best first
	reflexive []netip.AddrPort // from STUN and peers
	lan       []netip.AddrPort
	natType   string
	mapping   *portmap.Mapping
	mapErr    string
	tunnelUp  bool
	removed   bool
	lostAt    time.Time
	sigCancel context.CancelFunc
	lastSave  time.Time

	// Hub directory.
	dirVer   uint64
	dirCh    chan struct{}
	pending  map[wgkey.Key]*PendingJoin
	approved map[wgkey.Key]bool
	rejected map[wgkey.Key]time.Time
}

// New prepares an engine for an existing network configuration.
func New(cfg NetworkConfig, opts Options) *Engine {
	return newEngine(cfg, nil, opts)
}

// NewJoin prepares an engine that joins the network described by an
// invitation. cfg must carry the node's identity (ID, keys, secret, hub key).
func NewJoin(inv invite.Invite, cfg NetworkConfig, opts Options) *Engine {
	return newEngine(cfg, &inv, opts)
}

// NewMemberConfig creates the initial configuration used to join a network.
func NewMemberConfig(inv invite.Invite) NetworkConfig {
	cfg := NetworkConfig{
		ID:         inv.NetworkID,
		Name:       inv.Name,
		Role:       RoleMember,
		Secret:     inv.Secret,
		PrivateKey: wgkey.MustNewPrivate(),
		HubKey:     inv.HubKey,
		Signal:     inv.Signal,
		HubHost:    inv.Host,
		Enabled:    true,
		Relay:      true,
		Created:    time.Now(),
	}
	for _, ep := range inv.Endpoints {
		cfg.HubEndpoints = append(cfg.HubEndpoints, ep.String())
	}
	if cfg.Name == "" {
		cfg.Name = inv.NetworkID
	}
	return cfg
}

// NewHubConfig creates a new network owned by this node.
func NewHubConfig(name string, prefix netip.Prefix, port uint16) NetworkConfig {
	secret := netconf.NewSecret()
	return NetworkConfig{
		ID:         netconf.NewNetworkID(),
		Name:       name,
		Role:       RoleHub,
		Secret:     secret,
		PrivateKey: wgkey.MustNewPrivate(),
		Prefix:     prefix,
		Address:    netconf.HubAddr(prefix),
		MTU:        netconf.DefaultMTU,
		Obf:        netconf.GenerateObfuscationFor(secret),
		ListenPort: port,
		Enabled:    true,
		Relay:      true,
		Created:    time.Now(),
	}
}

func newEngine(cfg NetworkConfig, inv *invite.Invite, opts Options) *Engine {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Profile == nil {
		opts.Profile = func() string { return "BeamWG" }
	}
	if opts.CreateTUN == nil {
		opts.CreateTUN = platform.CreateTUN
	}
	if opts.ConfigureTUN == nil {
		opts.ConfigureTUN = platform.ConfigureInterface
	}
	if opts.Save == nil {
		opts.Save = func(NetworkConfig) {}
	}
	if opts.Notify == nil {
		opts.Notify = func(Event) {}
	}
	if len(opts.STUNServers) == 0 {
		opts.STUNServers = DefaultSTUN
	}
	if cfg.MTU == 0 {
		cfg.MTU = netconf.DefaultMTU
	}
	keys := cfg.Keys()
	e := &Engine{
		opts:     opts,
		keys:     keys,
		box:      ctrl.NewBox(keys.Ctrl, keys.CtrlMagic),
		myKey:    cfg.PublicKey(),
		boot:     uint32(ctrl.NewTX()),
		cfg:      cfg,
		inv:      inv,
		state:    StateStopped,
		ctrlCh:   make(chan ctrlIn, 256),
		joinCh:   make(chan joinReply, 8),
		kickCh:   make(chan struct{}, 1),
		peers:    map[wgkey.Key]*peer{},
		dirCh:    make(chan struct{}),
		pending:  map[wgkey.Key]*PendingJoin{},
		rejected: map[wgkey.Key]time.Time{},
		stopped:  make(chan struct{}),
	}
	name := cfg.Name
	e.logf = func(format string, args ...any) { opts.Logf("["+name+"] "+format, args...) }
	return e
}

func (e *Engine) debugf(format string, args ...any) {
	if e.opts.Debug {
		e.logf("debug: "+format, args...)
	}
}

// ID returns the network identifier.
func (e *Engine) ID() string { return e.cfg.ID }

// Config returns a copy of the current configuration.
func (e *Engine) Config() NetworkConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.Clone()
}

func (e *Engine) setState(s string) {
	e.mu.Lock()
	changed := e.state != s
	e.state = s
	if s != StateError {
		e.errMsg = ""
	}
	e.mu.Unlock()
	if changed {
		e.logf("state: %s", s)
		e.notifyStatus()
	}
}

func (e *Engine) fail(err error) {
	e.mu.Lock()
	e.state = StateError
	e.errMsg = err.Error()
	e.mu.Unlock()
	e.logf("error: %v", err)
	e.notifyStatus()
}

func (e *Engine) notifyStatus() {
	e.opts.Notify(Event{Type: EventStatus, Network: e.cfg.ID})
}

// save persists the configuration; callers must not hold e.mu.
func (e *Engine) save() {
	e.mu.Lock()
	cp := e.cfg.Clone()
	e.lastSave = time.Now()
	e.mu.Unlock()
	e.opts.Save(cp)
}

// Start brings the network up in the background.
func (e *Engine) Start() error {
	e.mu.Lock()
	if e.ctx != nil {
		e.mu.Unlock()
		return errors.New("engine already started")
	}
	e.ctx, e.cancel = context.WithCancel(context.Background())
	e.state = StateStarting
	e.mu.Unlock()

	// A network keeps the signaling service it was created with (the hub
	// listens there and invitations name it); empty means the default.
	if sig, err := signal.New(e.cfg.Signal, e.opts.HTTPClient); err != nil {
		e.logf("signaling disabled: %v", err)
	} else {
		e.sig = sig
	}

	port := uint16(0)
	if e.cfg.Role == RoleHub {
		port = e.cfg.ListenPort
	}
	sock, err := magicsock.Listen(port)
	if err != nil && port != 0 {
		e.cancel()
		e.ctx = nil
		return fmt.Errorf("UDP port %d is busy: %w", port, err)
	}
	if err != nil {
		e.cancel()
		e.ctx = nil
		return err
	}
	e.sock = sock
	sock.SetCtrlHandler(e.keys.CtrlMagic, e.onCtrl)
	if e.cfg.Role == RoleHub && e.cfg.ListenPort == 0 {
		e.mu.Lock()
		e.cfg.ListenPort = sock.Port()
		e.mu.Unlock()
		e.save()
	}
	e.logf("listening on UDP port %d", sock.Port())

	e.goFn(e.ctrlLoop)
	e.goFn(e.candidateLoop)
	e.goFn(e.run)
	return nil
}

func (e *Engine) goFn(fn func()) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		fn()
	}()
}

// run performs the role-specific startup and then the periodic work.
func (e *Engine) run() {
	var err error
	if e.cfg.Role == RoleHub {
		err = e.startHub()
	} else {
		err = e.startMember()
	}
	if err != nil {
		if e.ctx.Err() == nil {
			e.fail(err)
		}
		return
	}
	e.goFn(e.statsLoop)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case now := <-tick.C:
			e.tick(now)
		}
	}
}

// Stop tears the network down: says goodbye in the chat, releases the
// router port mapping and removes the virtual adapter.
func (e *Engine) Stop() {
	e.mu.Lock()
	if e.ctx == nil {
		e.mu.Unlock()
		return
	}
	cancel := e.cancel
	e.mu.Unlock()
	if c := e.chat.Load(); c != nil {
		c.Close()
	}
	cancel()
	if a := e.api.Load(); a != nil {
		a.Close()
	}
	if m := e.mapper.Load(); m != nil {
		m.Close()
	}
	e.wg.Wait()
	if d := e.dev.Load(); d != nil {
		d.Close()
	}
	if e.sock != nil {
		e.sock.Close()
	}
	e.mu.Lock()
	e.state = StateStopped
	e.tunnelUp = false
	e.mu.Unlock()
	e.logf("stopped")
	e.notifyStatus()
}

// setupTunnel creates the adapter and the AmneziaWG device.
func (e *Engine) setupTunnel() error {
	e.mu.Lock()
	cfg := e.cfg.Clone()
	e.mu.Unlock()
	if err := cfg.Obf.Validate(); err != nil {
		return fmt.Errorf("invalid obfuscation parameters: %w", err)
	}
	tdev, err := e.opts.CreateTUN(cfg.ID, cfg.MTU)
	if err != nil {
		return err
	}
	err = e.opts.ConfigureTUN(tdev, platform.InterfaceOptions{
		Address:        netip.PrefixFrom(cfg.Address, cfg.Prefix.Bits()),
		MTU:            cfg.MTU,
		GameMode:       e.opts.GameMode,
		PrivateProfile: e.opts.PrivateProfile,
		Logf:           e.logf,
	})
	if err != nil {
		tdev.Close()
		return fmt.Errorf("configure adapter: %w", err)
	}
	rtr := router.New(tdev, e.routerConfig())
	e.rtr.Store(rtr)
	logger := &device.Logger{
		Verbosef: device.DiscardLogf,
		Errorf: func(f string, a ...any) {
			msg := fmt.Sprintf(f, a...)
			// Peers without a known endpoint are normal (phones, members
			// that have not connected yet).
			if strings.Contains(msg, "no known endpoint") {
				return
			}
			e.logf("awg: %s", msg)
		},
	}
	if e.opts.WGLogLevel >= device.LogLevelVerbose {
		logger.Verbosef = func(f string, a ...any) { e.logf("awg: "+f, a...) }
	}
	dev := device.NewDevice(rtr, e.sock.Bind(), logger)
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\n", cfg.PrivateKey.Hex())
	b.WriteString(cfg.Obf.UAPI())
	b.WriteString("replace_peers=true\n")
	b.WriteString(e.initialPeersUAPI(&cfg))
	if err := dev.IpcSet(b.String()); err != nil {
		dev.Close()
		return fmt.Errorf("configure AmneziaWG: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return fmt.Errorf("start AmneziaWG: %w", err)
	}
	e.dev.Store(dev)
	e.mu.Lock()
	e.tunnelUp = true
	e.mu.Unlock()
	name, _ := tdev.Name()
	e.logf("tunnel up: %s on %s, address %s", name, cfg.Prefix, cfg.Address)

	cs := chat.New(chat.Config{
		Self:    cfg.Address,
		Prefix:  cfg.Prefix,
		Key:     e.myKey.String(),
		Name:    e.opts.Profile,
		Version: e.opts.Version,
		Logf:    e.logf,
	})
	cs.OnMessage = func(m chat.Message) {
		e.opts.Notify(Event{Type: EventChat, Network: cfg.ID, Data: m})
	}
	cs.OnPresence = func() {
		e.opts.Notify(Event{Type: EventPresence, Network: cfg.ID})
	}
	e.chat.Store(cs)
	cs.Start()
	return nil
}

func (e *Engine) initialPeersUAPI(cfg *NetworkConfig) string {
	var b strings.Builder
	if cfg.Role == RoleHub {
		// Members initiate; the hub only needs their last known address.
		for _, m := range cfg.Members {
			fmt.Fprintf(&b, "public_key=%s\nallowed_ip=%s/32\n", m.Key.Hex(), m.IP)
			if m.Kind == KindPC {
				if ap, err := netip.ParseAddrPort(m.Endpoint); err == nil {
					fmt.Fprintf(&b, "endpoint=%s\n", ap)
				}
			}
		}
		return b.String()
	}
	fmt.Fprintf(&b, "public_key=%s\nallowed_ip=%s\npersistent_keepalive_interval=%d\n", cfg.HubKey.Hex(), cfg.Prefix.Masked(), netconf.Keepalive)
	e.mu.Lock()
	switch {
	case e.hub != nil && e.hub.endpoint.IsValid():
		fmt.Fprintf(&b, "endpoint=%s\n", e.hub.endpoint)
	case len(cfg.HubEndpoints) > 0:
		// Start with the last known address so that WireGuard can
		// reconnect even before the first probe is answered.
		if ap, err := netip.ParseAddrPort(cfg.HubEndpoints[0]); err == nil {
			fmt.Fprintf(&b, "endpoint=%s\n", ap)
		}
	}
	e.mu.Unlock()
	return b.String()
}

// ipcSet applies a UAPI fragment, logging failures.
func (e *Engine) ipcSet(s string) {
	dev := e.dev.Load()
	if dev == nil || s == "" {
		return
	}
	if err := dev.IpcSet(s); err != nil {
		e.logf("awg config: %v", err)
	}
}

func (e *Engine) routerConfig() router.Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	cfg := router.Config{
		Self:      e.cfg.Address,
		Prefix:    e.cfg.Prefix,
		Hub:       netconf.HubAddr(e.cfg.Prefix),
		IsHub:     e.cfg.Role == RoleHub,
		Relay:     e.cfg.Relay,
		DenyPorts: router.DefaultDenyPorts,
	}
	if e.cfg.HubIP.IsValid() {
		cfg.Hub = e.cfg.HubIP
	}
	if e.cfg.Role == RoleHub {
		for _, m := range e.cfg.Members {
			cfg.Peers = append(cfg.Peers, router.Peer{IP: m.IP, Kind: kindOf(m.Kind)})
		}
	} else {
		cfg.Peers = append(cfg.Peers, router.Peer{IP: cfg.Hub, Kind: router.Desktop})
		for _, p := range e.peers {
			if p.ip.IsValid() && p != e.hub {
				cfg.Peers = append(cfg.Peers, router.Peer{IP: p.ip, Kind: kindOf(p.kind)})
			}
		}
	}
	return cfg
}

func kindOf(k MemberKind) router.PeerKind {
	if k == KindPhone {
		return router.Phone
	}
	return router.Desktop
}

func (e *Engine) updateRouter() {
	if r := e.rtr.Load(); r != nil {
		r.Update(e.routerConfig())
	}
}

// onCtrl runs on the socket's read goroutine.
func (e *Engine) onCtrl(pkt []byte, src netip.AddrPort) bool {
	m, err := e.box.Open(pkt)
	if errors.Is(err, ctrl.ErrStale) {
		return true
	}
	if err != nil {
		return false
	}
	select {
	case e.ctrlCh <- ctrlIn{m: m, src: src}:
	default:
	}
	return true
}

func (e *Engine) ctrlLoop() {
	for {
		select {
		case <-e.ctx.Done():
			return
		case in := <-e.ctrlCh:
			e.handleCtrl(in)
		}
	}
}

func (e *Engine) handleCtrl(in ctrlIn) {
	m := in.m
	if e.opts.Debug && m.Type != ctrl.TypePing && m.Type != ctrl.TypePong {
		via := in.src.String()
		if in.signal {
			via = "signaling"
		}
		e.debugf("ctrl %s from %.8s via %s", m.Type, m.From, via)
	}
	switch m.Type {
	case ctrl.TypeJoin:
		if e.cfg.Role == RoleHub {
			e.hubHandleJoin(m, in.src, in.signal)
		}
	case ctrl.TypeJoined, ctrl.TypeWait, ctrl.TypeDeny:
		if e.cfg.Role == RoleMember {
			e.memberHandleJoinReply(m, in.src, in.signal)
		}
	case ctrl.TypePing:
		if !in.signal {
			e.handlePing(m, in.src)
		}
	case ctrl.TypePong:
		if !in.signal {
			e.handlePong(m, in.src)
		}
	}
}

func (e *Engine) sendCtrl(m *ctrl.Msg, dst netip.AddrPort) {
	if !dst.IsValid() || e.sock == nil {
		return
	}
	m.From = e.myKey.String()
	m.TS = 0
	m.Boot = e.boot
	pkt, err := e.box.Seal(m)
	if err != nil {
		return
	}
	_ = e.sock.WriteTo(pkt, dst)
}

// wgPeerStats is parsed from the device's UAPI "get" output.
type wgPeerStats struct {
	Endpoint  netip.AddrPort
	Handshake time.Time
	Rx, Tx    uint64
}

func parseIpcGet(s string) map[wgkey.Key]*wgPeerStats {
	out := map[wgkey.Key]*wgPeerStats{}
	var cur *wgPeerStats
	var sec, nsec int64
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "public_key":
			b, err := hex.DecodeString(v)
			if err != nil || len(b) != 32 {
				cur = nil
				continue
			}
			var key wgkey.Key
			copy(key[:], b)
			cur = &wgPeerStats{}
			out[key] = cur
		case "endpoint":
			if cur != nil {
				cur.Endpoint, _ = netip.ParseAddrPort(v)
			}
		case "last_handshake_time_sec":
			sec, _ = strconv.ParseInt(v, 10, 64)
			if cur != nil && sec > 0 {
				cur.Handshake = time.Unix(sec, 0)
			}
		case "last_handshake_time_nsec":
			nsec, _ = strconv.ParseInt(v, 10, 64)
			if cur != nil && sec > 0 {
				cur.Handshake = time.Unix(sec, nsec)
			}
		case "rx_bytes":
			if cur != nil {
				cur.Rx, _ = strconv.ParseUint(v, 10, 64)
			}
		case "tx_bytes":
			if cur != nil {
				cur.Tx, _ = strconv.ParseUint(v, 10, 64)
			}
		}
	}
	return out
}

func (e *Engine) statsLoop() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
			e.pollWG()
		}
	}
}

// osName is reported to other members.
func osName() string { return runtime.GOOS }
