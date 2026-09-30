package signal

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server is a minimal, self-hostable rendezvous server that implements the
// subset of the ntfy protocol used by BeamWG (publish, poll and stream on
// /<topic>/json). Messages are kept in memory for TTL.
type Server struct {
	TTL        time.Duration
	MaxPerTopc int
	MaxBody    int64
	// Rate limit per client IP (requests per second, burst).
	Rate  float64
	Burst float64

	mu     sync.Mutex
	topics map[string]*srvTopic
	seq    uint64
	ips    map[string]*bucket
}

type srvMsg struct {
	seq  uint64
	id   string
	time time.Time
	text string
}

type srvTopic struct {
	msgs   []srvMsg
	notify chan struct{}
}

type bucket struct {
	tokens float64
	last   time.Time
}

// NewServer creates a server with sensible limits.
func NewServer() *Server {
	return &Server{TTL: time.Hour, MaxPerTopc: 200, MaxBody: 4096, Rate: 5, Burst: 60,
		topics: map[string]*srvTopic{}, ips: map[string]*bucket{}}
}

func (s *Server) allow(r *http.Request) bool {
	if s.Rate <= 0 {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.ips[host]
	now := time.Now()
	if b == nil {
		b = &bucket{tokens: s.Burst, last: now}
		s.ips[host] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * s.Rate
	if b.tokens > s.Burst {
		b.tokens = s.Burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func newMsgID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b[:])
}

// topicLocked returns (creating) a topic and expires old messages.
func (s *Server) topicLocked(name string) *srvTopic {
	t := s.topics[name]
	if t == nil {
		t = &srvTopic{notify: make(chan struct{})}
		s.topics[name] = t
	}
	cut := time.Now().Add(-s.TTL)
	i := 0
	for i < len(t.msgs) && t.msgs[i].time.Before(cut) {
		i++
	}
	t.msgs = t.msgs[i:]
	return t
}

// Cleanup drops expired messages and idle topics; call periodically.
func (s *Server) Cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.topics {
		if t := s.topicLocked(name); len(t.msgs) == 0 {
			delete(s.topics, name)
		}
	}
	for ip, b := range s.ips {
		if time.Since(b.last) > 10*time.Minute {
			delete(s.ips, ip)
		}
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(r.URL.Path, "/")
	if path == "" {
		io.WriteString(w, "beamwg-signal: ok\n")
		return
	}
	if !s.allow(r) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	topic, rest, _ := strings.Cut(path, "/")
	if validTopic(topic) != nil {
		http.Error(w, "invalid topic", http.StatusBadRequest)
		return
	}
	switch {
	case rest == "" && (r.Method == http.MethodPost || r.Method == http.MethodPut):
		s.publish(w, r, topic)
	case rest == "json" && r.Method == http.MethodGet:
		s.subscribe(w, r, topic)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (s *Server) publish(w http.ResponseWriter, r *http.Request, topic string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, s.MaxBody+1))
	if err != nil || int64(len(body)) > s.MaxBody {
		http.Error(w, "message too large", http.StatusRequestEntityTooLarge)
		return
	}
	s.mu.Lock()
	t := s.topicLocked(topic)
	s.seq++
	m := srvMsg{seq: s.seq, id: newMsgID(), time: time.Now(), text: string(body)}
	t.msgs = append(t.msgs, m)
	if len(t.msgs) > s.MaxPerTopc {
		t.msgs = t.msgs[len(t.msgs)-s.MaxPerTopc:]
	}
	close(t.notify)
	t.notify = make(chan struct{})
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(event(m, topic))
}

func event(m srvMsg, topic string) ntfyEvent {
	return ntfyEvent{ID: m.id, Time: m.time.Unix(), Event: "message", Message: m.text}
}

// after returns the messages following the since marker and the notify
// channel to wait on for more.
func (s *Server) after(topic, since string, lastSeq uint64) ([]srvMsg, uint64, chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.topicLocked(topic)
	var out []srvMsg
	if lastSeq > 0 {
		for _, m := range t.msgs {
			if m.seq > lastSeq {
				out = append(out, m)
			}
		}
	} else {
		start := 0
		switch {
		case since == "" || since == "all":
		case isDigits(since):
			sec, _ := strconv.ParseInt(since, 10, 64)
			cut := time.Unix(sec, 0)
			for start < len(t.msgs) && t.msgs[start].time.Before(cut) {
				start++
			}
		default:
			if d, err := time.ParseDuration(since); err == nil {
				cut := time.Now().Add(-d)
				for start < len(t.msgs) && t.msgs[start].time.Before(cut) {
					start++
				}
			} else {
				for i, m := range t.msgs {
					if m.id == since {
						start = i + 1
						break
					}
				}
			}
		}
		out = append(out, t.msgs[start:]...)
	}
	seq := lastSeq
	if n := len(t.msgs); n > 0 && t.msgs[n-1].seq > seq {
		seq = t.msgs[n-1].seq
	}
	if lastSeq == 0 && seq == 0 {
		seq = s.seq
	}
	return out, seq, t.notify
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

func (s *Server) subscribe(w http.ResponseWriter, r *http.Request, topic string) {
	q := r.URL.Query()
	since := q.Get("since")
	poll := q.Get("poll") == "1" || q.Get("poll") == "true"
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	enc := json.NewEncoder(w)
	msgs, seq, notify := s.after(topic, since, 0)
	if poll {
		for _, m := range msgs {
			enc.Encode(event(m, topic))
		}
		return
	}
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	enc.Encode(ntfyEvent{ID: newMsgID(), Time: time.Now().Unix(), Event: "open"})
	for _, m := range msgs {
		enc.Encode(event(m, topic))
	}
	flush()
	keepalive := time.NewTicker(30 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			enc.Encode(ntfyEvent{ID: newMsgID(), Time: time.Now().Unix(), Event: "keepalive"})
			flush()
		case <-notify:
			msgs, seq, notify = s.after(topic, "", seq)
			for _, m := range msgs {
				enc.Encode(event(m, topic))
			}
			flush()
		}
	}
}

// String describes the server limits.
func (s *Server) String() string {
	return fmt.Sprintf("ttl=%s max/topic=%d max body=%d rate=%.1f/s", s.TTL, s.MaxPerTopc, s.MaxBody, s.Rate)
}
