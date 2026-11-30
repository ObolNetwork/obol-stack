package network

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var cacheNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func TestSizeCache_RoundTripAndPrune(t *testing.T) {
	c := NewSizeCache(t.TempDir())

	if _, ok := c.Load("ethereum-hoodi", "/data/ethereum-hoodi"); ok {
		t.Fatal("empty cache returned a sample")
	}

	s := SizeSample{Path: "/data/ethereum-hoodi", ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, MeasuredAt: cacheNow}
	if err := c.Store("ethereum-hoodi", s, cacheNow); err != nil {
		t.Fatal(err)
	}

	old := SizeSample{Path: "/data/ethereum-old", MeasuredAt: cacheNow.Add(-8 * 24 * time.Hour)}
	if err := c.Store("ethereum-old", old, cacheNow.Add(-8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, ok := c.Load("ethereum-hoodi", "/data/ethereum-hoodi")
	if !ok || got.ExecutionBytes != 96<<30 || got.ConsensusBytes != 50<<30 || !got.MeasuredAt.Equal(cacheNow) {
		t.Fatalf("Load = %+v, %v", got, ok)
	}

	// A data dir that moved (re-initialised stack) doesn't match.
	if _, ok := c.Load("ethereum-hoodi", "/elsewhere/ethereum-hoodi"); ok {
		t.Fatal("sample for another data dir must not be used")
	}

	// Another write prunes entries older than a week, keeps the rest.
	if err := c.Store("ethereum-mainnet", SizeSample{Path: "/data/ethereum-mainnet", MeasuredAt: cacheNow}, cacheNow); err != nil {
		t.Fatal(err)
	}

	if _, ok := c.Load("ethereum-old", "/data/ethereum-old"); ok {
		t.Fatal("week-old entry not pruned")
	}

	if _, ok := c.Load("ethereum-hoodi", "/data/ethereum-hoodi"); !ok {
		t.Fatal("other namespace lost on write")
	}

	info, err := os.Stat(c.Path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode: %v %v", info, err)
	}
}

func TestSizeCache_CorruptFileIsEmpty(t *testing.T) {
	c := NewSizeCache(t.TempDir())

	for _, body := range []string{"{not json", `{"version":2,"sizes":{}}`, `{"version":1}`, ""} {
		if err := os.MkdirAll(filepath.Dir(c.Path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(c.Path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, ok := c.Load("ethereum-hoodi", "/data/ethereum-hoodi"); ok {
			t.Fatalf("corrupt file %q returned a sample", body)
		}

		// And a write replaces it with a valid file.
		if err := c.Store("ethereum-hoodi", SizeSample{Path: "/data/ethereum-hoodi", MeasuredAt: cacheNow}, cacheNow); err != nil {
			t.Fatal(err)
		}

		if _, ok := c.Load("ethereum-hoodi", "/data/ethereum-hoodi"); !ok {
			t.Fatalf("store after corrupt %q failed", body)
		}
	}
}

func TestSizeCache_RefreshLock(t *testing.T) {
	c := NewSizeCache(t.TempDir())

	release, ok := c.TryLockRefresh(cacheNow)
	if !ok {
		t.Fatal("first lock refused")
	}

	if _, ok := c.TryLockRefresh(time.Now()); ok {
		t.Fatal("second lock granted while the first is held")
	}

	// A lock left by a refresher that died expires.
	if _, ok := c.TryLockRefresh(time.Now().Add(2 * refreshLockAge)); !ok {
		t.Fatal("stale lock not taken over")
	}

	release()

	if _, ok := c.TryLockRefresh(time.Now()); !ok {
		t.Fatal("lock not released")
	}
}

// sizeFixture is a data dir with one node's PVC dirs that only the
// in-node du can read; du blocks until release is closed (when set).
type sizeFixture struct {
	dataDir, root string
	calls         atomic.Int32
	release       chan struct{}
	fail          atomic.Bool
	exec          uint64
}

func newSizeFixture(t *testing.T) *sizeFixture {
	t.Helper()

	f := &sizeFixture{dataDir: t.TempDir(), exec: 300 << 30}
	f.root = filepath.Join(f.dataDir, "ethereum-hoodi")

	for _, d := range []string{"execution-reth-hoodi", "consensus-silver-hoodi"} {
		if err := os.MkdirAll(filepath.Join(f.root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	return f
}

func (f *sizeFixture) prober(cache *SizeCache, now *atomic.Pointer[time.Time]) *NodeProber {
	return &NodeProber{
		DataDir:   f.dataDir,
		SizeCache: cache,
		Now:       func() time.Time { return *now.Load() },
		DiskUsage: func(context.Context, string) (uint64, bool, error) { return 0, true, nil },
		NodeDiskUsage: func(ctx context.Context, dirs []string) (map[string]uint64, error) {
			f.calls.Add(1)

			if f.release != nil {
				select {
				case <-f.release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			if f.fail.Load() {
				return nil, errors.New("docker exec: no such container")
			}

			return map[string]uint64{
				filepath.Join(f.root, "execution-reth-hoodi"):   f.exec,
				filepath.Join(f.root, "consensus-silver-hoodi"): 40 << 30,
			}, nil
		},
		FreeBytes: func(string) (uint64, error) { return 1 << 40, nil },
	}
}

func clock(t time.Time) *atomic.Pointer[time.Time] {
	var p atomic.Pointer[time.Time]
	p.Store(&t)

	return &p
}

var hoodi = Deployment{Type: TypeEthereum, ID: "hoodi", Namespace: "ethereum-hoodi", Network: "hoodi"}

// A fresh cached size (another run measured it a minute ago) is used
// as is: no du.
func TestStorage_FreshDiskCacheSkipsDU(t *testing.T) {
	f := newSizeFixture(t)
	cache := NewSizeCache(t.TempDir())

	if err := cache.Store(hoodi.Namespace, SizeSample{Path: f.root, ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, MeasuredAt: cacheNow.Add(-time.Minute)}, cacheNow); err != nil {
		t.Fatal(err)
	}

	st := f.prober(cache, clock(cacheNow)).storage(context.Background(), hoodi, nil)
	if st == nil || st.Stale || st.Partial || st.ExecutionBytes != 96<<30 || st.FreeBytes == nil || st.MeasuredAt == nil {
		t.Fatalf("got %+v", st)
	}

	if f.calls.Load() != 0 {
		t.Fatalf("du ran %d times despite a fresh cache", f.calls.Load())
	}
}

// Nothing cached: a pending state is published (with free space), the
// measurement is waited for, and the result lands in the disk cache.
func TestStorage_ColdMeasuresAndCaches(t *testing.T) {
	f := newSizeFixture(t)
	cache := NewSizeCache(t.TempDir())

	var published []*StorageStatus

	st := f.prober(cache, clock(cacheNow)).storage(context.Background(), hoodi, func(s *StorageStatus) { published = append(published, s) })

	if len(published) != 1 || !published[0].Pending || published[0].FreeBytes == nil {
		t.Fatalf("published %+v", published)
	}

	if st.Pending || st.Stale || st.Partial || st.ExecutionBytes != 300<<30 || !st.MeasuredAt.Equal(cacheNow) {
		t.Fatalf("got %+v", st)
	}

	if s, ok := cache.Load(hoodi.Namespace, f.root); !ok || s.ExecutionBytes != 300<<30 {
		t.Fatalf("not cached: %+v %v", s, ok)
	}
}

// Stale cache on a terminal: shown while the refresh runs; the refresh is
// waited for only up to SizeStaleWait, then the stale value is final.
func TestStorage_StaleWaitsBriefly(t *testing.T) {
	f := newSizeFixture(t)
	f.release = make(chan struct{})
	cache := NewSizeCache(t.TempDir())
	measured := cacheNow.Add(-2 * time.Hour)

	if err := cache.Store(hoodi.Namespace, SizeSample{Path: f.root, ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, MeasuredAt: measured}, cacheNow); err != nil {
		t.Fatal(err)
	}

	p := f.prober(cache, clock(cacheNow))
	p.SizeStaleWait = 50 * time.Millisecond

	var published []*StorageStatus

	st := p.storage(context.Background(), hoodi, func(s *StorageStatus) { published = append(published, s) })

	if len(published) != 1 || !published[0].Stale || !published[0].Refreshing || published[0].ExecutionBytes != 96<<30 {
		t.Fatalf("published %+v", published)
	}

	if !st.Stale || st.Refreshing || st.ExecutionBytes != 96<<30 || !st.MeasuredAt.Equal(measured) {
		t.Fatalf("got %+v", st)
	}

	if published[0] == st {
		t.Fatal("a published status must never be modified and returned")
	}

	// Within the bound, the new measurement wins.
	f2 := newSizeFixture(t)
	f2.release = make(chan struct{})
	close(f2.release)

	cache2 := NewSizeCache(t.TempDir())
	_ = cache2.Store(hoodi.Namespace, SizeSample{Path: f2.root, ExecutionBytes: 1, MeasuredAt: measured}, cacheNow)

	p2 := f2.prober(cache2, clock(cacheNow))
	p2.SizeStaleWait = 5 * time.Second

	if st := p2.storage(context.Background(), hoodi, nil); st.Stale || st.ExecutionBytes != 300<<30 {
		t.Fatalf("quick refresh: got %+v", st)
	}

	// The abandoned refresh still completes and updates the cache.
	close(f.release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if s, _ := cache.Load(hoodi.Namespace, f.root); s.ExecutionBytes == 300<<30 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("refresh after the wait bound never reached the cache")
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// A failed or partial measurement never replaces a good cached one.
func TestStorage_FailedRefreshKeepsGoodValue(t *testing.T) {
	f := newSizeFixture(t)
	f.fail.Store(true)
	cache := NewSizeCache(t.TempDir())
	measured := cacheNow.Add(-time.Hour)

	if err := cache.Store(hoodi.Namespace, SizeSample{Path: f.root, ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, MeasuredAt: measured}, cacheNow); err != nil {
		t.Fatal(err)
	}

	st := f.prober(cache, clock(cacheNow)).storage(context.Background(), hoodi, nil)
	if !st.Stale || st.Partial || st.ExecutionBytes != 96<<30 {
		t.Fatalf("got %+v", st)
	}

	if s, _ := cache.Load(hoodi.Namespace, f.root); !s.MeasuredAt.Equal(measured) || s.ExecutionBytes != 96<<30 {
		t.Fatalf("cache overwritten: %+v", s)
	}

	raw, _ := json.Marshal(st)
	if !strings.Contains(string(raw), `"stale":true`) || !strings.Contains(string(raw), `"measured_at":"2026-11-29T11:00:00Z"`) || strings.Contains(string(raw), "partial") {
		t.Fatalf("JSON = %s", raw)
	}
}

// --watch: an expired size is returned at once (stale, refreshing), the
// refresh finishes in the background, a later tick sees it, and a failing
// du is not re-run every tick.
func TestStorage_WatchRefreshesInBackground(t *testing.T) {
	f := newSizeFixture(t)
	f.release = make(chan struct{})
	now := clock(cacheNow)

	ctx := t.Context()

	p := f.prober(nil, now)
	p.SizeFresh = SizeWatchTTL
	p.SizeBackground = true
	p.StartSession(ctx)

	// First tick, nothing known: waits (the first frame shows "measuring").
	close(f.release)

	if st := p.storage(ctx, hoodi, nil); st.Stale || st.ExecutionBytes != 300<<30 {
		t.Fatalf("first tick: %+v", st)
	}

	// Two minutes on: stale value at once, refresh in the background.
	f.release = make(chan struct{})
	f.exec = 301 << 30
	later := cacheNow.Add(2 * time.Minute)
	now.Store(&later)

	st := p.storage(ctx, hoodi, nil)
	if !st.Stale || !st.Refreshing || st.ExecutionBytes != 300<<30 {
		t.Fatalf("refresh tick: %+v", st)
	}

	// Another tick while it still runs: no second du.
	if st := p.storage(ctx, hoodi, nil); !st.Refreshing {
		t.Fatalf("second tick: %+v", st)
	}

	close(f.release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		st := p.storage(ctx, hoodi, nil)
		if !st.Stale && st.ExecutionBytes == 301<<30 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("background refresh never landed: %+v", st)
		}

		time.Sleep(5 * time.Millisecond)
	}

	if f.calls.Load() != 2 {
		t.Fatalf("du ran %d times, want 2 (ticks join the running refresh)", f.calls.Load())
	}
}

// Gather with OnUpdate: the verdict arrives while the data size is still
// being measured; snapshots are independent copies (run with -race).
func TestGather_ProgressiveUpdates(t *testing.T) {
	f := newSizeFixture(t)
	f.release = make(chan struct{})

	p := f.prober(nil, clock(cacheNow))
	p.Pods = func(context.Context, string) ([]PodStatus, error) { return []PodStatus{}, nil }
	p.Forward = func(context.Context, string, string, int) (string, func(), error) {
		return "", nil, errors.New("no forwards in this test")
	}
	p.ERPCConfig = func(context.Context) (map[string]any, error) { return testERPCConfig(), nil }

	var (
		mu    sync.Mutex
		snaps []StatusReport
	)

	verdictFirst := make(chan struct{})

	var once sync.Once

	opts := StatusOptions{OnUpdate: func(r StatusReport) {
		mu.Lock()
		snaps = append(snaps, r)
		mu.Unlock()

		n := r.Nodes[0]
		if !n.Pending && n.Storage != nil && n.Storage.Pending {
			once.Do(func() { close(verdictFirst) })
		}
	}}

	done := make(chan StatusReport)

	go func() { done <- p.Gather(context.Background(), []Deployment{hoodi}, opts) }()

	select {
	case <-verdictFirst:
	case <-time.After(5 * time.Second):
		t.Fatal("no snapshot with a verdict and a pending data size")
	}

	close(f.release)

	r := <-done
	n := r.Nodes[0]

	if n.Pending || r.ERPC.Pending || n.Storage == nil || n.Storage.Pending || n.Storage.ExecutionBytes != 300<<30 {
		t.Fatalf("final report still pending: %+v / %+v", n, n.Storage)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(snaps) < 3 {
		t.Fatalf("only %d snapshots", len(snaps))
	}

	if !snaps[0].Nodes[0].Pending && !snaps[0].ERPC.Pending {
		t.Fatalf("first snapshot has nothing pending: %+v", snaps[0])
	}

	// Snapshots were not rewritten by later updates.
	for _, s := range snaps[:len(snaps)-1] {
		if s.Nodes[0].Storage != nil && !s.Nodes[0].Storage.Pending && s.Nodes[0].Storage.ExecutionBytes != 300<<30 {
			t.Fatalf("snapshot mutated: %+v", s.Nodes[0].Storage)
		}
	}

	if n.Verdict.State == "" || len(r.Unhealthy()) == 0 {
		t.Fatalf("final verdict = %+v", n.Verdict) // no forwards: unreachable
	}
}

// MeasureSizes (the detached refresh) ignores a fresh cache, stores a new
// complete sample, and leaves a good entry alone when it fails.
func TestMeasureSizes(t *testing.T) {
	f := newSizeFixture(t)
	cache := NewSizeCache(t.TempDir())
	_ = cache.Store(hoodi.Namespace, SizeSample{Path: f.root, ExecutionBytes: 1, MeasuredAt: cacheNow.Add(-time.Minute)}, cacheNow)

	p := f.prober(cache, clock(cacheNow))
	p.MeasureSizes(context.Background(), []Deployment{hoodi, {Namespace: "ethereum-missing"}})

	if s, _ := cache.Load(hoodi.Namespace, f.root); s.ExecutionBytes != 300<<30 || f.calls.Load() != 1 {
		t.Fatalf("cache = %+v, du calls %d", s, f.calls.Load())
	}

	f.fail.Store(true)
	later := cacheNow.Add(time.Hour)
	p2 := f.prober(cache, clock(later))
	p2.MeasureSizes(context.Background(), []Deployment{hoodi})

	if s, _ := cache.Load(hoodi.Namespace, f.root); s.ExecutionBytes != 300<<30 || !s.MeasuredAt.Equal(cacheNow) {
		t.Fatalf("failed refresh overwrote the cache: %+v", s)
	}
}
