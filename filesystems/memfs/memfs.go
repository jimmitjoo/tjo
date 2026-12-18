// Package memfs is a filesystems.FS in memory, for tests: what the code under
// test uploaded can be read back with File and Keys, and nothing touches disk
// or the network. Keys follow the same rule as S3, MinIO and localfs:
// Put(fileName, folder) stores folder/<base name>.
package memfs

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jimmitjoo/tjo/filesystems"
)

// FS holds files by key.
type FS struct {
	mu    sync.Mutex
	files map[string][]byte
	times map[string]time.Time
}

// New returns an empty FS.
func New() *FS {
	return &FS{files: map[string][]byte{}, times: map[string]time.Time{}}
}

func (m *FS) Put(ctx context.Context, fileName, folder string) error {
	b, err := os.ReadFile(fileName)
	if err != nil {
		return err
	}
	key := strings.TrimPrefix(path.Join(folder, filepath.Base(fileName)), "/")
	m.mu.Lock()
	m.files[key], m.times[key] = b, time.Now()
	m.mu.Unlock()
	return nil
}

// PutExclusive stores fileName under folder only when the destination key does
// not already exist, returning fs.ErrExist otherwise.
func (m *FS) PutExclusive(ctx context.Context, fileName, folder string) error {
	b, err := os.ReadFile(fileName)
	if err != nil {
		return err
	}
	key := strings.TrimPrefix(path.Join(folder, filepath.Base(fileName)), "/")
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.files[key]; exists {
		return fmt.Errorf("memfs: %s: %w", key, fs.ErrExist)
	}
	m.files[key], m.times[key] = b, time.Now()
	return nil
}

func (m *FS) Get(ctx context.Context, destination string, items ...string) error {
	for _, key := range items {
		b := m.File(key)
		if b == nil {
			return fmt.Errorf("memfs: %s: %w", key, fs.ErrNotExist)
		}
		if err := os.WriteFile(filepath.Join(destination, path.Base(key)), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (m *FS) List(ctx context.Context, prefix string) ([]filesystems.Listing, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []filesystems.Listing
	for key, b := range m.files {
		if strings.HasPrefix(key, prefix) {
			out = append(out, filesystems.Listing{Key: key, Size: float64(len(b)), LastModified: m.times[key]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *FS) Delete(ctx context.Context, items []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range items {
		delete(m.files, key)
		delete(m.times, key)
	}
	return nil
}

// File returns the stored bytes of key, or nil.
func (m *FS) File(key string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.files[key]; ok {
		return append([]byte(nil), b...)
	}
	return nil
}

// Keys returns every stored key, sorted.
func (m *FS) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.files))
	for k := range m.files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var _ filesystems.FS = (*FS)(nil)
