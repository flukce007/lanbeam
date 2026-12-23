package transfer

import (
	"bytes"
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
	chunkBufSize      = 1 << 20  // 1 MiB streaming buffer (reused via sync.Pool)
	maxHistoryEntries = 100
	metaSaveInterval  = 1500 * time.Millisecond
	minChunkSize      = 1 << 20  // 1 MiB
	maxChunkSize      = 32 << 20 // 32 MiB
	usbSafeChunkCap   = 8 << 20  // 8 MiB chunks for USB/exFAT ordered staging
	usbSafeMaxStaged  = 80 << 20 // 80 MiB RAM staging cap (well under 256 MiB memory limit)
	defaultMaxStreams = 4
	usbSafeMaxStreams = 3
)

var (
	ErrNotFound         = errors.New("upload session not found")
	ErrOffsetMismatch   = errors.New("offset mismatch")
	ErrInsufficientDisk = errors.New("insufficient disk space")
	ErrIncompleteFile   = errors.New("file size incomplete")
	ErrChecksumMismatch = errors.New("sha256 checksum mismatch")
	ErrInvalidRange     = errors.New("invalid chunk range")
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

// ByteRange represents a half-open received byte interval [Start, End).
type ByteRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

func mergeRanges(existing []ByteRange, add ByteRange) []ByteRange {
	if add.End <= add.Start {
		return existing
	}
	all := make([]ByteRange, 0, len(existing)+1)
	all = append(all, existing...)
	all = append(all, add)
	sort.Slice(all, func(i, j int) bool {
		if all[i].Start != all[j].Start {
			return all[i].Start < all[j].Start
		}
		return all[i].End < all[j].End
	})
	merged := all[:0]
	for _, r := range all {
		if len(merged) == 0 || r.Start > merged[len(merged)-1].End {
			merged = append(merged, r)
		} else if r.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = r.End
		}
	}
	out := make([]ByteRange, len(merged))
	copy(out, merged)
	return out
}

func totalRangeBytes(ranges []ByteRange) int64 {
	var sum int64
	for _, r := range ranges {
		if r.End > r.Start {
			sum += r.End - r.Start
		}
	}
	return sum
}

func contiguousPrefixEnd(ranges []ByteRange) int64 {
	if len(ranges) == 0 || ranges[0].Start != 0 {
		return 0
	}
	return ranges[0].End
}

func isRangesComplete(ranges []ByteRange, fileSize int64) bool {
	if fileSize == 0 {
		return true
	}
	return len(ranges) == 1 && ranges[0].Start == 0 && ranges[0].End == fileSize
}

func recommendChunkSize(fileSize int64, requested int64) int64 {
	if requested > 0 {
		if requested < minChunkSize {
			return minChunkSize
		}
		if requested > maxChunkSize {
			return maxChunkSize
		}
		return requested
	}
	switch {
	case fileSize >= 64<<20:
		return 16 << 20 // 16 MiB adaptive chunk for large files
	case fileSize >= 16<<20:
		return 8 << 20 // 8 MiB for medium files
	default:
		return 4 << 20 // 4 MiB default
	}
}

type SessionMeta struct {
	ID              string      `json:"id"`
	Fingerprint     string      `json:"fingerprint"`
	FileName        string      `json:"fileName"`
	FileSize        int64       `json:"fileSize"`
	LastModified    int64       `json:"lastModified"` // Unix ms
	DestDir         string      `json:"destDir"`
	ReceivedBytes   int64       `json:"receivedBytes"`
	CompletedRanges []ByteRange `json:"completedRanges,omitempty"`
	ChunkSize       int64       `json:"chunkSize,omitempty"`
	CreatedAt       int64       `json:"createdAt"`
	Source          string      `json:"source"`
}

type TransferView struct {
	ID              string      `json:"id"`
	FileName        string      `json:"fileName"`
	FinalPath       string      `json:"finalPath,omitempty"`
	DestDir         string      `json:"destDir"`
	FileSize        int64       `json:"fileSize"`
	ReceivedBytes   int64       `json:"receivedBytes"`
	CompletedRanges []ByteRange `json:"completedRanges,omitempty"`
	Progress        float64     `json:"progress"`
	SpeedBps        int64       `json:"speedBps"`
	Status          Status      `json:"status"`
	Resumed         bool        `json:"resumed"`
	Parallel        bool        `json:"parallel,omitempty"`
	DiskSafeMode    bool        `json:"diskSafeMode,omitempty"`
	Source          string      `json:"source"`
	SHA256          string      `json:"sha256,omitempty"`
	Verified        bool        `json:"verified,omitempty"`
	Error           string      `json:"error,omitempty"`
	UpdatedAt       int64       `json:"updatedAt"`
}

type session struct {
	mu            sync.Mutex
	diskWriteMu   sync.Mutex
	activeWrites  sync.WaitGroup
	closing       bool
	meta          SessionMeta
	partPath      string
	metaPath      string
	file          *os.File
	hasher        hash.Hash
	hashedBytes   int64
	sha256Hex     string
	verified      bool
	status        Status
	resumed       bool
	parallelUsed  bool
	usbSafeMode   bool
	stagedChunks  map[int64][]byte
	stagedBytes   int64
	seqFlushedEnd int64
	finalPath     string
	errMsg        string
	startedAt     time.Time
	lastEmitAt    time.Time
	lastMetaSave  time.Time
	windowStart   time.Time
	windowBytes   int64
	speedBps      int64
	updatedAt     int64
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
	var rangesCopy []ByteRange
	if len(s.meta.CompletedRanges) > 0 {
		rangesCopy = make([]ByteRange, len(s.meta.CompletedRanges))
		copy(rangesCopy, s.meta.CompletedRanges)
	}
	return TransferView{
		ID:              s.meta.ID,
		FileName:        s.meta.FileName,
		FinalPath:       s.finalPath,
		DestDir:         s.meta.DestDir,
		FileSize:        s.meta.FileSize,
		ReceivedBytes:   s.meta.ReceivedBytes,
		CompletedRanges: rangesCopy,
		Progress:        prog,
		SpeedBps:        s.speedBps,
		Status:          s.status,
		Resumed:         s.resumed,
		Parallel:        s.parallelUsed,
		DiskSafeMode:    s.usbSafeMode,
		Source:          s.meta.Source,
		SHA256:          s.sha256Hex,
		Verified:        s.verified,
		Error:           s.errMsg,
		UpdatedAt:       s.updatedAt,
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
	Parallel     bool   `json:"parallel,omitempty"`
	ChunkSize    int64  `json:"chunkSize,omitempty"`
}

type InitResponse struct {
	UploadID          string      `json:"uploadId"`
	Offset            int64       `json:"offset"`
	ChunkSize         int64       `json:"chunkSize"`
	Resumed           bool        `json:"resumed"`
	Skipped           bool        `json:"skipped,omitempty"`
	DestDir           string      `json:"destDir"`
	ParallelSupported bool        `json:"parallelSupported"`
	MaxStreams        int         `json:"maxStreams"`
	DiskSafeMode      bool        `json:"diskSafeMode,omitempty"`
	CompletedRanges   []ByteRange `json:"completedRanges,omitempty"`
}

type Manager struct {
	mu            sync.RWMutex
	sessions      map[string]*session
	history       []TransferView
	bufPool       sync.Pool
	subscribers   map[chan string]struct{}
	subMu         sync.Mutex
	getDestDir    func() string
	isDiskSafeDir func(string) bool
}

func NewManager(getDestDir func() string) *Manager {
	return &Manager{
		sessions:    make(map[string]*session),
		subscribers: make(map[chan string]struct{}),
		getDestDir:  getDestDir,
		isDiskSafeDir: func(dir string) bool {
			safe, _ := disk.IsExternalOrExFAT(dir)
			return safe
		},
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
			!s.closing &&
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

	// 2. Scan disk for leftover .lanbeam-*.meta.json + .part (supports resuming across PC/app restart!)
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
		// Reconcile ranges with actual on-disk file size
		if len(meta.CompletedRanges) > 0 {
			var valid []ByteRange
			for _, r := range meta.CompletedRanges {
				if r.Start >= 0 && r.End <= st.Size() && r.End > r.Start {
					valid = mergeRanges(valid, r)
				}
			}
			meta.CompletedRanges = valid
			meta.ReceivedBytes = totalRangeBytes(valid)
		} else {
			meta.ReceivedBytes = st.Size()
			if st.Size() > 0 {
				meta.CompletedRanges = []ByteRange{{Start: 0, End: st.Size()}}
			}
		}

		f, err := os.OpenFile(partPath, os.O_RDWR, 0o644)
		if err != nil {
			continue
		}
		now := time.Now()
		safeDisk := m.isDiskSafeDir != nil && m.isDiskSafeDir(destDir)
		s := &session{
			meta:          meta,
			partPath:      partPath,
			metaPath:      metaPath,
			file:          f,
			status:        StatusReceiving,
			resumed:       meta.ReceivedBytes > 0,
			usbSafeMode:   safeDisk,
			stagedChunks:  make(map[int64][]byte),
			seqFlushedEnd: contiguousPrefixEnd(meta.CompletedRanges),
			startedAt:     now,
			windowStart:   now,
			lastMetaSave:  now,
			updatedAt:     now.UnixMilli(),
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
	safeDisk := m.isDiskSafeDir != nil && m.isDiskSafeDir(destDir)
	chunkSz := recommendChunkSize(req.FileSize, req.ChunkSize)
	maxStreams := defaultMaxStreams
	if safeDisk {
		if chunkSz > usbSafeChunkCap {
			chunkSz = usbSafeChunkCap
		}
		maxStreams = usbSafeMaxStreams
	}

	// Fast skip for folder resume: if destination already has exact same filename & byte size, skip immediately!
	if req.SkipExisting {
		existingPath := filepath.Join(destDir, safeName)
		if st, err := os.Stat(existingPath); err == nil && !st.IsDir() && st.Size() == req.FileSize {
			return &InitResponse{
				UploadID:          "",
				Offset:            req.FileSize,
				ChunkSize:         chunkSz,
				Resumed:           false,
				Skipped:           true,
				DestDir:           destDir,
				ParallelSupported: true,
				MaxStreams:        maxStreams,
				DiskSafeMode:      safeDisk,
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
		if len(existing.meta.CompletedRanges) == 0 {
			if st, err := os.Stat(existing.partPath); err == nil && st.Size() <= existing.meta.FileSize {
				existing.meta.ReceivedBytes = st.Size()
				if st.Size() > 0 {
					existing.meta.CompletedRanges = []ByteRange{{Start: 0, End: st.Size()}}
				}
			}
		} else {
			existing.meta.ReceivedBytes = totalRangeBytes(existing.meta.CompletedRanges)
		}
		existing.resumed = existing.meta.ReceivedBytes > 0
		if req.Parallel {
			existing.parallelUsed = true
		}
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
		rangesCopy := make([]ByteRange, len(existing.meta.CompletedRanges))
		copy(rangesCopy, existing.meta.CompletedRanges)
		seqOffset := contiguousPrefixEnd(existing.meta.CompletedRanges)
		useChunk := chunkSz
		if existing.meta.ChunkSize >= minChunkSize && existing.meta.ChunkSize <= maxChunkSize {
			useChunk = existing.meta.ChunkSize
		}
		resp := &InitResponse{
			UploadID:          existing.meta.ID,
			Offset:            seqOffset,
			ChunkSize:         useChunk,
			Resumed:           existing.resumed,
			DestDir:           destDir,
			ParallelSupported: true,
			MaxStreams:        maxStreams,
			DiskSafeMode:      existing.usbSafeMode,
			CompletedRanges:   rangesCopy,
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
		ChunkSize:     chunkSz,
		CreatedAt:     now.UnixMilli(),
		Source:        src,
	}
	saveMeta(metaPath, meta)

	s := &session{
		meta:          meta,
		partPath:      partPath,
		metaPath:      metaPath,
		file:          f,
		hasher:        sha256.New(),
		hashedBytes:   0,
		status:        StatusReceiving,
		parallelUsed:  req.Parallel,
		usbSafeMode:   safeDisk,
		stagedChunks:  make(map[int64][]byte),
		seqFlushedEnd: 0,
		startedAt:     now,
		windowStart:   now,
		lastMetaSave:  now,
		updatedAt:     now.UnixMilli(),
	}

	m.mu.Lock()
	m.sessions[id] = s
	m.mu.Unlock()

	m.broadcast("transfer", s.viewLocked())

	return &InitResponse{
		UploadID:          id,
		Offset:            0,
		ChunkSize:         chunkSz,
		Resumed:           false,
		DestDir:           destDir,
		ParallelSupported: true,
		MaxStreams:        maxStreams,
		DiskSafeMode:      safeDisk,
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

func (s *session) ensureOpenFileLocked() (*os.File, error) {
	if s.file != nil {
		return s.file, nil
	}
	f, err := os.OpenFile(s.partPath, os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	s.file = f
	return f, nil
}

// WriteChunk handles backward-compatible sequential chunk uploads with throttled metadata writes.
func (m *Manager) WriteChunk(id string, offset int64, body io.Reader, contentLength int64) (int64, error) {
	m.mu.RLock()
	s, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return 0, ErrNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.status != StatusReceiving || s.closing {
		return s.meta.ReceivedBytes, ErrNotFound
	}
	if _, err := s.ensureOpenFileLocked(); err != nil {
		return s.meta.ReceivedBytes, fmt.Errorf("reopen part file: %w", err)
	}

	curEnd := contiguousPrefixEnd(s.meta.CompletedRanges)
	if len(s.meta.CompletedRanges) == 0 {
		curEnd = s.meta.ReceivedBytes
	}

	// Idempotent duplicate chunk handling (e.g. client retried after response got lost)
	if offset < curEnd {
		if contentLength > 0 && offset+contentLength <= curEnd {
			_, _ = io.Copy(io.Discard, body)
			return s.meta.ReceivedBytes, nil
		}
		return s.meta.ReceivedBytes, &OffsetMismatchError{Expected: curEnd, Got: offset}
	}
	if offset > curEnd {
		return s.meta.ReceivedBytes, &OffsetMismatchError{Expected: curEnd, Got: offset}
	}

	if _, err := s.file.Seek(offset, io.SeekStart); err != nil {
		return s.meta.ReceivedBytes, fmt.Errorf("seek: %w", err)
	}

	bufPtr := m.bufPool.Get().(*[]byte)
	buf := *bufPtr
	defer m.bufPool.Put(bufPtr)

	chunkStart := offset
	curPos := offset
	for {
		nr, rerr := body.Read(buf)
		if nr > 0 {
			nw, werr := s.file.Write(buf[:nr])
			if nw > 0 {
				if s.hasher != nil && s.hashedBytes == curPos {
					_, _ = s.hasher.Write(buf[:nw])
					s.hashedBytes += int64(nw)
				}
				curPos += int64(nw)
				s.meta.CompletedRanges = mergeRanges(s.meta.CompletedRanges, ByteRange{Start: chunkStart, End: curPos})
				s.meta.ReceivedBytes = totalRangeBytes(s.meta.CompletedRanges)
				s.windowBytes += int64(nw)
			}
			if werr != nil {
				// Close potentially invalidated USB/exFAT handle so the next client retry auto-reopens cleanly!
				if s.file != nil {
					_ = s.file.Close()
					s.file = nil
				}
				s.errMsg = werr.Error()
				saveMeta(s.metaPath, s.meta)
				s.lastMetaSave = time.Now()
				m.broadcast("transfer", s.viewLocked())
				return s.meta.ReceivedBytes, fmt.Errorf("write chunk: %w", werr)
			}
			if nw != nr {
				return s.meta.ReceivedBytes, io.ErrShortWrite
			}
			now := time.Now()
			if now.Sub(s.lastEmitAt) >= 150*time.Millisecond {
				elapsed := now.Sub(s.windowStart).Seconds()
				if elapsed >= 0.35 {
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
			// Network dropped mid-chunk! Persist exact range written so client resumes cleanly.
			saveMeta(s.metaPath, s.meta)
			s.lastMetaSave = time.Now()
			s.updatedAt = time.Now().UnixMilli()
			m.broadcast("transfer", s.viewLocked())
			return s.meta.ReceivedBytes, rerr
		}
	}

	if curPos > s.meta.FileSize {
		_ = s.file.Truncate(s.meta.FileSize)
		s.meta.CompletedRanges = []ByteRange{{Start: 0, End: s.meta.FileSize}}
		s.meta.ReceivedBytes = s.meta.FileSize
	}

	now := time.Now()
	elapsed := now.Sub(s.windowStart).Seconds()
	if elapsed >= 0.1 && s.windowBytes > 0 {
		s.speedBps = int64(float64(s.windowBytes) / elapsed)
	}
	s.updatedAt = now.UnixMilli()
	s.errMsg = ""
	if now.Sub(s.lastMetaSave) >= metaSaveInterval || s.meta.ReceivedBytes >= s.meta.FileSize {
		saveMeta(s.metaPath, s.meta)
		s.lastMetaSave = now
	}
	m.broadcast("transfer", s.viewLocked())
	return s.meta.ReceivedBytes, nil
}

// WriteChunkParallel accepts concurrent non-overlapping chunk uploads at arbitrary offsets using lock-free WriteAt.
// Multiple TCP streams for the same file write simultaneously without blocking each other on s.mu.
func (m *Manager) WriteChunkParallel(id string, offset int64, body io.Reader, contentLength int64) (int64, error) {
	m.mu.RLock()
	s, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return 0, ErrNotFound
	}

	s.mu.Lock()
	if s.status != StatusReceiving || s.closing {
		rec := s.meta.ReceivedBytes
		s.mu.Unlock()
		return rec, ErrNotFound
	}
	fileSize := s.meta.FileSize
	if offset < 0 || offset > fileSize || (contentLength > 0 && offset+contentLength > fileSize) {
		rec := s.meta.ReceivedBytes
		s.mu.Unlock()
		return rec, fmt.Errorf("%w: offset=%d len=%d fileSize=%d", ErrInvalidRange, offset, contentLength, fileSize)
	}
	s.parallelUsed = true
	usbSafe := s.usbSafeMode
	if usbSafe {
		s.activeWrites.Add(1)
		s.mu.Unlock()
		defer s.activeWrites.Done()
		return m.writeChunkUSBSafe(s, offset, body, contentLength, fileSize)
	}
	file, openErr := s.ensureOpenFileLocked()
	if openErr != nil {
		rec := s.meta.ReceivedBytes
		s.mu.Unlock()
		return rec, fmt.Errorf("reopen part file: %w", openErr)
	}
	// In direct random WriteAt mode, streaming sequential hash is bypassed and verified cleanly on CompleteUpload
	s.hasher = nil
	s.activeWrites.Add(1)
	s.mu.Unlock()
	defer s.activeWrites.Done()

	bufPtr := m.bufPool.Get().(*[]byte)
	buf := *bufPtr
	defer m.bufPool.Put(bufPtr)

	chunkStart := offset
	curPos := offset
	var unreportedBytes int64
	lastLocalReport := time.Now()

	for {
		nr, rerr := body.Read(buf)
		if nr > 0 {
			// Guard against client sending more bytes than declared FileSize
			maxAllowed := fileSize - curPos
			if maxAllowed <= 0 {
				_, _ = io.Copy(io.Discard, body)
				break
			}
			toWrite := nr
			if int64(toWrite) > maxAllowed {
				toWrite = int(maxAllowed)
			}
			nw, werr := file.WriteAt(buf[:toWrite], curPos)
			if nw > 0 {
				curPos += int64(nw)
				unreportedBytes += int64(nw)
			}
			if werr != nil {
				s.mu.Lock()
				if curPos > chunkStart {
					s.meta.CompletedRanges = mergeRanges(s.meta.CompletedRanges, ByteRange{Start: chunkStart, End: curPos})
					s.meta.ReceivedBytes = totalRangeBytes(s.meta.CompletedRanges)
				}
				// Drop invalidated USB/exFAT handle if still pointing to the failed handle so retry reopens cleanly
				if s.file == file {
					_ = s.file.Close()
					s.file = nil
				}
				s.errMsg = werr.Error()
				saveMeta(s.metaPath, s.meta)
				s.lastMetaSave = time.Now()
				rec := s.meta.ReceivedBytes
				v := s.viewLocked()
				s.mu.Unlock()
				m.broadcast("transfer", v)
				return rec, fmt.Errorf("writeAt chunk: %w", werr)
			}
			if nw != toWrite {
				return s.currentReceivedBytes(), io.ErrShortWrite
			}
			now := time.Now()
			if now.Sub(lastLocalReport) >= 180*time.Millisecond && unreportedBytes > 0 {
				lastLocalReport = now
				s.mu.Lock()
				s.meta.CompletedRanges = mergeRanges(s.meta.CompletedRanges, ByteRange{Start: chunkStart, End: curPos})
				s.meta.ReceivedBytes = totalRangeBytes(s.meta.CompletedRanges)
				s.windowBytes += unreportedBytes
				unreportedBytes = 0
				if now.Sub(s.lastEmitAt) >= 150*time.Millisecond {
					elapsed := now.Sub(s.windowStart).Seconds()
					if elapsed >= 0.35 {
						s.speedBps = int64(float64(s.windowBytes) / elapsed)
						if elapsed >= 1.5 {
							s.windowStart = now
							s.windowBytes = 0
						}
					}
					s.updatedAt = now.UnixMilli()
					s.lastEmitAt = now
					v := s.viewLocked()
					s.mu.Unlock()
					m.broadcast("transfer", v)
				} else {
					s.mu.Unlock()
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			s.mu.Lock()
			if curPos > chunkStart {
				s.meta.CompletedRanges = mergeRanges(s.meta.CompletedRanges, ByteRange{Start: chunkStart, End: curPos})
				s.meta.ReceivedBytes = totalRangeBytes(s.meta.CompletedRanges)
			}
			s.windowBytes += unreportedBytes
			saveMeta(s.metaPath, s.meta)
			s.lastMetaSave = time.Now()
			s.updatedAt = time.Now().UnixMilli()
			rec := s.meta.ReceivedBytes
			v := s.viewLocked()
			s.mu.Unlock()
			m.broadcast("transfer", v)
			return rec, rerr
		}
	}

	now := time.Now()
	s.mu.Lock()
	if curPos > chunkStart {
		s.meta.CompletedRanges = mergeRanges(s.meta.CompletedRanges, ByteRange{Start: chunkStart, End: curPos})
		s.meta.ReceivedBytes = totalRangeBytes(s.meta.CompletedRanges)
	}
	s.windowBytes += unreportedBytes
	elapsed := now.Sub(s.windowStart).Seconds()
	if elapsed >= 0.1 && s.windowBytes > 0 {
		s.speedBps = int64(float64(s.windowBytes) / elapsed)
		if elapsed >= 1.5 {
			s.windowStart = now
			s.windowBytes = 0
		}
	}
	s.updatedAt = now.UnixMilli()
	s.errMsg = ""
	if now.Sub(s.lastMetaSave) >= metaSaveInterval || s.meta.ReceivedBytes >= s.meta.FileSize {
		saveMeta(s.metaPath, s.meta)
		s.lastMetaSave = now
	}
	rec := s.meta.ReceivedBytes
	v := s.viewLocked()
	s.mu.Unlock()
	m.broadcast("transfer", v)
	return rec, nil
}

// writeChunkUSBSafe receives parallel network streams into RAM at full speed, then serializes
// ordered sequential writes (0 -> End) to exFAT/USB HDDs to eliminate exFAT zero-fill amplification
// and HDD random-seek USB power spikes.
func (m *Manager) writeChunkUSBSafe(s *session, offset int64, body io.Reader, contentLength int64, fileSize int64) (int64, error) {
	maxAllowed := fileSize - offset
	if maxAllowed <= 0 {
		_, _ = io.Copy(io.Discard, body)
		return s.currentReceivedBytes(), nil
	}

	initCap := 0
	if contentLength > 0 && contentLength <= maxChunkSize {
		initCap = int(minInt64(contentLength, maxAllowed))
	}
	var chunkBuf bytes.Buffer
	if initCap > 0 {
		chunkBuf.Grow(initCap)
	}

	bufPtr := m.bufPool.Get().(*[]byte)
	buf := *bufPtr
	defer m.bufPool.Put(bufPtr)

	var totalRead int64
	var unreportedBytes int64
	lastLocalReport := time.Now()

	for {
		nr, rerr := body.Read(buf)
		if nr > 0 {
			rem := maxAllowed - totalRead
			if rem <= 0 {
				_, _ = io.Copy(io.Discard, body)
				break
			}
			take := nr
			if int64(take) > rem {
				take = int(rem)
			}
			chunkBuf.Write(buf[:take])
			totalRead += int64(take)
			unreportedBytes += int64(take)

			now := time.Now()
			if now.Sub(lastLocalReport) >= 180*time.Millisecond && unreportedBytes > 0 {
				lastLocalReport = now
				s.mu.Lock()
				s.windowBytes += unreportedBytes
				unreportedBytes = 0
				if now.Sub(s.lastEmitAt) >= 150*time.Millisecond {
					elapsed := now.Sub(s.windowStart).Seconds()
					if elapsed >= 0.35 {
						s.speedBps = int64(float64(s.windowBytes) / elapsed)
						if elapsed >= 1.5 {
							s.windowStart = now
							s.windowBytes = 0
						}
					}
					s.updatedAt = now.UnixMilli()
					s.lastEmitAt = now
					v := s.viewLocked()
					s.mu.Unlock()
					m.broadcast("transfer", v)
				} else {
					s.mu.Unlock()
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			// Network dropped mid-chunk: discard partial unverified RAM buffer so client retries cleanly
			return s.currentReceivedBytes(), rerr
		}
	}

	data := chunkBuf.Bytes()
	if len(data) == 0 {
		return s.currentReceivedBytes(), nil
	}

	// Serialize all physical disk writes on exFAT/USB through diskWriteMu (never hold s.mu across WriteAt)
	s.diskWriteMu.Lock()
	defer s.diskWriteMu.Unlock()

	s.mu.Lock()
	if s.status != StatusReceiving || s.closing {
		rec := s.meta.ReceivedBytes
		s.mu.Unlock()
		return rec, ErrNotFound
	}
	if s.stagedChunks == nil {
		s.stagedChunks = make(map[int64][]byte)
	}
	if prev, exists := s.stagedChunks[offset]; exists {
		s.stagedBytes -= int64(len(prev))
	}
	s.stagedChunks[offset] = data
	s.stagedBytes += int64(len(data))
	s.windowBytes += unreportedBytes
	s.mu.Unlock()

	if err := m.flushStagedDiskLocked(s, false); err != nil {
		return s.currentReceivedBytes(), err
	}

	now := time.Now()
	s.mu.Lock()
	// Report combined progress (flushed on disk + safely staged in RAM) so UI progress stays smooth
	combinedRanges := make([]ByteRange, len(s.meta.CompletedRanges))
	copy(combinedRanges, s.meta.CompletedRanges)
	for off, b := range s.stagedChunks {
		combinedRanges = mergeRanges(combinedRanges, ByteRange{Start: off, End: off + int64(len(b))})
	}
	s.meta.ReceivedBytes = totalRangeBytes(combinedRanges)
	elapsed := now.Sub(s.windowStart).Seconds()
	if elapsed >= 0.1 && s.windowBytes > 0 {
		s.speedBps = int64(float64(s.windowBytes) / elapsed)
		if elapsed >= 1.5 {
			s.windowStart = now
			s.windowBytes = 0
		}
	}
	s.updatedAt = now.UnixMilli()
	s.errMsg = ""
	if now.Sub(s.lastMetaSave) >= metaSaveInterval || isRangesComplete(s.meta.CompletedRanges, s.meta.FileSize) {
		saveMeta(s.metaPath, s.meta)
		s.lastMetaSave = now
	}
	rec := s.meta.ReceivedBytes
	v := s.viewLocked()
	s.mu.Unlock()
	m.broadcast("transfer", v)
	return rec, nil
}

// flushStagedDiskLocked must be called with s.diskWriteMu held (and s.mu NOT held).
// It drains all contiguous chunks starting at s.seqFlushedEnd sequentially to disk, and only flushes
// out-of-order chunks if staged RAM exceeds usbSafeMaxStaged or forceAll is true.
func (m *Manager) flushStagedDiskLocked(s *session, forceAll bool) error {
	for {
		s.mu.Lock()
		var targetOff int64 = -1
		var chunk []byte
		isSequential := false

		if b, ok := s.stagedChunks[s.seqFlushedEnd]; ok {
			targetOff = s.seqFlushedEnd
			chunk = b
			isSequential = true
		} else if len(s.stagedChunks) > 0 && (forceAll || s.stagedBytes > usbSafeMaxStaged) {
			// Pick lowest offset to minimize exFAT hole expansion while bounding RAM
			for off := range s.stagedChunks {
				if targetOff == -1 || off < targetOff {
					targetOff = off
				}
			}
			chunk = s.stagedChunks[targetOff]
		}

		if targetOff == -1 {
			s.mu.Unlock()
			return nil
		}

		file, openErr := s.ensureOpenFileLocked()
		if openErr != nil {
			s.errMsg = openErr.Error()
			s.mu.Unlock()
			return fmt.Errorf("reopen part file: %w", openErr)
		}
		delete(s.stagedChunks, targetOff)
		s.stagedBytes -= int64(len(chunk))
		s.mu.Unlock()

		// Physical disk write outside s.mu (still serialized by s.diskWriteMu)
		nw, werr := file.WriteAt(chunk, targetOff)
		if werr != nil || nw != len(chunk) {
			if werr == nil {
				werr = io.ErrShortWrite
			}
			s.mu.Lock()
			if s.file == file {
				_ = s.file.Close()
				s.file = nil
			}
			s.errMsg = werr.Error()
			saveMeta(s.metaPath, s.meta)
			s.lastMetaSave = time.Now()
			v := s.viewLocked()
			s.mu.Unlock()
			m.broadcast("transfer", v)
			return fmt.Errorf("usb-safe writeAt: %w", werr)
		}

		s.mu.Lock()
		s.meta.CompletedRanges = mergeRanges(s.meta.CompletedRanges, ByteRange{Start: targetOff, End: targetOff + int64(nw)})
		if isSequential {
			if s.hasher != nil && s.hashedBytes == targetOff {
				_, _ = s.hasher.Write(chunk[:nw])
				s.hashedBytes += int64(nw)
			}
			s.seqFlushedEnd = contiguousPrefixEnd(s.meta.CompletedRanges)
		} else {
			// Out-of-order safety-valve flush: fall back to full streaming SHA-256 on CompleteUpload
			s.hasher = nil
			s.seqFlushedEnd = contiguousPrefixEnd(s.meta.CompletedRanges)
		}
		s.meta.ReceivedBytes = totalRangeBytes(s.meta.CompletedRanges)
		s.mu.Unlock()
	}
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func (s *session) currentReceivedBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta.ReceivedBytes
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
	// Mark closing temporarily while waiting for any in-flight parallel WriteAt calls to finish
	s.closing = true
	s.mu.Unlock()
	s.activeWrites.Wait()

	// Drain any remaining USB-safe staged RAM chunks to disk before verifying completeness & SHA-256
	s.diskWriteMu.Lock()
	flushErr := m.flushStagedDiskLocked(s, true)
	s.diskWriteMu.Unlock()
	if flushErr != nil {
		s.mu.Lock()
		s.closing = false
		s.mu.Unlock()
		return nil, flushErr
	}

	s.mu.Lock()
	if s.status == StatusCompleted {
		v := s.viewLocked()
		s.mu.Unlock()
		return &v, nil
	}
	completeByRanges := isRangesComplete(s.meta.CompletedRanges, s.meta.FileSize)
	if s.meta.ReceivedBytes != s.meta.FileSize || !completeByRanges {
		got := s.meta.ReceivedBytes
		want := s.meta.FileSize
		s.closing = false // allow client to upload missing ranges and retry complete
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: got %d of %d bytes", ErrIncompleteFile, got, want)
	}

	// Compute/finalize SHA-256 (streaming read of .part for parallel/resumed uploads)
	var actualSHA256 string
	if s.hasher != nil && s.hashedBytes == s.meta.FileSize {
		actualSHA256 = hex.EncodeToString(s.hasher.Sum(nil))
	} else if s.file != nil {
		if _, err := s.file.Seek(0, io.SeekStart); err == nil {
			h := sha256.New()
			bufPtr := m.bufPool.Get().(*[]byte)
			_, copyErr := io.CopyBuffer(h, io.LimitReader(s.file, s.meta.FileSize), *bufPtr)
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
			s.closing = false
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
		s.errMsg = fmt.Sprintf("rename failed: %v", err)
		s.closing = false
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
	s.closing = true
	s.mu.Unlock()
	s.activeWrites.Wait()

	s.mu.Lock()
	s.stagedChunks = nil
	s.stagedBytes = 0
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
	list := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		list = append(list, s)
	}
	m.mu.Unlock()

	for _, s := range list {
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		s.activeWrites.Wait()

		s.diskWriteMu.Lock()
		_ = m.flushStagedDiskLocked(s, true)
		s.diskWriteMu.Unlock()

		s.mu.Lock()
		s.stagedChunks = nil
		s.stagedBytes = 0
		if s.file != nil {
			_ = s.file.Close()
			s.file = nil
		}
		saveMeta(s.metaPath, s.meta)
		s.mu.Unlock()
	}
}
