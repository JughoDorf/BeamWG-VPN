package chat

import (
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu   sync.Mutex
	msgs []Message
}

func (r *recorder) add(m Message) {
	r.mu.Lock()
	r.msgs = append(r.msgs, m)
	r.mu.Unlock()
}

func (r *recorder) find(pred func(Message) bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.msgs {
		if pred(m) {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestChat(t *testing.T) {
	prefix := netip.MustParsePrefix("127.0.0.0/24")
	mk := func(ip, key, name string) (*Service, *recorder) {
		s := New(Config{Self: netip.MustParseAddr(ip), Prefix: prefix, Key: key, Name: func() string { return name }, Port: 47999, Logf: t.Logf})
		r := &recorder{}
		s.OnMessage = r.add
		s.Start()
		waitFor(t, "bind "+ip, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.conn != nil })
		return s, r
	}
	a, ra := mk("127.0.0.2", "keyA", "Alice-PC")
	defer a.Close()
	b, rb := mk("127.0.0.3", "keyB", "Боб")
	defer b.Close()

	// Loopback has no broadcast; deliver A's hello directly. B answers
	// newcomers with a unicast hello, so both learn about each other.
	a.sendHello(b.cfg.Self)
	waitFor(t, "presence", func() bool { return a.Online(b.cfg.Self) && b.Online(a.cfg.Self) })
	if p := b.Peers(); len(p) != 1 || p[0].Name != "Alice-PC" || p[0].Key != "keyA" {
		t.Fatalf("peers of B: %+v", p)
	}

	m, err := a.Send("  привет, игра на 25565!  ", netip.Addr{})
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != "привет, игра на 25565!" || !m.Mine || m.Targets != 1 {
		t.Fatalf("sent %+v", m)
	}
	waitFor(t, "delivery", func() bool {
		return rb.find(func(x Message) bool { return x.ID == m.ID && x.Name == "Alice-PC" && x.IP == "127.0.0.2" })
	})
	waitFor(t, "ack", func() bool { return ra.find(func(x Message) bool { return x.ID == m.ID && x.Delivered == 1 }) })

	// Private message.
	pm, err := b.Send("только тебе", a.cfg.Self)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "private", func() bool { return ra.find(func(x Message) bool { return x.ID == pm.ID && x.To == "127.0.0.2" }) })

	// Duplicates (retransmissions) are shown once.
	time.Sleep(1500 * time.Millisecond)
	n := 0
	for _, h := range b.History() {
		if h.ID == m.ID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("message stored %d times", n)
	}

	// Limits.
	long, _ := a.Send(strings.Repeat("я", 2000), netip.Addr{})
	if len([]rune(long.Text)) != MaxText {
		t.Fatalf("text not truncated: %d", len([]rune(long.Text)))
	}
	if _, err := a.Send("   ", netip.Addr{}); err == nil {
		t.Fatal("empty message accepted")
	}
	if _, err := a.Send("x", netip.MustParseAddr("127.0.0.9")); err != ErrNobody {
		t.Fatalf("expected ErrNobody, got %v", err)
	}

	// Goodbye marks the peer offline. A's bye goes to the (loopback-less)
	// broadcast address, so emulate its arrival.
	b.handle(a.cfg.Self, wire{T: "bye", K: "keyA"})
	if b.Online(a.cfg.Self) {
		t.Fatal("peer still online after bye")
	}
}
