package transfer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"lanbeam/internal/disk"
)

const (
	partPrefix        = ".lanbeam-"
	partSuffix        = ".part"
	metaSuffix        = ".meta.json"
	freeSpaceMargin   = 64 << 20 // 64 MiB safety margin
	chunkBufSize      = 256 << 10
	maxHistoryEntries = 100
)

var (
	ErrNotFound         = errors.New("upload session not found")
	ErrOffsetMismatch   = errors.New("offset mismatch")
	ErrInsufficientDisk = errors.New("insufficient disk space")
	ErrIncompleteFile   = errors.New("file size incomplete")
	ErrChecksumMismatch = errors.New("sha256 checksum mismatch")
)

type OffsetMismatchError struct {
	Expected int64
	Got      int64
}

func (e *OffsetMismatchError) Error() string {
	return fmt.Sprintf("offset mismatch: expected %d, got %d", e.Expected, e.Got)
}

type InsufficientSpaceError struct {
	Needed uint64
	Free   uint64
	Dest   string
}

func (e *InsufficientSpaceError) Error() string {
	return fmt.Sprintf("not enough space in %s: need %d bytes, free %d bytes", e.Dest, e.Needed, e.Free)
}

type Status string

const (
	StatusReceiving Status = "receiving"
	StatusCompleted Status = "completed"
	StatusCancelled Status = "cancelled"
	StatusError     Status = "error"
)

type SessionMeta struct {
	ID            string `json:"id"`
	Fingerprint   string `json:"fingerprint"`
	FileName      string `json:"fileName"`
	FileSize      int64  `json:"fileSize"`
	LastModified  int64  `json:"lastModified"` // Unix ms
	DestDir       string `json:"destDir"`
	ReceivedBytes int64  `json:"receivedBytes"`
	CreatedAt     int64  `json:"createdAt"`
	Source        string `json:"source"`
}

type TransferView struct {
	ID            string  `json:"id"`
	FileName      string  `json:"fileName"`
	FinalPath     string  `json:"finalPath,omitempty"`
	DestDir       string  `json:"destDir"`
	FileSize      int64   `json:"fileSize"`
	ReceivedBytes int64   `json:"receivedBytes"`
	Progress      float64 `json:"progress"`
	SpeedBps      int64   `json:"speedBps"`
	Status        Status  `json:"status"`
	Resumed       bool    `json:"resumed"`
	Source        string  `json:"source"`
	SHA256        string  `json:"sha256,omitempty"`
	Verified      bool    `json:"verified,omitempty"`
	Error         string  `json:"error,omitempty"`
	UpdatedAt     int64   `json:"updatedAt"`
}

type session struct {
	mu           sync.Mutex
	meta         SessionMeta
	partPath     string
	metaPath     string
	file         *os.File
	hasher       hash.Hash
	hashedBytes  int64
	sha256Hex    string
	verified     bool
	status       Status
	resumed      bool
	finalPath    string
	errMsg       string
	startedAt    time.Time
	lastEmitAt   time.Time
	windowStart  time.Time
	windowBytes  int64
	speedBps     int64
	updatedAt    int64
}

func (s *session) viewLocked() TransferView {
	prog := 0.0
	if s.meta.FileSize > 0 {
		prog = float64(s.meta.ReceivedBytes) * 100.0 / float64(s.meta.FileSize)
		if prog > 100 {
			prog = 100
		}
	} else if s.status == StatusCompleted {
		prog = 100
	}
	return TransferView{
		ID:            s.meta.ID,
		FileName:      s.meta.FileName,
		FinalPath:     s.finalPath,
		DestDir:       s.meta.DestDir,
		FileSize:      s.meta.FileSize,
		ReceivedBytes: s.meta.ReceivedBytes,
		Progress:      prog,
		SpeedBps:      s.speedBps,
		Status:        s.status,
		Resumed:       s.resumed,
		Source:        s.meta.Source,
		SHA256:        s.sha256Hex,
		Verified:      s.verified,
		Error:         s.errMsg,
		UpdatedAt:     s.updatedAt,
	}
}

type InitRequest struct {
	FileName     string `json:"fileName"`
	FileSize     int64  `json:"fileSize"`
	LastModified int64  `json:"lastModified"`
	Fingerprint  string `json:"fingerprint"`
	Source       string `json:"source"`
	SubDir       string `json:"subDir,omitempty"`
	SkipExisting bool   `json:"skipExisting,omitempty"`
}

type InitResponse struct {
	UploadID  string `json:"uploadId"`
	Offset    int64  `json:"offset"`
	ChunkSize int64  `json:"chunkSize"`
	Resumed   bool   `json:"resumed"`
	Skipped   bool   `json:"skipped,omitempty"`
	DestDir   string `json:"destDir"`
}

type Manager struct {
	mu          sync.RWMutex
	sessions    map[string]*session
	history     []TransferView
	bufPool     sync.Pool
	subscribers map[chan string]struct{}
	subMu       sync.Mutex
	getDestDir  func() string
}

func NewManager(getDestDir func() string) *Manager {
	return &Manager{
		sessions:    make(map[string]*session),
		subscribers: make(map[chan string]struct{}),
		getDestDir:  getDestDir,
		bufPool: sync.Pool{
			New: func() any {
				b := make([]byte, chunkBufSize)
				return &b
			},
		},
	}
}

func (m *Manager) Subscribe() chan string {
	ch := make(chan string, 32)
	m.subMu.Lock()
	m.subscribers[ch] = struct{}{}
	m.subMu.Unlock()
	return ch
}

func (m *Manager) Unsubscribe(ch chan string) {
	m.subMu.Lock()
	delete(m.subscribers, ch)
	m.subMu.Unlock()
	close(ch)
}

func (m *Manager) Broadcast(eventType string, payload any) {
	m.broadcast(eventType, payload)
}

func (m *Manager) broadcast(eventType string, payload any) {
	data, err := json.Marshal(map[string]any{
		"type": eventType,
		"data": payload,
	})
	if err != nil {
		return
	}
	msg := string(data)
	m.subMu.Lock()
	for ch := range m.subscribers {
		select {
		case ch <- msg:
		default:
		}
	}
	m.subMu.Unlock()
}

func SanitizeFileName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.TrimSpace(name)
	replacer := strings.NewReplacer(
		"<", "_", ">", "_", ":", "_", `"`, "_",
		"/", "_", `\`, "_", "|", "_", "?", "_", "*", "_",
	)
	name = replacer.Replace(name)
	// Strip control characters
	var b strings.Builder
	for _, r := range name {
		if r >= 32 && r != 127 {
			b.WriteRune(r)
		}
	}
	clean := strings.Trim(b.String(), ". ")
	if clean == "" || clean == "." || clean == ".." {
		clean = fmt.Sprintf("file_%d.bin", time.Now().Unix())
	}
	return clean
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (m *Manager) findResumable(destDir, fingerprint string, fileSize int64) (*session, bool) {
	if fingerprint == "" {
		return nil, false
	}
	// 1. Check active in-memory sessions first
	m.mu.RLock()
	for _, s := range m.sessions {
		s.mu.Lock()
		match := s.status == StatusReceiving &&
			s.meta.DestDir == destDir &&
			s.meta.Fingerprint == fingerprint &&
			s.meta.FileSize == fileSize
		s.mu.Unlock()
		if match {
			m.mu.RUnlock()
			return s, true
		}
	}
	m.mu.RUnlock()

	// 2. Scan disk for leftover .lanbeam-*.meta.json + .part (supports resuming even after PC/app restart!)
	entries, err := os.ReadDir(destDir)
	if err != nil {
		return nil, false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), partPrefix) || !strings.HasSuffix(e.Name(), metaSuffix) {
			continue
		}
		metaPath := filepath.Join(destDir, e.Name())
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var meta SessionMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}
		if meta.Fingerprint != fingerprint || meta.FileSize != fileSize {
			continue
		}
		partPath := filepath.Join(destDir, partPrefix+meta.ID+partSuffix)
		st, err := os.Stat(partPath)
		if err != nil || st.IsDir() || st.Size() > fileSize {
			continue
		}
		meta.DestDir = destDir
		meta.ReceivedBytes = st.Size()
		f, err := os.OpenFile(partPath, os.O_RDWR, 0o644)
		if err != nil {
			continue
		}
		now := time.Now()
		s := &session{
			meta:        meta,
			partPath:    partPath,
			metaPath:    metaPath,
			file:        f,
			status:      StatusReceiving,
			resumed:     meta.ReceivedBytes > 0,
			startedAt:   now,
			windowStart: now,
			updatedAt:   now.UnixMilli(),
		}
		m.mu.Lock()
		m.sessions[meta.ID] = s
		m.mu.Unlock()
		return s, true
	}
	return nil, false
}

func SanitizeSubDir(subDir string) string {
	norm := strings.ReplaceAll(subDir, `\`, "/")
	rawParts := strings.Split(norm, "/")
	cleanParts := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." || p == ".." {
			continue
		}
		replacer := strings.NewReplacer(
			"<", "_", ">", "_", ":", "_", `"`, "_",
			"/", "_", `\`, "_", "|", "_", "?", "_", "*", "_",
		)
		p = replacer.Replace(p)
		var b strings.Builder
		for _, r := range p {
			if r >= 32 && r != 127 {
				b.WriteRune(r)
			}
		}
		seg := strings.Trim(b.String(), ". ")
		if seg != "" && seg != "." && seg != ".." {
			cleanParts = append(cleanParts, seg)
		}
	}
	return filepath.Join(cleanParts...)
}

func (m *Manager) InitUpload(req InitRequest) (*InitResponse, error) {
	if req.FileSize < 0 {
		return nil, errors.New("invalid file size")
	}
	destDir := m.getDestDir()
	if req.SubDir != "" {
		safeSub := SanitizeSubDir(req.SubDir)
		if safeSub != "" {
			destDir = filepath.Join(destDir, safeSub)
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("create dest dir: %w", err)
	}

	safeName := SanitizeFileName(req.FileName)

	// Fast skip for folder resume: if destination already has exact same filename & byte size, skip immediately!
	if req.SkipExisting {
		existingPath := filepath.Join(destDir, safeName)
		if st, err := os.Stat(existingPath); err == nil && !st.IsDir() && st.Size() == req.FileSize {
			return &InitResponse{
				UploadID:  "",
				Offset:    req.FileSize,
				ChunkSize: 4 << 20,
				Resumed:   false,
				Skipped:   true,
				DestDir:   destDir,
			}, nil
		}
	}

	fp := req.Fingerprint
	if fp == "" {
		fp = fmt.Sprintf("%s|%s|%d|%d", destDir, safeName, req.FileSize, req.LastModified)
	}

	// Check for existing partial upload to resume
	if existing, ok := m.findResumable(destDir, fp, req.FileSize); ok {
		existing.mu.Lock()
		// Re-verify actual on-disk size so offset is always exact
		if st, err := os.Stat(existing.partPath); err == nil && st.Size() <= existing.meta.FileSize {
			existing.meta.ReceivedBytes = st.Size()
		}
		existing.resumed = existing.meta.ReceivedBytes > 0
		existing.updatedAt = time.Now().UnixMilli()
		remaining := uint64(0)
		if existing.meta.FileSize > existing.meta.ReceivedBytes {
			remaining = uint64(existing.meta.FileSize - existing.meta.ReceivedBytes)
		}
		freeB, _, err := disk.FreeSpace(destDir)
		if err == nil && remaining+freeSpaceMargin > freeB {
			existing.mu.Unlock()
			return nil, &InsufficientSpaceError{Needed: remaining, Free: freeB, Dest: destDir}
		}
		resp := &InitResponse{
			UploadID:  existing.meta.ID,
			Offset:    existing.meta.ReceivedBytes,
			ChunkSize: 4 << 20, // 4 MiB recommended chunk size
			Resumed:   existing.resumed,
			DestDir:   destDir,
		}
		v := existing.viewLocked()
		existing.mu.Unlock()
		m.broadcast("transfer", v)
		return resp, nil
	}

	// Pre-flight disk space check before accepting any bytes
	freeB, _, err := disk.FreeSpace(destDir)
	if err == nil && uint64(req.FileSize)+freeSpaceMargin > freeB {
		return nil, &InsufficientSpaceError{Needed: uint64(req.FileSize), Free: freeB, Dest: destDir}
	}

	id := newID()
	partPath := filepath.Join(destDir, partPrefix+id+partSuffix)
	metaPath := filepath.Join(destDir, partPrefix+id+metaSuffix)

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create part file: %w", err)
	}

	now := time.Now()
	src := req.Source
	if src == "" {
		src = "Device"
	}
	meta := SessionMeta{
		ID:            id,
		Fingerprint:   fp,
		FileName:      safeName,
		FileSize:      req.FileSize,
		LastModified:  req.LastModified,
		DestDir:       destDir,
		ReceivedBytes: 0,
		CreatedAt:     now.UnixMilli(),
		Source:        src,
	}
	saveMeta(metaPath, meta)

	s := &session{
		meta:        meta,
		partPath:    partPath,
		metaPath:    metaPath,
		file:        f,
		hasher:      sha256.New(),
		hashedBytes: 0,
		status:      StatusReceiving,
		startedAt:   now,
		windowStart: now,
		updatedAt:   now.UnixMilli(),
	}

	m.mu.Lock()
	m.sessions[id] = s
	m.mu.Unlock()

	m.broadcast("transfer", s.viewLocked())

	return &InitResponse{
		UploadID:  id,
		Offset:    0,
		ChunkSize: 4 << 20,
		Resumed:   false,
		DestDir:   destDir,
	}, nil
}

func saveMeta(path string, meta SessionMeta) {
	b, err := json.Marshal(meta)
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0o644)
}

func (m *Manager) GetStatus(id string) (*TransferView, error) {
	m.mu.RLock()
	s, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.viewLocked()
	return &v, nil
}

func (m *Manager) WriteChunk(id string, offset int64, body io.Reader, contentLength int64) (int64, error) {
	m.mu.RLock()
	s, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return 0, ErrNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.status != StatusReceiving || s.file == nil {
		return s.meta.ReceivedBytes, ErrNotFound
	}

	// Idempotent duplicate chunk handling (e.g. client retried after response got lost)
	if offset < s.meta.ReceivedBytes {
		if contentLength > 0 && offset+contentLength <= s.meta.ReceivedBytes {
			_, _ = io.Copy(io.Discard, body)
			return s.meta.ReceivedBytes, nil
		}
		return s.meta.ReceivedBytes, &OffsetMismatchError{Expected: s.meta.ReceivedBytes, Got: offset}
	}
	if offset > s.meta.ReceivedBytes {
		return s.meta.ReceivedBytes, &OffsetMismatchError{Expected: s.meta.ReceivedBytes, Got: offset}
	}

	if _, err := s.file.Seek(offset, io.SeekStart); err != nil {
		return s.meta.ReceivedBytes, fmt.Errorf("seek: %w", err)
	}

	bufPtr := m.bufPool.Get().(*[]byte)
	buf := *bufPtr
	defer m.bufPool.Put(bufPtr)

	var written int64
	for {
		nr, rerr := body.Read(buf)
		if nr > 0 {
			nw, werr := s.file.Write(buf[:nr])
			if nw > 0 {
				if s.hasher != nil && s.hashedBytes == s.meta.ReceivedBytes {
					_, _ = s.hasher.Write(buf[:nw])
					s.hashedBytes += int64(nw)
				}
				written += int64(nw)
				s.meta.ReceivedBytes += int64(nw)
				s.windowBytes += int64(nw)
			}
			if werr != nil {
				// Truncate back to exact written position and persist meta
				s.errMsg = werr.Error()
				saveMeta(s.metaPath, s.meta)
				m.broadcast("transfer", s.viewLocked())
				return s.meta.ReceivedBytes, fmt.Errorf("write chunk: %w", werr)
			}
			if nw != nr {
				return s.meta.ReceivedBytes, io.ErrShortWrite
			}
			now := time.Now()
			if now.Sub(s.lastEmitAt) >= 150*time.Millisecond {
				elapsed := now.Sub(s.windowStart).Seconds()
				if elapsed >= 0.4 {
					s.speedBps = int64(float64(s.windowBytes) / elapsed)
					if elapsed >= 1.5 {
						s.windowStart = now
						s.windowBytes = 0
					}
				}
				s.updatedAt = now.UnixMilli()
				s.lastEmitAt = now
				m.broadcast("transfer", s.viewLocked())
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			// Network dropped mid-chunk! Keep whatever bytes were safely written to disk so client resumes cleanly.
			saveMeta(s.metaPath, s.meta)
			s.updatedAt = time.Now().UnixMilli()
			m.broadcast("transfer", s.viewLocked())
			return s.meta.ReceivedBytes, rerr
		}
	}

	if s.meta.ReceivedBytes > s.meta.FileSize {
		_ = s.file.Truncate(s.meta.FileSize)
		s.meta.ReceivedBytes = s.meta.FileSize
	}

	now := time.Now()
	elapsed := now.Sub(s.windowStart).Seconds()
	if elapsed >= 0.1 && s.windowBytes > 0 {
		s.speedBps = int64(float64(s.windowBytes) / elapsed)
	}
	s.updatedAt = now.UnixMilli()
	s.errMsg = ""
	saveMeta(s.metaPath, s.meta)
	m.broadcast("transfer", s.viewLocked())
	return s.meta.ReceivedBytes, nil
}

func uniquePath(dir, name string) string {
	candidate := filepath.Join(dir, name)
	if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		c := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		if _, err := os.Stat(c); errors.Is(err, os.ErrNotExist) {
			return c
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, time.Now().Unix(), ext))
}

func (m *Manager) CompleteUpload(id string, expectedSHA256 string) (*TransferView, error) {
	m.mu.RLock()
	s, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}

	s.mu.Lock()
	if s.status == StatusCompleted {
		v := s.viewLocked()
		s.mu.Unlock()
		return &v, nil
	}
	if s.meta.ReceivedBytes != s.meta.FileSize {
		got := s.meta.ReceivedBytes
		want := s.meta.FileSize
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: got %d of %d bytes", ErrIncompleteFile, got, want)
	}

	// Compute/finalize SHA-256 (falls back to streaming read of .part if resumed across restart)
	var actualSHA256 string
	if s.hasher != nil && s.hashedBytes == s.meta.FileSize {
		actualSHA256 = hex.EncodeToString(s.hasher.Sum(nil))
	} else if s.file != nil {
		if _, err := s.file.Seek(0, io.SeekStart); err == nil {
			h := sha256.New()
			bufPtr := m.bufPool.Get().(*[]byte)
			_, copyErr := io.CopyBuffer(h, s.file, *bufPtr)
			m.bufPool.Put(bufPtr)
			if copyErr == nil {
				actualSHA256 = hex.EncodeToString(h.Sum(nil))
			}
		}
	}

	expectedClean := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if expectedClean != "" {
		if actualSHA256 == "" || actualSHA256 != expectedClean {
			s.errMsg = fmt.Sprintf("SHA-256 mismatch (expected %s, got %s)", expectedClean, actualSHA256)
			v := s.viewLocked()
			s.mu.Unlock()
			m.broadcast("transfer", v)
			return nil, fmt.Errorf("%w: expected %s, got %s", ErrChecksumMismatch, expectedClean, actualSHA256)
		}
	}

	if s.file != nil {
		// Flush buffered bytes to physical disk before rename (crucial for exFAT/USB drives before source deletion!)
		if err := s.file.Sync(); err != nil {
			log.Printf("[transfer] Sync warning for %s: %v", s.partPath, err)
		}
		// Close file handle before rename (required on Windows & exFAT)
		_ = s.file.Close()
		s.file = nil
	}

	finalPath := uniquePath(s.meta.DestDir, s.meta.FileName)
	if err := os.Rename(s.partPath, finalPath); err != nil {
		// Reopen in case retry is needed
		s.errMsg = fmt.Sprintf("rename failed: %v", err)
		v := s.viewLocked()
		s.mu.Unlock()
		m.broadcast("transfer", v)
		return nil, err
	}

	// Best-effort preserve original modified time (never fail transfer if filesystem rejects it!)
	if s.meta.LastModified > 0 {
		mtime := time.UnixMilli(s.meta.LastModified)
		if err := os.Chtimes(finalPath, mtime, mtime); err != nil {
			log.Printf("[transfer] Chtimes skipped for %s: %v", finalPath, err)
		}
	}

	// Remove sidecar metadata file (NO Zone.Identifier ADS touched -> 100% exFAT safe!)
	_ = os.Remove(s.metaPath)

	s.status = StatusCompleted
	s.finalPath = finalPath
	s.sha256Hex = actualSHA256
	s.verified = expectedClean != "" && actualSHA256 == expectedClean
	s.speedBps = 0
	s.updatedAt = time.Now().UnixMilli()
	bigFile := s.meta.FileSize >= (100 << 20)
	view := s.viewLocked()
	s.mu.Unlock()

	m.mu.Lock()
	delete(m.sessions, id)
	m.history = append([]TransferView{view}, m.history...)
	if len(m.history) > maxHistoryEntries {
		m.history = m.history[:maxHistoryEntries]
	}
	m.mu.Unlock()

	m.broadcast("transfer", view)
	if bigFile {
		debug.FreeOSMemory()
	}
	return &view, nil
}

func (m *Manager) CancelUpload(id string) error {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if !ok {
		return ErrNotFound
	}

	s.mu.Lock()
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	_ = os.Remove(s.partPath)
	_ = os.Remove(s.metaPath)
	s.status = StatusCancelled
	s.speedBps = 0
	s.updatedAt = time.Now().UnixMilli()
	view := s.viewLocked()
	s.mu.Unlock()

	m.broadcast("transfer", view)
	return nil
}

func (m *Manager) ListTransfers() []TransferView {
	m.mu.RLock()
	out := make([]TransferView, 0, len(m.sessions)+len(m.history))
	for _, s := range m.sessions {
		s.mu.Lock()
		out = append(out, s.viewLocked())
		s.mu.Unlock()
	}
	out = append(out, m.history...)
	m.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].Status == StatusReceiving && out[j].Status != StatusReceiving {
			return true
		}
		if out[i].Status != StatusReceiving && out[j].Status == StatusReceiving {
			return false
		}
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	return out
}

func (m *Manager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		s.mu.Lock()
		if s.file != nil {
			_ = s.file.Close()
			s.file = nil
		}
		saveMeta(s.metaPath, s.meta)
		s.mu.Unlock()
	}
}
