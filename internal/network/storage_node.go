package network

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/config"
)

// nodeDiskUsageTimeout bounds the one du run inside the k3d node.
const nodeDiskUsageTimeout = 20 * time.Second

// errSizeTimedOut marks a size measurement cut short by its deadline.
var errSizeTimedOut = errors.New("size measurement timed out")

// nodeDUExec runs argv in the k3d node container and returns stdout.
// Swappable for tests.
var nodeDUExec = func(ctx context.Context, container string, argv ...string) ([]byte, error) {
	args := append([]string{"exec", container}, argv...)

	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("docker exec %s: %w: %s", container, err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

// k3dNodeDiskUsage measures data directories from inside the k3d node,
// where they are readable: local-path PVC directories belong to each
// client's uid (often 10001 or root, mode 2770), so a walk as the user
// counts nothing. It runs one read-only `timeout <secs> du -sk` with the
// paths as separate arguments (no shell), mapping <DataDir>/x to /data/x, the
// node's mount of the data dir. Only for the k3d backend; nil otherwise.
func k3dNodeDiskUsage(cfg *config.Config) func(ctx context.Context, dirs []string) (map[string]uint64, error) {
	backend := "k3d"
	if data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, ".stack-backend")); err == nil {
		backend = strings.TrimSpace(string(data))
	}

	if backend != "k3d" {
		return nil
	}

	return func(ctx context.Context, dirs []string) (map[string]uint64, error) {
		data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, ".stack-id"))
		if err != nil {
			return nil, fmt.Errorf("stack ID: %w", err)
		}

		stackID := strings.TrimSpace(string(data))
		if stackID == "" {
			return nil, errors.New("stack ID is empty")
		}

		container := "k3d-obol-stack-" + stackID + "-server-0"

		toHost := map[string]string{}
		paths := []string{}

		for _, dir := range dirs {
			rel, err := filepath.Rel(cfg.DataDir, dir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return nil, fmt.Errorf("%s is not under the data dir %s", dir, cfg.DataDir)
			}

			nodePath := "/data/" + filepath.ToSlash(rel)
			toHost[nodePath] = dir
			paths = append(paths, nodePath)
		}

		// Interactive calls get nodeDiskUsageTimeout; a caller that set a
		// longer deadline (the size refreshers) keeps it, so a large node
		// can still be measured once and cached.
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) <= nodeDiskUsageTimeout {
			var cancel context.CancelFunc

			ctx, cancel = context.WithTimeout(ctx, nodeDiskUsageTimeout)
			defer cancel()
		}

		// docker exec doesn't stop the process in the node when the client
		// goes (Ctrl-C, deadline), so du is bounded in the node too:
		// `timeout` (GNU coreutils in the k3s image) ends it at the same
		// deadline.
		dl, _ := ctx.Deadline()
		secs := max(1, int(math.Ceil(time.Until(dl).Seconds())))

		duArgv := append([]string{"du", "-sk", "--"}, paths...)
		argv := append([]string{"timeout", "-k", "5", strconv.Itoa(secs)}, duArgv...) //nolint:goconst // argv of the in-node command

		out, err := nodeDUExec(ctx, container, argv...)
		if err != nil && missingExecutable(err) {
			out, err = nodeDUExec(ctx, container, duArgv...) // a node image without timeout
		}

		if err != nil && (ctx.Err() != nil || duTimedOut(err)) {
			err = fmt.Errorf("%w after %ds: %w", errSizeTimedOut, secs, err)
		}

		sizes := parseDUOutput(out, toHost)
		if len(sizes) == 0 && err != nil {
			return nil, err
		}

		// du exits non-zero if one path vanished or time ran out; the
		// paths it measured are kept, the error says why others are not.
		return sizes, err
	}
}

// duTimedOut reports the exit status `timeout` gives when it ended du
// (124, or 137 when it had to kill it).
func duTimedOut(err error) bool {
	var ee *exec.ExitError

	return errors.As(err, &ee) && (ee.ExitCode() == 124 || ee.ExitCode() == 137)
}

// missingExecutable reports docker exec failing because the command isn't
// in the container (exit 126/127).
func missingExecutable(err error) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) && (ee.ExitCode() == 126 || ee.ExitCode() == 127) {
		return true
	}

	return strings.Contains(err.Error(), "executable file not found")
}

// parseDUOutput reads `du -sk` lines ("<KiB>\t<path>") into host-path
// sizes in bytes, ignoring paths it wasn't asked about.
func parseDUOutput(out []byte, toHost map[string]string) map[string]uint64 {
	sizes := map[string]uint64{}

	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		kib, path, ok := strings.Cut(sc.Text(), "\t")
		if !ok {
			continue
		}

		host, known := toHost[strings.TrimSpace(path)]
		if !known {
			continue
		}

		n, err := strconv.ParseUint(strings.TrimSpace(kib), 10, 64)
		if err != nil {
			continue
		}

		sizes[host] = n * 1024
	}

	return sizes
}
