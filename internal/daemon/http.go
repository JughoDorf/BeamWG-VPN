package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/engine"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// Handler returns the control API.
func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.State(), nil)
	})
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var p SettingsPatch
		if !decode(w, r, &p) {
			return
		}
		respond(w)(d.UpdateSettings(p))
	})
	mux.HandleFunc("POST /api/suspend", func(w http.ResponseWriter, r *http.Request) {
		d.Suspend()
		reply(w, ok(), nil)
	})
	mux.HandleFunc("POST /api/resume", func(w http.ResponseWriter, r *http.Request) {
		d.Resume()
		reply(w, ok(), nil)
	})
	mux.HandleFunc("GET /api/logs", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string][]string{"lines": d.logs.Lines()}, nil)
	})
	mux.HandleFunc("POST /api/networks", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name   string `json:"name"`
			Subnet string `json:"subnet"`
			Port   int    `json:"port"`
		}
		if !decode(w, r, &req) {
			return
		}
		respond(w)(d.CreateNetwork(req.Name, req.Subnet, req.Port))
	})
	mux.HandleFunc("POST /api/join", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Link string `json:"link"`
		}
		if !decode(w, r, &req) {
			return
		}
		id, err := d.Join(req.Link)
		reply(w, map[string]string{"id": id}, err)
	})
	mux.HandleFunc("GET /api/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		respond(w)(d.NetworkStatus(r.PathValue("id")))
	})
	mux.HandleFunc("PATCH /api/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		var s engine.Settings
		if !decode(w, r, &s) {
			return
		}
		reply(w, ok(), d.ApplyNetworkSettings(r.PathValue("id"), s))
	})
	mux.HandleFunc("DELETE /api/networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, ok(), d.Remove(r.PathValue("id")))
	})
	mux.HandleFunc("POST /api/networks/{id}/connect", func(w http.ResponseWriter, r *http.Request) {
		reply(w, ok(), d.Connect(r.PathValue("id")))
	})
	mux.HandleFunc("POST /api/networks/{id}/disconnect", func(w http.ResponseWriter, r *http.Request) {
		d.Disconnect(r.PathValue("id"))
		reply(w, ok(), nil)
	})
	mux.HandleFunc("GET /api/networks/{id}/invite", func(w http.ResponseWriter, r *http.Request) {
		e, err := d.running(r.PathValue("id"))
		if err != nil {
			reply(w, nil, err)
			return
		}
		link, err := e.Invite()
		reply(w, map[string]string{"link": link}, err)
	})
	mux.HandleFunc("POST /api/networks/{id}/phones", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		if !decode(w, r, &req) {
			return
		}
		e, err := d.running(r.PathValue("id"))
		if err != nil {
			reply(w, nil, err)
			return
		}
		respond(w)(e.AddPhone(req.Name))
	})
	mux.HandleFunc("GET /api/networks/{id}/phones/{key}", func(w http.ResponseWriter, r *http.Request) {
		e, k, err := d.runningKey(r)
		if err != nil {
			reply(w, nil, err)
			return
		}
		respond(w)(e.PhoneConfig(k))
	})
	mux.HandleFunc("DELETE /api/networks/{id}/members/{key}", func(w http.ResponseWriter, r *http.Request) {
		e, k, err := d.runningKey(r)
		if err != nil {
			reply(w, nil, err)
			return
		}
		reply(w, ok(), e.RemoveMember(k, r.URL.Query().Get("ban") == "1"))
	})
	mux.HandleFunc("POST /api/networks/{id}/pending/{key}/{action}", func(w http.ResponseWriter, r *http.Request) {
		e, k, err := d.runningKey(r)
		if err != nil {
			reply(w, nil, err)
			return
		}
		switch r.PathValue("action") {
		case "approve":
			err = e.Approve(k)
		case "reject":
			err = e.Reject(k)
		default:
			err = errors.New("unknown action")
		}
		reply(w, ok(), err)
	})
	mux.HandleFunc("GET /api/networks/{id}/chat", func(w http.ResponseWriter, r *http.Request) {
		e := d.engine(r.PathValue("id"))
		if e == nil {
			reply(w, map[string]any{"messages": []any{}}, nil)
			return
		}
		reply(w, map[string]any{"messages": e.ChatHistory()}, nil)
	})
	mux.HandleFunc("POST /api/networks/{id}/chat", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
			To   string `json:"to"`
		}
		if !decode(w, r, &req) {
			return
		}
		e, err := d.running(r.PathValue("id"))
		if err != nil {
			reply(w, nil, err)
			return
		}
		var to netip.Addr
		if req.To != "" {
			if to, err = netip.ParseAddr(req.To); err != nil {
				reply(w, nil, err)
				return
			}
		}
		respond(w)(e.ChatSend(req.Text, to))
	})
	mux.HandleFunc("GET /api/events", d.serveEvents)
	return mux
}

func (d *Daemon) running(id string) (*engine.Engine, error) {
	if e := d.engine(id); e != nil {
		return e, nil
	}
	d.mu.Lock()
	exists := d.networkIndexLocked(id) >= 0
	d.mu.Unlock()
	if !exists {
		return nil, errNotFound
	}
	return nil, errors.New("сеть отключена — сначала подключите её")
}

func (d *Daemon) runningKey(r *http.Request) (*engine.Engine, wgkey.Key, error) {
	e, err := d.running(r.PathValue("id"))
	if err != nil {
		return nil, wgkey.Key{}, err
	}
	k, err := wgkey.Parse(r.PathValue("key"))
	return e, k, err
}

var errNotFound = errors.New("сеть не найдена")

func ok() map[string]bool { return map[string]bool{"ok": true} }

// respond adapts reply to calls returning (value, error).
func respond(w http.ResponseWriter) func(any, error) {
	return func(v any, err error) { reply(w, v, err) }
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		reply(w, nil, fmt.Errorf("bad request: %w", err))
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errNotFound) {
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(v)
}

func (d *Daemon) serveEvents(w http.ResponseWriter, r *http.Request) {
	fl, okf := w.(http.Flusher)
	if !okf {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ch, cancel := d.events.subscribe()
	defer cancel()
	io.WriteString(w, "event: hello\ndata: {}\n\n")
	fl.Flush()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			io.WriteString(w, ": ping\n\n")
			fl.Flush()
		case ev := <-ch:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.typ, ev.data)
			fl.Flush()
		}
	}
}
