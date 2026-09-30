// Package chat implements the serverless chat and presence of a network.
//
// Everything travels inside the tunnel over plain UDP sockets bound to the
// node's virtual address: every node periodically broadcasts a "hello" to
// the network's broadcast address (the router relays it to every desktop
// peer) to maintain the list of online users, and chat messages are sent as
// unicast datagrams to each online peer and acknowledged.
package chat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jughodorf/beamwg-vpn/internal/netconf"
)

// Timing parameters.
const (
	HelloInterval = 5 * time.Second
	OfflineAfter  = 16 * time.Second
	retryInterval = time.Second
	maxAttempts   = 6
	// MaxText is the maximum message length in characters.
	MaxText     = 500
	historySize = 300
)

// Message is a chat message.
type Message struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	Name      string `json:"name"`
	IP        string `json:"ip"`
	Text      string `json:"text"`
	TS        int64  `json:"ts"`
	To        string `json:"to,omitempty"`
	Mine      bool   `json:"mine,omitempty"`
	Delivered int    `json:"delivered,omitempty"`
	Targets   int    `json:"targets,omitempty"`
}

// Peer is a node seen through presence broadcasts.
type Peer struct {
	Key      string    `json:"key"`
	Name     string    `json:"name"`
	IP       string    `json:"ip"`
	Status   string    `json:"status,omitempty"`
	Version  string    `json:"version,omitempty"`
	LastSeen time.Time `json:"last_seen"`
	Online   bool      `json:"online"`
}

// Config configures a Service.
type Config struct {
	Self    netip.Addr
	Prefix  netip.Prefix
	Key     string
	Name    func() string
	Version string
	Logf    func(string, ...any)
	// Port defaults to netconf.ChatPort.
	Port int
}

type wire struct {
	T  string `json:"t"`
	K  string `json:"k"`
	N  string `json:"n,omitempty"`
	V  string `json:"v,omitempty"`
	S  string `json:"s,omitempty"`
	ID string `json:"id,omitempty"`
	X  string `json:"x,omitempty"`
	TS int64  `json:"ts,omitempty"`
	P  bool   `json:"p,omitempty"`
}

type pending struct {
	msg     *Message
	data    []byte
	waiting map[netip.Addr]int // attempts so far
}

// Service is the chat endpoint of one network.
type Service struct {
	cfg   Config
	bcast netip.Addr

	// OnMessage is called for every new message (incoming and own).
	OnMessage func(Message)
	// OnPresence is called when the set of online peers changes.
	OnPresence func()

	mu      sync.Mutex
	conn    *net.UDPConn
	peers   map[netip.Addr]*Peer
	history []*Message
	seen    map[string]time.Time
	pending map[string]*pending

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New creates a service; call Start to open the socket.
func New(cfg Config) *Service {
	if cfg.Port == 0 {
		cfg.Port = netconf.ChatPort
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		cfg:     cfg,
		bcast:   netconf.BroadcastAddr(cfg.Prefix),
		peers:   map[netip.Addr]*Peer{},
		seen:    map[string]time.Time{},
		pending: map[string]*pending{},
		ctx:     ctx,
		cancel:  cancel,
	}
}

// Start binds the socket (retrying while the address becomes usable) and
// starts the presence loop.
func (s *Service) Start() {
	s.wg.Add(1)
	go s.run()
}

func (s *Service) run() {
	defer s.wg.Done()
	var conn *net.UDPConn
	for attempt := 0; ; attempt++ {
		c, err := listen(s.ctx, s.cfg.Self, s.cfg.Port)
		if err == nil {
			conn = c
			break
		}
		if attempt%20 == 0 {
			s.cfg.Logf("chat: cannot bind %s:%d yet: %v", s.cfg.Self, s.cfg.Port, err)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	s.wg.Add(1)
	go s.readLoop(conn)

	hello := time.NewTicker(HelloInterval)
	retry := time.NewTicker(retryInterval)
	defer hello.Stop()
	defer retry.Stop()
	s.sendHello(s.bcast)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-hello.C:
			s.sendHello(s.bcast)
			s.expire()
		case <-retry.C:
			s.retransmit()
		}
	}
}

// Close says goodbye and stops the service.
func (s *Service) Close() {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		s.send(s.bcast, wire{T: "bye", K: s.cfg.Key})
	}
	s.cancel()
	if conn != nil {
		conn.Close()
	}
	s.wg.Wait()
}

func (s *Service) name() string {
	if s.cfg.Name != nil {
		return s.cfg.Name()
	}
	return ""
}

func (s *Service) send(dst netip.Addr, w wire) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return
	}
	b, err := json.Marshal(w)
	if err != nil {
		return
	}
	_, _ = conn.WriteToUDPAddrPort(b, netip.AddrPortFrom(dst, uint16(s.cfg.Port)))
}

func (s *Service) sendHello(dst netip.Addr) {
	s.send(dst, wire{T: "hello", K: s.cfg.Key, N: s.name(), V: s.cfg.Version, S: "online"})
}

// Announce sends a presence update immediately (e.g. after a rename).
func (s *Service) Announce() { s.sendHello(s.bcast) }

func (s *Service) readLoop(conn *net.UDPConn) {
	defer s.wg.Done()
	buf := make([]byte, 4096)
	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		ip := src.Addr().Unmap()
		if ip == s.cfg.Self || !s.cfg.Prefix.Contains(ip) {
			continue
		}
		var w wire
		if json.Unmarshal(buf[:n], &w) != nil || w.K == "" || w.K == s.cfg.Key {
			continue
		}
		s.handle(ip, w)
	}
}

func clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max])
	}
	return strings.TrimSpace(s)
}

func (s *Service) handle(ip netip.Addr, w wire) {
	switch w.T {
	case "hello":
		s.mu.Lock()
		p := s.peers[ip]
		isNew := p == nil || !p.Online
		if p == nil {
			p = &Peer{IP: ip.String()}
			s.peers[ip] = p
		}
		changed := isNew || p.Name != clean(w.N, 64)
		p.Key, p.Name, p.Status, p.Version = w.K, clean(w.N, 64), clean(w.S, 32), clean(w.V, 32)
		p.LastSeen, p.Online = time.Now(), true
		s.mu.Unlock()
		if isNew {
			// Let the newcomer learn about us without waiting a period.
			s.sendHello(ip)
		}
		if changed && s.OnPresence != nil {
			s.OnPresence()
		}
	case "bye":
		s.mu.Lock()
		p := s.peers[ip]
		changed := p != nil && p.Online
		if p != nil {
			p.Online = false
		}
		s.mu.Unlock()
		if changed && s.OnPresence != nil {
			s.OnPresence()
		}
	case "msg":
		s.send(ip, wire{T: "ack", K: s.cfg.Key, ID: w.ID})
		s.mu.Lock()
		if _, dup := s.seen[w.ID]; dup || w.ID == "" {
			s.mu.Unlock()
			return
		}
		s.seen[w.ID] = time.Now()
		m := &Message{ID: w.ID, From: w.K, Name: clean(w.N, 64), IP: ip.String(), Text: clean(w.X, MaxText), TS: w.TS}
		if w.P {
			m.To = s.cfg.Self.String()
		}
		s.appendLocked(m)
		s.mu.Unlock()
		if s.OnMessage != nil {
			s.OnMessage(*m)
		}
	case "ack":
		s.mu.Lock()
		pd := s.pending[w.ID]
		var update *Message
		if pd != nil {
			if _, ok := pd.waiting[ip]; ok {
				delete(pd.waiting, ip)
				pd.msg.Delivered++
				cp := *pd.msg
				update = &cp
			}
			if len(pd.waiting) == 0 {
				delete(s.pending, w.ID)
			}
		}
		s.mu.Unlock()
		if update != nil && s.OnMessage != nil {
			s.OnMessage(*update)
		}
	}
}

func (s *Service) appendLocked(m *Message) {
	s.history = append(s.history, m)
	if len(s.history) > historySize {
		s.history = s.history[len(s.history)-historySize:]
	}
}

func (s *Service) expire() {
	s.mu.Lock()
	changed := false
	for _, p := range s.peers {
		if p.Online && time.Since(p.LastSeen) > OfflineAfter {
			p.Online = false
			changed = true
		}
	}
	for id, t := range s.seen {
		if time.Since(t) > time.Hour {
			delete(s.seen, id)
		}
	}
	s.mu.Unlock()
	if changed && s.OnPresence != nil {
		s.OnPresence()
	}
}

func (s *Service) retransmit() {
	type out struct {
		dst  netip.Addr
		data []byte
	}
	var sends []out
	s.mu.Lock()
	for id, pd := range s.pending {
		for ip, n := range pd.waiting {
			if n >= maxAttempts {
				delete(pd.waiting, ip)
				continue
			}
			pd.waiting[ip] = n + 1
			sends = append(sends, out{ip, pd.data})
		}
		if len(pd.waiting) == 0 {
			delete(s.pending, id)
		}
	}
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		return
	}
	for _, o := range sends {
		_, _ = conn.WriteToUDPAddrPort(o.data, netip.AddrPortFrom(o.dst, uint16(s.cfg.Port)))
	}
}

func newID() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ErrNobody is returned when there is no online recipient.
var ErrNobody = errors.New("nobody is online")

// Send sends a message to everybody online, or to one peer when to is valid.
func (s *Service) Send(text string, to netip.Addr) (Message, error) {
	text = clean(text, MaxText)
	if text == "" {
		return Message{}, errors.New("empty message")
	}
	m := &Message{ID: newID(), From: s.cfg.Key, Name: s.name(), IP: s.cfg.Self.String(), Text: text, TS: time.Now().UnixMilli(), Mine: true}
	w := wire{T: "msg", K: s.cfg.Key, N: m.Name, ID: m.ID, X: text, TS: m.TS}
	if to.IsValid() {
		m.To = to.String()
		w.P = true
	}
	data, err := json.Marshal(w)
	if err != nil {
		return Message{}, err
	}
	s.mu.Lock()
	if s.conn == nil {
		s.mu.Unlock()
		return Message{}, errors.New("chat is not connected yet")
	}
	targets := map[netip.Addr]int{}
	for ip, p := range s.peers {
		if p.Online && (!to.IsValid() || ip == to) {
			targets[ip] = 0
		}
	}
	if to.IsValid() && len(targets) == 0 {
		s.mu.Unlock()
		return Message{}, ErrNobody
	}
	m.Targets = len(targets)
	s.seen[m.ID] = time.Now()
	s.appendLocked(m)
	if len(targets) > 0 {
		s.pending[m.ID] = &pending{msg: m, data: data, waiting: targets}
	}
	cp := *m
	s.mu.Unlock()
	s.retransmit() // first transmission
	if s.OnMessage != nil {
		s.OnMessage(cp)
	}
	return cp, nil
}

// History returns the stored messages, oldest first.
func (s *Service) History() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.history))
	for i, m := range s.history {
		out[i] = *m
	}
	return out
}

// Peers returns the known peers sorted by address.
func (s *Service) Peers() []Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Peer, 0, len(s.peers))
	for _, p := range s.peers {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out
}

// Online reports whether the peer with the given address is online.
func (s *Service) Online(ip netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peers[ip]
	return p != nil && p.Online
}
