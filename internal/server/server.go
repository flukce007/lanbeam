package server

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"lanbeam/internal/config"
	"lanbeam/internal/disk"
	"lanbeam/internal/netutil"
	"lanbeam/internal/outbox"
	"lanbeam/internal/qr"
	"lanbeam/internal/transfer"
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
	native   NativeHooks
	mux      *http.ServeMux
}

func New(cfg *config.Config, tm *transfer.Manager, ob *outbox.Store, native NativeHooks) *Server {
	s := &Server{
		cfg:      cfg,
		transfer: tm,
		outbox:   ob,
		native:   native,
		mux:      http.NewServeMux(),
	}
	ob.SetOnChange(func() {
		tm.Broadcast("outbox", map[string]any{
			"items":    ob.List(),
			"settings": ob.GetSettings(),
		})
	})
	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler {
	return withCORS(s.mux)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Upload-Offset")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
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
	s.mux.HandleFunc("/api/info", s.handleInfo)
	s.mux.HandleFunc("/api/qr.png", s.handleQR)
	s.mux.HandleFunc("/api/drives", s.handleDrives)
	s.mux.HandleFunc("/api/browse", s.handleBrowse)
	s.mux.HandleFunc("/api/config/dest", s.handleSetDest)
	s.mux.HandleFunc("/api/open-dest", s.handleOpenDest)
	s.mux.HandleFunc("/api/open-recycle-bin", s.handleOpenRecycleBin)
	s.mux.HandleFunc("/api/recycle-bin/status", s.handleRecycleBinStatus)
	s.mux.HandleFunc("/api/native/pick-folder", s.handleNativePickFolder)
	s.mux.HandleFunc("/api/native/pick-files", s.handleNativePickFiles)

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

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	ip := netutil.PrimaryLANIPv4()
	port := s.cfg.GetPort()
	dest := s.cfg.GetDestDir()
	freeB, totalB, _ := disk.FreeSpace(dest)
	label, fsName := disk.VolumeInfo(dest)

	isLocal := strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost")
	writeJSON(w, http.StatusOK, map[string]any{
		"deviceName":    s.cfg.GetDeviceName(),
		"ip":            ip,
		"port":          port,
		"url":           fmt.Sprintf("http://%s:%d", ip, port),
		"candidates":    netutil.ListLANIPv4(),
		"destDir":       dest,
		"destLabel":     label,
		"destFs":        fsName,
		"destFreeBytes": freeB,
		"destTotalBytes": totalB,
		"isLocalClient": isLocal,
		"protocol":      "IPv4-Only Resumable Chunked v1",
		"discoveryPort": netutil.DiscoveryPort,
	})
}

func (s *Server) handleQR(w http.ResponseWriter, r *http.Request) {
	ip := r.URL.Query().Get("ip")
	if ip == "" {
		ip = netutil.PrimaryLANIPv4()
	}
	target := fmt.Sprintf("http://%s:%d", ip, s.cfg.GetPort())
	png, err := qr.EncodePNG(target, 280)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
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

	// Send initial snapshot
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
		received, err := s.transfer.WriteChunk(id, offset, r.Body, r.ContentLength)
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
