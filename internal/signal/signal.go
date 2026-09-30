// Package signal implements the rendezvous ("signaling") channel used when
// two BeamWG nodes cannot reach each other directly yet: the joining node and
// the hub exchange their candidate endpoints through a free public service,
// then punch a hole through their NATs.
//
// Every payload is end-to-end encrypted with a key derived from the network
// secret; the service only sees opaque blobs in an unguessable mailbox
// (topic). Supported services:
//
//	https://ntfy.sh                       ntfy protocol (default, no account)
//	ntfy+https://ntfy.example.org         self-hosted ntfy or beamwg-signal
//	firebase+https://<db>.firebaseio.com  Firebase Realtime Database REST
//	supabase+https://<ref>.supabase.co?key=<anon key>   Supabase (PostgREST)
//	none                                  disabled
package signal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultURL is used when a network does not specify a service.
const DefaultURL = "https://ntfy.sh"

// Message is a blob retrieved from a mailbox.
type Message struct {
	ID   string
	Data string
	Time time.Time
}

// Backend is a rendezvous service.
type Backend interface {
	// Name identifies the backend in logs and the UI.
	Name() string
	// Publish appends data (a short printable string) to the topic.
	Publish(ctx context.Context, topic, data string) error
	// Poll returns the messages after cursor (an ID returned earlier), or,
	// with an empty cursor, the messages newer than since.
	Poll(ctx context.Context, topic, cursor string, since time.Time) ([]Message, error)
}

// Streamer is implemented by backends that can push messages.
type Streamer interface {
	// Stream delivers messages until ctx is cancelled or the connection
	// fails.
	Stream(ctx context.Context, topic, cursor string, since time.Time, fn func(Message)) error
}

// Acker is implemented by backends where consumed messages should be deleted.
type Acker interface {
	Ack(ctx context.Context, topic string, ids []string) error
}

// New creates the backend for a service URL.
func New(raw string, client *http.Client) (Backend, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = DefaultURL
	}
	if raw == "none" || raw == "off" {
		return nil, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 0}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("signaling URL: %w", err)
	}
	kind, scheme, ok := strings.Cut(u.Scheme, "+")
	if !ok {
		kind, scheme = "ntfy", u.Scheme
	}
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("signaling URL %q: unsupported scheme", raw)
	}
	u.Scheme = scheme
	switch kind {
	case "ntfy":
		return newNtfy(u, client), nil
	case "firebase":
		return newFirebase(u, client), nil
	case "supabase":
		return newSupabase(u, client)
	}
	return nil, fmt.Errorf("signaling URL %q: unknown service %q", raw, kind)
}

// Subscribe delivers every new message of topic to fn until ctx is done,
// reconnecting on errors. Messages are deduplicated by ID.
func Subscribe(ctx context.Context, b Backend, topic string, since time.Time, pollEvery time.Duration, logf func(string, ...any), fn func(Message)) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var mu sync.Mutex
	seen := map[string]time.Time{}
	cursor := ""
	deliver := func(m Message) {
		mu.Lock()
		if _, dup := seen[m.ID]; dup {
			mu.Unlock()
			return
		}
		seen[m.ID] = time.Now()
		cursor = m.ID
		if len(seen) > 1024 {
			for id, t := range seen {
				if time.Since(t) > time.Hour {
					delete(seen, id)
				}
			}
		}
		mu.Unlock()
		fn(m)
	}
	getCursor := func() string {
		mu.Lock()
		defer mu.Unlock()
		return cursor
	}
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		var err error
		if s, ok := b.(Streamer); ok {
			start := time.Now()
			err = s.Stream(ctx, topic, getCursor(), since, deliver)
			if time.Since(start) > time.Minute {
				backoff = 2 * time.Second
			}
		} else {
			var msgs []Message
			msgs, err = b.Poll(ctx, topic, getCursor(), since)
			for _, m := range msgs {
				deliver(m)
			}
			if a, ok := b.(Acker); ok && len(msgs) > 0 {
				ids := make([]string, len(msgs))
				for i, m := range msgs {
					ids[i] = m.ID
				}
				actx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_ = a.Ack(actx, topic, ids)
				cancel()
			}
			if err == nil {
				backoff = 2 * time.Second
				if !sleep(ctx, pollEvery) {
					return
				}
				continue
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logf("signaling %s: %v", b.Name(), err)
		}
		if !sleep(ctx, backoff) {
			return
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// HTTPError reports a non-success HTTP status.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body)
}

var errTopic = errors.New("invalid topic")

func validTopic(t string) error {
	if t == "" || len(t) > 64 {
		return errTopic
	}
	for _, c := range t {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return errTopic
		}
	}
	return nil
}
