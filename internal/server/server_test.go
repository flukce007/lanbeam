package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"lanbeam/internal/config"
	"lanbeam/internal/outbox"
	"lanbeam/internal/transfer"
	"lanbeam/internal/tunnel"
)

func newTestServer(t *testing.T) (*Server, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Load(filepath.Join(dir, "cfg.json"), 8765, dir)
	tm := transfer.NewManager(cfg.GetDestDir)
	ob := outbox.NewStore()
	tun := tunnel.NewManager(dir)
	return New(cfg, tm, ob, tun, NativeHooks{}), cfg
}

func TestRemoteAuthEnforcementAndLocalAccess(t *testing.T) {
	srv, cfg := newTestServer(t)
	h := srv.Handler()
	token := cfg.GetRemoteSettings().Token

	// 1. Remote IP (EasyTier/WAN) without token -> 401
	req := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	req.RemoteAddr = "10.126.126.9:54321"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated remote client, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2. Remote IP with wrong token -> 401
	reqWrong := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	reqWrong.RemoteAddr = "10.126.126.9:54321"
	reqWrong.Header.Set("X-LanBeam-Token", "WRONG-TOKEN")
	recWrong := httptest.NewRecorder()
	h.ServeHTTP(recWrong, reqWrong)
	if recWrong.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong remote token, got %d", recWrong.Code)
	}

	// 3. Remote IP with valid token -> 200
	reqOK := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	reqOK.RemoteAddr = "10.126.126.9:54321"
	reqOK.Header.Set("X-LanBeam-Token", token)
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid remote token, got %d (%s)", recOK.Code, recOK.Body.String())
	}

	// 4. Remote client CANNOT mutate remote config even with valid token -> 403
	reqMutate := httptest.NewRequest(http.MethodPost, "/api/config/remote", bytes.NewBufferString(`{"regenerateToken":true}`))
	reqMutate.RemoteAddr = "10.126.126.9:54321"
	reqMutate.Header.Set("X-LanBeam-Token", token)
	recMutate := httptest.NewRecorder()
	h.ServeHTTP(recMutate, reqMutate)
	if recMutate.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when remote tries to change remote config, got %d", recMutate.Code)
	}

	// 5. Disable remote access -> 403 even with valid token
	disabled := false
	if _, err := cfg.UpdateRemoteSettings(&disabled, nil, false); err != nil {
		t.Fatal(err)
	}
	reqDis := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	reqDis.RemoteAddr = "10.126.126.9:54321"
	reqDis.Header.Set("X-LanBeam-Token", token)
	recDis := httptest.NewRecorder()
	h.ServeHTTP(recDis, reqDis)
	if recDis.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when remote access disabled, got %d", recDis.Code)
	}

	// 6. Loopback local client always works without token -> 200
	reqLocal := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	reqLocal.RemoteAddr = "127.0.0.1:43210"
	recLocal := httptest.NewRecorder()
	h.ServeHTTP(recLocal, reqLocal)
	if recLocal.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback client, got %d", recLocal.Code)
	}

	// 7. /api/ping is always accessible for reachability probe -> 200
	reqPing := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	reqPing.RemoteAddr = "10.126.126.9:54321"
	recPing := httptest.NewRecorder()
	h.ServeHTTP(recPing, reqPing)
	if recPing.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/ping, got %d", recPing.Code)
	}

	// 8. Cloudflare Quick Tunnel arrives via loopback 127.0.0.1 WITH CF-Connecting-IP header:
	// MUST be treated as remote (401 without token, 200 with token, 403 on local-only /api/tunnel/start)!
	enabled := true
	if _, err := cfg.UpdateRemoteSettings(&enabled, nil, false); err != nil {
		t.Fatal(err)
	}
	reqCFNoTok := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	reqCFNoTok.RemoteAddr = "127.0.0.1:55555"
	reqCFNoTok.Header.Set("CF-Connecting-IP", "203.0.113.99")
	recCFNoTok := httptest.NewRecorder()
	h.ServeHTTP(recCFNoTok, reqCFNoTok)
	if recCFNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for Cloudflare proxied request without token, got %d", recCFNoTok.Code)
	}

	reqCFWithTok := httptest.NewRequest(http.MethodGet, "/api/info", nil)
	reqCFWithTok.RemoteAddr = "127.0.0.1:55555"
	reqCFWithTok.Header.Set("CF-Connecting-IP", "203.0.113.99")
	reqCFWithTok.Header.Set("X-LanBeam-Token", token)
	recCFWithTok := httptest.NewRecorder()
	h.ServeHTTP(recCFWithTok, reqCFWithTok)
	if recCFWithTok.Code != http.StatusOK {
		t.Fatalf("expected 200 for Cloudflare proxied request with valid token, got %d", recCFWithTok.Code)
	}

	reqCFTunnelStart := httptest.NewRequest(http.MethodPost, "/api/tunnel/start", nil)
	reqCFTunnelStart.RemoteAddr = "127.0.0.1:55555"
	reqCFTunnelStart.Header.Set("CF-Connecting-IP", "203.0.113.99")
	reqCFTunnelStart.Header.Set("X-LanBeam-Token", token)
	recCFTunnelStart := httptest.NewRecorder()
	h.ServeHTTP(recCFTunnelStart, reqCFTunnelStart)
	if recCFTunnelStart.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when Cloudflare remote tries /api/tunnel/start, got %d", recCFTunnelStart.Code)
	}
}

func TestHTTPParallelUploadFlow(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()

	payload := make([]byte, 3*1024*1024+512)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	wantHash := hex.EncodeToString(sum[:])

	initBody, _ := json.Marshal(transfer.InitRequest{
		FileName:  "http_parallel.bin",
		FileSize:  int64(len(payload)),
		Parallel:  true,
		ChunkSize: 1 << 20,
	})
	reqInit := httptest.NewRequest(http.MethodPost, "/api/uploads/init", bytes.NewReader(initBody))
	reqInit.RemoteAddr = "127.0.0.1:1111"
	recInit := httptest.NewRecorder()
	h.ServeHTTP(recInit, reqInit)
	if recInit.Code != http.StatusOK {
		t.Fatalf("init failed: %d %s", recInit.Code, recInit.Body.String())
	}
	var ir transfer.InitResponse
	if err := json.Unmarshal(recInit.Body.Bytes(), &ir); err != nil {
		t.Fatal(err)
	}

	// Send second half before first half with parallel=1
	half := len(payload) / 2
	for _, seg := range []struct {
		off  int
		data []byte
	}{
		{half, payload[half:]},
		{0, payload[:half]},
	} {
		u := "/api/uploads/" + ir.UploadID + "/chunk?offset=" + itoa(seg.off) + "&parallel=1"
		reqPut := httptest.NewRequest(http.MethodPut, u, bytes.NewReader(seg.data))
		reqPut.RemoteAddr = "127.0.0.1:1111"
		reqPut.ContentLength = int64(len(seg.data))
		recPut := httptest.NewRecorder()
		h.ServeHTTP(recPut, reqPut)
		if recPut.Code != http.StatusOK {
			t.Fatalf("parallel chunk off=%d failed: %d %s", seg.off, recPut.Code, recPut.Body.String())
		}
	}

	compBody, _ := json.Marshal(map[string]string{"sha256": wantHash})
	reqComp := httptest.NewRequest(http.MethodPost, "/api/uploads/"+ir.UploadID+"/complete", bytes.NewReader(compBody))
	reqComp.RemoteAddr = "127.0.0.1:1111"
	recComp := httptest.NewRecorder()
	h.ServeHTTP(recComp, reqComp)
	if recComp.Code != http.StatusOK {
		t.Fatalf("complete failed: %d %s", recComp.Code, recComp.Body.String())
	}
	var view transfer.TransferView
	if err := json.Unmarshal(recComp.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Verified || view.SHA256 != wantHash {
		t.Fatalf("expected verified sha256=%s, got %+v", wantHash, view)
	}
}

func itoa(v int) string {
	return json.Number(bytes.NewBufferString("").String()).String() + func() string {
		b, _ := json.Marshal(v)
		return string(b)
	}()
}
