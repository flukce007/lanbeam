package tunnel

import (
	"context"
	"testing"
)

func TestParseTunnelURL(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{
			line: "2026-12-23T05:50:00Z INF |  https://solar-tiger-fast-beam.trycloudflare.com  |",
			want: "https://solar-tiger-fast-beam.trycloudflare.com",
		},
		{
			line: "2026-12-23T05:50:00Z INF Requesting new quick Tunnel on trycloudflare.com...",
			want: "",
		},
		{
			line: "http://not-https.trycloudflare.com",
			want: "",
		},
		{
			line: "https://evil.trycloudflare.com.attacker.org",
			want: "",
		},
	}
	for _, tc := range cases {
		if got := ParseTunnelURL(tc.line); got != tc.want {
			t.Errorf("ParseTunnelURL(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestStartFailsCleanlyWhenBinaryMissing(t *testing.T) {
	// Use empty temp dir and empty PATH so cloudflared is guaranteed missing
	t.Setenv("PATH", "")
	mgr := NewManager(t.TempDir())
	st := mgr.Status()
	if st.Installed {
		t.Fatal("expected Installed=false when binary missing")
	}
	if _, err := mgr.Start(context.Background(), 8765); err == nil {
		t.Fatal("expected error when starting with missing cloudflared")
	}
	if mgr.Status().State != StateError {
		t.Fatalf("expected StateError, got %s", mgr.Status().State)
	}
	if mgr.Stop().State != StateStopped {
		t.Fatal("expected StateStopped after Stop()")
	}
}
