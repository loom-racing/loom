package can

import (
	"errors"
	"sync"
	"time"
)

// Virtual buses live inside the loom process ("virtual:<name>"). Every
// frame written by one connection is delivered to all others as RX and
// echoed back to the writer as TX, like SocketCAN with RECV_OWN_MSGS.

var (
	vmu   sync.Mutex
	vbuss = map[string]*vbus{}
)

type vbus struct {
	mu    sync.Mutex
	conns map[*vconn]struct{}
}

type vconn struct {
	bus    *vbus
	ch     chan Frame
	closed chan struct{}
	once   sync.Once
}

var errClosed = errors.New("virtual CAN connection closed")

func openVirtual(name string) Conn {
	vmu.Lock()
	b, ok := vbuss[name]
	if !ok {
		b = &vbus{conns: map[*vconn]struct{}{}}
		vbuss[name] = b
	}
	vmu.Unlock()

	c := &vconn{bus: b, ch: make(chan Frame, 1024), closed: make(chan struct{})}
	b.mu.Lock()
	b.conns[c] = struct{}{}
	b.mu.Unlock()
	return c
}

func (c *vconn) Read() (Frame, error) {
	select {
	case f := <-c.ch:
		return f, nil
	case <-c.closed:
		return Frame{}, errClosed
	}
}

func (c *vconn) Write(f Frame) error {
	select {
	case <-c.closed:
		return errClosed
	default:
	}
	f.Time = time.Now()
	c.bus.mu.Lock()
	defer c.bus.mu.Unlock()
	for other := range c.bus.conns {
		g := f
		g.Dir = RX
		if other == c {
			g.Dir = TX
		}
		select {
		case other.ch <- g:
		default: // reader too slow: drop, like a full socket buffer
		}
	}
	return nil
}

func (c *vconn) Close() error {
	c.once.Do(func() {
		c.bus.mu.Lock()
		delete(c.bus.conns, c)
		c.bus.mu.Unlock()
		close(c.closed)
	})
	return nil
}
