package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"lanbeam/internal/config"
	"lanbeam/internal/desktop"
	"lanbeam/internal/disk"
	"lanbeam/internal/netutil"
	"lanbeam/internal/outbox"
	"lanbeam/internal/server"
	"lanbeam/internal/transfer"
	"lanbeam/internal/tunnel"
)

// tunedTCPListener optimizes accepted IPv4 sockets for high-throughput LAN & EasyTier WAN transfers.
type tunedTCPListener struct {
	*net.TCPListener
}

func (ln tunedTCPListener) Accept() (net.Conn, error) {
	tc, err := ln.AcceptTCP()
	if err != nil {
		return nil, err
	}
	_ = tc.SetKeepAlive(true)
	_ = tc.SetKeepAlivePeriod(30 * time.Second)
	_ = tc.SetNoDelay(true)
	_ = tc.SetReadBuffer(4 << 20)
	_ = tc.SetWriteBuffer(4 << 20)
	return tc, nil
}

func main() {
	// Keep RAM bounded even when receiving 30+ GB files with parallel streams
	debug.SetMemoryLimit(256 << 20)

	portFlag := flag.Int("port", 0, "HTTP IPv4 port (default 8765)")
	destFlag := flag.String("dest", "", "Default destination directory")
	headless := flag.Bool("headless", false, "Run headless without opening the desktop window")
	flag.Parse()

	if !*headless {
		// Prevent duplicate instances: bring existing LanBeam window to front
		if desktop.ActivateExistingInstance() {
			return
		}
	}

	exePath, err := os.Executable()
	cfgDir := "."
	if err == nil {
		cfgDir = filepath.Dir(exePath)
	}
	cfgPath := filepath.Join(cfgDir, "lanbeam-config.json")
	cfg := config.Load(cfgPath, *portFlag, *destFlag)

	tm := transfer.NewManager(cfg.GetDestDir)
	ob := outbox.NewStore()
	tun := tunnel.NewManager(cfgDir)

	nativeHooks := server.NativeHooks{
		PickFolder: func() (string, error) {
			return desktop.PickFolderNative(desktop.MainHWND(), "เลือกโฟลเดอร์ปลายทางสำหรับ LanBeam")
		},
		PickFiles: func() ([]string, error) {
			return desktop.PickFilesNative(desktop.MainHWND(), "เลือกไฟล์จาก PC เพื่อส่งไปมือถือ")
		},
	}

	srv := server.New(cfg, tm, ob, tun, nativeHooks)

	preferredPort := cfg.GetPort()
	// CRITICAL: Force exclusive IPv4-only listener (tcp4 + SO_EXCLUSIVEADDRUSE on Windows)
	// so we never silently overlap with another process bound to 127.0.0.1:<port> (e.g. agy-mcp)
	// and automatically fall back to the next free port if preferredPort is occupied.
	rawLn, port, err := netutil.ListenExclusiveIPv4WithFallback(preferredPort, netutil.MaxPortFallbackAttempts)
	if err != nil {
		log.Fatalf("Failed to bind IPv4 port starting at %d: %v", preferredPort, err)
	}
	if port != preferredPort {
		log.Printf("[warn] port %d is already in use by another process; switched LanBeam to port %d", preferredPort, port)
		cfg.SetRuntimePort(port)
	}
	var ln net.Listener = rawLn
	if tcpLn, ok := rawLn.(*net.TCPListener); ok {
		ln = tunedTCPListener{TCPListener: tcpLn}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Keep E2E-encrypted beacon fresh while Quick Tunnel stays open
	srv.StartBeaconLoop(ctx)

	// Auto-start Cloudflare Quick Tunnel on launch if user enabled TunnelAutoStart
	if cfg.GetRemoteSettings().TunnelAutoStart && tun.Status().Installed {
		go func() {
			if _, err := tun.Start(ctx, port); err != nil {
				log.Printf("[warn] auto-start tunnel failed: %v", err)
			}
		}()
	}

	// Start IPv4 UDP discovery responder (port 47891) for Android & nearby PCs (LocalSend-style)
	if err := netutil.StartUDPDiscovery(ctx, func() netutil.OfferPayload {
		dest := cfg.GetDestDir()
		freeB, _, _ := disk.FreeSpace(dest)
		_, fsName := disk.VolumeInfo(dest)
		remoteIP := ""
		remoteProv := ""
		if vpn, ok := netutil.PrimaryRemoteVPN(); ok {
			remoteIP = vpn.IP
			remoteProv = vpn.Provider
		}
		return netutil.OfferPayload{
			DeviceID:       cfg.GetDeviceID(),
			DeviceType:     "windows",
			Version:        config.AppVersion,
			Name:           cfg.GetDeviceName(),
			IP:             netutil.PrimaryLANIPv4(),
			Port:           port,
			DestDir:        dest,
			FreeBytes:      freeB,
			FileSystem:     fsName,
			RemoteIP:       remoteIP,
			RemoteProvider: remoteProv,
		}
	}); err != nil {
		log.Printf("[warn] UDP discovery disabled: %v", err)
	}

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP server error: %v", err)
		}
	}()

	shutdown := func() {
		cancel()
		tun.Stop()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutdownCancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		tm.CloseAll()
	}

	if *headless {
		lanIP := netutil.PrimaryLANIPv4()
		fmt.Printf("LanBeam v%s headless listening on http://%s:%d -> %s\n", config.AppVersion, lanIP, port, cfg.GetDestDir())
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		shutdown()
		return
	}

	appURL := fmt.Sprintf("http://127.0.0.1:%d/?app=1", port)
	err = desktop.RunWindow(desktop.WindowOptions{
		Title:  fmt.Sprintf("LanBeam v%s", config.AppVersion),
		URL:    appURL,
		Width:  1080,
		Height: 720,
		OnOpenDest: func() {
			_ = exec.Command("explorer.exe", cfg.GetDestDir()).Start()
		},
		OnBeforeEnd: shutdown,
	})
	if err != nil {
		// Fallback to browser only if WebView2 runtime is somehow missing
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", fmt.Sprintf("http://127.0.0.1:%d", port)).Start()
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		shutdown()
	}
}
