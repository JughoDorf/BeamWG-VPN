package signal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// firebase uses the REST API of the Firebase Realtime Database. Messages are
// stored under /beamwg/<topic>/<push id>. Recommended database rules:
//
//	{
//	  "rules": {
//	    "beamwg": {
//	      "$topic": {
//	        ".read": true,
//	        ".write": true,
//	        "$msg": { ".validate": "newData.child('d').isString() && newData.child('d').val().length < 4096" }
//	      }
//	    }
//	  }
//	}
//
// Listing /beamwg itself stays forbidden, so a mailbox can only be read by
// someone who knows its name (derived from the network secret).
type firebase struct {
	base   string
	auth   string
	client *http.Client
}

func newFirebase(u *url.URL, c *http.Client) *firebase {
	auth := u.Query().Get("auth")
	u.RawQuery = ""
	return &firebase{base: strings.TrimRight(u.String(), "/"), auth: auth, client: c}
}

func (f *firebase) Name() string { return "firebase " + f.base }

func (f *firebase) url(path string, q url.Values) string {
	if q == nil {
		q = url.Values{}
	}
	if f.auth != "" {
		q.Set("auth", f.auth)
	}
	s := f.base + "/beamwg/" + path + ".json"
	if enc := q.Encode(); enc != "" {
		s += "?" + enc
	}
	return s
}

func (f *firebase) do(ctx context.Context, method, u string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &HTTPError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func (f *firebase) Publish(ctx context.Context, topic, data string) error {
	if err := validTopic(topic); err != nil {
		return err
	}
	body := map[string]any{"d": data, "t": map[string]string{".sv": "timestamp"}}
	return f.do(ctx, http.MethodPost, f.url(topic, nil), body, nil)
}

// pushChars is the alphabet of Firebase push IDs, which start with the
// creation time in milliseconds and therefore sort chronologically.
const pushChars = "-0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ_abcdefghijklmnopqrstuvwxyz"

func pushPrefix(t time.Time) string {
	ms := t.UnixMilli()
	var b [8]byte
	for i := 7; i >= 0; i-- {
		b[i] = pushChars[ms%64]
		ms /= 64
	}
	return string(b[:])
}

func (f *firebase) Poll(ctx context.Context, topic, cursor string, since time.Time) ([]Message, error) {
	if err := validTopic(topic); err != nil {
		return nil, err
	}
	start := cursor
	if start == "" {
		start = pushPrefix(since)
	}
	q := url.Values{}
	q.Set("orderBy", `"$key"`)
	q.Set("startAt", fmt.Sprintf("%q", start))
	var raw map[string]struct {
		D string `json:"d"`
		T int64  `json:"t"`
	}
	if err := f.do(ctx, http.MethodGet, f.url(topic, q), nil, &raw); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		if k != cursor {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]Message, 0, len(keys))
	for _, k := range keys {
		out = append(out, Message{ID: k, Data: raw[k].D, Time: time.UnixMilli(raw[k].T)})
	}
	return out, nil
}

// Ack deletes consumed messages so the database does not grow.
func (f *firebase) Ack(ctx context.Context, topic string, ids []string) error {
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			_ = f.do(ctx, http.MethodDelete, f.url(topic+"/"+id, nil), nil, nil)
		}(id)
	}
	wg.Wait()
	return nil
}
