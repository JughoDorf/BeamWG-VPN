package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/api"
	"github.com/jughodorf/beamwg-vpn/internal/version"
)

//go:embed web
var webFS embed.FS

const cookieName = "beamwg_ui"

// server serves the web interface on 127.0.0.1 and proxies /api to the
// BeamWG service. Access requires a per-launch secret delivered in the URL
// the window is opened with and then kept in an HttpOnly cookie.
type server struct {
	token  string
	addr   string
	client *api.Client
	ln     net.Listener
	proxy  *httputil.ReverseProxy
	hooks  Hooks

	mu      sync.Mutex
	pending []string // invitation links waiting to be shown
}

// Hooks are platform actions triggered from the web page.
type Hooks struct {
	Quit         func()
	StartService func() error
	Autostart    func() (bool, error)
	SetAutostart func(bool) error
	OpenURL      func(string) error
	// OpenWindow opens a separate native window: view "chat" (for a
	// network) or "settings". Nil in the browser, where the page opens
	// a popup itself.
	OpenWindow     func(view, network string) error
	PlatformNative bool // true when running inside the native window
}

func newServer(client *api.Client, hooks Hooks) (*server, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	s := &server{
		token:  hex.EncodeToString(b[:]),
		addr:   ln.Addr().String(),
		client: client,
		ln:     ln,
		hooks:  hooks,
	}
	target, _ := url.Parse("http://beamwg")
	s.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("Origin")
			r.Out.Header.Del("Referer")
		},
		Transport:     client.Transport(),
		FlushInterval: -1, // server-sent events
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			json.NewEncoder(w).Encode(map[string]any{"error": "Служба BeamWG не запущена", "service_down": true})
		},
	}
	return s, nil
}

// URL returns the address the window must open (it carries the secret).
func (s *server) URL() string { return "http://" + s.addr + "/?t=" + s.token }

func (s *server) serve() error {
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	return srv.Serve(s.ln)
}

func (s *server) authorized(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	return err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) == 1
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Refuse DNS rebinding and cross-site requests.
	if r.Host != s.addr {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if o := r.Header.Get("Origin"); o != "" && o != "http://"+s.addr {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if t := r.URL.Query().Get("t"); t != "" && r.URL.Path == "/" {
		if subtle.ConstantTimeCompare([]byte(t), []byte(s.token)) == 1 {
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			// Keep the other parameters (which window to show).
			q := r.URL.Query()
			q.Del("t")
			target := "/"
			if len(q) > 0 {
				target += "?" + q.Encode()
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
	}
	if !s.authorized(r) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "BeamWG: откройте интерфейс из значка в трее или командой beamwg.")
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/"):
		if r.URL.Path != "/api/events" {
			// Never let a request to the service hang forever: the page
			// has only a handful of connections to this server.
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			r = r.WithContext(ctx)
		}
		s.proxy.ServeHTTP(w, r)
	case strings.HasPrefix(r.URL.Path, "/ui/"):
		s.serveUI(w, r)
	default:
		s.serveStatic(w, r)
	}
}

func (s *server) serveStatic(w http.ResponseWriter, r *http.Request) {
	sub, _ := fs.Sub(webFS, "web")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
	http.FileServer(http.FS(sub)).ServeHTTP(w, r)
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(v)
}

func (s *server) serveUI(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/ui/info":
		auto := false
		if s.hooks.Autostart != nil {
			auto, _ = s.hooks.Autostart()
		}
		reply(w, map[string]any{
			"version":             version.Version,
			"native":              s.hooks.PlatformNative,
			"autostart":           auto,
			"can_quit":            s.hooks.Quit != nil,
			"can_start":           s.hooks.StartService != nil,
			"autostart_supported": s.hooks.SetAutostart != nil,
			"windows":             s.hooks.OpenWindow != nil,
		}, nil)
	case "/ui/poll":
		// Links forwarded by other instances and "show window" requests.
		s.mu.Lock()
		links := s.pending
		s.pending = nil
		s.mu.Unlock()
		if links == nil {
			links = []string{}
		}
		reply(w, map[string]any{"links": links}, nil)
	case "/ui/quit":
		if r.Method != http.MethodPost || s.hooks.Quit == nil {
			http.Error(w, "not supported", http.StatusBadRequest)
			return
		}
		reply(w, map[string]bool{"ok": true}, nil)
		go s.hooks.Quit()
	case "/ui/start-service":
		if r.Method != http.MethodPost || s.hooks.StartService == nil {
			http.Error(w, "not supported", http.StatusBadRequest)
			return
		}
		reply(w, map[string]bool{"ok": true}, s.hooks.StartService())
	case "/ui/autostart":
		if r.Method != http.MethodPost || s.hooks.SetAutostart == nil {
			http.Error(w, "not supported", http.StatusBadRequest)
			return
		}
		var req struct {
			Enabled bool `json:"enabled"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
		reply(w, map[string]bool{"ok": true}, s.hooks.SetAutostart(req.Enabled))
	case "/ui/window":
		if r.Method != http.MethodPost || s.hooks.OpenWindow == nil {
			http.Error(w, "not supported", http.StatusBadRequest)
			return
		}
		var req struct {
			View    string `json:"view"`
			Network string `json:"net"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
		reply(w, map[string]bool{"ok": true}, s.hooks.OpenWindow(req.View, req.Network))
	case "/ui/open":
		var req struct {
			URL string `json:"url"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
		if !strings.HasPrefix(req.URL, "https://") || s.hooks.OpenURL == nil {
			http.Error(w, "bad url", http.StatusBadRequest)
			return
		}
		reply(w, map[string]bool{"ok": true}, s.hooks.OpenURL(req.URL))
	default:
		http.NotFound(w, r)
	}
}

// addLink queues an invitation link for the page.
func (s *server) addLink(link string) {
	s.mu.Lock()
	s.pending = append(s.pending, link)
	s.mu.Unlock()
}
