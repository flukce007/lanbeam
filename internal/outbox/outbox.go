package outbox

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"lanbeam/internal/disk"
)

type DeleteFilter struct {
	ExcludeExtensions []string `json:"excludeExtensions"`
	IncludeExtensions []string `json:"includeExtensions"`
	ExcludeKeywords   []string `json:"excludeKeywords"`
	MinSizeMB         int64    `json:"minSizeMB"`
}

type Settings struct {
	DeleteAfterSend        bool         `json:"deleteAfterSend"`
	AllowPermanentFallback bool         `json:"allowPermanentFallback"`
	Filter                 DeleteFilter `json:"filter"`
}

type Item struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Path          string            `json:"path"`
	Size          int64             `json:"size"`
	ModTime       int64             `json:"modTime"`
	AddedAt       int64             `json:"addedAt"`
	KeepProtected bool              `json:"keepProtected"`
	DownloadCount int               `json:"downloadCount"`
	Status        string            `json:"status"` // ready | downloaded | trashed | deleted_permanently | trash_full_pending | kept_filtered
	StatusNote    string            `json:"statusNote,omitempty"`
	SHA256        string            `json:"sha256,omitempty"`
	RecycleCheck  *disk.RecycleCheck `json:"recycleCheck,omitempty"`
	FilterBlocked bool              `json:"filterBlocked,omitempty"`
	FilterReason  string            `json:"filterReason,omitempty"`
}

type ConfirmResult struct {
	Item       Item              `json:"item"`
	Verified   bool              `json:"verified"`
	Action     string            `json:"action"` // kept | kept_filtered | trashed | deleted_permanently | trash_full_pending
	Note       string            `json:"note"`
	Recycle    *disk.RecycleCheck `json:"recycle,omitempty"`
}

type Store struct {
	mu       sync.RWMutex
	items    map[string]Item
	settings Settings
	onChange func()
}

func NewStore() *Store {
	return &Store{
		items: make(map[string]Item),
		settings: Settings{
			DeleteAfterSend:        false,
			AllowPermanentFallback: false,
			Filter: DeleteFilter{
				ExcludeExtensions: []string{},
				IncludeExtensions: []string{},
				ExcludeKeywords:   []string{},
				MinSizeMB:         0,
			},
		},
	}
}

func (s *Store) SetOnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

func (s *Store) notifyChange() {
	s.mu.RLock()
	fn := s.onChange
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func normalizeList(in []string, stripDot bool) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{})
	for _, raw := range in {
		v := strings.ToLower(strings.TrimSpace(raw))
		if stripDot {
			v = strings.TrimPrefix(v, ".")
		}
		if v == "" {
			continue
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

func (s *Store) GetSettings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings
}

func (s *Store) UpdateSettings(st Settings) Settings {
	st.Filter.ExcludeExtensions = normalizeList(st.Filter.ExcludeExtensions, true)
	st.Filter.IncludeExtensions = normalizeList(st.Filter.IncludeExtensions, true)
	st.Filter.ExcludeKeywords = normalizeList(st.Filter.ExcludeKeywords, false)
	if st.Filter.MinSizeMB < 0 {
		st.Filter.MinSizeMB = 0
	}
	s.mu.Lock()
	s.settings = st
	s.mu.Unlock()
	s.notifyChange()
	return st
}

// ShouldDelete evaluates per-item protection and DeleteFilter rules.
func (f DeleteFilter) Check(fileName string, sizeBytes int64, keepProtected bool) (allow bool, reason string) {
	if keepProtected {
		return false, "ล็อกเก็บไว้ไม่ลบ (รายไฟล์)"
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(fileName), "."))
	lowerName := strings.ToLower(fileName)

	for _, ex := range f.ExcludeExtensions {
		if ext == ex {
			return false, fmt.Sprintf("ติดฟิลเตอร์ยกเว้นนามสกุล .%s", ex)
		}
	}
	if len(f.IncludeExtensions) > 0 {
		matched := false
		for _, inc := range f.IncludeExtensions {
			if ext == inc {
				matched = true
				break
			}
		}
		if !matched {
			return false, fmt.Sprintf("ไม่อยู่ในนามสกุลที่อนุญาตให้ลบ (.%s)", ext)
		}
	}
	for _, kw := range f.ExcludeKeywords {
		if kw != "" && strings.Contains(lowerName, kw) {
			return false, fmt.Sprintf("ติดฟิลเตอร์คำว่า \"%s\"", kw)
		}
	}
	if f.MinSizeMB > 0 {
		minBytes := f.MinSizeMB * 1024 * 1024
		if sizeBytes < minBytes {
			return false, fmt.Sprintf("ขนาดเล็กกว่าเกณฑ์ขั้นต่ำ %d MB", f.MinSizeMB)
		}
	}
	return true, ""
}

func (s *Store) AddFile(path string) (Item, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Item{}, err
	}
	if st.IsDir() {
		return Item{}, os.ErrInvalid
	}
	chk := disk.CheckRecycleBinCapacity(path, st.Size())
	item := Item{
		ID:           newID(),
		Name:         filepath.Base(path),
		Path:         path,
		Size:         st.Size(),
		ModTime:      st.ModTime().UnixMilli(),
		AddedAt:      time.Now().UnixMilli(),
		Status:       "ready",
		RecycleCheck: &chk,
	}
	s.mu.Lock()
	s.items[item.ID] = item
	s.mu.Unlock()
	s.notifyChange()
	return item, nil
}

func (s *Store) Get(id string) (Item, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	it, ok := s.items[id]
	return it, ok
}

func (s *Store) Remove(id string) {
	s.mu.Lock()
	delete(s.items, id)
	s.mu.Unlock()
	s.notifyChange()
}

func (s *Store) ToggleKeepProtected(id string) (Item, error) {
	s.mu.Lock()
	it, ok := s.items[id]
	if !ok {
		s.mu.Unlock()
		return Item{}, os.ErrNotExist
	}
	it.KeepProtected = !it.KeepProtected
	s.items[id] = it
	s.mu.Unlock()
	s.notifyChange()
	return it, nil
}

func (s *Store) ComputeSHA256(id string) (Item, error) {
	s.mu.RLock()
	it, ok := s.items[id]
	s.mu.RUnlock()
	if !ok {
		return Item{}, os.ErrNotExist
	}
	st, err := os.Stat(it.Path)
	if err != nil {
		return it, err
	}
	if it.SHA256 != "" && it.Size == st.Size() && it.ModTime == st.ModTime().UnixMilli() {
		return it, nil
	}

	f, err := os.Open(it.Path)
	if err != nil {
		return it, err
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return it, err
	}
	sumHex := hex.EncodeToString(h.Sum(nil))

	s.mu.Lock()
	if cur, exists := s.items[id]; exists {
		cur.SHA256 = sumHex
		cur.Size = st.Size()
		cur.ModTime = st.ModTime().UnixMilli()
		s.items[id] = cur
		it = cur
	}
	s.mu.Unlock()
	return it, nil
}

// ConfirmDownloaded verifies the downloaded byte size and SHA-256 from the phone,
// then moves the PC source file to Windows Recycle Bin if DeleteAfterSend is enabled and allowed by filter.
func (s *Store) ConfirmDownloaded(id string, receivedBytes int64, clientSHA256 string) (*ConfirmResult, error) {
	it, err := s.ComputeSHA256(id)
	if err != nil {
		return nil, err
	}
	if receivedBytes != it.Size {
		return nil, fmt.Errorf("size mismatch: phone got %d, PC has %d", receivedBytes, it.Size)
	}
	clientHashClean := strings.ToLower(strings.TrimSpace(clientSHA256))
	if clientHashClean != "" && clientHashClean != it.SHA256 {
		return nil, errors.New("sha256 checksum mismatch between PC and phone")
	}

	s.mu.Lock()
	cur, ok := s.items[id]
	if !ok {
		s.mu.Unlock()
		return nil, os.ErrNotExist
	}
	cur.DownloadCount++
	cur.SHA256 = it.SHA256
	settings := s.settings
	s.items[id] = cur
	s.mu.Unlock()

	if !settings.DeleteAfterSend {
		s.updateItemStatus(id, "downloaded", "ส่งไปมือถือแล้ว (เก็บต้นทางไว้)", nil)
		updated, _ := s.Get(id)
		return &ConfirmResult{Item: updated, Verified: true, Action: "kept", Note: "โหมดส่งแล้วลบปิดอยู่ — เก็บไฟล์ต้นทางไว้"}, nil
	}

	allowDel, reason := settings.Filter.Check(cur.Name, cur.Size, cur.KeepProtected)
	if !allowDel {
		s.updateItemStatus(id, "kept_filtered", reason, nil)
		updated, _ := s.Get(id)
		return &ConfirmResult{Item: updated, Verified: true, Action: "kept_filtered", Note: reason}, nil
	}

	chk := disk.CheckRecycleBinCapacity(cur.Path, cur.Size)
	if chk.CanRecycle {
		if err := disk.MoveToRecycleBin(cur.Path); err != nil {
			chk.CanRecycle = false
			chk.Reason = err.Error()
		} else {
			s.updateItemStatus(id, "trashed", "ย้ายต้นทางลงถังขยะ Windows แล้ว", &chk)
			updated, _ := s.Get(id)
			return &ConfirmResult{Item: updated, Verified: true, Action: "trashed", Note: "ย้ายต้นทางลงถังขยะ Windows แล้ว", Recycle: &chk}, nil
		}
	}

	// Recycle Bin is full or unsupported for this drive
	if settings.AllowPermanentFallback {
		if err := disk.DeletePermanently(cur.Path); err != nil {
			return nil, fmt.Errorf("permanent delete failed: %w", err)
		}
		s.updateItemStatus(id, "deleted_permanently", "ลบถาวรแล้ว (ถังขยะเต็ม/ไม่รองรับ — ยอมรับความเสี่ยงแล้ว)", &chk)
		updated, _ := s.Get(id)
		return &ConfirmResult{Item: updated, Verified: true, Action: "deleted_permanently", Note: "ลบถาวรแล้วตามที่ยอมรับความเสี่ยง", Recycle: &chk}, nil
	}

	// Do NOT delete without explicit risk consent! Mark pending so user can confirm on PC.
	note := chk.Reason
	if note == "" {
		note = "ถังขยะ Windows เต็มหรือไม่รองรับไดรฟ์นี้ — รอยืนยันลบถาวร"
	}
	s.updateItemStatus(id, "trash_full_pending", note, &chk)
	updated, _ := s.Get(id)
	return &ConfirmResult{Item: updated, Verified: true, Action: "trash_full_pending", Note: note, Recycle: &chk}, nil
}

// ConfirmPermanentDelete permanently deletes a file that is waiting in trash_full_pending state.
func (s *Store) ConfirmPermanentDelete(id string) (Item, error) {
	s.mu.RLock()
	it, ok := s.items[id]
	s.mu.RUnlock()
	if !ok {
		return Item{}, os.ErrNotExist
	}
	if it.Status != "trash_full_pending" && it.DownloadCount == 0 {
		return it, errors.New("ไฟล์นี้ยังไม่ได้ยืนยันการส่งไปมือถือ")
	}
	if err := disk.DeletePermanently(it.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return it, err
	}
	s.updateItemStatus(id, "deleted_permanently", "ผู้ใช้ยอมรับความเสี่ยงและลบถาวรแล้ว", it.RecycleCheck)
	updated, _ := s.Get(id)
	return updated, nil
}

// KeepPendingFile clears the trash_full_pending state and keeps the source file intact.
func (s *Store) KeepPendingFile(id string) (Item, error) {
	s.mu.RLock()
	it, ok := s.items[id]
	s.mu.RUnlock()
	if !ok {
		return Item{}, os.ErrNotExist
	}
	s.updateItemStatus(id, "downloaded", "ผู้ใช้เลือกเก็บไฟล์ต้นทางไว้ (ไม่ลบถาวร)", it.RecycleCheck)
	updated, _ := s.Get(id)
	return updated, nil
}

func (s *Store) updateItemStatus(id, status, note string, chk *disk.RecycleCheck) {
	s.mu.Lock()
	if cur, ok := s.items[id]; ok {
		cur.Status = status
		cur.StatusNote = note
		if chk != nil {
			cur.RecycleCheck = chk
		}
		s.items[id] = cur
	}
	s.mu.Unlock()
	s.notifyChange()
}

func (s *Store) List() []Item {
	s.mu.RLock()
	settings := s.settings
	raw := make([]Item, 0, len(s.items))
	for _, it := range s.items {
		raw = append(raw, it)
	}
	s.mu.RUnlock()

	out := make([]Item, 0, len(raw))
	for _, it := range raw {
		if it.Status == "trashed" || it.Status == "deleted_permanently" {
			out = append(out, it)
			continue
		}
		if st, err := os.Stat(it.Path); err == nil {
			it.Size = st.Size()
			chk := disk.CheckRecycleBinCapacity(it.Path, st.Size())
			it.RecycleCheck = &chk
			allow, reason := settings.Filter.Check(it.Name, st.Size(), it.KeepProtected)
			it.FilterBlocked = !allow
			it.FilterReason = reason
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].AddedAt > out[j].AddedAt
	})
	return out
}
