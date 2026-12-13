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
)

func main() {
	// Keep RAM bounded even when receiving 30+ GB files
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

	nativeHooks := server.NativeHooks{
		PickFolder: func() (string, error) {
			return desktop.PickFolderNative(desktop.MainHWND(), "เลือกโฟลเดอร์ปลายทางสำหรับ LanBeam")
		},
		PickFiles: func() ([]string, error) {
			return desktop.PickFilesNative(desktop.MainHWND(), "เลือกไฟล์จาก PC เพื่อส่งไปมือถือ")
		},
	}

	srv := server.New(cfg, tm, ob, nativeHooks)

	port := cfg.GetPort()
	// CRITICAL: Force IPv4-only listener (tcp4) to completely avoid IPv6 Neighbor Discovery stalls!
	ln, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		log.Fatalf("Failed to bind IPv4 port %d: %v", port, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start IPv4 UDP discovery responder (port 47891) for Android Share Sheet app
	if err := netutil.StartUDPDiscovery(ctx, func() netutil.OfferPayload {
		dest := cfg.GetDestDir()
		freeB, _, _ := disk.FreeSpace(dest)
		_, fsName := disk.VolumeInfo(dest)
		return netutil.OfferPayload{
			Name:       cfg.GetDeviceName(),
			IP:         netutil.PrimaryLANIPv4(),
			Port:       port,
			DestDir:    dest,
			FreeBytes:  freeB,
			FileSystem: fsName,
		}
	}); err != nil {
		log.Printf("[warn] UDP discovery disabled: %v", err)
	}

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("HTTP server error: %v", err)
		}
	}()

	shutdown := func() {
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutdownCancel()
		_ = httpSrv.Shutdown(shutdownCtx)
		tm.CloseAll()
	}

	if *headless {
		lanIP := netutil.PrimaryLANIPv4()
		fmt.Printf("LanBeam headless listening on http://%s:%d -> %s\n", lanIP, port, cfg.GetDestDir())
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		shutdown()
		return
	}

	appURL := fmt.Sprintf("http://127.0.0.1:%d/?app=1", port)
	err = desktop.RunWindow(desktop.WindowOptions{
		Title:  "LanBeam",
		URL:    appURL,
		Width:  1020,
		Height: 680,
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
