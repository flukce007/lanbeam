package outbox

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type Item struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	AddedAt int64  `json:"addedAt"`
}

type Store struct {
	mu    sync.RWMutex
	items map[string]Item
}

func NewStore() *Store {
	return &Store{items: make(map[string]Item)}
}

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Store) AddFile(path string) (Item, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Item{}, err
	}
	if st.IsDir() {
		return Item{}, os.ErrInvalid
	}
	item := Item{
		ID:      newID(),
		Name:    filepath.Base(path),
		Path:    path,
		Size:    st.Size(),
		AddedAt: time.Now().UnixMilli(),
	}
	s.mu.Lock()
	s.items[item.ID] = item
	s.mu.Unlock()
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
}

func (s *Store) List() []Item {
	s.mu.RLock()
	out := make([]Item, 0, len(s.items))
	for _, it := range s.items {
		if st, err := os.Stat(it.Path); err == nil {
			it.Size = st.Size()
			out = append(out, it)
		}
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return out[i].AddedAt > out[j].AddedAt
	})
	return out
}
