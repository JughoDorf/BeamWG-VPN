package signal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewURLs(t *testing.T) {
	cases := map[string]string{
		"":                                     "https://ntfy.sh",
		"https://ntfy.sh/":                     "https://ntfy.sh",
		"ntfy+http://10.0.0.1:8080":            "http://10.0.0.1:8080",
		"firebase+https://x.firebaseio.com":    "firebase https://x.firebaseio.com",
		"supabase+https://x.supabase.co?key=k": "supabase https://x.supabase.co",
	}
	for in, want := range cases {
		b, err := New(in, nil)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if b.Name() != want {
			t.Errorf("%q: name %q, want %q", in, b.Name(), want)
		}
	}
	if b, err := New("none", nil); b != nil || err != nil {
		t.Fatal("none must disable signaling")
	}
	for _, bad := range []string{"ftp://x", "foo+https://x", "supabase+https://x.supabase.co"} {
		if _, err := New(bad, nil); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func testBackend(t *testing.T, b Backend) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	topic := "bwgtest" + strconv.FormatInt(time.Now().UnixNano()%1e6, 10)
	start := time.Now().Add(-time.Second)
	if err := b.Publish(ctx, topic, "first"); err != nil {
		t.Fatal(err)
	}
	msgs, err := b.Poll(ctx, topic, "", start)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Data != "first" {
		t.Fatalf("poll: %+v", msgs)
	}
	if err := b.Publish(ctx, topic, "second"); err != nil {
		t.Fatal(err)
	}
	msgs, err = b.Poll(ctx, topic, msgs[0].ID, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Data != "second" {
		t.Fatalf("poll after cursor: %+v", msgs)
	}

	// Subscribe sees old and new messages exactly once.
	var mu sync.Mutex
	var got []string
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	go Subscribe(sctx, b, topic, start, 100*time.Millisecond, t.Logf, func(m Message) {
		mu.Lock()
		got = append(got, m.Data)
		mu.Unlock()
	})
	time.Sleep(300 * time.Millisecond)
	if err := b.Publish(ctx, topic, "third"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, ",") != "first,second,third" {
		t.Fatalf("subscribe got %v", got)
	}
}

func TestNtfyWithBuiltinServer(t *testing.T) {
	srv := httptest.NewServer(NewServer())
	defer srv.Close()
	b, err := New("ntfy+"+srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	testBackend(t, b)
}

func TestServerLimits(t *testing.T) {
	s := NewServer()
	s.Rate, s.Burst = 1, 3
	srv := httptest.NewServer(s)
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/bad$topic", "text/plain", strings.NewReader("x"))
	if resp.StatusCode != 400 {
		t.Fatalf("invalid topic: %d", resp.StatusCode)
	}
	resp, _ = http.Post(srv.URL+"/t1", "text/plain", strings.NewReader(strings.Repeat("x", 5000)))
	if resp.StatusCode != 413 {
		t.Fatalf("large body: %d", resp.StatusCode)
	}
	resp, _ = http.Post(srv.URL+"/t1", "text/plain", strings.NewReader("x"))
	resp, _ = http.Post(srv.URL+"/t1", "text/plain", strings.NewReader("x"))
	if resp.StatusCode != 429 {
		t.Fatalf("rate limit: %d", resp.StatusCode)
	}
}

// fakeFirebase emulates the Realtime Database REST endpoints used.
type fakeFirebase struct {
	mu   sync.Mutex
	data map[string]map[string]map[string]any
	n    int
}

func (f *fakeFirebase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Query().Get("auth") != "secret" {
		http.Error(w, `{"error":"Permission denied"}`, 401)
		return
	}
	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/beamwg/"), ".json")
	topic, id, _ := strings.Cut(path, "/")
	switch r.Method {
	case http.MethodPost:
		var v map[string]any
		json.NewDecoder(r.Body).Decode(&v)
		f.n++
		key := pushPrefix(time.Now()) + fmt.Sprintf("%012d", f.n)
		v["t"] = time.Now().UnixMilli()
		if f.data[topic] == nil {
			f.data[topic] = map[string]map[string]any{}
		}
		f.data[topic][key] = v
		json.NewEncoder(w).Encode(map[string]string{"name": key})
	case http.MethodGet:
		if r.URL.Query().Get("orderBy") != `"$key"` {
			http.Error(w, "bad orderBy", 400)
			return
		}
		start, _ := strconv.Unquote(r.URL.Query().Get("startAt"))
		out := map[string]any{}
		for k, v := range f.data[topic] {
			if k >= start {
				out[k] = v
			}
		}
		if len(out) == 0 {
			io.WriteString(w, "null")
			return
		}
		json.NewEncoder(w).Encode(out)
	case http.MethodDelete:
		delete(f.data[topic], id)
		io.WriteString(w, "null")
	}
}

func TestFirebase(t *testing.T) {
	ff := &fakeFirebase{data: map[string]map[string]map[string]any{}}
	srv := httptest.NewServer(ff)
	defer srv.Close()
	b, err := New("firebase+"+srv.URL+"?auth=secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	testBackend(t, b)
	// Consumed messages were deleted by Subscribe.
	ff.mu.Lock()
	defer ff.mu.Unlock()
	for topic, msgs := range ff.data {
		if len(msgs) != 0 {
			t.Fatalf("topic %s still has %d messages", topic, len(msgs))
		}
	}
}

func TestPushPrefixOrder(t *testing.T) {
	a := pushPrefix(time.UnixMilli(1_700_000_000_000))
	b := pushPrefix(time.UnixMilli(1_700_000_000_001))
	c := pushPrefix(time.UnixMilli(1_800_000_000_000))
	s := []string{c, b, a}
	sort.Strings(s)
	if s[0] != a || s[1] != b || s[2] != c {
		t.Fatal("push id prefixes do not sort chronologically")
	}
}

// fakeSupabase emulates the PostgREST endpoints used.
type fakeSupabase struct {
	mu   sync.Mutex
	rows []map[string]any
	id   int64
}

func (f *fakeSupabase) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("apikey") != "anon" || r.Header.Get("Authorization") != "Bearer anon" {
		http.Error(w, "no key", 401)
		return
	}
	q := r.URL.Query()
	switch r.Method {
	case http.MethodPost:
		var v map[string]any
		json.NewDecoder(r.Body).Decode(&v)
		f.id++
		v["id"] = f.id
		v["created_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		f.rows = append(f.rows, v)
		w.WriteHeader(201)
	case http.MethodGet:
		topic := strings.TrimPrefix(q.Get("topic"), "eq.")
		var out []map[string]any
		for _, row := range f.rows {
			if row["topic"] != topic {
				continue
			}
			if c := q.Get("id"); c != "" {
				min, _ := strconv.ParseInt(strings.TrimPrefix(c, "gt."), 10, 64)
				if row["id"].(int64) <= min {
					continue
				}
			}
			if c := q.Get("created_at"); c != "" {
				since, _ := time.Parse(time.RFC3339Nano, strings.TrimPrefix(c, "gt."))
				ts, _ := time.Parse(time.RFC3339Nano, row["created_at"].(string))
				if !ts.After(since) {
					continue
				}
			}
			out = append(out, row)
		}
		if out == nil {
			out = []map[string]any{}
		}
		json.NewEncoder(w).Encode(out)
	case http.MethodDelete:
		ids := strings.TrimSuffix(strings.TrimPrefix(q.Get("id"), "in.("), ")")
		del := map[string]bool{}
		for _, id := range strings.Split(ids, ",") {
			del[id] = true
		}
		kept := f.rows[:0]
		for _, row := range f.rows {
			if !del[strconv.FormatInt(row["id"].(int64), 10)] {
				kept = append(kept, row)
			}
		}
		f.rows = kept
		w.WriteHeader(204)
	}
}

func TestSupabase(t *testing.T) {
	fs := &fakeSupabase{}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	b, err := New("supabase+"+srv.URL+"?key=anon", nil)
	if err != nil {
		t.Fatal(err)
	}
	testBackend(t, b)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.rows) != 0 {
		t.Fatalf("%d rows left after ack", len(fs.rows))
	}
}
