package launcher

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/loom-racing/loom/internal/ipc"
)

// Options for Run.
type Options struct {
	Socket string
	Log    *slog.Logger
	// StartDaemon starts an in-process daemon when none is running. It must
	// return once the daemon is accepting sessions (or failed), plus a stop
	// func. May be nil.
	StartDaemon func(ctx context.Context) (stop func(), err error)
}

// Run runs a game command (Steam's %command%) as a child process and returns
// its exit code. Loom problems never prevent the game from starting: they
// are logged and the game runs without telemetry.
func Run(args []string, o Options) int {
	if len(args) == 0 {
		o.Log.Error("no command given; use: loom run -- %command%")
		return 2
	}
	game := Detect(os.Getenv, args)
	o.Log.Info("launching", "game", game.Name, "cmd", args[0])

	msg := ipc.Message{GameID: game.ID, PID: os.Getpid(), Args: args}
	sess, err := ipc.StartSession(o.Socket, msg)
	if err != nil && o.StartDaemon != nil {
		o.Log.Info("no daemon running, starting an embedded one", "reason", err)
		ctx, cancel := context.WithCancel(context.Background())
		stop, derr := o.StartDaemon(ctx)
		if derr != nil {
			cancel()
			o.Log.Error("embedded daemon failed; running game without loom", "err", derr)
		} else {
			defer func() { stop(); cancel() }()
			sess, err = ipc.StartSession(o.Socket, msg)
		}
	}
	if err != nil {
		o.Log.Error("no game session; running game without loom", "err", err)
	} else {
		defer sess.Close()
	}

	return runChild(args, o.Log)
}

func runChild(args []string, log *slog.Logger) int {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	// Catch signals before starting so none slip through; forward them.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigs)

	if err := cmd.Start(); err != nil {
		log.Error("cannot start game", "err", err)
		return 127
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				cmd.Process.Signal(s)
			case <-done:
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)

	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	default:
		log.Error("waiting for game", "err", err)
		return 1
	}
}
