//go:build windows

package netutil

import (
	"context"
	"net"
	"syscall"
)

// soExclusiveAddrUse matches Windows SO_EXCLUSIVEADDRUSE (~SO_REUSEADDR = -5).
// Setting this prevents binding 0.0.0.0:<port> when another process already holds 127.0.0.1:<port>.
const soExclusiveAddrUse = ^syscall.SO_REUSEADDR

func exclusiveListenConfig() net.ListenConfig {
	return net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, soExclusiveAddrUse, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
}

func listenExclusiveIPv4Addr(ctx context.Context, addr string) (net.Listener, error) {
	lc := exclusiveListenConfig()
	return lc.Listen(ctx, "tcp4", addr)
}
