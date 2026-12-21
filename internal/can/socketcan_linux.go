package can

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Linux can_frame flags (include/uapi/linux/can.h).
const (
	canEFFFlag = 0x80000000
	canRTRFlag = 0x40000000
	canEFFMask = 0x1FFFFFFF
	canSFFMask = 0x000007FF

	frameSize = 16 // sizeof(struct can_frame)
)

// socketConn is a raw CAN_RAW socket integrated with the Go poller, so a
// blocked Read returns as soon as Close is called.
type socketConn struct {
	f *os.File
}

func openSocketCAN(iface string) (Conn, error) {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", iface, err)
	}
	if ifi.Flags&net.FlagUp == 0 {
		return nil, fmt.Errorf("%s is down", iface)
	}
	fd, err := unix.Socket(unix.AF_CAN, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.CAN_RAW)
	if err != nil {
		return nil, fmt.Errorf("socket: %w", err)
	}
	// Receive our own frames back (flagged MSG_CONFIRM) once they actually
	// made it onto the bus, so the workbench shows real TX traffic.
	if err := unix.SetsockoptInt(fd, unix.SOL_CAN_RAW, unix.CAN_RAW_RECV_OWN_MSGS, 1); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("setsockopt: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrCAN{Ifindex: ifi.Index}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("bind %s: %w", iface, err)
	}
	return &socketConn{f: os.NewFile(uintptr(fd), "can:"+iface)}, nil
}

func (c *socketConn) Read() (Frame, error) {
	rc, err := c.f.SyscallConn()
	if err != nil {
		return Frame{}, err
	}
	var (
		buf   [frameSize]byte
		n     int
		flags int
		rerr  error
	)
	err = rc.Read(func(fd uintptr) bool {
		n, _, flags, _, rerr = unix.Recvmsg(int(fd), buf[:], nil, 0)
		return !errors.Is(rerr, unix.EAGAIN)
	})
	if err != nil {
		return Frame{}, err
	}
	if rerr != nil {
		return Frame{}, rerr
	}
	if n < frameSize {
		return Frame{}, fmt.Errorf("short CAN frame (%d bytes)", n)
	}
	f := decodeFrame(buf[:])
	f.Time = time.Now()
	if flags&unix.MSG_CONFIRM != 0 {
		f.Dir = TX
	}
	return f, nil
}

func (c *socketConn) Write(f Frame) error {
	buf := encodeFrame(f)
	_, err := c.f.Write(buf[:])
	return err
}

func (c *socketConn) Close() error { return c.f.Close() }

func encodeFrame(f Frame) [frameSize]byte {
	var buf [frameSize]byte
	id := f.ID
	if f.Extended {
		id = id&canEFFMask | canEFFFlag
	} else {
		id &= canSFFMask
	}
	if f.RTR {
		id |= canRTRFlag
	}
	binary.NativeEndian.PutUint32(buf[0:], id)
	buf[4] = f.Len
	copy(buf[8:], f.Data[:f.Len])
	return buf
}

func decodeFrame(buf []byte) Frame {
	raw := binary.NativeEndian.Uint32(buf[0:])
	f := Frame{Len: min(buf[4], 8), RTR: raw&canRTRFlag != 0}
	if raw&canEFFFlag != 0 {
		f.Extended = true
		f.ID = raw & canEFFMask
	} else {
		f.ID = raw & canSFFMask
	}
	copy(f.Data[:], buf[8:8+f.Len])
	return f
}
