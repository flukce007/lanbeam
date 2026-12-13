package netutil

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
)

const DiscoveryPort = 47891
const DiscoverMagic = "LANBEAM_DISCOVER_V1"

type IPv4Candidate struct {
	InterfaceName string `json:"interfaceName"`
	IP            string `json:"ip"`
	Score         int    `json:"score"`
}

type OfferPayload struct {
	Type       string `json:"type"`
	Name       string `json:"name"`
	IP         string `json:"ip"`
	Port       int    `json:"port"`
	DestDir    string `json:"destDir"`
	FreeBytes  uint64 `json:"freeBytes"`
	FileSystem string `json:"fileSystem"`
}

func isVirtualOrVPN(name string) bool {
	low := strings.ToLower(name)
	bad := []string{
		"vethernet", "wsl", "hyper-v", "radmin", "openvpn", "wintun",
		"wireguard", "tailscale", "zerotier", "virtualbox", "vmware",
		"bluetooth", "loopback", "teredo", "isatap", "hamachi", "nordlynx",
	}
	for _, b := range bad {
		if strings.Contains(low, b) {
			return true
		}
	}
	return false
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
		if isVirtualOrVPN(iface.Name) {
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
			// Skip Radmin/CGNAT/non-RFC1918 unless nothing else exists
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

func PrimaryLANIPv4() string {
	cands := ListLANIPv4()
	if len(cands) > 0 {
		return cands[0].IP
	}
	return "127.0.0.1"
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
		buf := make([]byte, 1024)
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
