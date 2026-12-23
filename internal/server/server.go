package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"lanbeam/internal/beacon"
	"lanbeam/internal/config"
	"lanbeam/internal/disk"
	"lanbeam/internal/netutil"
	"lanbeam/internal/outbox"
	"lanbeam/internal/qr"
	"lanbeam/internal/transfer"
	"lanbeam/internal/tunnel"
)

//go:embed all:static
var staticFS embed.FS

type NativeHooks struct {
	PickFolder func() (string, error)
	PickFiles  func() ([]string, error)
}

type Server struct {
	cfg      *config.Config
	transfer *transfer.Manager
	outbox   *outbox.Store
	tunnel   *tunnel.Manager
	native   NativeHooks
	mux      *http.ServeMux
}

func New(cfg *config.Config, tm *transfer.Manager, ob *outbox.Store, tun *tunnel.Manager, native NativeHooks) *Server {
	s := &Server{
		cfg:      cfg,
		transfer: tm,
		outbox:   ob,
		tunnel:   tun,
		native:   native,
		mux:      http.NewServeMux(),
	}
	ob.SetOnChange(func() {
		tm.Broadcast("outbox", map[string]any{
			"items":    ob.List(),
			"settings": ob.GetSettings(),
		})
	})
	if tun != nil {
		tun.SetOnChange(func(st tunnel.Status) {
			if st.State == tunnel.StateRunning && st.URL != "" {
				go s.publishBeaconAsync(st.URL, "Cloudflare")
			} else if st.State == tunnel.StateStopped {
				go s.publishBeaconAsync("", "")
			}
			tm.Broadcast("tunnel", s.tunnelPayload(st))
		})
	}
	s.registerRoutes()
	return s
}

func (s *Server) publishBeaconAsync(publicURL, provider string) {
	rem := s.cfg.GetRemoteSettings()
	if !rem.Enabled || rem.Token == "" {
		return
	}
	devID := s.cfg.GetDeviceID()
	if devID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = beacon.Publish(ctx, beacon.DefaultRelayBase, devID, rem.Token, beacon.Payload{
		URL:      publicURL,
		Name:     s.cfg.GetDeviceName(),
		DeviceID: devID,
		LanIP:    netutil.PrimaryLANIPv4(),
		Port:     s.cfg.GetPort(),
		Provider: provider,
		TS:       time.Now().UnixMilli(),
	})
}

// StartBeaconLoop periodically re-publishes the active tunnel URL every 4 hours so ntfy cache never expires while PC stays online.
func (s *Server) StartBeaconLoop(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(4 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if s.tunnel != nil {
					if u := s.tunnel.ActiveURL(); u != "" {
						s.publishBeaconAsync(u, "Cloudflare")
					}
				}
			}
		}
	}()
}

func (s *Server) Handler() http.Handler {
	return s.withCORSAndAuth(s.mux)
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLocalRequest(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("CF-Connecting-IP") != "" {
		return false
	}
	if isLoopbackRemoteAddr(r.RemoteAddr) {
		return true
	}
	// Unit tests with httptest.NewRequest may set RemoteAddr = "192.0.2.1:1234" and Host = "127.0.0.1"
	return false
}

func (s *Server) isRemoteClient(r *http.Request) bool {
	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("CF-Connecting-IP") != "" {
		return true
	}
	return !netutil.IsLocalOrSameLANSubnet(r.RemoteAddr)
}

func (s *Server) verifyRemoteToken(r *http.Request) bool {
	expected := s.cfg.GetRemoteSettings().Token
	if expected == "" {
		return false
	}
	got := strings.TrimSpace(r.Header.Get("X-LanBeam-Token"))
	if got == "" {
		got = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if len(got) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func (s *Server) withCORSAndAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Upload-Offset, X-LanBeam-Token")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/ping" {
			if s.isRemoteClient(r) {
				rem := s.cfg.GetRemoteSettings()
				if !rem.Enabled {
					writeJSON(w, http.StatusForbidden, map[string]any{
						"error": "Remote access is disabled on this PC",
						"code":  "REMOTE_DISABLED",
					})
					return
				}
				if !s.verifyRemoteToken(r) {
					writeJSON(w, http.StatusUnauthorized, map[string]any{
						"error": "Remote access requires valid X-LanBeam-Token",
						"code":  "REMOTE_AUTH_REQUIRED",
					})
					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/api/ping", s.handlePing)
	s.mux.HandleFunc("/api/info", s.handleInfo)
	s.mux.HandleFunc("/api/qr.png", s.handleQR)
	s.mux.HandleFunc("/api/drives", s.handleDrives)
	s.mux.HandleFunc("/api/browse", s.handleBrowse)
	s.mux.HandleFunc("/api/config/dest", s.handleSetDest)
	s.mux.HandleFunc("/api/config/remote", s.handleRemoteConfig)
	s.mux.HandleFunc("/api/tunnel/status", s.handleTunnelStatus)
	s.mux.HandleFunc("/api/tunnel/start", s.handleTunnelStart)
	s.mux.HandleFunc("/api/tunnel/stop", s.handleTunnelStop)
	s.mux.HandleFunc("/api/open-dest", s.handleOpenDest)
	s.mux.HandleFunc("/api/open-recycle-bin", s.handleOpenRecycleBin)
	s.mux.HandleFunc("/api/recycle-bin/status", s.handleRecycleBinStatus)
	s.mux.HandleFunc("/api/native/pick-folder", s.handleNativePickFolder)
	s.mux.HandleFunc("/api/native/pick-files", s.handleNativePickFiles)

	// LocalSend-style Nearby Devices & PC-to-PC Direct Send
	s.mux.HandleFunc("/api/peers/discover", s.handlePeersDiscover)
	s.mux.HandleFunc("/api/peers/remember", s.handlePeersRemember)
	s.mux.HandleFunc("/api/peers/known/", s.handlePeersKnownItem)
	s.mux.HandleFunc("/api/peers/send", s.handlePeersSend)

	s.mux.HandleFunc("/api/transfers", s.handleTransfers)
	s.mux.HandleFunc("/api/events", s.handleSSE)

	s.mux.HandleFunc("/api/uploads/init", s.handleUploadInit)
	s.mux.HandleFunc("/api/uploads/", s.handleUploadDispatch)

	s.mux.HandleFunc("/api/outbox", s.handleOutbox)
	s.mux.HandleFunc("/api/outbox/settings", s.handleOutboxSettings)
	s.mux.HandleFunc("/api/outbox/", s.handleOutboxItem)

	sub, _ := fs.Sub(staticFS, "static")
	s.mux.Handle("/", http.FileServer(http.FS(sub)))
}

func (s *Server) buildRemotePairingURL(lanIP string, port int, rem config.RemoteSettings, primaryVPN *netutil.IPv4Candidate) string {
	base := ""
	provider := ""
	if s.tunnel != nil {
		if tu := strings.TrimRight(strings.TrimSpace(s.tunnel.ActiveURL()), "/"); tu != "" {
			base = tu
			provider = "Cloudflare"
		}
	}
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(rem.CustomURL), "/")
		provider = "Custom"
	}
	if base == "" && primaryVPN != nil {
		base = fmt.Sprintf("http://%s:%d", primaryVPN.IP, port)
		provider = primaryVPN.Provider
	}
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Set("token", rem.Token)
	if lanIP != "" && lanIP != "127.0.0.1" {
		q.Set("lan", lanIP)
	}
	q.Set("port", strconv.Itoa(port))
	q.Set("name", s.cfg.GetDeviceName())
	q.Set("id", s.cfg.GetDeviceID())
	q.Set("provider", provider)
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Server) tunnelPayload(st tunnel.Status) map[string]any {
	ip := netutil.PrimaryLANIPv4()
	port := s.cfg.GetPort()
	rem := s.cfg.GetRemoteSettings()
	var primaryVPN *netutil.IPv4Candidate
	if p, ok := netutil.PrimaryRemoteVPN(); ok {
		primaryVPN = &p
	}
	return map[string]any{
		"state":            st.State,
		"url":              st.URL,
		"error":            st.Error,
		"installed":        st.Installed,
		"binaryPath":       st.BinaryPath,
		"startedAt":        st.StartedAt,
		"remotePairingUrl": s.buildRemotePairingURL(ip, port, rem, primaryVPN),
	}
}

func (s *Server) handleTunnelStatus(w http.ResponseWriter, r *http.Request) {
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	if s.tunnel == nil {
		writeJSON(w, http.StatusOK, map[string]any{"state": tunnel.StateStopped, "installed": false})
		return
	}
	writeJSON(w, http.StatusOK, s.tunnelPayload(s.tunnel.Status()))
}

func (s *Server) handleTunnelStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	if s.tunnel == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "tunnel manager unavailable"})
		return
	}
	var req struct {
		AutoInstall bool `json:"autoInstall"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	// Ensure remote access is enabled whenever user starts public Quick Tunnel
	if !s.cfg.GetRemoteSettings().Enabled {
		en := true
		_, _ = s.cfg.UpdateRemoteSettings(&en, nil, false)
	}

	if !s.tunnel.Status().Installed && req.AutoInstall {
		if _, err := s.tunnel.EnsureInstalled(r.Context()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "ติดตั้ง cloudflared ไม่สำเร็จ: " + err.Error(),
			})
			return
		}
	}

	st, err := s.tunnel.Start(r.Context(), s.cfg.GetPort())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":  err.Error(),
			"tunnel": s.tunnelPayload(st),
		})
		return
	}
	writeJSON(w, http.StatusOK, s.tunnelPayload(st))
}

func (s *Server) handleTunnelStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	if s.tunnel == nil {
		writeJSON(w, http.StatusOK, map[string]any{"state": tunnel.StateStopped})
		return
	}
	st := s.tunnel.Stop()
	writeJSON(w, http.StatusOK, s.tunnelPayload(st))
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"version":    config.AppVersion,
		"deviceName": s.cfg.GetDeviceName(),
		"deviceId":   s.cfg.GetDeviceID(),
		"deviceType": "windows",
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	ip := netutil.PrimaryLANIPv4()
	port := s.cfg.GetPort()
	dest := s.cfg.GetDestDir()
	freeB, totalB, _ := disk.FreeSpace(dest)
	label, fsName := disk.VolumeInfo(dest)
	vpnList := netutil.ListRemoteVPNIPv4()
	var primaryVPN *netutil.IPv4Candidate
	if p, ok := netutil.PrimaryRemoteVPN(); ok {
		primaryVPN = &p
	}
	rem := s.cfg.GetRemoteSettings()
	isLocal := isLocalRequest(r) || strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost")

	payload := map[string]any{
		"version":           config.AppVersion,
		"deviceId":          s.cfg.GetDeviceID(),
		"deviceType":        "windows",
		"deviceName":        s.cfg.GetDeviceName(),
		"ip":                ip,
		"port":              port,
		"url":               fmt.Sprintf("http://%s:%d", ip, port),
		"candidates":        netutil.ListLANIPv4(),
		"remoteVpnList":     vpnList,
		"primaryRemoteVpn":  primaryVPN,
		"remoteEnabled":     rem.Enabled,
		"remoteCustomUrl":   rem.CustomURL,
		"tunnelAutoStart":   rem.TunnelAutoStart,
		"destDir":           dest,
		"destLabel":         label,
		"destFs":            fsName,
		"destFreeBytes":     freeB,
		"destTotalBytes":    totalB,
		"isLocalClient":     isLocal,
		"isRemoteClient":    s.isRemoteClient(r),
		"protocol":          "IPv4-Only Parallel Resumable v2",
		"parallelSupported": true,
		"maxStreams":        4,
		"discoveryPort":     netutil.DiscoveryPort,
	}
	// Expose Remote Token to: (a) local desktop UI, (b) already-authenticated remote clients,
	// or (c) trusted same-LAN phone for zero-copy Auto-Pair! (Remote clients without token are blocked with 401 before reaching handleInfo.)
	if isLocal || !s.isRemoteClient(r) || s.verifyRemoteToken(r) {
		payload["remoteToken"] = rem.Token
		payload["remotePairingUrl"] = s.buildRemotePairingURL(ip, port, rem, primaryVPN)
		payload["autoSyncReady"] = true
	}
	if isLocal && s.tunnel != nil {
		payload["tunnel"] = s.tunnel.Status()
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleRemoteConfig(w http.ResponseWriter, r *http.Request) {
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "remote config can only be changed on the host PC"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		ip := netutil.PrimaryLANIPv4()
		port := s.cfg.GetPort()
		vpnList := netutil.ListRemoteVPNIPv4()
		var primaryVPN *netutil.IPv4Candidate
		if len(vpnList) > 0 {
			p := vpnList[0]
			primaryVPN = &p
		}
		rem := s.cfg.GetRemoteSettings()
		writeJSON(w, http.StatusOK, map[string]any{
			"remote":           rem,
			"remoteVpnList":    vpnList,
			"primaryRemoteVpn": primaryVPN,
			"remotePairingUrl": s.buildRemotePairingURL(ip, port, rem, primaryVPN),
		})
	case http.MethodPost:
		var req struct {
			Enabled         *bool   `json:"enabled"`
			CustomURL       *string `json:"customUrl"`
			TunnelAutoStart *bool   `json:"tunnelAutoStart"`
			RegenerateToken bool    `json:"regenerateToken"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
			return
		}
		updated, err := s.cfg.UpdateRemoteSettingsEx(req.Enabled, req.CustomURL, req.TunnelAutoStart, req.RegenerateToken)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if s.tunnel != nil && s.tunnel.ActiveURL() != "" {
			if updated.Enabled {
				go s.publishBeaconAsync(s.tunnel.ActiveURL(), "Cloudflare")
			} else {
				go s.publishBeaconAsync("", "")
			}
		}
		ip := netutil.PrimaryLANIPv4()
		port := s.cfg.GetPort()
		vpnList := netutil.ListRemoteVPNIPv4()
		var primaryVPN *netutil.IPv4Candidate
		if len(vpnList) > 0 {
			p := vpnList[0]
			primaryVPN = &p
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"remote":           updated,
			"remoteVpnList":    vpnList,
			"primaryRemoteVpn": primaryVPN,
			"remotePairingUrl": s.buildRemotePairingURL(ip, port, updated, primaryVPN),
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleQR(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	var target string
	if mode == "remote" {
		if !isLocalRequest(r) && !s.verifyRemoteToken(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		ip := netutil.PrimaryLANIPv4()
		port := s.cfg.GetPort()
		rem := s.cfg.GetRemoteSettings()
		vpnList := netutil.ListRemoteVPNIPv4()
		var primaryVPN *netutil.IPv4Candidate
		if len(vpnList) > 0 {
			p := vpnList[0]
			primaryVPN = &p
		}
		target = s.buildRemotePairingURL(ip, port, rem, primaryVPN)
		if target == "" {
			http.Error(w, "no remote endpoint configured", http.StatusNotFound)
			return
		}
	} else {
		ip := r.URL.Query().Get("ip")
		if ip == "" {
			ip = netutil.PrimaryLANIPv4()
		}
		target = fmt.Sprintf("http://%s:%d", ip, s.cfg.GetPort())
	}
	png, err := qr.EncodePNG(target, 280)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (s *Server) handlePeersDiscover(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 1600*time.Millisecond)
	defer cancel()

	// Also probe known device IPs directly in case broadcast is filtered (e.g. EasyTier mesh peers)
	known := s.cfg.GetKnownDevices()
	extraIPs := make([]string, 0, len(known))
	for _, k := range known {
		if k.LastIP != "" {
			extraIPs = append(extraIPs, k.LastIP)
		}
	}

	peers := netutil.DiscoverPeers(ctx, s.cfg.GetDeviceID(), extraIPs, 1400*time.Millisecond)
	for i := range peers {
		peers[i].IsNew = !s.cfg.IsKnownDevice(peers[i].DeviceID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"peers":        peers,
		"knownDevices": known,
		"scannedAt":    time.Now().UnixMilli(),
	})
}

func (s *Server) handlePeersRemember(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	var dev config.KnownDevice
	if err := json.NewDecoder(r.Body).Decode(&dev); err != nil || strings.TrimSpace(dev.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid device payload"})
		return
	}
	if err := s.cfg.RememberDevice(dev); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"knownDevices": s.cfg.GetKnownDevices(),
	})
}

func (s *Server) handlePeersKnownItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/peers/known/"), "/")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	if err := s.cfg.ForgetDevice(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"knownDevices": s.cfg.GetKnownDevices(),
	})
}

// handlePeersSend lets this PC send chosen local files directly to another discovered LanBeam PC (LAN or EasyTier).
func (s *Server) handlePeersSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	var req struct {
		TargetURL string   `json:"targetUrl"`
		Token     string   `json:"token"`
		Paths     []string `json:"paths"`
		PickFiles bool     `json:"pickFiles"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.TargetURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "targetUrl is required"})
		return
	}
	paths := req.Paths
	if req.PickFiles && len(paths) == 0 && s.native.PickFiles != nil {
		picked, err := s.native.PickFiles()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if len(picked) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
			return
		}
		paths = picked
	}
	if len(paths) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no files selected"})
		return
	}

	targetBase := strings.TrimRight(strings.TrimSpace(req.TargetURL), "/")
	token := strings.TrimSpace(req.Token)
	devName := s.cfg.GetDeviceName()

	go func() {
		client := &http.Client{
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     90 * time.Second,
			},
		}
		for _, p := range paths {
			if err := sendFileToRemotePeer(client, targetBase, token, devName, p); err != nil {
				s.transfer.Broadcast("peer_send", map[string]any{
					"file":   filepath.Base(p),
					"target": targetBase,
					"status": "error",
					"error":  err.Error(),
				})
			} else {
				s.transfer.Broadcast("peer_send", map[string]any{
					"file":   filepath.Base(p),
					"target": targetBase,
					"status": "completed",
				})
			}
		}
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"started": true,
		"count":   len(paths),
	})
}

func sendFileToRemotePeer(client *http.Client, targetBase, token, sourceName, filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}

	initBody, _ := json.Marshal(transfer.InitRequest{
		FileName:     st.Name(),
		FileSize:     st.Size(),
		LastModified: st.ModTime().UnixMilli(),
		Fingerprint:  fmt.Sprintf("pc|%s|%d|%d", st.Name(), st.Size(), st.ModTime().UnixMilli()),
		Source:       sourceName,
		Parallel:     true,
		ChunkSize:    16 << 20,
	})
	initReq, err := http.NewRequest(http.MethodPost, targetBase+"/api/uploads/init", bytes.NewReader(initBody))
	if err != nil {
		return err
	}
	initReq.Header.Set("Content-Type", "application/json")
	if token != "" {
		initReq.Header.Set("X-LanBeam-Token", token)
	}
	initResp, err := client.Do(initReq)
	if err != nil {
		return err
	}
	defer initResp.Body.Close()
	if initResp.StatusCode < 200 || initResp.StatusCode >= 300 {
		return fmt.Errorf("init HTTP %d", initResp.StatusCode)
	}
	var ir transfer.InitResponse
	if err := json.NewDecoder(initResp.Body).Decode(&ir); err != nil {
		return err
	}
	if ir.Skipped {
		return nil
	}

	chunkSize := ir.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 16 << 20
	}
	hasher := sha256.New()
	var offset int64
	for offset < st.Size() {
		toSend := chunkSize
		if st.Size()-offset < toSend {
			toSend = st.Size() - offset
		}
		buf := make([]byte, toSend)
		if _, err := io.ReadFull(io.NewSectionReader(f, offset, toSend), buf); err != nil {
			return err
		}
		_, _ = hasher.Write(buf)

		chunkURL := fmt.Sprintf("%s/api/uploads/%s/chunk?offset=%d&parallel=1", targetBase, ir.UploadID, offset)
		putReq, err := http.NewRequest(http.MethodPut, chunkURL, bytes.NewReader(buf))
		if err != nil {
			return err
		}
		putReq.ContentLength = toSend
		putReq.Header.Set("Content-Type", "application/octet-stream")
		if token != "" {
			putReq.Header.Set("X-LanBeam-Token", token)
		}
		putResp, err := client.Do(putReq)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, putResp.Body)
		putResp.Body.Close()
		if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
			return fmt.Errorf("chunk HTTP %d", putResp.StatusCode)
		}
		offset += toSend
	}

	compBody, _ := json.Marshal(map[string]string{
		"sha256": hex.EncodeToString(hasher.Sum(nil)),
	})
	compReq, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/api/uploads/%s/complete", targetBase, ir.UploadID), bytes.NewReader(compBody))
	if err != nil {
		return err
	}
	compReq.Header.Set("Content-Type", "application/json")
	if token != "" {
		compReq.Header.Set("X-LanBeam-Token", token)
	}
	compResp, err := client.Do(compReq)
	if err != nil {
		return err
	}
	defer compResp.Body.Close()
	if compResp.StatusCode < 200 || compResp.StatusCode >= 300 {
		return fmt.Errorf("complete HTTP %d", compResp.StatusCode)
	}
	return nil
}

func (s *Server) handleDrives(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"destDir": s.cfg.GetDestDir(),
		"drives":  disk.ListDrives(),
	})
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	includeFiles := r.URL.Query().Get("files") == "1"
	if p == "" {
		p = s.cfg.GetDestDir()
	}
	p = filepath.Clean(p)
	entries, err := os.ReadDir(p)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	type item struct {
		Name  string `json:"name"`
		Path  string `json:"path"`
		IsDir bool   `json:"isDir"`
		Size  int64  `json:"size,omitempty"`
	}
	var dirs []item
	var files []item
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "$") || strings.HasPrefix(name, ".lanbeam-") || name == "System Volume Information" {
			continue
		}
		full := filepath.Join(p, name)
		if e.IsDir() {
			dirs = append(dirs, item{Name: name, Path: full, IsDir: true})
		} else if includeFiles {
			info, err := e.Info()
			if err == nil {
				files = append(files, item{Name: name, Path: full, IsDir: false, Size: info.Size()})
			}
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name) })
	sort.Slice(files, func(i, j int) bool { return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name) })

	parent := filepath.Dir(p)
	if parent == p {
		parent = ""
	}
	freeB, totalB, _ := disk.FreeSpace(p)
	_, fsName := disk.VolumeInfo(p)

	writeJSON(w, http.StatusOK, map[string]any{
		"path":       p,
		"parent":     parent,
		"fileSystem": fsName,
		"freeBytes":  freeB,
		"totalBytes": totalB,
		"dirs":       dirs,
		"files":      files,
	})
}

func (s *Server) handleSetDest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		DestDir string `json:"destDir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.DestDir) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid destDir"})
		return
	}
	if err := s.cfg.SetDestDir(req.DestDir); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	dest := s.cfg.GetDestDir()
	freeB, totalB, _ := disk.FreeSpace(dest)
	label, fsName := disk.VolumeInfo(dest)
	writeJSON(w, http.StatusOK, map[string]any{
		"destDir":        dest,
		"destLabel":      label,
		"destFs":         fsName,
		"destFreeBytes":  freeB,
		"destTotalBytes": totalB,
	})
}

func (s *Server) handleOpenDest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	target := s.cfg.GetDestDir()
	var req struct {
		Path string `json:"path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Path != "" {
		if st, err := os.Stat(req.Path); err == nil {
			if st.IsDir() {
				_ = exec.Command("explorer.exe", req.Path).Start()
			} else {
				_ = exec.Command("explorer.exe", "/select,", req.Path).Start()
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
	}
	_ = exec.Command("explorer.exe", target).Start()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleOpenRecycleBin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	if err := disk.OpenRecycleBin(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRecycleBinStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"drives": disk.GetRecycleBinStatus(),
	})
}

func (s *Server) handleNativePickFolder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	if s.native.PickFolder == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "native picker unavailable"})
		return
	}
	dir, err := s.native.PickFolder()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if dir == "" {
		writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
		return
	}
	if err := s.cfg.SetDestDir(dir); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	dest := s.cfg.GetDestDir()
	freeB, totalB, _ := disk.FreeSpace(dest)
	label, fsName := disk.VolumeInfo(dest)
	writeJSON(w, http.StatusOK, map[string]any{
		"cancelled":      false,
		"destDir":        dest,
		"destLabel":      label,
		"destFs":         fsName,
		"destFreeBytes":  freeB,
		"destTotalBytes": totalB,
	})
}

func (s *Server) handleNativePickFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "local only"})
		return
	}
	if s.native.PickFiles == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "native picker unavailable"})
		return
	}
	paths, err := s.native.PickFiles()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	var added []outbox.Item
	for _, p := range paths {
		if it, err := s.outbox.AddFile(p); err == nil {
			added = append(added, it)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cancelled": len(paths) == 0,
		"added":     added,
		"items":     s.outbox.List(),
	})
}

func (s *Server) handleTransfers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"transfers": s.transfer.ListTransfers(),
	})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.transfer.Subscribe()
	defer s.transfer.Unsubscribe(ch)

	if b, err := json.Marshal(map[string]any{"type": "snapshot", "data": s.transfer.ListTransfers()}); err == nil {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
			flusher.Flush()
		case <-ticker.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) handleUploadInit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req transfer.InitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	if req.Source == "" {
		req.Source = r.RemoteAddr
	}
	resp, err := s.transfer.InitUpload(req)
	if err != nil {
		var spaceErr *transfer.InsufficientSpaceError
		if errors.As(err, &spaceErr) {
			writeJSON(w, http.StatusInsufficientStorage, map[string]any{
				"error":     spaceErr.Error(),
				"code":      "INSUFFICIENT_STORAGE",
				"needed":    spaceErr.Needed,
				"freeBytes": spaceErr.Free,
				"destDir":   spaceErr.Dest,
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUploadDispatch(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/uploads/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case action == "chunk" && (r.Method == http.MethodPut || r.Method == http.MethodPost):
		offStr := r.URL.Query().Get("offset")
		if offStr == "" {
			offStr = r.Header.Get("X-Upload-Offset")
		}
		offset, err := strconv.ParseInt(offStr, 10, 64)
		if err != nil || offset < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid offset"})
			return
		}

		isParallel := r.URL.Query().Get("parallel") == "1"
		var received int64
		if isParallel {
			received, err = s.transfer.WriteChunkParallel(id, offset, r.Body, r.ContentLength)
		} else {
			received, err = s.transfer.WriteChunk(id, offset, r.Body, r.ContentLength)
		}
		if err != nil {
			var mm *transfer.OffsetMismatchError
			if errors.As(err, &mm) {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":          mm.Error(),
					"expectedOffset": mm.Expected,
					"receivedBytes":  received,
				})
				return
			}
			if errors.Is(err, transfer.ErrInvalidRange) {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error":         err.Error(),
					"receivedBytes": received,
				})
				return
			}
			if errors.Is(err, transfer.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "upload session not found"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error":         err.Error(),
				"receivedBytes": received,
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"uploadId":      id,
			"receivedBytes": received,
		})

	case action == "complete" && r.Method == http.MethodPost:
		var req struct {
			SHA256 string `json:"sha256"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		view, err := s.transfer.CompleteUpload(id, req.SHA256)
		if err != nil {
			if errors.Is(err, transfer.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
				return
			}
			if errors.Is(err, transfer.ErrChecksumMismatch) {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "code": "CHECKSUM_MISMATCH"})
				return
			}
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, view)

	case action == "status" && r.Method == http.MethodGet:
		view, err := s.transfer.GetStatus(id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, view)

	case action == "" && r.Method == http.MethodDelete:
		if err := s.transfer.CancelUpload(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleOutbox(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"items":    s.outbox.List(),
			"settings": s.outbox.GetSettings(),
		})
	case http.MethodPost:
		var req struct {
			Path  string   `json:"path"`
			Paths []string `json:"paths"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
			return
		}
		if req.Path != "" {
			req.Paths = append(req.Paths, req.Path)
		}
		var added []outbox.Item
		for _, p := range req.Paths {
			it, err := s.outbox.AddFile(p)
			if err == nil {
				added = append(added, it)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"added":    added,
			"items":    s.outbox.List(),
			"settings": s.outbox.GetSettings(),
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleOutboxSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"settings": s.outbox.GetSettings()})
	case http.MethodPost:
		var req outbox.Settings
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
			return
		}
		updated := s.outbox.UpdateSettings(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"settings": updated,
			"items":    s.outbox.List(),
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleOutboxItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/outbox/"), "/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(rest, "/")
	id := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case action == "protect" && r.Method == http.MethodPost:
		it, err := s.outbox.ToggleKeepProtected(id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"item": it})
		return

	case action == "meta" && r.Method == http.MethodGet:
		it, err := s.outbox.ComputeSHA256(id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"item":     it,
			"settings": s.outbox.GetSettings(),
		})
		return

	case action == "confirm-downloaded" && r.Method == http.MethodPost:
		var req struct {
			ReceivedBytes int64  `json:"receivedBytes"`
			SHA256        string `json:"sha256"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
			return
		}
		res, err := s.outbox.ConfirmDownloaded(id, req.ReceivedBytes, req.SHA256)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
		return

	case action == "confirm-permanent" && r.Method == http.MethodPost:
		it, err := s.outbox.ConfirmPermanentDelete(id)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"item": it})
		return

	case action == "keep-pending" && r.Method == http.MethodPost:
		it, err := s.outbox.KeepPendingFile(id)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"item": it})
		return
	}

	if action != "" {
		http.NotFound(w, r)
		return
	}

	if r.Method == http.MethodDelete {
		s.outbox.Remove(id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	it, ok := s.outbox.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(it.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, transfer.SanitizeFileName(it.Name)))
	// http.ServeContent natively supports HTTP Range requests (resumable downloads on phone!)
	http.ServeContent(w, r, it.Name, st.ModTime(), f)
}
