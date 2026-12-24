package netutil

import (
	"context"
	"fmt"
	"net"
)

// MaxPortFallbackAttempts is how many consecutive ports above the preferred port
// LanBeam will try if the preferred port is already occupied by another process.
const MaxPortFallbackAttempts = 20

// ListenExclusiveIPv4 binds 0.0.0.0:<port> exclusively on IPv4 so Windows never
// silently overlaps with another process listening on 127.0.0.1:<port>.
func ListenExclusiveIPv4(port int) (net.Listener, error) {
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid port %d", port)
	}
	return listenExclusiveIPv4Addr(context.Background(), fmt.Sprintf("0.0.0.0:%d", port))
}

// ListenExclusiveIPv4WithFallback tries preferredPort first, then increments up to
// maxFallback times if another process already holds that port.
func ListenExclusiveIPv4WithFallback(preferredPort int, maxFallback int) (net.Listener, int, error) {
	if preferredPort <= 0 || preferredPort > 65535 {
		preferredPort = 8765
	}
	if maxFallback < 0 {
		maxFallback = 0
	}

	var lastErr error
	for offset := 0; offset <= maxFallback; offset++ {
		p := preferredPort + offset
		if p > 65535 {
			break
		}
		ln, err := ListenExclusiveIPv4(p)
		if err == nil {
			return ln, p, nil
		}
		lastErr = err
	}
	return nil, 0, fmt.Errorf("failed to bind IPv4 port %d..%d: %w", preferredPort, min(preferredPort+maxFallback, 65535), lastErr)
}
