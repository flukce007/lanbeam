package netutil

import (
	"fmt"
	"net"
	"testing"
)

func TestListenExclusiveIPv4WithFallbackAvoidsLoopbackConflict(t *testing.T) {
	// Simulate another local process (e.g. agy-mcp) holding 127.0.0.1:<port>
	blocker, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to create loopback blocker: %v", err)
	}
	defer blocker.Close()

	blockedPort := blocker.Addr().(*net.TCPAddr).Port

	// Direct exclusive bind on the same port must fail instead of silently overlapping
	if ln, err := ListenExclusiveIPv4(blockedPort); err == nil {
		_ = ln.Close()
		t.Fatalf("expected ListenExclusiveIPv4(%d) to fail when 127.0.0.1:%d is already bound", blockedPort, blockedPort)
	}

	// Fallback bind must automatically move to the next free port
	ln, actualPort, err := ListenExclusiveIPv4WithFallback(blockedPort, MaxPortFallbackAttempts)
	if err != nil {
		t.Fatalf("expected fallback bind to succeed, got error: %v", err)
	}
	defer ln.Close()

	if actualPort == blockedPort {
		t.Fatalf("expected fallback port != %d, got %d", blockedPort, actualPort)
	}

	// Verify we can actually connect to 127.0.0.1:<actualPort> and reach our listener
	done := make(chan error, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			_ = conn.Close()
		}
		done <- acceptErr
	}()

	conn, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", actualPort))
	if err != nil {
		t.Fatalf("failed to dial fallback listener on 127.0.0.1:%d: %v", actualPort, err)
	}
	_ = conn.Close()

	if acceptErr := <-done; acceptErr != nil {
		t.Fatalf("fallback listener did not accept loopback connection: %v", acceptErr)
	}
}
