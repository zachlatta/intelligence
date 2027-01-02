package gateway

import (
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// limitUnacked is a net.Dialer's Control that sets TCP_USER_TIMEOUT to d; zero leaves the
// kernel's default.
func limitUnacked(d time.Duration) func(network, address string, c syscall.RawConn) error {
	if d <= 0 {
		return nil
	}
	return func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
		}); err != nil {
			return err
		}
		return os.NewSyscallError("setsockopt TCP_USER_TIMEOUT", serr)
	}
}
