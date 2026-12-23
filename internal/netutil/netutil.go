package netutil

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"time"
)

const DiscoveryPort = 47891
const DiscoverMagic = "LANBEAM_DISCOVER_V1"

type IPv4Candidate struct {
	InterfaceName    string `json:"interfaceName"`
	IP               string `json:"ip"`
	Score            int    `json:"score"`
	Provider         string `json:"provider,omitempty"` // e.g., "EasyTier", "WireGuard", "NetBird", "OpenVPN", "Radmin VPN"
	IsRemoteVPN      bool   `json:"isRemoteVpn,omitempty"`
	MobileCompatible bool   `json:"mobileCompatible,omitempty"`
}

type OfferPayload struct {
	Type           string `json:"type"`
	DeviceID       string `json:"deviceId,omitempty"`
	DeviceType     string `json:"deviceType,omitempty"` // "windows", "android", "mac", "linux"
	Version        string `json:"version,omitempty"`
	Name           string `json:"name"`
	IP             string `json:"ip"`
	Port           int    `json:"port"`
	DestDir        string `json:"destDir"`
	FreeBytes      uint64 `json:"freeBytes"`
	FileSystem     string `json:"fileSystem"`
	RemoteIP       string `json:"remoteIp,omitempty"`
	RemoteProvider string `json:"remoteProvider,omitempty"`
}

type DiscoveredPeer struct {
	DeviceID       string `json:"deviceId"`
	DeviceType     string `json:"deviceType"`
	Version        string `json:"version,omitempty"`
	Name           string `json:"name"`
	IP             string `json:"ip"`
	Port           int    `json:"port"`
	DestDir        string `json:"destDir,omitempty"`
	FreeBytes      uint64 `json:"freeBytes,omitempty"`
	FileSystem     string `json:"fileSystem,omitempty"`
	RemoteIP       string `json:"remoteIp,omitempty"`
	RemoteProvider string `json:"remoteProvider,omitempty"`
	IsNew          bool   `json:"isNew"`
	Transport      string `json:"transport"` // "lan" or "vpn"
	LastSeen       int64  `json:"lastSeen"`
}

func isHypervisorOrVirtualNonVPN(name string) bool {
	low := strings.ToLower(name)
	bad := []string{
		"vethernet", "wsl", "hyper-v", "virtualbox", "vmware",
		"bluetooth", "loopback", "teredo", "isatap", "docker", "npcap",
	}
	for _, b := range bad {
		if strings.Contains(low, b) {
			return true
		}
	}
	return false
}

// DetectVPNProvider identifies known open-source and mesh VPN interfaces by adapter name and/or IPv4 address.
// EasyTier gets highest priority as the primary recommended open-source P2P mesh VPN.
func DetectVPNProvider(ifaceName string, ip net.IP) (provider string, score int, ok bool) {
	low := strings.ToLower(ifaceName)
	v4 := ip.To4()

	// 1. Explicit adapter name matches (EasyTier first!)
	switch {
	case strings.Contains(low, "easytier") || strings.HasPrefix(low, "et_") || strings.HasPrefix(low, "et-"):
		return "EasyTier", 200, true
	case strings.Contains(low, "netbird") || low == "wt0":
		return "NetBird", 180, true
	case strings.Contains(low, "wireguard") || strings.HasPrefix(low, "wg"):
		return "WireGuard", 170, true
	case strings.Contains(low, "tailscale"):
		return "Tailscale", 160, true
	case strings.Contains(low, "zerotier"):
		return "ZeroTier", 150, true
	case strings.Contains(low, "openvpn") || strings.Contains(low, "tap-windows"):
		return "OpenVPN", 130, true
	case strings.Contains(low, "radmin"):
		return "Radmin VPN", 110, true
	case strings.Contains(low, "nordlynx") || strings.Contains(low, "hamachi"):
		return "Mesh VPN", 100, true
	}

	// 2. Wintun / generic TUN adapters (EasyTier on Windows often creates a Wintun adapter like "easytier" or "tun0" with 10.126.x.x / 10.144.x.x)
	if strings.Contains(low, "wintun") || strings.HasPrefix(low, "tun") || strings.Contains(low, "utun") {
		if v4 != nil && v4[0] == 10 && (v4[1] == 126 || v4[1] == 144) {
			return "EasyTier", 195, true
		}
		return "Mesh VPN (TUN)", 140, true
	}

	// 3. CGNAT 100.64.0.0/10 range (Tailscale / NetBird / EasyTier CGNAT) when not an obvious physical Wi-Fi/Ethernet
	if v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		if !strings.Contains(low, "wi-fi") && !strings.Contains(low, "wifi") && !strings.Contains(low, "ethernet") {
			return "Mesh VPN", 145, true
		}
	}

	return "", 0, false
}

func isVirtualOrVPN(name string, ip net.IP) bool {
	if isHypervisorOrVirtualNonVPN(name) {
		return true
	}
	_, _, isVPN := DetectVPNProvider(name, ip)
	return isVPN
}

func ListLANIPv4() []IPv4Candidate {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []IPv4Candidate
	for _, iface := range ifaces {
		if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
			continue
		}
		if isHypervisorOrVirtualNonVPN(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			if isVirtualOrVPN(iface.Name, v4) {
				continue
			}
			score := 10
			if v4[0] == 192 && v4[1] == 168 {
				score = 100
			} else if v4[0] == 10 {
				score = 90
			} else if v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31 {
				score = 80
			}
			low := strings.ToLower(iface.Name)
			if strings.Contains(low, "wi-fi") || strings.Contains(low, "wifi") || strings.Contains(low, "wlan") {
				score += 20
			} else if strings.Contains(low, "ethernet") {
				score += 15
			}
			out = append(out, IPv4Candidate{
				InterfaceName: iface.Name,
				IP:            v4.String(),
				Score:         score,
				IsRemoteVPN:   false,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].IP < out[j].IP
	})
	return out
}

// IsMobileCompatibleVPN returns false for PC-only VPNs like Radmin VPN that have no Android client.
func IsMobileCompatibleVPN(provider string) bool {
	low := strings.ToLower(strings.TrimSpace(provider))
	if low == "" || strings.Contains(low, "radmin") || strings.Contains(low, "hamachi") {
		return false
	}
	return true
}

// ListRemoteVPNIPv4 detects active IPv4 addresses on EasyTier, NetBird, WireGuard, OpenVPN, Tailscale, ZeroTier, Radmin, etc.
func ListRemoteVPNIPv4() []IPv4Candidate {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []IPv4Candidate
	for _, iface := range ifaces {
		if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
			continue
		}
		if isHypervisorOrVirtualNonVPN(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			prov, score, ok := DetectVPNProvider(iface.Name, v4)
			if !ok {
				continue
			}
			out = append(out, IPv4Candidate{
				InterfaceName:    iface.Name,
				IP:               v4.String(),
				Score:            score,
				Provider:         prov,
				IsRemoteVPN:      true,
				MobileCompatible: IsMobileCompatibleVPN(prov),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MobileCompatible != out[j].MobileCompatible {
			return out[i].MobileCompatible
		}
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].IP < out[j].IP
	})
	return out
}

func PrimaryLANIPv4() string {
	cands := ListLANIPv4()
	if len(cands) > 0 {
		return cands[0].IP
	}
	return "127.0.0.1"
}

// PrimaryRemoteVPN returns the best active mobile-compatible remote VPN (e.g. EasyTier, NetBird, WireGuard, Tailscale).
// PC-only VPNs such as Radmin VPN are intentionally excluded so Android pairing links never point to unreachable IPs.
func PrimaryRemoteVPN() (IPv4Candidate, bool) {
	for _, c := range ListRemoteVPNIPv4() {
		if c.MobileCompatible {
			return c, true
		}
	}
	return IPv4Candidate{}, false
}

// IsLocalOrSameLANSubnet returns true if remoteIP is loopback or falls inside any active non-VPN LAN subnet of this machine.
// Requests from EasyTier / VPN / WAN subnets return false so the server enforces Remote Token authentication.
func IsLocalOrSameLANSubnet(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, iface := range ifaces {
		if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
			continue
		}
		if isHypervisorOrVirtualNonVPN(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			localV4 := ipNet.IP.To4()
			if localV4 == nil || isVirtualOrVPN(iface.Name, localV4) {
				continue
			}
			if ipNet.Contains(v4) {
				return true
			}
		}
	}
	return false
}

// StartUDPDiscovery listens on IPv4 UDP port 47891 and responds to LANBEAM_DISCOVER_V1 probes.
func StartUDPDiscovery(ctx context.Context, buildOffer func() OfferPayload) error {
	addr := &net.UDPAddr{IP: net.IPv4zero, Port: DiscoveryPort}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return fmt.Errorf("listen udp4 :%d: %w", DiscoveryPort, err)
	}
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, remote, err := conn.ReadFromUDP(buf)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				continue
			}
			msg := strings.TrimSpace(string(buf[:n]))
			if !strings.HasPrefix(msg, DiscoverMagic) {
				continue
			}
			offer := buildOffer()
			// Ignore probes sent by our own deviceId to avoid self-echo
			if offer.DeviceID != "" && strings.Contains(msg, offer.DeviceID) {
				continue
			}
			offer.Type = "LANBEAM_OFFER_V1"
			payload, err := json.Marshal(offer)
			if err != nil {
				continue
			}
			if _, err := conn.WriteToUDP(payload, remote); err != nil {
				log.Printf("[discovery] reply to %s failed: %v", remote, err)
			}
		}
	}()
	return nil
}

func lanBroadcastTargets() []net.IP {
	seen := map[string]struct{}{}
	var out []net.IP
	add := func(ip net.IP) {
		v4 := ip.To4()
		if v4 == nil {
			return
		}
		s := v4.String()
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, v4)
		}
	}
	add(net.IPv4bcast)
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
			continue
		}
		if isHypervisorOrVirtualNonVPN(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			if len(ipNet.Mask) == 4 {
				bcast := make(net.IP, 4)
				for i := 0; i < 4; i++ {
					bcast[i] = v4[i] | ^ipNet.Mask[i]
				}
				add(bcast)
			}
		}
	}
	return out
}

// DiscoverPeers broadcasts LANBEAM_DISCOVER_V1 over IPv4 UDP and collects all responding LanBeam devices (PCs & Androids).
func DiscoverPeers(ctx context.Context, selfDeviceID string, extraUnicastIPs []string, timeout time.Duration) []DiscoveredPeer {
	if timeout <= 0 {
		timeout = 1400 * time.Millisecond
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil
	}
	defer conn.Close()

	probe := DiscoverMagic
	if selfDeviceID != "" {
		probe = DiscoverMagic + " " + selfDeviceID
	}
	probeBytes := []byte(probe)

	targets := lanBroadcastTargets()
	for _, extra := range extraUnicastIPs {
		if ip := net.ParseIP(strings.TrimSpace(extra)); ip != nil && ip.To4() != nil {
			targets = append(targets, ip.To4())
		}
	}

	// Send two probe waves (0ms and +250ms) for reliability on Wi-Fi
	sendWave := func() {
		for _, t := range targets {
			_, _ = conn.WriteToUDP(probeBytes, &net.UDPAddr{IP: t, Port: DiscoveryPort})
		}
	}
	sendWave()
	go func() {
		select {
		case <-time.After(250 * time.Millisecond):
			sendWave()
		case <-ctx.Done():
		}
	}()

	selfIPs := map[string]struct{}{}
	for _, c := range ListLANIPv4() {
		selfIPs[c.IP] = struct{}{}
	}
	for _, c := range ListRemoteVPNIPv4() {
		selfIPs[c.IP] = struct{}{}
	}

	deadline := time.Now().Add(timeout)
	_ = conn.SetReadDeadline(deadline)

	found := map[string]DiscoveredPeer{}
	buf := make([]byte, 4096)
	for {
		if ctx.Err() != nil {
			break
		}
		n, remote, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		var offer OfferPayload
		if err := json.Unmarshal(buf[:n], &offer); err != nil {
			continue
		}
		if offer.Type != "LANBEAM_OFFER_V1" {
			continue
		}
		if selfDeviceID != "" && offer.DeviceID == selfDeviceID {
			continue
		}
		ip := strings.TrimSpace(offer.IP)
		if ip == "" && remote != nil {
			ip = remote.IP.String()
		}
		if ip == "" {
			continue
		}
		if offer.DeviceID == "" {
			if _, isSelf := selfIPs[ip]; isSelf {
				continue
			}
		}
		devID := offer.DeviceID
		if devID == "" {
			devID = fmt.Sprintf("legacy-%s-%d", ip, offer.Port)
		}
		devType := offer.DeviceType
		if devType == "" {
			devType = "windows"
		}
		transport := "lan"
		if remote != nil && !IsLocalOrSameLANSubnet(remote.IP.String()) {
			transport = "vpn"
		}
		found[devID] = DiscoveredPeer{
			DeviceID:       devID,
			DeviceType:     devType,
			Version:        offer.Version,
			Name:           offer.Name,
			IP:             ip,
			Port:           offer.Port,
			DestDir:        offer.DestDir,
			FreeBytes:      offer.FreeBytes,
			FileSystem:     offer.FileSystem,
			RemoteIP:       offer.RemoteIP,
			RemoteProvider: offer.RemoteProvider,
			Transport:      transport,
			LastSeen:       time.Now().UnixMilli(),
		}
	}

	out := make([]DiscoveredPeer, 0, len(found))
	for _, p := range found {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return out[i].IP < out[j].IP
	})
	return out
}
