// Package web serves loom's configuration UI: server-rendered html/template
// pages enhanced with htmx and Alpine.js, styled with Tailwind (compiled
// ahead of time, see go:generate below), all embedded in the binary.
// Live values stream over Server-Sent Events.
package web

//go:generate tailwindcss -i styles/input.css -o static/app.css --minify

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/loom-racing/loom/internal/daemon"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

type Server struct {
	d     *daemon.Daemon
	pages map[string]*template.Template
}

var funcs = template.FuncMap{
	"fmtValue": fmtValue,
	"since": func(t time.Time) string {
		return time.Since(t).Round(time.Second).String()
	},
}

// Handler builds the UI for a daemon.
func Handler(d *daemon.Daemon) http.Handler {
	s := &Server{d: d, pages: map[string]*template.Template{}}
	for _, page := range []string{"dashboard", "signals", "can", "calibration", "routing", "config", "module"} {
		s.pages[page] = template.Must(template.New("").Funcs(funcs).ParseFS(templateFS,
			"templates/layout.html", "templates/partials.html", "templates/"+page+".html"))
	}
	partials := template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/partials.html"))

	static, _ := fs.Sub(staticFS, "static")
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, "dashboard", s.dashboardData())
	})
	mux.HandleFunc("GET /signals", func(w http.ResponseWriter, r *http.Request) {
		filter := r.URL.Query().Get("filter")
		s.render(w, "signals", map[string]any{
			"Page": "signals", "Filter": filter, "Signals": d.Bus.Snapshot(patterns(filter)...),
		})
	})
	mux.HandleFunc("GET /partials/status", func(w http.ResponseWriter, r *http.Request) {
		partials.ExecuteTemplate(w, "status", s.dashboardData())
	})
	mux.HandleFunc("GET /api/signals", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(d.Bus.Snapshot(patterns(r.URL.Query().Get("filter"))...))
	})
	mux.HandleFunc("GET /events", s.events)
	s.canRoutes(mux)
	s.calibRoutes(mux)
	s.routeRoutes(mux)
	s.configRoutes(mux)
	s.moduleRoutes(mux)
	return localOnly(http.NewCrossOriginProtection().Handler(mux))
}

func (s *Server) dashboardData() map[string]any {
	return map[string]any{
		"Page": "dashboard", "Session": s.d.Session(), "Modules": s.d.Modules(), "Config": s.d.Config().Path,
	}
}

func (s *Server) render(w http.ResponseWriter, page string, data map[string]any) {
	data["Devices"] = s.devices()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages[page].ExecuteTemplate(w, "layout", data); err != nil {
		s.d.Log.Error("render", "page", page, "err", err)
	}
}

// events streams signal values as SSE. Updates are coalesced and flushed at
// most every 33 ms (~30 Hz): the UI wants the latest value, not every one.
// Each message is a JSON object {name: value}.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	pats := patterns(r.URL.Query().Get("filter"))
	sub := s.d.Bus.Subscribe(256, pats...)
	defer sub.Close()

	pending := map[string]float64{}
	for _, u := range s.d.Bus.Snapshot(pats...) {
		pending[u.Name] = u.Value
	}
	tick := time.NewTicker(33 * time.Millisecond)
	defer tick.Stop()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case batch := <-sub.C:
			for _, u := range batch {
				pending[u.Name] = u.Value
			}
		case <-tick.C:
			if len(pending) == 0 {
				continue
			}
			out := make(map[string]string, len(pending))
			for k, v := range pending {
				out[k] = fmtValue(v)
			}
			b, _ := json.Marshal(out)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
				return
			}
			fl.Flush()
			clear(pending)
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			fl.Flush()
		}
	}
}

// patterns turns a filter box value ("car.*, pedal.*" or a bare substring
// like "rpm") into bus glob patterns.
func patterns(filter string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(filter, func(r rune) bool { return r == ',' || r == ' ' }) {
		if !strings.ContainsAny(p, "*?[") {
			p = "*" + p + "*"
		}
		out = append(out, p)
	}
	return out
}

func fmtValue(v float64) string {
	switch {
	case v == math.Trunc(v) && math.Abs(v) < 1e9:
		return fmt.Sprintf("%.0f", v)
	case math.Abs(v) >= 100:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.3f", v)
	}
}

// localOnly rejects requests whose Host isn't a loopback name, so a web page
// using DNS rebinding can't talk to the UI. CrossOriginProtection (applied
// inside) stops other sites from POSTing to it, which matters because the
// API can put arbitrary frames on a bus wired to real hardware.
func localOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if hn, _, err := net.SplitHostPort(host); err == nil {
			host = hn
		}
		switch strings.Trim(host, "[]") {
		case "localhost", "127.0.0.1", "::1":
			h.ServeHTTP(w, r)
		default:
			http.Error(w, "loom only answers on localhost", http.StatusForbidden)
		}
	})
}
