package defaults

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/embed"
	"github.com/ObolNetwork/obol-stack/internal/fsutil"
	"github.com/ObolNetwork/obol-stack/internal/images"
)

const (
	backendK3d = "k3d"
	backendK3s = "k3s"

	stackIDFile          = ".stack-id"
	stackBackendFile     = ".stack-backend"
	litellmMasterKeyFile = ".litellm-master-key"
	stampFile            = ".obol-defaults-stamp"
	// devImageTagFile records the tag the dev-mode manifest rewrite stamped
	// the locally-built images with. internal/stack reads it at build time so
	// the image it builds/imports matches what the rendered manifests pin —
	// even if HEAD moved between `stack init` and `stack up`.
	devImageTagFile = ".dev-image-tag"
)

// DevImageTag returns the tag used for locally-built dev images under
// OBOL_DEVELOPMENT. It is `dev-<short-git-sha>` of the working tree, so each
// branch/worktree builds a distinct tag and parallel dev stacks sharing one
// Docker daemon never clobber each other's images (the `:latest` collision that
// let a sibling worktree's build poison an unrelated stack). Committing changes
// the SHA and triggers a fresh build; uncommitted changes reuse the committed
// tag unless OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES is set. Falls back to `latest`
// when the source is not a git checkout (e.g. a tarball build), preserving the
// previous behaviour there.
func DevImageTag() string {
	cmd := exec.Command("git", "rev-parse", "--short=12", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "latest"
	}
	sha := strings.TrimSpace(string(out))
	if !regexp.MustCompile(`^[0-9a-f]{7,40}$`).MatchString(sha) {
		return "latest"
	}
	return "dev-" + sha
}

// ReadDevImageTag returns the dev image tag persisted at RefreshInfrastructure
// time, or "latest" if none was recorded (non-dev install, or pre-dates this
// mechanism). internal/stack uses it to tag the images it builds.
func ReadDevImageTag(cfg *config.Config) string {
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, devImageTagFile))
	if err != nil {
		return "latest"
	}
	tag := strings.TrimSpace(string(data))
	if tag == "" {
		return "latest"
	}
	return tag
}

// ResolveWorkloadImage returns the image reference for stack-owned workloads
// created dynamically at runtime (tunnel storefront, demo-server) rather than
// through the rendered defaults tree. Under OBOL_DEVELOPMENT it pins the
// locally-imported tag recorded at RefreshInfrastructure time, matching what
// `stack up` builds and imports into the cluster. images.Resolve alone returns
// `:latest` in dev mode, which imagePullPolicy IfNotPresent then satisfies
// from a stale registry pull instead of the local build.
func ResolveWorkloadImage(cfg *config.Config, repo string) string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OBOL_DEVELOPMENT")), "true") {
		return images.ResolveDev(repo, ReadDevImageTag(cfg))
	}
	return images.Resolve(repo)
}

// RefreshInfrastructureIfChanged refreshes the generated defaults tree when
// the embedded infrastructure assets, backend, or stack ID changed. Hand-edited
// files are preserved (see RefreshInfrastructure); callers with a UI should
// use RefreshInfrastructure + ReportRefresh so kept files are surfaced.
func RefreshInfrastructureIfChanged(cfg *config.Config, backendName, stackID string) (bool, error) {
	res, err := RefreshInfrastructure(cfg, backendName, stackID, RefreshOptions{})
	return res.Refreshed, err
}

// EnsureLiteLLMMasterKey returns the stack's random 256-bit LiteLLM master key,
// generating and persisting it (0600) in cfg.ConfigDir/.litellm-master-key on
// first init so the master key cannot be predicted from the 2-word petname
// cluster ID exposed on Kubernetes node labels and metrics.
func EnsureLiteLLMMasterKey(cfg *config.Config) (string, error) {
	return EnsureLiteLLMMasterKeyFor(cfg, "", false)
}

// EnsureLiteLLMMasterKeyFor is EnsureLiteLLMMasterKey, except that with
// adoptLegacy it records the pre-v0.19 "sk-obol-<stackID>" key instead of a
// random one: for re-initialising a stack whose cluster (and its
// litellm-secrets) is kept.
func EnsureLiteLLMMasterKeyFor(cfg *config.Config, stackID string, adoptLegacy bool) (string, error) {
	path := filepath.Join(cfg.ConfigDir, litellmMasterKeyFile)
	if data, err := os.ReadFile(path); err == nil {
		if key := strings.TrimSpace(string(data)); key != "" {
			return key, nil
		}
	}
	var key string
	if adoptLegacy && stackID != "" {
		key = "sk-obol-" + stackID
	} else {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("generate LiteLLM master key: %w", err)
		}
		key = "sk-obol-" + hex.EncodeToString(buf)
	}
	if err := fsutil.WriteSecret(path, []byte(key+"\n")); err != nil {
		return "", fmt.Errorf("write LiteLLM master key: %w", err)
	}
	return key, nil
}

// RotateLegacyLiteLLMMasterKey replaces the pre-v0.19 master key
// "sk-obol-<stackID>", which anyone can derive from the stack's public petname,
// with a random one in cfg.ConfigDir/.litellm-master-key. Reports whether it
// rotated. Call it before RefreshInfrastructure: the render stamp hashes the
// key, so the new key reaches litellm-secrets (Reloader rolls LiteLLM) on the
// same `obol stack up`. Every other holder reads litellm-secrets live (obol
// CLI, serviceoffer-controller, x402-verifier) or no longer holds the master
// key at all (agents use per-caller LiteLLM tokens), so nothing else needs a
// manual step.
func RotateLegacyLiteLLMMasterKey(cfg *config.Config, stackID string) (bool, error) {
	if cfg == nil || cfg.ConfigDir == "" || stackID == "" {
		return false, nil
	}
	if LiteLLMMasterKey(cfg, stackID) != "sk-obol-"+stackID {
		return false, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return false, fmt.Errorf("generate LiteLLM master key: %w", err)
	}
	if err := fsutil.WriteSecret(filepath.Join(cfg.ConfigDir, litellmMasterKeyFile), []byte("sk-obol-"+hex.EncodeToString(buf)+"\n")); err != nil {
		return false, fmt.Errorf("write LiteLLM master key: %w", err)
	}
	return true, nil
}

// SetLiteLLMMasterKey records key as the stack's LiteLLM master key, for when
// the in-cluster litellm-secrets is restored from an archive. Reports whether
// the recorded key changed.
func SetLiteLLMMasterKey(cfg *config.Config, key string) (bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return false, errors.New("empty LiteLLM master key")
	}
	path := filepath.Join(cfg.ConfigDir, litellmMasterKeyFile)
	if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) == key {
		return false, nil
	}
	if err := fsutil.WriteSecret(path, []byte(key+"\n")); err != nil {
		return false, fmt.Errorf("write LiteLLM master key: %w", err)
	}
	return true, nil
}

// LiteLLMMasterKey resolves the LiteLLM master key for cfg: prefers the
// persisted random .litellm-master-key written by stack init, falling back to
// legacy "sk-obol-<stackID>" so pre-v0.19 clusters upgraded in place without
// re-init keep working seamlessly.
func LiteLLMMasterKey(cfg *config.Config, fallbackStackID string) string {
	if cfg != nil && cfg.ConfigDir != "" {
		if data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, litellmMasterKeyFile)); err == nil {
			if key := strings.TrimSpace(string(data)); key != "" {
				return key
			}
		}
		if fallbackStackID == "" {
			fallbackStackID = StackID(cfg)
		}
	}
	if fallbackStackID == "" {
		return "sk-obol-default"
	}
	return "sk-obol-" + fallbackStackID
}

// renderInfrastructure writes the embedded infrastructure defaults for the
// current stack into defaultsDir, with placeholders and image refs resolved.
func renderInfrastructure(cfg *config.Config, defaultsDir, backendName, stackID string) error {
	replacements, err := InfrastructureReplacements(backendName, stackID)
	if err != nil {
		return err
	}
	// The master key is resolved here only (needs cfg for .litellm-master-key);
	// InfrastructureReplacements deliberately has no stack-ID fallback for it.
	replacements["{{LITELLM_MASTER_KEY}}"] = LiteLLMMasterKey(cfg, stackID)

	if err := embed.CopyDefaults(defaultsDir, replacements); err != nil {
		return err
	}

	// Rewrite stack-owned image placeholders (and any legacy pin form) to
	// the policy from internal/images. Digests are never stored in git —
	// production binds short-SHA + registry digest at apply time; dev uses
	// the per-commit local-import tag. See internal/images package docs.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OBOL_DEVELOPMENT")), "true") {
		devTag := DevImageTag()
		if err := images.RewriteTree(defaultsDir, func(repo string) string {
			return images.ResolveDev(repo, devTag)
		}); err != nil {
			return fmt.Errorf("rewrite managed image refs (dev): %w", err)
		}
		if err := os.WriteFile(filepath.Join(cfg.ConfigDir, devImageTagFile), []byte(devTag), 0o600); err != nil {
			return fmt.Errorf("persist dev image tag: %w", err)
		}
	} else {
		var missing []string
		resolve := func(repo string) string {
			ref, err := images.ResolveChecked(repo)
			if errors.Is(err, images.ErrTagNotFound) {
				missing = append(missing, ref)
			}
			return ref
		}
		if err := images.RewriteTree(defaultsDir, resolve); err != nil {
			return fmt.Errorf("rewrite managed image refs: %w", err)
		}
		// Fail before anything is applied: rolling workloads to a tag that
		// was never published leaves them in ImagePullBackOff (and a fresh
		// install with none of these components).
		if err := unpublishedImagesError(missing); err != nil {
			return err
		}
	}

	return nil
}

// CheckPublishedImages fails when the registry has no image under a tag this
// build pins (stack up runs it before starting the cluster). Dev builds and
// OBOL_DEVELOPMENT pin :latest or local tags and always pass; registry
// outages pass too (see images.ResolveChecked). Lookups are cached, so the
// render that follows does not query the registry again.
func CheckPublishedImages() error {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OBOL_DEVELOPMENT")), "true") {
		return nil
	}
	var missing []string
	for _, repo := range images.Managed {
		if ref, err := images.ResolveChecked(repo); errors.Is(err, images.ErrTagNotFound) {
			missing = append(missing, ref)
		}
	}
	return unpublishedImagesError(missing)
}

func unpublishedImagesError(missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("this obol build (commit %s) pins images that are not published:\n  %s\n"+
		"the release is incomplete; reinstall a published release, or set OBOL_SKIP_IMAGE_DIGEST=true to apply the tags anyway",
		images.PinTag(), strings.Join(missing, "\n  "))
}

// InfrastructureReplacements returns the placeholder values used when copying
// embedded infrastructure defaults.
func InfrastructureReplacements(backendName, stackID string) (map[string]string, error) {
	ollamaHost := OllamaHostForBackend(backendName)

	ollamaHostIP, err := OllamaHostIPForBackend(backendName)
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"{{OLLAMA_HOST}}":    ollamaHost,
		"{{OLLAMA_HOST_IP}}": ollamaHostIP,
		"{{CLUSTER_ID}}":     stackID,
	}, nil
}

// DetectedBackendName reads the persisted backend choice, defaulting to k3d for
// legacy stacks that predate .stack-backend.
func DetectedBackendName(cfg *config.Config) string {
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, stackBackendFile))
	if err != nil {
		return backendK3d
	}

	backendName := strings.TrimSpace(string(data))
	if backendName == "" {
		return backendK3d
	}

	return backendName
}

// StackID reads the persisted stack ID.
func StackID(cfg *config.Config) string {
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, stackIDFile))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}

func infrastructureStamp(cfg *config.Config, backendName, stackID string) (string, error) {
	digest, err := embed.InfrastructureDigest()
	if err != nil {
		return "", err
	}

	// image= forces a re-copy when the binary's GitCommit (or, in dev mode,
	// the checkout's dev-<sha> tag) changes so image pins and the persisted
	// dev tag track the current build even if template bytes are unchanged.
	identity := images.StampIdentity()
	if identity == "dev" {
		identity = "dev:" + DevImageTag()
	}

	// mkey= re-renders when the LiteLLM master key changes (e.g. restored by
	// obol stack import), so litellm-secrets never lags the key file. Only a
	// truncated hash is stored.
	sum := sha256.Sum256([]byte(LiteLLMMasterKey(cfg, stackID)))

	return fmt.Sprintf("digest=%s\nbackend=%s\nstackID=%s\nimage=%s\nmkey=%s\n",
		digest, backendName, stackID, identity, hex.EncodeToString(sum[:8])), nil
}

// OllamaHostForBackend returns the hostname/IP that reaches the host Ollama
// instance from inside the cluster.
func OllamaHostForBackend(backendName string) string {
	if backendName == backendK3s {
		return "127.0.0.1"
	}

	if runtime.GOOS == "darwin" {
		return "host.docker.internal"
	}

	return "host.k3d.internal"
}

// OllamaHostIPForBackend resolves the Ollama host to an IP address.
// ClusterIP+Endpoints requires an IP, not a hostname.
//
// Resolution order on darwin+k3d:
//  1. Resolve host.docker.internal from inside a transient Docker container
//     (works for Docker Desktop, Colima, Rancher Desktop — each exposes a
//     different host gateway IP, but all expose host.docker.internal inside
//     containers).
//  2. Fall back to the Docker Desktop magic gateway IP (192.168.65.254) so
//     Docker Desktop users without a working `docker` CLI still work.
//
// Whatever the backend resolves to, the result is never a loopback address:
// see the guard below.
func OllamaHostIPForBackend(backendName string) (string, error) {
	ip, err := resolveOllamaHostIP(backendName)
	if err != nil {
		return "", err
	}

	// Kubernetes rejects loopback addresses in Endpoints (enforced since v1.33):
	// inside a pod's network namespace 127.0.0.1 is the pod itself, not the host,
	// so such an endpoint could never have worked. k3s hits this by design — it
	// runs directly on the host, so OllamaHostForBackend returns 127.0.0.1 — and
	// some Docker runtimes map host.docker.internal to loopback too. Substitute
	// the host's primary routable address, which is what pods can actually reach.
	if parsed := net.ParseIP(ip); parsed != nil && parsed.IsLoopback() {
		hostIP, hostErr := hostPrimaryIP()
		if hostErr != nil {
			return "", fmt.Errorf(
				"Ollama host resolved to loopback address %q, which Kubernetes rejects in Endpoints, "+
					"and no routable host address could be determined: %w", ip, hostErr)
		}

		return hostIP, nil
	}

	return ip, nil
}

// hostPrimaryIP returns the host's primary routable IPv4 address — the address
// pods reach the host on when the cluster runs on that same host.
func hostPrimaryIP() (string, error) {
	// A UDP "dial" sends no packets; it only asks the kernel which route it
	// would take, which yields the address of the default-route interface.
	// 192.0.2.1 is TEST-NET-1 (RFC 5737) and is never actually contacted.
	if conn, dialErr := net.Dial("udp", "192.0.2.1:80"); dialErr == nil {
		defer conn.Close()

		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && !addr.IP.IsLoopback() {
			if v4 := addr.IP.To4(); v4 != nil {
				return v4.String(), nil
			}
		}
	}

	// No default route (isolated or air-gapped host): take the first up,
	// non-loopback IPv4 address instead.
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("enumerate network interfaces: %w", err)
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}

		addrs, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}

		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP.IsLoopback() {
				continue
			}

			if v4 := ipNet.IP.To4(); v4 != nil {
				return v4.String(), nil
			}
		}
	}

	return "", errors.New("no routable non-loopback IPv4 address found on any interface")
}

// resolveOllamaHostIP performs the per-backend resolution. Callers should use
// OllamaHostIPForBackend, which additionally rejects loopback results.
func resolveOllamaHostIP(backendName string) (string, error) {
	host := OllamaHostForBackend(backendName)

	if net.ParseIP(host) != nil {
		return host, nil
	}

	addrs, err := net.LookupHost(host)
	if err == nil && len(addrs) > 0 {
		return addrs[0], nil
	}

	if backendName == backendK3d {
		if ip, dockerErr := ResolveHostGatewayViaDocker(); dockerErr == nil {
			return ip, nil
		}

		if runtime.GOOS == "darwin" {
			return DockerDesktopGatewayIP(), nil
		}

		if runtime.GOOS == "linux" {
			ip, bridgeErr := DockerBridgeGatewayIP()
			if bridgeErr == nil {
				return ip, nil
			}

			return "", fmt.Errorf("cannot resolve Ollama host %q to IP: %w; docker0 fallback also failed: %w", host, err, bridgeErr)
		}
	}

	return "", fmt.Errorf("cannot resolve Ollama host %q to IP: %w\n\tEnsure Docker Desktop, Colima, or Rancher Desktop is running", host, err)
}

// DockerDesktopGatewayIP returns the Docker Desktop VM gateway IP.
//
// This is a hardcoded magic value valid only for Docker Desktop on macOS.
// Colima and Rancher Desktop use different bridge IPs (e.g. 192.168.5.2 for
// Colima's default profile), so prefer ResolveHostGatewayViaDocker which
// works across all macOS Docker runtimes.
func DockerDesktopGatewayIP() string {
	return "192.168.65.254"
}

// ResolveHostGatewayViaDocker asks the local Docker daemon to resolve the
// host gateway by running a tiny container that prints the IP of
// host.docker.internal. This works on Docker Desktop, Colima, and Rancher
// Desktop because all three expose host.docker.internal inside containers
// and map it to whatever bridge gateway their VM is using.
//
// Falls back to --add-host=host.docker.internal:host-gateway when the bare
// hostname is not pre-populated by the runtime.
func ResolveHostGatewayViaDocker() (string, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return "", fmt.Errorf("docker CLI not found: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, args := range [][]string{
		{"run", "--rm", "alpine:3", "getent", "hosts", "host.docker.internal"},
		{"run", "--rm", "--add-host=host.docker.internal:host-gateway", "alpine:3", "getent", "hosts", "host.docker.internal"},
	} {
		out, err := exec.CommandContext(ctx, "docker", args...).Output()
		if err != nil {
			continue
		}

		fields := strings.Fields(strings.TrimSpace(string(out)))
		if len(fields) < 1 {
			continue
		}

		if ip := net.ParseIP(fields[0]); ip != nil && ip.To4() != nil {
			return ip.String(), nil
		}
	}

	return "", errors.New("docker host gateway resolution returned no IPv4 address")
}

// DockerBridgeGatewayIP returns the IPv4 address of an active Docker bridge
// interface.
func DockerBridgeGatewayIP() (string, error) {
	if ip, err := BridgeInterfaceIP("docker0"); err == nil {
		return ip, nil
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("cannot list network interfaces: %w", err)
	}

	for _, iface := range ifaces {
		if !strings.HasPrefix(iface.Name, "br-") {
			continue
		}
		if ip, err := BridgeInterfaceIP(iface.Name); err == nil {
			return ip, nil
		}
	}

	return "", errors.New("no active Docker bridge interface found (docker0 or br-*)")
}

// BridgeInterfaceIP returns the IPv4 address of a named network interface.
func BridgeInterfaceIP(name string) (string, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return "", fmt.Errorf("interface %s not found: %w", name, err)
	}

	if iface.Flags&net.FlagUp == 0 {
		return "", fmt.Errorf("interface %s is down", name)
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return "", fmt.Errorf("cannot get addresses for %s: %w", name, err)
	}

	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.To4() != nil {
			return ipNet.IP.String(), nil
		}
	}

	return "", fmt.Errorf("no IPv4 address found on interface %s", name)
}
