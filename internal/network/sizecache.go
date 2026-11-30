package network

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/fsutil"
)

// Data-size freshness. A one-shot `network status` reuses a measurement
// younger than SizeFreshTTL (from the on-disk cache, so separate runs
// share it); --watch re-measures every SizeWatchTTL. Older values are
// still shown, marked stale, while a new measurement runs; values older
// than sizeMaxStale are dropped.
const (
	SizeFreshTTL = 5 * time.Minute
	SizeWatchTTL = time.Minute
	sizeMaxStale = 7 * 24 * time.Hour
)

// SizeSample is one complete measurement of a node's data directory.
type SizeSample struct {
	Path           string    `json:"path"`
	ExecutionBytes uint64    `json:"execution_bytes"`
	ConsensusBytes uint64    `json:"consensus_bytes"`
	MeasuredAt     time.Time `json:"measured_at"`
}

// SizeCache persists complete size measurements per namespace in one JSON
// file (<StateDir>/network/sizes.json), so one-shot `network status` runs
// don't re-run the slow in-node du every time. Partial or failed
// measurements are never stored. Safe for concurrent use in one process;
// across processes the last writer wins per namespace.
type SizeCache struct {
	Path string

	mu sync.Mutex
}

type sizeCacheFile struct {
	Version int                   `json:"version"`
	Sizes   map[string]SizeSample `json:"sizes"`
}

// NewSizeCache returns the cache under stateDir.
func NewSizeCache(stateDir string) *SizeCache {
	return &SizeCache{Path: filepath.Join(stateDir, "network", "sizes.json")}
}

// read loads the file; a missing, unreadable or corrupt file is empty.
func (c *SizeCache) read() map[string]SizeSample {
	data, err := os.ReadFile(c.Path)
	if err != nil {
		return map[string]SizeSample{}
	}

	var f sizeCacheFile
	if json.Unmarshal(data, &f) != nil || f.Version != 1 || f.Sizes == nil {
		return map[string]SizeSample{}
	}

	return f.Sizes
}

// Load returns the cached sample for namespace if it was measured at root
// (a re-initialised stack may move the data dir).
func (c *SizeCache) Load(namespace, root string) (SizeSample, bool) {
	if c == nil {
		return SizeSample{}, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	s, ok := c.read()[namespace]
	if !ok || s.Path != root || s.MeasuredAt.IsZero() {
		return SizeSample{}, false
	}

	return s, true
}

// Store records s for namespace. The file is re-read first so another
// process's namespaces are kept, and entries older than sizeMaxStale
// (uninstalled nodes) are pruned. Written atomically.
func (c *SizeCache) Store(namespace string, s SizeSample, now time.Time) error {
	if c == nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	sizes := c.read()
	sizes[namespace] = s

	for ns, e := range sizes {
		if now.Sub(e.MeasuredAt) > sizeMaxStale {
			delete(sizes, ns)
		}
	}

	data, err := json.MarshalIndent(sizeCacheFile{Version: 1, Sizes: sizes}, "", "  ")
	if err != nil {
		return err
	}

	return fsutil.WriteSecret(c.Path, append(data, '\n'))
}

// refreshLockAge is how long a size-refresh marker blocks another refresh
// (a little longer than SizeRefreshBound, so a live refresher keeps it
// and a crashed one can't block forever).
const refreshLockAge = SizeRefreshBound + time.Minute

// SizeRefreshBound bounds the detached size refresher: no user waits on it,
// so it may take as long as du needs on a large (archive) node.
const SizeRefreshBound = 15 * time.Minute

// TryLockRefresh claims the single background size refresh for this
// state dir. It returns a release func, or ok=false when another refresh
// started less than refreshLockAge ago.
func (c *SizeCache) TryLockRefresh(now time.Time) (release func(), ok bool) {
	if c == nil {
		return nil, false
	}

	lock := c.Path + ".refresh"
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return nil, false
	}

	for range 2 {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return c.UnlockRefresh, true
		}

		if !errors.Is(err, fs.ErrExist) {
			return nil, false
		}

		info, err := os.Stat(lock)
		if err != nil || now.Sub(info.ModTime()) < refreshLockAge {
			return nil, false
		}

		_ = os.Remove(lock) // left behind by a refresher that died
	}

	return nil, false
}

// UnlockRefresh ends the background size refresh claimed by
// TryLockRefresh (the detached refresher calls it when done).
func (c *SizeCache) UnlockRefresh() {
	if c != nil {
		_ = os.Remove(c.Path + ".refresh")
	}
}
