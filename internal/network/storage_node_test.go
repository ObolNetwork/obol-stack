package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/config"
)

// The host walk can't read the clients' PVC dirs; the node fallback fills
// in exactly those, and the sizes are no longer partial.
func TestStorage_NodeFallbackFillsUnreadableDirs(t *testing.T) {
	dataDir := t.TempDir()
	root := filepath.Join(dataDir, "ethereum-hoodi")

	for _, d := range []string{"execution-reth-hoodi", "consensus-silver-hoodi", "something-else"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var asked []string

	p := &NodeProber{
		DataDir: dataDir,
		DiskUsage: func(context.Context, string) (uint64, bool, error) {
			return 0, true, nil // unreadable, as for a 10001-owned dir
		},
		NodeDiskUsage: func(_ context.Context, dirs []string) (map[string]uint64, error) {
			asked = append(asked, dirs...)

			return map[string]uint64{
				filepath.Join(root, "execution-reth-hoodi"):   300 << 30,
				filepath.Join(root, "consensus-silver-hoodi"): 40 << 30,
			}, nil
		},
	}

	st := p.storage(context.Background(), Deployment{Namespace: "ethereum-hoodi"}, nil)
	if st == nil {
		t.Fatal("no storage status")
	}

	if st.Partial || st.ExecutionBytes != 300<<30 || st.ConsensusBytes != 40<<30 {
		t.Fatalf("got %+v", st)
	}

	slices.Sort(asked)
	if want := []string{filepath.Join(root, "consensus-silver-hoodi"), filepath.Join(root, "execution-reth-hoodi")}; !slices.Equal(asked, want) {
		t.Errorf("asked the node for %v, want only the unreadable PVC dirs %v", asked, want)
	}
}

// When the node can't help either, the result stays partial ("unknown").
func TestStorage_NodeFallbackFailureStaysPartial(t *testing.T) {
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "ethereum-hoodi", "execution-reth-hoodi"), 0o755); err != nil {
		t.Fatal(err)
	}

	p := &NodeProber{
		DataDir:       dataDir,
		DiskUsage:     func(context.Context, string) (uint64, bool, error) { return 0, true, nil },
		NodeDiskUsage: func(context.Context, []string) (map[string]uint64, error) { return nil, errors.New("no docker") },
	}

	if st := p.storage(context.Background(), Deployment{Namespace: "ethereum-hoodi"}, nil); st == nil || !st.Partial {
		t.Fatalf("got %+v, want partial", st)
	}
}

// One read-only du in the node: paths as separate argv (no shell), mapped
// from <DataDir>/x to /data/x; output parsed back to host paths.
func TestK3dNodeDiskUsage(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, ".stack-id"), []byte("fancy-fox\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := nodeDUExec
	t.Cleanup(func() { nodeDUExec = orig })

	var gotContainer string

	var gotArgv []string

	nodeDUExec = func(_ context.Context, container string, argv ...string) ([]byte, error) {
		gotContainer, gotArgv = container, argv

		return []byte("314572800\t/data/ethereum-hoodi/execution-reth-hoodi\n41943040\t/data/ethereum-hoodi/consensus-silver-hoodi\nbogus line\n"), nil
	}

	du := k3dNodeDiskUsage(&config.Config{ConfigDir: cfgDir, DataDir: dataDir})
	if du == nil {
		t.Fatal("no node fallback for the k3d backend")
	}

	exec := filepath.Join(dataDir, "ethereum-hoodi", "execution-reth-hoodi")
	cons := filepath.Join(dataDir, "ethereum-hoodi", "consensus-silver-hoodi")

	sizes, err := du(context.Background(), []string{exec, cons})
	if err != nil {
		t.Fatal(err)
	}

	if gotContainer != "k3d-obol-stack-fancy-fox-server-0" {
		t.Errorf("container %q", gotContainer)
	}

	// Bounded in the node too (Ctrl-C doesn't stop a docker exec'd du).
	if want := []string{"timeout", "-k", "5", "20", "du", "-sk", "--", "/data/ethereum-hoodi/execution-reth-hoodi", "/data/ethereum-hoodi/consensus-silver-hoodi"}; !slices.Equal(gotArgv, want) {
		t.Errorf("argv %q, want %q", gotArgv, want)
	}

	if sizes[exec] != 314572800*1024 || sizes[cons] != 41943040*1024 {
		t.Errorf("sizes %v", sizes)
	}

	if _, err := du(context.Background(), []string{"/etc"}); err == nil {
		t.Error("a path outside the data dir must be refused")
	}
}

func TestK3dNodeDiskUsage_NotForK3s(t *testing.T) {
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, ".stack-backend"), []byte("k3s\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if k3dNodeDiskUsage(&config.Config{ConfigDir: cfgDir, DataDir: t.TempDir()}) != nil {
		t.Error("k3s backend has no k3d node to exec into")
	}
}

// Interactive calls are capped at nodeDiskUsageTimeout; the detached
// refresher's longer deadline is kept so a large node can be measured.
func TestK3dNodeDiskUsage_DeadlineBounds(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, ".stack-id"), []byte("fancy-fox\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := nodeDUExec
	t.Cleanup(func() { nodeDUExec = orig })

	var left time.Duration

	nodeDUExec = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		dl, _ := ctx.Deadline()
		left = time.Until(dl)

		return nil, nil
	}

	du := k3dNodeDiskUsage(&config.Config{ConfigDir: cfgDir, DataDir: dataDir})
	dir := filepath.Join(dataDir, "ethereum-hoodi", "execution-reth-hoodi")

	_, _ = du(context.Background(), []string{dir})
	if left <= 0 || left > nodeDiskUsageTimeout {
		t.Errorf("no deadline: %v left, want <= %v", left, nodeDiskUsageTimeout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), SizeRefreshBound)
	defer cancel()

	_, _ = du(ctx, []string{dir})
	if left <= nodeDiskUsageTimeout {
		t.Errorf("refresher deadline clamped to %v", left)
	}
}

// The in-node timeout follows the caller's deadline: the refreshers' long
// bound, not the interactive 20s.
func TestK3dNodeDiskUsage_InNodeTimeoutFollowsDeadline(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, ".stack-id"), []byte("fancy-fox\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := nodeDUExec
	t.Cleanup(func() { nodeDUExec = orig })

	var gotArgv []string

	nodeDUExec = func(_ context.Context, _ string, argv ...string) ([]byte, error) {
		gotArgv = argv
		return nil, nil
	}

	du := k3dNodeDiskUsage(&config.Config{ConfigDir: cfgDir, DataDir: dataDir})

	ctx, cancel := context.WithTimeout(context.Background(), SizeRefreshBound)
	defer cancel()

	_, _ = du(ctx, []string{filepath.Join(dataDir, "ethereum-hoodi", "execution-reth-hoodi")})

	if want := []string{"timeout", "-k", "5", "900", "du", "-sk", "--", "/data/ethereum-hoodi/execution-reth-hoodi"}; !slices.Equal(gotArgv, want) {
		t.Errorf("argv %q, want %q", gotArgv, want)
	}
}

// A timeout (exit 124 from timeout, or the deadline) is reported as such,
// with the paths du finished; a node without timeout falls back to bare du.
func TestK3dNodeDiskUsage_TimeoutAndFallback(t *testing.T) {
	cfgDir, dataDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, ".stack-id"), []byte("fancy-fox\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := nodeDUExec
	t.Cleanup(func() { nodeDUExec = orig })

	exitErr := func(code int) error {
		err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
		if err == nil {
			t.Fatalf("exit %d: no error", code)
		}

		return err
	}

	du := k3dNodeDiskUsage(&config.Config{ConfigDir: cfgDir, DataDir: dataDir})
	exe := filepath.Join(dataDir, "ethereum-hoodi", "execution-reth-hoodi")
	cons := filepath.Join(dataDir, "ethereum-hoodi", "consensus-silver-hoodi")

	nodeDUExec = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("1\t/data/ethereum-hoodi/consensus-silver-hoodi\n"), exitErr(124)
	}

	sizes, err := du(context.Background(), []string{exe, cons})
	if !errors.Is(err, errSizeTimedOut) || sizes[cons] != 1024 || len(sizes) != 1 {
		t.Fatalf("timeout: sizes %v, err %v", sizes, err)
	}

	var calls [][]string

	nodeDUExec = func(_ context.Context, _ string, argv ...string) ([]byte, error) {
		calls = append(calls, argv)
		if argv[0] == "timeout" {
			return nil, exitErr(127)
		}

		return []byte("2\t/data/ethereum-hoodi/execution-reth-hoodi\n"), nil
	}

	sizes, err = du(context.Background(), []string{exe})
	if err != nil || sizes[exe] != 2048 || len(calls) != 2 || calls[1][0] != "du" {
		t.Fatalf("fallback: sizes %v, err %v, calls %q", sizes, err, calls)
	}
}
