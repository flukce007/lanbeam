package netutil

import (
	"net"
	"testing"
)

func TestDetectVPNProviderPriority(t *testing.T) {
	cases := []struct {
		name     string
		ip       string
		wantProv string
		wantOK   bool
	}{
		{"easytier", "10.126.126.1", "EasyTier", true},
		{"et_tun0", "10.144.1.2", "EasyTier", true},
		{"Wintun", "10.126.0.5", "EasyTier", true},
		{"wt0", "100.80.1.5", "NetBird", true},
		{"WireGuard Tunnel", "10.8.0.2", "WireGuard", true},
		{"Tailscale", "100.64.1.10", "Tailscale", true},
		{"OpenVPN Wintun", "10.9.0.4", "OpenVPN", true},
		{"Radmin VPN", "26.10.20.30", "Radmin VPN", true},
		{"Wi-Fi", "192.168.1.50", "", false},
		{"Ethernet", "192.168.0.10", "", false},
	}

	for _, tc := range cases {
		prov, score, ok := DetectVPNProvider(tc.name, net.ParseIP(tc.ip))
		if ok != tc.wantOK || prov != tc.wantProv {
			t.Errorf("DetectVPNProvider(%q, %q) = (%q, %d, %v), want (%q, %v)",
				tc.name, tc.ip, prov, score, ok, tc.wantProv, tc.wantOK)
		}
	}

	_, etScore, _ := DetectVPNProvider("easytier", net.ParseIP("10.126.126.1"))
	_, wgScore, _ := DetectVPNProvider("WireGuard", net.ParseIP("10.8.0.2"))
	if etScore <= wgScore {
		t.Errorf("expected EasyTier score (%d) > WireGuard score (%d)", etScore, wgScore)
	}
}

func TestIsMobileCompatibleVPNExcludesPCOnlyVPNs(t *testing.T) {
	if !IsMobileCompatibleVPN("EasyTier") {
		t.Fatal("EasyTier must be mobile-compatible")
	}
	if !IsMobileCompatibleVPN("NetBird") || !IsMobileCompatibleVPN("WireGuard") || !IsMobileCompatibleVPN("Tailscale") {
		t.Fatal("Open-source mesh VPNs must be mobile-compatible")
	}
	if IsMobileCompatibleVPN("Radmin VPN") {
		t.Fatal("Radmin VPN is PC-only and must NOT be marked mobile-compatible")
	}
	if IsMobileCompatibleVPN("Hamachi") || IsMobileCompatibleVPN("") {
		t.Fatal("Hamachi/empty must not be mobile-compatible")
	}
}

func TestIsLocalOrSameLANSubnetLoopbackAndPublic(t *testing.T) {
	if !IsLocalOrSameLANSubnet("127.0.0.1:51234") {
		t.Fatal("expected loopback IPv4 to be local")
	}
	if !IsLocalOrSameLANSubnet("[::1]:51234") {
		t.Fatal("expected loopback IPv6 to be local")
	}
	if IsLocalOrSameLANSubnet("8.8.8.8:443") {
		t.Fatal("public IP must not be treated as local LAN")
	}
	if IsLocalOrSameLANSubnet("invalid-ip") {
		t.Fatal("malformed IP must not be treated as local LAN")
	}
}
