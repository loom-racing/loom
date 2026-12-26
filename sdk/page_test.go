package sdk

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"

	pb "github.com/loom-racing/loom/sdk/pluginpb"
)

// fakeStream plays loom: it accepts every ServePage.
type fakeStream struct {
	grpc.ServerStream
	toHost chan *pb.ServePage
	h      *streamHost
}

func (f *fakeStream) Context() context.Context { return context.Background() }
func (f *fakeStream) Recv() (*pb.HostMessage, error) {
	select {}
}
func (f *fakeStream) Send(m *pb.ModuleMessage) error {
	if p := m.GetServePage(); p != nil {
		f.toHost <- p
		f.h.mu.Lock()
		f.h.pending[p.Request] <- ""
		delete(f.h.pending, p.Request)
		f.h.mu.Unlock()
	}
	return nil
}

func TestServePageStreamsAndCleansUp(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	f := &fakeStream{toHost: make(chan *pb.ServePage, 1)}
	h := newStreamHost("m", true, f)
	f.h = h
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "first")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	if err := h.ServePage(Page{Title: "T", Handler: mux}); err != nil {
		t.Fatal(err)
	}
	p := <-f.toHost
	if fi, err := os.Stat(filepath.Dir(p.Socket)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket directory: %v %v", fi, err)
	}
	if err := h.ServePage(Page{Title: "T", Handler: mux}); err == nil {
		t.Error("second page accepted")
	}

	c := http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return net.Dial("unix", p.Socket)
	}}, Timeout: 5 * time.Second}
	res, err := c.Get("http://x/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	r := bufio.NewReader(res.Body)
	if line, err := r.ReadString('\n'); err != nil || line != "first\n" {
		t.Fatalf("stream: %q %v", line, err)
	}
	h.shutdown() // must end the open stream too
	if _, err := r.ReadString('\n'); err == nil {
		t.Error("stream still open after shutdown")
	}
	if _, err := os.Stat(filepath.Dir(p.Socket)); !os.IsNotExist(err) {
		t.Errorf("socket directory remains: %v", err)
	}
}

func TestServePageOnOldLoom(t *testing.T) {
	h := newStreamHost("m", false, &fakeStream{})
	err := h.ServePage(Page{Title: "T", Handler: http.NotFoundHandler()})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	if err := h.ServePage(Page{Title: "T"}); err == nil || errors.Is(err, ErrUnsupported) {
		t.Fatalf("page without a handler: %v", err)
	}
}
