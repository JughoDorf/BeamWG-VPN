// Package api contains the transport and client of the local control API
// exposed by the BeamWG service to the UI and the command line tool.
//
// The API is plain HTTP/JSON carried over a Windows named pipe (access
// restricted to administrators and interactive users) or a Unix socket.
package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to the service.
type Client struct {
	Addr string
	http *http.Client
	// stream is used for the event stream (no timeout).
	stream *http.Client
}

// NewClient creates a client for the service listening at addr (empty for
// the default address).
func NewClient(addr string) *Client {
	if addr == "" {
		addr = DefaultAddr()
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return Dial(ctx, addr)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &Client{
		Addr:   addr,
		http:   &http.Client{Transport: tr, Timeout: 60 * time.Second},
		stream: &http.Client{Transport: tr},
	}
}

// Transport returns an http.RoundTripper reaching the service; requests
// may use any host name.
func (c *Client) Transport() http.RoundTripper { return c.http.Transport }

// Error is returned for API errors.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

// IsUnavailable reports whether err means the service is not running.
func IsUnavailable(err error) bool {
	var ae *Error
	if errors.As(err, &ae) {
		return false
	}
	return err != nil
}

// Do performs a request with an optional JSON body and decodes the JSON
// response into out (if not nil).
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://beamwg"+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("служба BeamWG недоступна (%s): %w", c.Addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(b, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		return &Error{Status: resp.StatusCode, Message: e.Error}
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Get is a shortcut for GET requests.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.Do(ctx, http.MethodGet, path, nil, out)
}

// Post is a shortcut for POST requests.
func (c *Client) Post(ctx context.Context, path string, body, out any) error {
	return c.Do(ctx, http.MethodPost, path, body, out)
}

// PathEscape escapes a path segment.
func PathEscape(s string) string { return url.PathEscape(s) }

// ServerEvent is one server-sent event.
type ServerEvent struct {
	Type string
	Data json.RawMessage
}

// Events streams server-sent events until ctx is done or the connection
// breaks.
func (c *Client) Events(ctx context.Context, fn func(ServerEvent)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://beamwg/api/events", nil)
	if err != nil {
		return err
	}
	resp, err := c.stream.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var ev ServerEvent
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if ev.Type != "" {
				fn(ev)
			}
			ev = ServerEvent{}
		case strings.HasPrefix(line, "event: "):
			ev.Type = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			ev.Data = json.RawMessage(strings.TrimPrefix(line, "data: "))
		}
	}
	return sc.Err()
}
