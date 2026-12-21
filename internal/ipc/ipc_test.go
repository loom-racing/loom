package ipc

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionLifecycle(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "loom.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	if _, err := Listen(sock); err == nil {
		t.Fatal("second Listen succeeded while a daemon is running")
	}

	started := make(chan Message, 1)
	ended := make(chan struct{})
	go Serve(l, func(m Message) (func(), error) {
		if m.GameID == "bad" {
			return nil, errors.New("nope")
		}
		started <- m
		return func() { close(ended) }, nil
	})

	if _, err := StartSession(sock, Message{GameID: "bad"}); err == nil {
		t.Fatal("refused session returned no error")
	}

	s, err := StartSession(sock, Message{GameID: "beamng", PID: 42})
	if err != nil {
		t.Fatal(err)
	}
	if m := <-started; m.GameID != "beamng" || m.PID != 42 {
		t.Fatalf("daemon got %+v", m)
	}
	select {
	case <-ended:
		t.Fatal("session ended early")
	case <-time.After(50 * time.Millisecond):
	}
	s.Close()
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("session did not end after Close")
	}
}
