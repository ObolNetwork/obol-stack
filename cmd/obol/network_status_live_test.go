package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/network"
	"github.com/ObolNetwork/obol-stack/internal/ui"
)

func pendingFrameReport() network.StatusReport {
	d := network.Deployment{
		Type: "ethereum", ID: "hoodi", Namespace: "ethereum-hoodi", Network: "hoodi",
		ExecutionClient: "reth", ConsensusClient: "silver", Mode: "full", ArchiveScope: "full",
	}

	return network.StatusReport{
		Time: sampleNow,
		ERPC: network.ERPCStatus{Endpoint: network.ERPCEndpoint, Health: network.ERPCUnknown, Pending: true},
		Nodes: []network.NodeStatus{{
			Deployment: d, Pending: true, GrafanaURL: network.GrafanaNodeURL(d.Namespace),
			Storage: &network.StorageStatus{Path: "/data/ethereum-hoodi", FreeBytes: u64(1319413953331), Pending: true},
		}},
	}
}

// The first live frame: eRPC and the node still checking, data size
// measuring with free space already known.
func TestRenderStatus_PendingFrame(t *testing.T) {
	out := render(pendingFrameReport(), renderOptions{Spinner: "⠹"})
	t.Log("\n" + out)

	want := `==> RPC gateway (eRPC)  ·  http://obol.stack:8080/rpc/<network>  ·  ⠹ checking…
    Routes reads to the best upstream per chain; local nodes are tried first.

==> Local node  ethereum/hoodi  ·  reth + silver  ·  full
    ⠹ checking pods and node APIs…

    Data       ⠹ measuring… · 1.2 TiB free
    Grafana    http://obol.stack:8080/grafana/d/obol-eth-node?var-namespace=ethereum-hoodi
`
	if out != want {
		t.Fatalf("pending frame:\n%s\nwant:\n%s", out, want)
	}

	// A static frame never shows a spinner glyph.
	if static := render(pendingFrameReport(), renderOptions{}); strings.Contains(static, "⠹") || !strings.Contains(static, "Data       measuring… · 1.2 TiB free") {
		t.Fatalf("static pending frame:\n%s", static)
	}
}

func TestRenderStatus_DataLineStates(t *testing.T) {
	measured := sampleNow.Add(-2 * time.Hour)
	free := u64(1319413953331)

	cases := []struct {
		name string
		st   network.StorageStatus
		o    renderOptions
		want string
	}{
		{
			"fresh",
			network.StorageStatus{ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, FreeBytes: free, MeasuredAt: &measured},
			renderOptions{},
			"Data       exec 96 GiB · cons 50 GiB · 1.2 TiB free",
		},
		{
			"stale refreshing (live)",
			network.StorageStatus{ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, FreeBytes: free, MeasuredAt: &measured, Stale: true, Refreshing: true},
			renderOptions{Spinner: "⠼"},
			"Data       exec 96 GiB · cons 50 GiB (2h ago, ⠼ refreshing…) · 1.2 TiB free",
		},
		{
			"stale refreshing (watch)",
			network.StorageStatus{ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, FreeBytes: free, MeasuredAt: &measured, Stale: true, Refreshing: true},
			renderOptions{Watch: true},
			"Data       exec 96 GiB · cons 50 GiB (2h ago, refreshing…) · 1.2 TiB free",
		},
		{
			"stale final, detached refresh",
			network.StorageStatus{ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, FreeBytes: free, MeasuredAt: &measured, Stale: true},
			renderOptions{BackgroundRefresh: true},
			"Data       exec 96 GiB · cons 50 GiB (2h ago, refreshing in the background) · 1.2 TiB free",
		},
		{
			"stale final",
			network.StorageStatus{ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, FreeBytes: free, MeasuredAt: &measured, Stale: true},
			renderOptions{},
			"Data       exec 96 GiB · cons 50 GiB (2h ago) · 1.2 TiB free",
		},
		{
			"stale, refresh timed out (watch)",
			network.StorageStatus{ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, FreeBytes: free, MeasuredAt: &measured, Stale: true, RefreshFailed: "timed out"},
			renderOptions{Watch: true},
			"Data       exec 96 GiB · cons 50 GiB (2h ago, refresh timed out) · 1.2 TiB free",
		},
		{
			"stale, refresh incomplete",
			network.StorageStatus{ExecutionBytes: 96 << 30, ConsensusBytes: 50 << 30, FreeBytes: free, MeasuredAt: &measured, Stale: true, RefreshFailed: "incomplete"},
			renderOptions{Watch: true},
			"Data       exec 96 GiB · cons 50 GiB (2h ago, refresh incomplete) · 1.2 TiB free",
		},
		{
			"unknown, timed out (watch)",
			network.StorageStatus{FreeBytes: free, Partial: true, RefreshFailed: "timed out"},
			renderOptions{Watch: true},
			"Data       exec unknown · cons unknown (timed out) · 1.2 TiB free",
		},
		{
			"unknown, measuring again (watch)",
			network.StorageStatus{FreeBytes: free, Partial: true, Refreshing: true},
			renderOptions{Watch: true},
			"Data       exec unknown · cons unknown (measuring…) · 1.2 TiB free",
		},
		{
			"unknown",
			network.StorageStatus{FreeBytes: free, Partial: true},
			renderOptions{},
			"Data       exec unknown · cons unknown · 1.2 TiB free",
		},
		{
			"partial",
			network.StorageStatus{ExecutionBytes: 10 << 30, FreeBytes: free, Partial: true},
			renderOptions{},
			"Data       exec ≥10 GiB · cons unknown · 1.2 TiB free",
		},
	}

	for _, tc := range cases {
		n := syncedNode()
		st := tc.st
		n.Storage = &st

		out := render(network.StatusReport{Time: sampleNow, ERPC: sampleERPC("obol-rpc-mainnet"), Nodes: []network.NodeStatus{n}}, tc.o)
		if !strings.Contains(out, tc.want) {
			t.Errorf("%s: missing %q in\n%s", tc.name, tc.want, out)
		}
	}
}

func TestLiveFrame_RedrawsAndFallsBackWhenTooTall(t *testing.T) {
	var out bytes.Buffer

	height := 6
	lf := &liveFrame{out: &out, width: func() int { return 80 }, height: func() int { return height }}

	lf.draw("a\nb\n")
	lf.draw("a\nb\nc\n")

	if got := out.String(); got != "a\nb\n\x1b[2A\r\x1b[Ja\nb\nc\n" {
		t.Fatalf("redraw = %q", got)
	}

	// Taller than the terminal: erase, show one static line instead of a
	// blank screen, stop drawing; the final frame replaces that line.
	out.Reset()
	lf.draw("1\n2\n3\n4\n5\n6\n")
	lf.draw("1\n2\n")
	lf.draw("1\n2\n3\n")
	lf.finish("1\n2\n3\n4\n5\n6\n7\n")

	want := "\x1b[3A\r\x1b[J" + overflowNotice + "\n" + "\x1b[1A\r\x1b[J1\n2\n3\n4\n5\n6\n7\n"
	if got := out.String(); got != want {
		t.Fatalf("overflow = %q\nwant      %q", got, want)
	}

	// The notice is gone from what remains on screen: only the final frame
	// follows the last erase.
	if got := out.String(); strings.Contains(got[strings.LastIndex(got, "\x1b[J"):], "Checking network status") {
		t.Fatal("the notice survives the final frame")
	}
}

// liveFixture is a prober whose data size blocks until release closes.
func liveFixture(t *testing.T) (*network.NodeProber, network.Deployment, chan struct{}) {
	t.Helper()

	dataDir := t.TempDir()
	root := filepath.Join(dataDir, "ethereum-hoodi")

	for _, d := range []string{"execution-reth-hoodi", "consensus-silver-hoodi"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	release := make(chan struct{})

	p := &network.NodeProber{
		DataDir: dataDir,
		Pods:    func(context.Context, string) ([]network.PodStatus, error) { return []network.PodStatus{}, nil },
		Forward: func(context.Context, string, string, int) (string, func(), error) {
			return "", nil, errors.New("no forwards in this test")
		},
		DiskUsage: func(context.Context, string) (uint64, bool, error) { return 0, true, nil },
		NodeDiskUsage: func(ctx context.Context, dirs []string) (map[string]uint64, error) {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			return map[string]uint64{
				filepath.Join(root, "execution-reth-hoodi"):   96 << 30,
				filepath.Join(root, "consensus-silver-hoodi"): 50 << 30,
			}, nil
		},
		FreeBytes: func(string) (uint64, error) { return 1319413953331, nil },
	}

	d := network.Deployment{Type: "ethereum", ID: "hoodi", Namespace: "ethereum-hoodi", Network: "hoodi", ExecutionClient: "reth", ConsensusClient: "silver"}

	return p, d, release
}

// syncBuffer is a bytes.Buffer safe to read while liveStatus writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.String()
}

// One-shot on a terminal: frames while the size is measured, a static
// final frame with the size, cursor hidden then restored.
func TestLiveStatus_DrawsProgressThenFinal(t *testing.T) {
	p, d, release := liveFixture(t)

	var out syncBuffer

	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(out.String(), "measuring…") && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
	}()

	report, interrupted := liveStatus(context.Background(), p, []network.Deployment{d}, network.StatusOptions{}, renderOptions{},
		&out, func() int { return 120 }, func() int { return 60 }, nil)
	if interrupted {
		t.Fatal("interrupted")
	}

	got := out.String()
	if !strings.HasPrefix(got, "\x1b[?25l") || !strings.HasSuffix(got, "\x1b[?25h") {
		t.Fatalf("cursor not hidden/restored: %q", got)
	}

	if !strings.Contains(got, "\x1b[J") {
		t.Fatal("no in-place redraw")
	}

	last := got[strings.LastIndex(got, "\x1b[J")+len("\x1b[J"):]
	if !strings.Contains(last, "exec 96 GiB · cons 50 GiB · 1.2 TiB free") || strings.ContainsAny(last, "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏") {
		t.Fatalf("final frame:\n%s", last)
	}

	if s := report.Nodes[0].Storage; s == nil || s.Pending || s.ExecutionBytes != 96<<30 {
		t.Fatalf("report storage = %+v", s)
	}
}

// Ctrl-C mid-measurement: returns interrupted and the cursor comes back.
func TestLiveStatus_InterruptRestoresCursor(t *testing.T) {
	p, d, release := liveFixture(t)
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())

	var out syncBuffer

	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(out.String(), "measuring…") && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()

	_, interrupted := liveStatus(ctx, p, []network.Deployment{d}, network.StatusOptions{}, renderOptions{},
		&out, func() int { return 120 }, func() int { return 60 }, nil)
	if !interrupted {
		t.Fatal("not interrupted")
	}

	if got := out.String(); !strings.HasSuffix(got, "\x1b[?25h") {
		t.Fatalf("cursor not restored: %q", got)
	}
}

// --watch on a terminal: the first tick fills in progressively (the data
// size shows "measuring…" first), later ticks redraw complete frames.
func TestWatchStatus_FirstTickProgressive(t *testing.T) {
	p, d, release := liveFixture(t)

	var out syncBuffer

	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(out.String(), "measuring…") && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	err := watchStatus(ctx, ui.NewForTest(&bytes.Buffer{}, &bytes.Buffer{}), p, func() []network.Deployment { return []network.Deployment{d} },
		&network.StatusOptions{}, time.Second, &out, func() int { return 120 })
	if err != nil {
		t.Fatal(err)
	}

	got := out.String()
	measuring := strings.Index(got, "measuring…")
	sized := strings.Index(got, "exec 96 GiB · cons 50 GiB · 1.2 TiB free")

	if measuring < 0 || sized < measuring {
		t.Fatalf("want a measuring frame before the sized one:\n%q", got)
	}

	if !strings.HasSuffix(got, "\x1b[?25h") {
		t.Fatal("cursor not restored")
	}

	// The second tick (after 1s) must not blank the size again.
	if strings.Count(got, "measuring…") > 0 && strings.LastIndex(got, "measuring…") > sized {
		t.Fatalf("a later frame went back to measuring:\n%q", got)
	}
}

// Mid-way frames: a node that is in before eRPC isn't called
// unregistered, and an eRPC table listing a node still being checked
// doesn't show it as failed.
func TestRenderStatus_MixedPendingFrames(t *testing.T) {
	// Node done, eRPC pending (Gather leaves the node unlinked).
	n := syncedNode()
	n.ERPC = nil
	out := render(network.StatusReport{
		Time:  sampleNow,
		ERPC:  network.ERPCStatus{Endpoint: network.ERPCEndpoint, Health: network.ERPCUnknown, Pending: true},
		Nodes: []network.NodeStatus{n},
	}, renderOptions{Spinner: "⠹"})

	if strings.Contains(out, "not registered") || !strings.Contains(out, "✓ Synced — head block 1,834,001\n") {
		t.Fatalf("node-before-eRPC frame:\n%s", out)
	}

	// eRPC done, node pending.
	p := network.NodeStatus{Deployment: syncedNode().Deployment, Pending: true}
	out = render(network.StatusReport{Time: sampleNow, ERPC: sampleERPC("obol-rpc-mainnet"), Nodes: []network.NodeStatus{p}}, renderOptions{Spinner: "⠹"})

	if !strings.Contains(out, "● local ethereum/hoodi (checking…)") || strings.Contains(out, "()") {
		t.Fatalf("eRPC-before-node frame:\n%s", out)
	}
}

func staleCacheFixture(t *testing.T, age time.Duration) (*network.NodeProber, network.Deployment, chan struct{}) {
	t.Helper()

	p, d, release := liveFixture(t)
	p.SizeCache = network.NewSizeCache(t.TempDir())

	measured := time.Now().Add(-age)
	if err := p.SizeCache.Store(d.Namespace, network.SizeSample{
		Path: filepath.Join(p.DataDir, d.Namespace), ExecutionBytes: 90 << 30, ConsensusBytes: 45 << 30, MeasuredAt: measured,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}

	return p, d, release
}

// Only a stale size and a slow du: the one-shot ends after the short wait
// with the stale size and starts the detached refresh; a fresh size
// needs neither.
func TestLiveStatus_StaleSizeStartsBackgroundRefresh(t *testing.T) {
	p, d, release := staleCacheFixture(t, 2*time.Hour)
	defer close(release)

	p.SizeStaleWait = 50 * time.Millisecond

	var (
		out   syncBuffer
		calls int
	)

	report, interrupted := liveStatus(context.Background(), p, []network.Deployment{d}, network.StatusOptions{}, renderOptions{},
		&out, func() int { return 120 }, func() int { return 60 }, func() bool { calls++; return true })
	if interrupted || calls != 1 {
		t.Fatalf("interrupted=%v refresh calls=%d", interrupted, calls)
	}

	if s := report.Nodes[0].Storage; s == nil || !s.Stale || s.ExecutionBytes != 90<<30 {
		t.Fatalf("storage = %+v", s)
	}

	got := out.String()
	if last := got[strings.LastIndex(got, "\x1b[J"):]; !strings.Contains(last, "exec 90 GiB · cons 45 GiB (2h ago, refreshing in the background)") {
		t.Fatalf("final frame:\n%s", last)
	}

	// Fresh cache: no du wait, no refresh.
	p2, d2, release2 := staleCacheFixture(t, time.Minute)
	defer close(release2)

	calls = 0

	report, _ = liveStatus(context.Background(), p2, []network.Deployment{d2}, network.StatusOptions{}, renderOptions{},
		&syncBuffer{}, func() int { return 120 }, func() int { return 60 }, func() bool { calls++; return true })
	if calls != 0 || report.Nodes[0].Storage.Stale {
		t.Fatalf("fresh cache: refresh calls=%d storage=%+v", calls, report.Nodes[0].Storage)
	}
}

// The detached child: measures regardless of the cache, needs no cluster,
// and removes the refresh lock.
func TestNetworkStatus_RefreshSizesNeedsNoClusterAndUnlocks(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.StateDir = t.TempDir()

	cache := network.NewSizeCache(cfg.StateDir)
	if _, ok := cache.TryLockRefresh(time.Now()); !ok {
		t.Fatal("lock")
	}

	root := newRootCommand(cfg)
	if err := root.Run(context.Background(), []string{"obol", "network", "status", "--refresh-sizes"}); err != nil {
		t.Fatalf("refresh-sizes: %v", err)
	}

	if _, ok := cache.TryLockRefresh(time.Now()); !ok {
		t.Fatal("the refresh lock was left behind")
	}
}

// A terminal too short for the frame: one static line while the size is
// measured (not a blank screen), then the final frame replaces it.
func TestLiveStatus_ShortTerminalShowsNotice(t *testing.T) {
	p, d, release := liveFixture(t)

	var out syncBuffer

	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for !strings.Contains(out.String(), overflowNotice) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}

		close(release)
	}()

	_, interrupted := liveStatus(context.Background(), p, []network.Deployment{d}, network.StatusOptions{}, renderOptions{},
		&out, func() int { return 120 }, func() int { return 4 }, nil)
	if interrupted {
		t.Fatal("interrupted")
	}

	got := out.String()
	if strings.Count(got, overflowNotice) != 1 {
		t.Fatalf("want the notice once, got:\n%q", got)
	}

	final := got[strings.LastIndex(got, "\x1b[J"):]
	if strings.Contains(final, overflowNotice) || !strings.Contains(final, "exec 96 GiB · cons 50 GiB") {
		t.Fatalf("final frame:\n%q", final)
	}
}

// Pipes and other non-terminals never get the live frame (or its
// overflow notice): they print the final report once.
func TestCanDrawLive_NotOnNonTTY(t *testing.T) {
	var out bytes.Buffer

	if canDrawLive(ui.NewForTest(&out, &out)) {
		t.Fatal("live drawing on a non-TTY")
	}
}
