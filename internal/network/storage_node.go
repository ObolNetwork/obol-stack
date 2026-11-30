package network

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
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
// counts nothing. It runs one read-only `du -sk` with the paths as
// separate arguments (no shell), mapping <DataDir>/x to /data/x, the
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
		argv := []string{"du", "-sk", "--"}

		for _, dir := range dirs {
			rel, err := filepath.Rel(cfg.DataDir, dir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return nil, fmt.Errorf("%s is not under the data dir %s", dir, cfg.DataDir)
			}

			nodePath := "/data/" + filepath.ToSlash(rel)
			toHost[nodePath] = dir
			argv = append(argv, nodePath)
		}

		// Interactive calls get nodeDiskUsageTimeout; a caller that set a
		// longer deadline (the detached size refresher) keeps it, so a large
		// node can still be measured once and cached.
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) <= nodeDiskUsageTimeout {
			var cancel context.CancelFunc

			ctx, cancel = context.WithTimeout(ctx, nodeDiskUsageTimeout)
			defer cancel()
		}

		out, err := nodeDUExec(ctx, container, argv...)

		sizes := parseDUOutput(out, toHost)
		if len(sizes) == 0 && err != nil {
			return nil, err
		}

		// du exits non-zero if one path vanished; keep the ones it measured.
		return sizes, nil
	}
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
