package web

import (
	"context"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/loom-racing/loom/internal/daemon"
	"github.com/loom-racing/loom/sdk"
)

// maxPage limits pages placed inside loom's layout, which are buffered.
const maxPage = 8 << 20

// device is a menu entry for a module's page.
type device struct{ Title, URL, Page string }

func pagePrefix(module string) string { return "/m/" + url.PathEscape(module) }

func (s *Server) devices() []device {
	var out []device
	for _, m := range s.d.Modules() {
		if m.PageTitle != "" {
			out = append(out, device{Title: m.PageTitle, URL: pagePrefix(m.Name) + "/", Page: "module:" + m.Name})
		}
	}
	return out
}

func (s *Server) moduleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/m/{module}/", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("module")
		for _, m := range s.d.Modules() {
			if m.Name == name {
				s.modulePage(w, r, m)
				return
			}
		}
		http.NotFound(w, r)
	})
}

// modulePage forwards a request to the module's own HTTP server.
func (s *Server) modulePage(w http.ResponseWriter, r *http.Request, m daemon.ModuleState) {
	if m.PageSocket == "" {
		s.pageUnavailable(w, m)
		return
	}
	// The request path is /m/<module>/<rest>, with the module escaped any
	// way the browser liked: cut at the third slash.
	parts := strings.SplitN(r.URL.EscapedPath(), "/", 4)
	raw := "/" + parts[3]
	path, err := url.PathUnescape(raw)
	if err != nil {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	prefix := pagePrefix(m.Name)

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", m.PageSocket)
		},
		// The socket changes when the module restarts, so nothing is pooled.
		DisableKeepAlives:  true,
		DisableCompression: true,
	}
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1, // event streams
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL.Scheme, p.Out.URL.Host = "http", "module"
			p.Out.URL.Path, p.Out.URL.RawPath = path, raw
			p.Out.Header.Set("X-Forwarded-Prefix", prefix)
			p.Out.Header.Del("Accept-Encoding") // the layout needs plain HTML
		},
		ModifyResponse: func(res *http.Response) error {
			// A mux redirects to paths it knows, which lack the prefix.
			if l := res.Header.Get("Location"); strings.HasPrefix(l, "/") && !strings.HasPrefix(l, "//") {
				res.Header.Set("Location", prefix+l)
			}
			if res.Header.Get(sdk.LayoutHeader) == "" {
				return nil
			}
			return s.wrapPage(res, m)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // the browser went away
			}
			s.d.Log.Warn("module page", "module", m.Name, "path", r.URL.Path, "err", err)
			s.pageUnavailable(w, m)
		},
	}
	proxy.ServeHTTP(w, r)
}

// wrapPage puts a module's HTML inside loom's layout.
func (s *Server) wrapPage(res *http.Response, m daemon.ModuleState) error {
	body, err := io.ReadAll(io.LimitReader(res.Body, maxPage+1))
	res.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > maxPage {
		return fmt.Errorf("page is larger than %d bytes", maxPage)
	}
	var out strings.Builder
	err = s.pages["module"].ExecuteTemplate(&out, "layout", map[string]any{
		"Page": "module:" + m.Name, "Devices": s.devices(),
		"Content": template.HTML(body), // plugins are trusted, see README
	})
	if err != nil {
		return err
	}
	res.Header.Del(sdk.LayoutHeader)
	res.Header.Del("Content-Length")
	res.ContentLength = -1
	res.Body = io.NopCloser(strings.NewReader(out.String()))
	return nil
}

func (s *Server) pageUnavailable(w http.ResponseWriter, m daemon.ModuleState) {
	data := map[string]any{"Page": "module:" + m.Name, "Title": m.PageTitle, "LastErr": m.LastErr, "Retry": m.Enabled}
	if m.PageTitle == "" {
		data["Title"] = m.Name
	}
	switch {
	case !m.Enabled:
		data["Message"] = "This module is disabled in the config."
	case !m.Running:
		data["Message"] = "This module stopped. loom is restarting it."
	default:
		data["Message"] = "This module hasn't opened a page."
	}
	w.Header().Set("Loom-Page-Unavailable", "1")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	s.render(w, "module", data)
}
