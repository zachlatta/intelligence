//go:build !linux

package gateway

import (
	"syscall"
	"time"
)

// limitUnacked: only Linux has TCP_USER_TIMEOUT. HTTP/2's PING and keepalive still apply.
func limitUnacked(time.Duration) func(network, address string, c syscall.RawConn) error { return nil }
