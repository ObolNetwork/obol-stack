package network

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// watchDU is an in-node du for the --watch tests: it times out or answers,
// and records the deadline each call was given.
type watchDU struct {
	root     string
	calls    atomic.Int32
	timeout  atomic.Bool
	mu       sync.Mutex
	deadline []time.Duration
}

func (w *watchDU) du(ctx context.Context, _ []string) (map[string]uint64, error) {
	w.calls.Add(1)

	left := time.Duration(-1)
	if dl, ok := ctx.Deadline(); ok {
		left = time.Until(dl)
	}

	w.mu.Lock()
	w.deadline = append(w.deadline, left)
	w.mu.Unlock()

	if w.timeout.Load() {
		return nil, fmt.Errorf("%w after 20s: exit status 124", errSizeTimedOut)
	}

	return map[string]uint64{
		filepath.Join(w.root, "execution-reth-hoodi"):   300 << 30,
		filepath.Join(w.root, "consensus-silver-hoodi"): 40 << 30,
	}, nil
}

func (w *watchDU) lastDeadline() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.deadline[len(w.deadline)-1]
}

func newWatchProber(t *testing.T, cache *SizeCache, now *atomic.Pointer[time.Time]) (*NodeProber, *watchDU) {
	t.Helper()

	dataDir := t.TempDir()
	root := filepath.Join(dataDir, "ethereum-hoodi")

	for _, d := range []string{"execution-reth-hoodi", "consensus-silver-hoodi"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	w := &watchDU{root: root}
	p := &NodeProber{
		DataDir:        dataDir,
		SizeCache:      cache,
		Now:            func() time.Time { return *now.Load() },
		DiskUsage:      func(context.Context, string) (uint64, bool, error) { return 0, true, nil },
		NodeDiskUsage:  w.du,
		FreeBytes:      func(string) (uint64, error) { return 1 << 40, nil },
		SizeFresh:      SizeWatchTTL,
		SizeBackground: true,
	}
	p.StartSession(t.Context())

	return p, w
}

// settle polls storage until no refresh is running.
func settle(t *testing.T, p *NodeProber) *StorageStatus {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for {
		st := p.storage(t.Context(), hoodi, nil)
		if !st.Refreshing {
			return st
		}

		if time.Now().After(deadline) {
			t.Fatalf("refresh never finished: %+v", st)
		}

		time.Sleep(2 * time.Millisecond)
	}
}

// --watch: the background refresh gets the long bound, a timed-out refresh
// keeps the good size and says so, it is retried after a short backoff
// (not a full TTL), and a later success clears the marker.
func TestStorage_WatchRefreshTimeoutKeepsSizeAndRetries(t *testing.T) {
	cache := NewSizeCache(t.TempDir())
	now := clock(cacheNow)
	p, w := newWatchProber(t, cache, now)

	measured := cacheNow.Add(-2 * time.Minute)
	if err := cache.Store(hoodi.Namespace, SizeSample{Path: w.root, ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, MeasuredAt: measured}, cacheNow); err != nil {
		t.Fatal(err)
	}

	w.timeout.Store(true)

	if st := p.storage(t.Context(), hoodi, nil); !st.Stale || !st.Refreshing || st.ExecutionBytes != 96<<30 {
		t.Fatalf("refresh tick: %+v", st)
	}

	st := settle(t, p)
	if !st.Stale || st.RefreshFailed != "timed out" || st.ExecutionBytes != 96<<30 || !st.MeasuredAt.Equal(measured) {
		t.Fatalf("after the timeout: %+v", st)
	}

	if left := w.lastDeadline(); left <= nodeDiskUsageTimeout {
		t.Errorf("watch refresh got %v, want the long bound (> %v)", left, nodeDiskUsageTimeout)
	}

	if s, _ := cache.Load(hoodi.Namespace, w.root); !s.MeasuredAt.Equal(measured) {
		t.Fatalf("a timed-out refresh overwrote the cache: %+v", s)
	}

	// Within the backoff: no new du, the failure stays visible.
	soon := cacheNow.Add(10 * time.Second)
	now.Store(&soon)

	if st := p.storage(t.Context(), hoodi, nil); st.Refreshing || st.RefreshFailed != "timed out" || w.calls.Load() != 1 {
		t.Fatalf("within the backoff: %+v, %d du calls", st, w.calls.Load())
	}

	// Past the backoff (well before SizeWatchTTL): retried, and it works.
	w.timeout.Store(false)

	later := cacheNow.Add(sizeRetryBackoff + time.Second)
	now.Store(&later)

	if st := p.storage(t.Context(), hoodi, nil); !st.Refreshing || st.RefreshFailed != "" {
		t.Fatalf("retry tick: %+v", st)
	}

	st = settle(t, p)
	if st.Stale || st.RefreshFailed != "" || st.ExecutionBytes != 300<<30 {
		t.Fatalf("after the retry: %+v", st)
	}

	if w.calls.Load() != 2 {
		t.Fatalf("du ran %d times, want 2", w.calls.Load())
	}
}

// --watch with nothing cached: the first measurement is waited for (with
// the interactive cap); once it timed out, later ticks don't wait, and
// the retry gets the long bound.
func TestStorage_WatchColdTimeoutRetriesInBackground(t *testing.T) {
	now := clock(cacheNow)
	p, w := newWatchProber(t, nil, now)
	w.timeout.Store(true)

	st := p.storage(t.Context(), hoodi, nil)
	if !st.Partial || st.RefreshFailed != "timed out" || st.Refreshing {
		t.Fatalf("first tick: %+v", st)
	}

	if left := w.lastDeadline(); left > 0 {
		t.Errorf("first measurement has a deadline of %v; the node du caps it itself", left)
	}

	w.timeout.Store(false)

	later := cacheNow.Add(sizeRetryBackoff + time.Second)
	now.Store(&later)

	if st := p.storage(t.Context(), hoodi, nil); !st.Refreshing || !st.Partial {
		t.Fatalf("retry tick must not wait: %+v", st)
	}

	st = settle(t, p)
	if st.Partial || st.ExecutionBytes != 300<<30 {
		t.Fatalf("after the retry: %+v", st)
	}

	if left := w.lastDeadline(); left <= nodeDiskUsageTimeout {
		t.Errorf("retry got %v, want the long bound", left)
	}
}

func TestRetryAfterBacksOffToTTL(t *testing.T) {
	p := &NodeProber{SizeFresh: SizeWatchTTL}

	for n, want := range map[int]time.Duration{1: 15 * time.Second, 2: 30 * time.Second, 3: time.Minute, 9: time.Minute} {
		if got := p.retryAfter(n); got != want {
			t.Errorf("retryAfter(%d) = %v, want %v", n, got, want)
		}
	}
}
