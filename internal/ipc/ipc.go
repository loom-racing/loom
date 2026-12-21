// Package ipc is the control channel between `loom run` (the Steam wrapper)
// and the loom daemon: newline-delimited JSON over a unix socket.
//
// A game session is a held-open connection: the wrapper sends a "session"
// message when the game starts and keeps the connection until the game
// exits. If the wrapper dies, the closed connection still ends the session.
package ipc

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// SocketPath is $XDG_RUNTIME_DIR/loom.sock (falls back to the temp dir).
func SocketPath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "loom.sock")
}

// Message is sent from the wrapper to the daemon.
type Message struct {
	Type   string   `json:"type"` // "session"
	GameID string   `json:"game_id"`
	PID    int      `json:"pid,omitempty"`
	Args   []string `json:"args,omitempty"`
}

// Reply is the daemon's answer.
type Reply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// Session is the wrapper's side of a running game session.
type Session struct{ conn net.Conn }

// StartSession connects to the daemon and announces a game. Close the
// session when the game exits.
func StartSession(socket string, m Message) (*Session, error) {
	conn, err := net.Dial("unix", socket)
	if err != nil {
		return nil, err
	}
	m.Type = "session"
	if err := json.NewEncoder(conn).Encode(m); err != nil {
		conn.Close()
		return nil, err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("daemon reply: %w", err)
	}
	var r Reply
	if err := json.Unmarshal(line, &r); err != nil {
		conn.Close()
		return nil, err
	}
	if !r.OK {
		conn.Close()
		return nil, fmt.Errorf("daemon refused session: %s", r.Error)
	}
	return &Session{conn: conn}, nil
}

func (s *Session) Close() error { return s.conn.Close() }

// Handler receives sessions on the daemon side. It is called when a session
// starts and must return a func that is called once when it ends.
type Handler func(m Message) (end func(), err error)

// Serve accepts connections on l until it is closed.
func Serve(l net.Listener, h Handler) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		go handle(conn, h)
	}
}

func handle(conn net.Conn, h Handler) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	var m Message
	reply := func(rep Reply) { json.NewEncoder(conn).Encode(rep) }
	if err := json.Unmarshal(line, &m); err != nil {
		reply(Reply{Error: "bad message: " + err.Error()})
		return
	}
	if m.Type != "session" {
		reply(Reply{Error: "unknown message type " + m.Type})
		return
	}
	end, err := h(m)
	if err != nil {
		reply(Reply{Error: err.Error()})
		return
	}
	defer end()
	reply(Reply{OK: true})
	// Block until the wrapper hangs up.
	for {
		if _, err := r.ReadBytes('\n'); err != nil {
			return
		}
	}
}

// Listen creates the daemon socket. If a stale socket file exists (no
// daemon answering), it is removed; if a daemon is answering, it fails.
func Listen(socket string) (net.Listener, error) {
	if c, err := net.Dial("unix", socket); err == nil {
		c.Close()
		return nil, fmt.Errorf("another loom daemon is running (%s)", socket)
	}
	os.Remove(socket)
	l, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	os.Chmod(socket, 0o600)
	return l, nil
}
