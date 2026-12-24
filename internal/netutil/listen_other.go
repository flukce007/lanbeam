//go:build !windows

package netutil

import (
	"context"
	"net"
)

func listenExclusiveIPv4Addr(ctx context.Context, addr string) (net.Listener, error) {
	var lc net.ListenConfig
	return lc.Listen(ctx, "tcp4", addr)
}
