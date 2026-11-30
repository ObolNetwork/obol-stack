package network

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// StorageStatus is the on-disk size of a node's data (local-path PVCs live
// under <DataDir>/<namespace>/<pvc>) and the free space next to it.
type StorageStatus struct {
	Path           string  `json:"path"`
	ExecutionBytes uint64  `json:"execution_bytes"`
	ConsensusBytes uint64  `json:"consensus_bytes"`
	FreeBytes      *uint64 `json:"free_bytes,omitempty"`
	// Partial means some of it couldn't be read (permissions) or summed in
	// time; the sizes are then lower bounds.
	Partial bool `json:"partial,omitempty"`
	// MeasuredAt is when the sizes were measured (they may come from the
	// on-disk cache). Nil when nothing was measured.
	MeasuredAt *time.Time `json:"measured_at,omitempty"`
	// Stale means the sizes are an older complete measurement (past the
	// freshness TTL) because a new one has not finished.
	Stale bool `json:"stale,omitempty"`

	// Pending: no size is known yet, a measurement is running. Only seen in
	// progressive updates, never in a final report.
	Pending bool `json:"-"`
	// Refreshing: Stale sizes shown while a new measurement runs.
	Refreshing bool `json:"-"`
	// RefreshFailed says why the last measurement didn't give a complete
	// size ("timed out" or "incomplete") when the sizes shown are older or
	// partial; it is retried after a short backoff.
	RefreshFailed string `json:"-"`
	// timedOut: this measurement was cut short by its deadline.
	timedOut bool
}

// MarshalJSON writes a size that could not be read at all (partial, and
// nothing counted) as null rather than 0, matching "unknown" in the
// human output.
func (s StorageStatus) MarshalJSON() ([]byte, error) {
	size := func(n uint64) *uint64 {
		if s.Pending || (s.Partial && n == 0) {
			return nil
		}

		return &n
	}

	return json.Marshal(struct {
		Path           string     `json:"path"`
		ExecutionBytes *uint64    `json:"execution_bytes"`
		ConsensusBytes *uint64    `json:"consensus_bytes"`
		FreeBytes      *uint64    `json:"free_bytes,omitempty"`
		Partial        bool       `json:"partial,omitempty"`
		MeasuredAt     *time.Time `json:"measured_at,omitempty"`
		Stale          bool       `json:"stale,omitempty"`
	}{s.Path, size(s.ExecutionBytes), size(s.ConsensusBytes), s.FreeBytes, s.Partial, s.MeasuredAt, s.Stale})
}

// TotalBytes is execution + consensus data.
func (s *StorageStatus) TotalBytes() uint64 { return s.ExecutionBytes + s.ConsensusBytes }

// sizeState is what the prober knows about one namespace's data size.
type sizeState struct {
	root string
	// good is the last complete measurement (this process or the disk
	// cache); last is the last measurement this process finished, which
	// may be partial.
	good *SizeSample
	last *StorageStatus
	// running is closed when the in-flight measurement ends.
	running chan struct{}
	// failures counts measurements in a row that were partial or failed;
	// failedAt and failReason describe the last one.
	failures   int
	failedAt   time.Time
	failReason string
}

// sizeRetryBackoff is the first wait before re-running a measurement that
// failed or came back partial; it doubles per failure up to the
// freshness TTL.
const sizeRetryBackoff = 15 * time.Second

func (p *NodeProber) retryAfter(failures int) time.Duration {
	ttl := p.sizeTTL()

	d := sizeRetryBackoff
	for i := 1; i < failures && d < ttl; i++ {
		d *= 2
	}

	return min(d, ttl)
}

func (p *NodeProber) sizeTTL() time.Duration {
	if p.SizeFresh > 0 {
		return p.SizeFresh
	}

	return SizeFreshTTL
}

func (p *NodeProber) fresh(at time.Time, now time.Time) bool {
	age := now.Sub(at)
	return age >= 0 && age < p.sizeTTL() // a future timestamp is stale
}

// sizeEntry returns the namespace's state, seeding it from the disk cache.
// Callers hold sizeMu.
func (p *NodeProber) sizeEntry(namespace, root string, now time.Time) *sizeState {
	if p.sizes == nil {
		p.sizes = map[string]*sizeState{}
	}

	e, ok := p.sizes[namespace]
	if ok && e.root == root {
		return e
	}

	e = &sizeState{root: root}
	if s, ok := p.SizeCache.Load(namespace, root); ok && now.Sub(s.MeasuredAt) <= sizeMaxStale {
		e.good = &s
	}

	p.sizes[namespace] = e

	return e
}

// fromSample is base with a complete measurement's sizes.
func fromSample(base StorageStatus, s SizeSample, stale bool) *StorageStatus {
	at := s.MeasuredAt
	base.ExecutionBytes, base.ConsensusBytes = s.ExecutionBytes, s.ConsensusBytes
	base.MeasuredAt, base.Stale = &at, stale

	return &base
}

// storage reports d's data size and free space. Free space is read every
// time. Sizes come from a complete measurement younger than the freshness
// TTL (in-process or the on-disk SizeCache) when there is one; otherwise
// one measurement per namespace runs (single-flight) and:
//   - SizeBackground (--watch): an older value is returned at once, marked
//     stale, and the measurement finishes in the background, bounded by
//     SizeRefreshBound rather than the interactive du cap (a cold du of a
//     large node takes longer). Only the very first measurement of a
//     namespace, with nothing to show yet, is waited for (interactive cap);
//     after it failed, ticks show what is known while a long one runs;
//   - SizeStaleWait > 0 (one-shot on a terminal): an older value is shown
//     and the measurement is waited for up to that long;
//   - otherwise the measurement is waited for (bounded by its own
//     timeouts and ctx).
//
// publish, when set, receives intermediate states (pending, or stale and
// refreshing) before storage returns. Every status handed out is a fresh
// value that is never modified afterwards. Nil when unknown.
func (p *NodeProber) storage(ctx context.Context, d Deployment, publish func(*StorageStatus)) *StorageStatus {
	if p.DiskUsage == nil || p.DataDir == "" {
		return nil
	}

	root := filepath.Join(p.DataDir, d.Namespace)
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil
	}

	base := StorageStatus{Path: root}
	if p.FreeBytes != nil {
		if free, err := p.FreeBytes(root); err == nil {
			base.FreeBytes = &free
		}
	}

	now := p.now()

	p.sizeMu.Lock()
	e := p.sizeEntry(d.Namespace, root, now)
	good := e.good

	if good != nil && p.fresh(good.MeasuredAt, now) {
		p.sizeMu.Unlock()
		return fromSample(base, *good, false)
	}

	// A measurement that failed or came back partial is retried only
	// after a backoff (a --watch tick must not re-run a failing du every
	// few seconds).
	if e.running == nil && e.failures > 0 && now.Sub(e.failedAt) < p.retryAfter(e.failures) {
		p.sizeMu.Unlock()
		return p.settled(base, d.Namespace, root)
	}

	// --watch: no tick waits for a refresh once something was shown.
	background := p.SizeBackground && (good != nil || e.failures > 0)

	done := e.running
	if done == nil {
		done = make(chan struct{})
		e.running = done

		mctx := ctx
		if p.sessionCtx != nil {
			mctx = p.sessionCtx // outlives the tick that started it
		}

		go func() {
			bounded, cancel := mctx, context.CancelFunc(func() {})
			if background {
				// du keeps a deadline longer than its interactive cap.
				bounded, cancel = context.WithTimeout(mctx, SizeRefreshBound)
			}
			defer cancel()

			p.measure(bounded, d.Namespace, root, done)
		}()
	}
	p.sizeMu.Unlock()

	if background && good == nil {
		st := p.settled(base, d.Namespace, root)
		st.Refreshing, st.RefreshFailed = true, ""

		return st
	}

	if good != nil {
		stale := fromSample(base, *good, true)
		stale.Refreshing = true

		if p.SizeBackground {
			return stale
		}

		if publish != nil {
			publish(stale)
		}

		if p.SizeStaleWait > 0 {
			timer := time.NewTimer(p.SizeStaleWait)
			defer timer.Stop()

			select {
			case <-done:
				return p.settled(base, d.Namespace, root)
			case <-timer.C:
			case <-ctx.Done():
			}

			return fromSample(base, *good, true)
		}
	} else if publish != nil {
		pending := base
		pending.Pending = true
		publish(&pending)
	}

	select {
	case <-done:
	case <-ctx.Done():
	}

	return p.settled(base, d.Namespace, root)
}

// settled is the best answer once waiting is over: a fresh complete
// measurement, else an older complete one marked stale, else the last
// partial result, else unknown.
func (p *NodeProber) settled(base StorageStatus, namespace, root string) *StorageStatus {
	now := p.now()

	p.sizeMu.Lock()
	e := p.sizeEntry(namespace, root, now)
	good, last := e.good, e.last

	failed := ""
	if e.running == nil && e.failures > 0 {
		failed = e.failReason
	}
	p.sizeMu.Unlock()

	switch {
	case good != nil:
		out := fromSample(base, *good, !p.fresh(good.MeasuredAt, now))
		if out.Stale {
			out.RefreshFailed = failed
		}

		return out
	case last != nil:
		out := base
		out.ExecutionBytes, out.ConsensusBytes = last.ExecutionBytes, last.ConsensusBytes
		out.Partial, out.MeasuredAt = last.Partial, last.MeasuredAt
		out.RefreshFailed = failed

		return &out
	default:
		out := base
		out.Partial = true // nothing measured: "unknown"

		return &out
	}
}

// measure runs one measurement of root and records it: a complete one
// replaces the good sample (and is written to the disk cache); a partial
// one never overwrites a good sample, and is counted as a failure (retried
// after a backoff).
func (p *NodeProber) measure(ctx context.Context, namespace, root string, done chan struct{}) {
	st := p.measureDirs(ctx, root)
	at := p.now()
	st.MeasuredAt = &at

	var sample *SizeSample
	if !st.Partial {
		sample = &SizeSample{Path: root, ExecutionBytes: st.ExecutionBytes, ConsensusBytes: st.ConsensusBytes, MeasuredAt: at}
	}

	p.sizeMu.Lock()
	if e, ok := p.sizes[namespace]; ok && e.running == done {
		e.last = st
		if sample != nil {
			e.good = sample
			e.failures, e.failReason = 0, ""
		} else {
			e.failures++
			e.failedAt = at
			e.failReason = "incomplete"

			if st.timedOut {
				e.failReason = "timed out"
			}
		}

		e.running = nil
	}
	p.sizeMu.Unlock()

	if sample != nil {
		_ = p.SizeCache.Store(namespace, *sample, at) // best-effort
	}

	close(done)
}

// MeasureSizes measures every deployment's data directory now, ignoring
// any cached value, and records complete results in the cache (the
// detached refresh behind a one-shot `network status`).
func (p *NodeProber) MeasureSizes(ctx context.Context, deployments []Deployment) {
	if p.DiskUsage == nil || p.DataDir == "" {
		return
	}

	var wg sync.WaitGroup

	for _, d := range deployments {
		root := filepath.Join(p.DataDir, d.Namespace)
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}

		done := make(chan struct{})

		p.sizeMu.Lock()
		e := p.sizeEntry(d.Namespace, root, p.now())
		e.running = done
		p.sizeMu.Unlock()

		wg.Go(func() { p.measure(ctx, d.Namespace, root, done) })
	}

	wg.Wait()
}

// measureDirs sums the execution-* and consensus-* PVC dirs under root:
// a host walk first (3s bound), then one in-node du for the dirs the walk
// couldn't read.
func (p *NodeProber) measureDirs(ctx context.Context, root string) *StorageStatus {
	st := &StorageStatus{Path: root}

	entries, err := os.ReadDir(root)
	if err != nil {
		st.Partial = true
		return st
	}

	outer := ctx // the node fallback has its own, longer bound

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	sizes := map[string]uint64{}

	var unread []string

	for _, e := range entries {
		if !e.IsDir() || !isNodeDataDir(e.Name()) {
			continue
		}

		dir := filepath.Join(root, e.Name())

		n, partial, err := p.DiskUsage(ctx, dir)
		if err != nil || partial {
			unread = append(unread, dir)
		}

		sizes[dir] = n
	}

	// The PVC dirs belong to the clients' uids, so the walk above usually
	// can't read them. Measure those from inside the node instead.
	if len(unread) > 0 && p.NodeDiskUsage != nil {
		measured, err := p.NodeDiskUsage(outer, unread)
		if err != nil && (errors.Is(err, errSizeTimedOut) || errors.Is(err, context.DeadlineExceeded)) {
			st.timedOut = true
		}

		// Keep what it measured even when it failed for other paths.
		still := unread[:0]

		for _, dir := range unread {
			if n, ok := measured[dir]; ok {
				sizes[dir] = n
			} else {
				still = append(still, dir)
			}
		}

		unread = still
	}

	st.Partial = len(unread) > 0

	for dir, n := range sizes {
		if strings.HasPrefix(filepath.Base(dir), "execution-") {
			st.ExecutionBytes += n
		} else {
			st.ConsensusBytes += n
		}
	}

	return st
}

// isNodeDataDir reports a node's PVC directory (execution-* or consensus-*).
func isNodeDataDir(name string) bool {
	return strings.HasPrefix(name, "execution-") || strings.HasPrefix(name, "consensus-")
}

// dirUsage sums file sizes under dir. Unreadable entries and a context
// that expires mid-walk make the result partial, never an error.
func dirUsage(ctx context.Context, dir string) (uint64, bool, error) {
	var (
		total   uint64
		partial bool
	)

	err := filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			partial = true
			if e != nil && e.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if ctx.Err() != nil {
			partial = true
			return fs.SkipAll
		}

		if e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				total += uint64(info.Size())
			} else {
				partial = true
			}
		}

		return nil
	})

	return total, partial, err
}
