package ui

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jughodorf/beamwg-vpn/internal/api"
)

func startTestServer(t *testing.T) *server {
	t.Helper()
	// A socket nobody listens on: the service is "down".
	client := api.NewClient(filepath.Join(t.TempDir(), "none.sock"))
	s, err := newServer(client, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	go s.serve()
	t.Cleanup(func() { s.ln.Close() })
	return s
}

func noRedirect() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func get(t *testing.T, c *http.Client, s *server, path string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+s.addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestServerRequiresToken(t *testing.T) {
	s := startTestServer(t)
	c := noRedirect()

	if r := get(t, c, s, "/", nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no cookie: status %d", r.StatusCode)
	}
	if r := get(t, c, s, "/api/state", nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("api without cookie: status %d", r.StatusCode)
	}
	if r := get(t, c, s, "/?t=wrong", nil); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: status %d", r.StatusCode)
	}

	r := get(t, c, s, "/?t="+s.token, nil)
	if r.StatusCode != http.StatusFound {
		t.Fatalf("token login: status %d", r.StatusCode)
	}
	var cookie *http.Cookie
	for _, ck := range r.Cookies() {
		if ck.Name == cookieName {
			cookie = ck
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.Value != s.token {
		t.Fatalf("login cookie = %+v", cookie)
	}
	auth := map[string]string{"Cookie": cookieName + "=" + s.token}

	r = get(t, c, s, "/", auth)
	body, _ := io.ReadAll(r.Body)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(body), "app.js") {
		t.Fatalf("index: status %d body %.80q", r.StatusCode, body)
	}
	if csp := r.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("missing CSP: %q", csp)
	}

	// The service is not running: the proxy answers with a marker the page
	// understands instead of a bare gateway error.
	r = get(t, c, s, "/api/state", auth)
	var e struct {
		ServiceDown bool `json:"service_down"`
	}
	if r.StatusCode != http.StatusBadGateway || json.NewDecoder(r.Body).Decode(&e) != nil || !e.ServiceDown {
		t.Fatalf("api with service down: status %d, %+v", r.StatusCode, e)
	}
}

func TestServerRejectsForeignHostAndOrigin(t *testing.T) {
	s := startTestServer(t)
	c := noRedirect()
	cookie := cookieName + "=" + s.token

	// DNS rebinding: the page is reached under another host name.
	if r := get(t, c, s, "/?t="+s.token, map[string]string{"Host": "evil.example:80"}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign host: status %d", r.StatusCode)
	}
	// Cross-site request from a web page, even with the cookie attached.
	if r := get(t, c, s, "/api/state", map[string]string{"Cookie": cookie, "Origin": "https://evil.example"}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: status %d", r.StatusCode)
	}
	if r := get(t, c, s, "/ui/info", map[string]string{"Cookie": cookie, "Origin": "http://" + s.addr}); r.StatusCode != http.StatusOK {
		t.Fatalf("same origin: status %d", r.StatusCode)
	}
}

func TestServerQueuesLinks(t *testing.T) {
	s := startTestServer(t)
	c := noRedirect()
	auth := map[string]string{"Cookie": cookieName + "=" + s.token}
	s.addLink("beamwg://join?net=abc")

	var p struct{ Links []string }
	if err := json.NewDecoder(get(t, c, s, "/ui/poll", auth).Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	if len(p.Links) != 1 || p.Links[0] != "beamwg://join?net=abc" {
		t.Fatalf("links = %q", p.Links)
	}
	if err := json.NewDecoder(get(t, c, s, "/ui/poll", auth).Body).Decode(&p); err != nil {
		t.Fatal(err)
	}
	if len(p.Links) != 0 {
		t.Fatalf("links delivered twice: %q", p.Links)
	}
}

// The access secret in the address is exchanged for a cookie; the other
// parameters (which window to show) must survive the redirect.
func TestLoginKeepsWindowParameters(t *testing.T) {
	s := startTestServer(t)
	r := get(t, noRedirect(), s, "/?t="+s.token+"&view=chat&net=abc", nil)
	if r.StatusCode != http.StatusFound {
		t.Fatalf("status %d", r.StatusCode)
	}
	if loc := r.Header.Get("Location"); loc != "/?net=abc&view=chat" {
		t.Fatalf("redirect to %q", loc)
	}
}
