package signal

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ntfy speaks the publish/subscribe protocol of https://ntfy.sh (and of the
// self-hosted ntfy server or beamwg-signal).
type ntfy struct {
	base   string
	client *http.Client
}

func newNtfy(u *url.URL, c *http.Client) *ntfy {
	u.RawQuery = ""
	return &ntfy{base: strings.TrimRight(u.String(), "/"), client: c}
}

func (n *ntfy) Name() string { return n.base }

type ntfyEvent struct {
	ID      string `json:"id"`
	Time    int64  `json:"time"`
	Event   string `json:"event"`
	Message string `json:"message"`
}

func (n *ntfy) Publish(ctx context.Context, topic, data string) error {
	if err := validTopic(topic); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.base+"/"+topic, strings.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &HTTPError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

func sinceParam(cursor string, since time.Time) string {
	if cursor != "" {
		return cursor
	}
	if since.IsZero() {
		return "all"
	}
	return strconv.FormatInt(since.Unix(), 10)
}

func (n *ntfy) Poll(ctx context.Context, topic, cursor string, since time.Time) ([]Message, error) {
	if err := validTopic(topic); err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	u := fmt.Sprintf("%s/%s/json?poll=1&since=%s", n.base, topic, url.QueryEscape(sinceParam(cursor, since)))
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &HTTPError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	var out []Message
	err = readEvents(resp.Body, func(m Message) { out = append(out, m) })
	return out, err
}

func (n *ntfy) Stream(ctx context.Context, topic, cursor string, since time.Time, fn func(Message)) error {
	if err := validTopic(topic); err != nil {
		return err
	}
	u := fmt.Sprintf("%s/%s/json?since=%s", n.base, topic, url.QueryEscape(sinceParam(cursor, since)))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &HTTPError{resp.StatusCode, strings.TrimSpace(string(b))}
	}
	// The server sends keepalives every ~45 s; treat a silent connection
	// as dead.
	body := &idleReader{r: resp.Body, timeout: 2 * time.Minute, cancel: func() { resp.Body.Close() }}
	body.arm()
	defer body.stop()
	err = readEvents(body, fn)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return err
}

func readEvents(r io.Reader, fn func(Message)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev ntfyEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Event != "message" || ev.ID == "" {
			continue
		}
		fn(Message{ID: ev.ID, Data: ev.Message, Time: time.Unix(ev.Time, 0)})
	}
	return sc.Err()
}

// idleReader closes the stream when no data arrives for timeout.
type idleReader struct {
	r       io.Reader
	timeout time.Duration
	cancel  func()
	t       *time.Timer
}

func (i *idleReader) arm() { i.t = time.AfterFunc(i.timeout, i.cancel) }
func (i *idleReader) stop() {
	if i.t != nil {
		i.t.Stop()
	}
}

func (i *idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.t.Reset(i.timeout)
	}
	return n, err
}
