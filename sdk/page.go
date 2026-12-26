package sdk

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	pb "github.com/loom-racing/loom/sdk/pluginpb"
)

// Page is a module's page in loom's UI.
//
// Handler is any http.Handler, usually an http.ServeMux with several routes.
// loom removes the /m/<module name> prefix, so the page itself is "/". Use
// relative links ("static/app.js", "settings"): the browser resolves them
// under the prefix, which is also sent as X-Forwarded-Prefix.
//
// Requests have already passed loom's localhost and cross-origin checks.
type Page struct {
	Title   string // menu entry
	Handler http.Handler
}

// LayoutHeader is the response header UseLayout sets.
const LayoutHeader = "Loom-Layout"

// UseLayout makes loom put this response inside its own page, with the menu
// and styles, so write only the content (no <html> or <body>). Call it
// before writing. Responses without it reach the browser unchanged.
//
// Alpine.js and htmx are loaded, and these style classes are always
// available: page-title, card, card-title, badge, code, kbd, input, btn,
// btn-primary. Bring your own CSS for anything else.
func UseLayout(w http.ResponseWriter) {
	w.Header().Set(LayoutHeader, "page")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

// ErrUnsupported is returned for features the running loom doesn't have.
var ErrUnsupported = errors.New("not supported by this version of loom")

func (p Page) validate() error {
	if p.Title == "" || p.Handler == nil {
		return errors.New("a page needs a title and a handler")
	}
	return nil
}

// pageServer serves a page on a unix socket in a private directory.
type pageServer struct {
	dir    string
	socket string
	srv    *http.Server
}

func newPageServer(h http.Handler) (*pageServer, error) {
	// MkdirTemp creates the directory with mode 0700.
	dir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "loom-page-")
	if err != nil {
		if dir, err = os.MkdirTemp("", "loom-page-"); err != nil {
			return nil, err
		}
	}
	s := &pageServer{
		dir: dir, socket: filepath.Join(dir, "http.sock"),
		srv: &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second},
	}
	ln, err := net.Listen("unix", s.socket)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	go s.srv.Serve(ln)
	return s, nil
}

func (s *pageServer) close() {
	s.srv.Close() // also ends open streams
	os.RemoveAll(s.dir)
}

func (h *streamHost) ServePage(p Page) error {
	if err := p.validate(); err != nil {
		return err
	}
	if !h.pages {
		return fmt.Errorf("page %q: %w", p.Title, ErrUnsupported)
	}
	srv, err := newPageServer(p.Handler)
	if err != nil {
		return err
	}
	h.mu.Lock()
	if h.closed || h.page != nil {
		closed := h.closed
		h.mu.Unlock()
		srv.close()
		if closed {
			return errStopped
		}
		return errors.New("the module already has a page")
	}
	h.page = srv
	h.mu.Unlock()

	err = h.request(func(id uint32) *pb.ModuleMessage {
		return &pb.ModuleMessage{Msg: &pb.ModuleMessage_ServePage{ServePage: &pb.ServePage{
			Request: id, Title: p.Title, Socket: srv.socket,
		}}}
	}, nil)
	if err != nil {
		h.mu.Lock()
		if h.page == srv {
			h.page = nil
		}
		h.mu.Unlock()
		srv.close()
	}
	return err
}
