package main

import (
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"
)

type boundaryFile struct {
	Read  int64 `json:"read"`
	Write int64 `json:"write"`
}

type boundaryStore struct {
	path     string
	fallback int64

	mu       sync.RWMutex
	read     int64
	write    int64
	modTime  time.Time
	size     int64
	warnMu   sync.Mutex
	lastWarn time.Time
}

func newBoundaryStore(path string, fallback int64) *boundaryStore {
	b := &boundaryStore{path: path, fallback: fallback, read: fallback, write: fallback}
	b.reload(true)
	return b
}

func (b *boundaryStore) get() (int64, int64) {
	b.reload(false)
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.read, b.write
}

func (b *boundaryStore) getRead() int64 {
	r, _ := b.get()
	return r
}

func (b *boundaryStore) reload(force bool) {
	st, err := os.Stat(b.path)
	if err != nil {
		b.warn(err)
		return
	}
	b.mu.RLock()
	unchanged := !force && st.ModTime().Equal(b.modTime) && st.Size() == b.size
	b.mu.RUnlock()
	if unchanged {
		return
	}
	data, err := os.ReadFile(b.path)
	if err != nil {
		b.warn(err)
		return
	}
	var bf boundaryFile
	if err := json.Unmarshal(data, &bf); err != nil {
		b.warn(err)
		return
	}
	if bf.Read <= 0 || bf.Write <= 0 {
		b.warn(errInvalidBoundary)
		return
	}
	if bf.Write < bf.Read {
		b.warn(errWriteBelowRead)
		return
	}
	b.mu.Lock()
	b.read, b.write = bf.Read, bf.Write
	b.modTime, b.size = st.ModTime(), st.Size()
	b.mu.Unlock()
}

var (
	errInvalidBoundary = &boundaryError{"boundary must contain positive read/write unix timestamps"}
	errWriteBelowRead  = &boundaryError{"write floor is below read boundary"}
)

type boundaryError struct{ s string }

func (e *boundaryError) Error() string { return e.s }

func (b *boundaryStore) warn(err error) {
	now := time.Now()
	b.warnMu.Lock()
	if now.Sub(b.lastWarn) < time.Minute {
		b.warnMu.Unlock()
		return
	}
	b.lastWarn = now
	b.warnMu.Unlock()
	b.mu.RLock()
	r, w := b.read, b.write
	b.mu.RUnlock()
	log.Printf("boundary: %v (using read=%d write=%d)", err, r, w)
}
