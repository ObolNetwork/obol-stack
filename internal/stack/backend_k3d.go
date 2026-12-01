package stack

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/config"
	stackdefaults "github.com/ObolNetwork/obol-stack/internal/defaults"
	"github.com/ObolNetwork/obol-stack/internal/embed"
	"github.com/ObolNetwork/obol-stack/internal/tools"
	"github.com/ObolNetwork/obol-stack/internal/ui"
)

// tlsInsecureSkipVerify returns a TLS config that skips certificate verification.
// Used only for health-checking the local k3s API server which uses a self-signed cert.
func tlsInsecureSkipVerify() *tls.Config {
	return &tls.Config{InsecureSkipVerify: true} //nolint:gosec // local k3s health check only
}

const (
	k3dConfigFile = "k3d.yaml"

	// DefaultBindAddress is where k3d publishes the cluster API and ingress
	// ports by default, so neither LAN peers nor a VPS's public interface can
	// reach the unauthenticated operator routes (Docker's DNAT bypasses ufw's
	// INPUT rules). On native Linux Docker the docker0 bridge address is added
	// too (see defaultBindAddresses).
	DefaultBindAddress = "127.0.0.1"

	// BindAddressEnv overrides the host addresses used by obol stack init.
	BindAddressEnv = "OBOL_BIND_ADDRESS"
)

// defaultBridgeAddrFn returns the docker0 address on native Linux Docker, or
// "" (macOS, Docker Desktop, no docker0). Swappable for tests.
var defaultBridgeAddrFn = func() string {
	if runtime.GOOS != "linux" { //nolint:goconst // GOOS literal, as elsewhere in this package
		return ""
	}
	ip, err := stackdefaults.BridgeInterfaceIP("docker0")
	if err != nil {
		return ""
	}
	return ip
}

// defaultBindAddresses is 127.0.0.1 plus, on native Linux Docker, the docker0
// bridge address. Containers on the host (a dev container using
// host.docker.internal / host-gateway, both 172.17.0.1) keep reaching
// obol.stack and the API that way; the bridge is not reachable from the LAN.
func defaultBindAddresses() string {
	if br := defaultBridgeAddrFn(); br != "" {
		return DefaultBindAddress + "," + br
	}
	return DefaultBindAddress
}

// resolveBindAddresses parses --bind-address / OBOL_BIND_ADDRESS: one or more
// comma-separated IP literals. An unspecified address (0.0.0.0, ::) means all
// interfaces and must stand alone.
func resolveBindAddresses(setting string) ([]netip.Addr, error) {
	raw := strings.TrimSpace(setting)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(BindAddressEnv))
	}
	if raw == "" {
		raw = defaultBindAddresses()
	}
	var addrs []netip.Addr
	seen := map[netip.Addr]bool{}
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		addr, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("invalid bind address %q: want IP literals, comma-separated (e.g. 127.0.0.1 or 127.0.0.1,172.17.0.1)", part)
		}
		addr = addr.Unmap()
		if !seen[addr] {
			seen[addr] = true
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("invalid bind address %q: no addresses", raw)
	}
	if len(addrs) > 1 {
		for _, a := range addrs {
			if a.IsUnspecified() {
				return nil, fmt.Errorf("bind address %s means all interfaces and cannot be combined with others", a)
			}
		}
	}
	return addrs, nil
}

// bindPrefix is the "<ip>:" host-IP prefix of a k3d port mapping.
func bindPrefix(addr netip.Addr) string {
	if addr.Is6() {
		return "[" + addr.String() + "]:"
	}
	return addr.String() + ":"
}

// applyBindAddresses templates the k3d config for addrs: the first address
// takes the kubeAPI hostIP and the template's ingress mappings. Each
// additional address shares the same host API port and gets its own ingress
// mappings.
func applyBindAddresses(k3dConfig string, addrs []netip.Addr, pickPort func() (int, error)) (string, error) {
	k3dConfig = strings.ReplaceAll(k3dConfig, "{{BIND_HOST_IP}}", addrs[0].String())
	k3dConfig = strings.ReplaceAll(k3dConfig, "{{BIND_PORT_PREFIX}}", bindPrefix(addrs[0]))
	if len(addrs) == 1 {
		return k3dConfig, nil
	}

	apiPort, err := pickPort()
	if err != nil {
		return "", fmt.Errorf("pick a host port for the cluster API: %w", err)
	}
	apiLine := fmt.Sprintf("  hostIP: %q\n", addrs[0].String())
	if !strings.Contains(k3dConfig, apiLine) {
		return "", errors.New("k3d config template has no kubeAPI hostIP line")
	}
	k3dConfig = strings.Replace(k3dConfig, apiLine, apiLine+fmt.Sprintf("  hostPort: \"%d\"\n", apiPort), 1)

	for _, addr := range addrs[1:] {
		prefix := bindPrefix(addr)
		for _, hp := range [][2]int{{80, 80}, {8080, 80}, {443, 443}, {8443, 443}} {
			k3dConfig = insertK3dPortMapping(k3dConfig, portBlockWithPrefix(prefix, hp[0], hp[1]))
		}
		// k3d's kubeAPI binding and an explicit port mapping to the same
		// serverlb port can overwrite each other in Docker. Publish secondary
		// API addresses directly on the k3s server to keep the primary binding
		// advertised in the kubeconfig reachable.
		apiMapping := fmt.Sprintf("  - port: %s%d:6443\n    nodeFilters:\n      - server:0:direct\n", prefix, apiPort)
		k3dConfig = insertK3dPortMapping(k3dConfig, apiMapping)
	}
	return k3dConfig, nil
}

// K3dBackend manages clusters via k3d (k3s inside Docker containers)
type K3dBackend struct {
	// NodeMemory is the --node-memory setting for Init: a size, "auto"
	// ("" falls back to OBOL_NODE_MEMORY, then auto) or "off".
	NodeMemory string
	// BindAddress is the --bind-address setting for Init: comma-separated IPs
	// ("" falls back to OBOL_BIND_ADDRESS, then defaultBindAddresses).
	BindAddress string
}

func (b *K3dBackend) Name() string { return BackendK3d }

func (b *K3dBackend) Prerequisites(cfg *config.Config) error {
	// Check Docker is running
	cmd := exec.Command("docker", "info")
	cmd.Stdout = nil

	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return errors.New("docker is not running; k3d backend requires Docker — start Docker and try again")
	}

	// Check k3d binary exists
	if _, err := os.Stat(cfg.ToolPath("k3d")); os.IsNotExist(err) {
		return tools.MissingError("k3d")
	}

	return nil
}

func (b *K3dBackend) Init(cfg *config.Config, u *ui.UI, stackID string, force bool) error {
	absDataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("failed to get absolute path for data directory: %w", err)
	}

	absConfigDir, err := filepath.Abs(cfg.ConfigDir)
	if err != nil {
		return fmt.Errorf("failed to get absolute path for config directory: %w", err)
	}

	stackName := "obol-stack-" + stackID

	bindAddrs, err := resolveBindAddresses(b.BindAddress)
	if err != nil {
		return err
	}

	// Template k3d config with actual values
	k3dConfig := embed.K3dConfig
	k3dConfig = strings.ReplaceAll(k3dConfig, "{{STACK_ID}}", stackID)
	k3dConfig = strings.ReplaceAll(k3dConfig, "{{DATA_DIR}}", absDataDir)
	k3dConfig = strings.ReplaceAll(k3dConfig, "{{CONFIG_DIR}}", absConfigDir)
	k3dConfig, err = applyBindAddresses(k3dConfig, bindAddrs, pickAvailableHostPort)
	if err != nil {
		return err
	}
	u.Infof("Cluster ports published on %s (change with --bind-address or %s)", joinAddrs(bindAddrs), BindAddressEnv)

	setting := b.NodeMemory
	if setting == "" {
		setting = os.Getenv(NodeMemoryEnv)
	}

	nodeMemory, err := resolveNodeMemory(setting)
	if err != nil {
		return err
	}

	k3dConfig = strings.ReplaceAll(k3dConfig, "{{SERVERS_MEMORY}}", k3dSize(nodeMemory))
	if nodeMemory > 0 {
		u.Infof("Cluster node memory: %s, no swap (change with --node-memory or %s)", humanGiB(nodeMemory), NodeMemoryEnv)
	}

	// Rewrite occupied host-port mappings so k3d cluster create won't fail
	// when another local stack is already bound to the default ingress ports.
	// Under --force, ports held by this cluster's own serverlb are not conflicts.
	k3dConfig = stripConflictingPorts(k3dConfig, u, force, stackName)

	k3dConfigPath := filepath.Join(cfg.ConfigDir, k3dConfigFile)
	if err := os.WriteFile(k3dConfigPath, []byte(k3dConfig), 0o600); err != nil {
		return fmt.Errorf("failed to write k3d config: %w", err)
	}

	return nil
}

func (b *K3dBackend) IsRunning(cfg *config.Config, stackID string) (bool, error) {
	stackName := "obol-stack-" + stackID
	listCmd := exec.Command(cfg.ToolPath("k3d"), "cluster", "list", "--no-headers")

	output, err := listCmd.Output()
	if err != nil {
		return false, fmt.Errorf("k3d list command failed: %w", err)
	}

	return strings.Contains(string(output), stackName), nil
}

func (b *K3dBackend) Up(cfg *config.Config, u *ui.UI, stackID string) ([]byte, error) {
	stackName := "obol-stack-" + stackID
	k3dConfigPath := filepath.Join(cfg.ConfigDir, k3dConfigFile)
	var registrySetup *devRegistrySetup

	running, err := b.IsRunning(cfg, stackID)
	if err != nil {
		return nil, err
	}

	// Ensure the dev registry caches are running on every Up, in BOTH the
	// existing-cluster and fresh-create branches. `k3d cluster start` does
	// not auto-restart standalone registry containers attached via
	// `--registry-use` at create time — it only starts the cluster's own
	// nodes. Without this call, every retry after a `cluster stop` (or any
	// other path that left the registry containers in an `Exited` state)
	// falls back to direct upstream pulls and re-fetches every image,
	// costing minutes per attempt.
	if os.Getenv("OBOL_DEVELOPMENT") == "true" {
		setup, setupErr := ensureDevRegistries(cfg, u)
		if setupErr != nil {
			u.Warnf("Dev registry cache unavailable, falling back to direct upstream pulls: %v", setupErr)
		} else {
			registrySetup = setup
		}
	}

	if running {
		u.Warn("Cluster already exists, starting it")

		startCmd := exec.Command(cfg.ToolPath("k3d"), "cluster", "start", stackName)
		if err := u.Exec(ui.ExecConfig{
			Name: "Starting existing k3d cluster",
			Cmd:  startCmd,
		}); err != nil {
			return nil, fmt.Errorf("failed to start existing cluster: %w", err)
		}
	} else {
		// Create data directory if it doesn't exist
		absDataDir, err := filepath.Abs(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("failed to get absolute path for data directory: %w", err)
		}

		if err := os.MkdirAll(absDataDir, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create data directory: %w", err)
		}

		// Re-check port availability — port state may have changed since
		// 'obol stack init' wrote the k3d config.
		ensureK3dPortsAvailable(k3dConfigPath, u)

		createCmd := exec.Command(
			cfg.ToolPath("k3d"),
			k3dCreateArgs(stackName, k3dConfigPath, registrySetup)...,
		)
		if err := u.Exec(ui.ExecConfig{
			Name: "Creating k3d cluster",
			Cmd:  createCmd,
		}); err != nil {
			return nil, fmt.Errorf("failed to create cluster: %w", err)
		}
	}

	if raw, err := os.ReadFile(k3dConfigPath); err == nil {
		enforceNodeMemory(u, stackName, string(raw))
	}

	// Export kubeconfig
	kubeconfigCmd := exec.Command(cfg.ToolPath("k3d"), "kubeconfig", "get", stackName)

	kubeconfigData, err := kubeconfigCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to get kubeconfig: %w", err)
	}

	// k3d generates kubeconfig with server: https://0.0.0.0:<port>.
	// On macOS, Go's HTTP client and helm can't connect to 0.0.0.0.
	// Replace with 127.0.0.1 which works on all platforms.
	kubeconfigData = []byte(strings.ReplaceAll(string(kubeconfigData), "https://0.0.0.0:", "https://127.0.0.1:"))

	// Wait for the Kubernetes API server to be reachable.
	if err := waitForAPIServer(u, kubeconfigData); err != nil {
		return nil, fmt.Errorf("cluster started but API server not ready: %w", err)
	}

	return kubeconfigData, nil
}

// waitForAPIServer polls the Kubernetes API server URL from the kubeconfig
// until it responds or a timeout is reached.
func waitForAPIServer(u *ui.UI, kubeconfigData []byte) error {
	// Extract the server URL from kubeconfig
	var serverURL string

	for line := range strings.SplitSeq(string(kubeconfigData), "\n") {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "server:"); ok {
			serverURL = strings.TrimSpace(after)
			break
		}
	}

	if serverURL == "" {
		return errors.New("could not find server URL in kubeconfig")
	}

	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: tlsInsecureSkipVerify(),
		},
	}

	return u.RunWithSpinner("Waiting for Kubernetes API server", func() error {
		deadline := time.Now().Add(120 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := client.Get(serverURL + "/version")
			if err == nil {
				resp.Body.Close()

				if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized {
					return nil
				}
			}

			time.Sleep(2 * time.Second)
		}

		return fmt.Errorf("timed out after 120s waiting for API server at %s", serverURL)
	})
}

func (b *K3dBackend) Down(cfg *config.Config, u *ui.UI, stackID string) error {
	stackName := "obol-stack-" + stackID

	u.Infof("Stopping stack: %s", stackName)

	stopCmd := exec.Command(cfg.ToolPath("k3d"), "cluster", "stop", stackName)
	if err := u.Exec(ui.ExecConfig{
		Name: "Stopping k3d cluster",
		Cmd:  stopCmd,
	}); err != nil {
		// Deleting the cluster destroys every in-cluster resource (sub-agent
		// wallet Secrets, CRs), so it is never a silent fallback for a
		// failed stop: ask on a TTY (default No), refuse otherwise.
		u.Warnf("Graceful stop failed: %v", err)
		if !u.CanPrompt() {
			return fmt.Errorf("failed to stop cluster %s (not deleting it without confirmation; delete it yourself with 'k3d cluster delete %s' or run 'obol stack purge'): %w", stackName, stackName, err)
		}
		u.Warn("Deleting the cluster destroys everything in it, including sub-agent wallet Secrets (config and host data are kept).")
		if !u.Confirm(fmt.Sprintf("Delete cluster %s instead?", stackName), false) {
			return fmt.Errorf("failed to stop cluster %s (left in place): %w", stackName, err)
		}

		deleteCmd := exec.Command(cfg.ToolPath("k3d"), "cluster", "delete", stackName)
		if err := u.Exec(ui.ExecConfig{
			Name: "Deleting k3d cluster",
			Cmd:  deleteCmd,
		}); err != nil {
			return fmt.Errorf("failed to stop cluster: %w", err)
		}
	}

	return nil
}

func (b *K3dBackend) Destroy(cfg *config.Config, u *ui.UI, stackID string) error {
	stackName := "obol-stack-" + stackID

	deleteCmd := exec.Command(cfg.ToolPath("k3d"), "cluster", "delete", stackName)
	if err := u.Exec(ui.ExecConfig{
		Name: "Deleting cluster containers",
		Cmd:  deleteCmd,
	}); err != nil {
		u.Warnf("Failed to delete cluster (may already be deleted): %v", err)
	}

	return nil
}

func (b *K3dBackend) DataDir(cfg *config.Config) string {
	return "/data"
}

// portBlock returns the YAML block for a given host:container port mapping as
// it appears in bare (unprefixed) k3d configs.
func portBlock(host, container int) string {
	return portBlockWithPrefix("", host, container)
}

func joinAddrs(addrs []netip.Addr) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func portBlockWithPrefix(bindPrefix string, host, container int) string {
	return fmt.Sprintf("  - port: %s%d:%d\n    nodeFilters:\n      - loadbalancer\n", bindPrefix, host, container)
}

// stripConflictingPorts removes occupied default k3d ingress mappings. If all
// default host ports for a container port are occupied, it adds an ephemeral
// host-port mapping so multiple dev stacks can coexist on the same machine.
// When force is true, ports published by the existing clusterName load-balancer
// are treated as owned (not foreign conflicts).
func stripConflictingPorts(k3dConfig string, u *ui.UI, force bool, clusterName string) string {
	owned := map[int]bool{}
	if force {
		owned = k3dOwnedHostPorts(clusterName)
	}
	return rewriteConflictingPorts(k3dConfig, u, hostPortAvailable, pickAvailableHostPort, owned)
}

func rewriteConflictingPorts(
	k3dConfig string,
	u *ui.UI,
	available func(int) bool,
	pickPort func() (int, error),
	owned map[int]bool,
) string {
	hasMapping := map[int]bool{}
	// Every bind address carries its own mapping; a fallback port must be
	// published on all of them, not just the first.
	bindPrefixesByContainer := map[int][]string{}

	for _, c := range parseK3dPortMappings(k3dConfig) {
		if c.containerPort != 80 && c.containerPort != 443 {
			continue
		}
		if !slices.Contains(bindPrefixesByContainer[c.containerPort], c.bindPrefix) {
			bindPrefixesByContainer[c.containerPort] = append(bindPrefixesByContainer[c.containerPort], c.bindPrefix)
		}

		block := portBlockWithPrefix(c.bindPrefix, c.hostPort, c.containerPort)
		if !strings.Contains(k3dConfig, block) {
			continue
		}
		if available(c.hostPort) || owned[c.hostPort] {
			hasMapping[c.containerPort] = true
			continue
		}

		k3dConfig = strings.Replace(k3dConfig, block, "", 1)
		if fallbackPort := fallbackForDefaultPort(c); fallbackPort > 0 {
			u.Warnf("Port %d is in use — removed %d:%d mapping (use port %d instead if available)",
				c.hostPort, c.hostPort, c.containerPort, fallbackPort)
		} else {
			u.Warnf("Port %d is in use — removed %d:%d mapping", c.hostPort, c.hostPort, c.containerPort)
		}
	}

	for _, containerPort := range []int{80, 443} {
		if hasMapping[containerPort] {
			continue
		}

		hostPort, err := pickPort()
		if err != nil {
			u.Warnf("No default host port is available for container port %d and no ephemeral port could be selected: %v", containerPort, err)
			continue
		}
		prefixes := bindPrefixesByContainer[containerPort]
		if len(prefixes) == 0 {
			prefixes = []string{""}
		}
		for _, prefix := range prefixes {
			k3dConfig = insertK3dPortMapping(k3dConfig, portBlockWithPrefix(prefix, hostPort, containerPort))
		}
		u.Warnf("All default host ports for container port %d are in use — using %d:%d instead", containerPort, hostPort, containerPort)
	}

	return k3dConfig
}

type k3dPortMapping struct {
	bindPrefix    string
	hostPort      int
	containerPort int
}

func parseK3dPortMappings(k3dConfig string) []k3dPortMapping {
	var mappings []k3dPortMapping
	for _, line := range strings.Split(k3dConfig, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "- port:") {
			continue
		}

		portSpec := strings.TrimSpace(strings.TrimPrefix(line, "- port:"))
		lastColon := strings.LastIndexByte(portSpec, ':')
		if lastColon <= 0 {
			continue
		}
		containerPort, containerErr := strconv.Atoi(portSpec[lastColon+1:])
		if containerErr != nil {
			continue
		}
		rest := portSpec[:lastColon]
		bindPrefix := ""
		hostStr := rest
		if prevColon := strings.LastIndexByte(rest, ':'); prevColon >= 0 {
			bindPrefix = rest[:prevColon+1]
			hostStr = rest[prevColon+1:]
		}
		hostPort, hostErr := strconv.Atoi(hostStr)
		if hostErr != nil {
			continue
		}
		mappings = append(mappings, k3dPortMapping{
			bindPrefix:    bindPrefix,
			hostPort:      hostPort,
			containerPort: containerPort,
		})
	}
	return mappings
}

func fallbackForDefaultPort(mapping k3dPortMapping) int {
	switch {
	case mapping.hostPort == 80 && mapping.containerPort == 80:
		return 8080
	case mapping.hostPort == 443 && mapping.containerPort == 443:
		return 8443
	default:
		return 0
	}
}

func hostPortAvailable(port int) bool {
	return checkPortsAvailable([]int{port}) == nil
}

// k3dOwnedHostPorts returns the host ports currently published by the
// existing obol-managed k3d cluster's load-balancer container — the
// cluster that "--force" is about to tear down and recreate. Used so
// rewriteConflictingPorts does not treat a port as a foreign conflict when
// it is actually held by the very cluster being recreated. Returns an
// empty map (no exceptions) if the container can't be found/inspected —
// callers fall back to the normal availability check in that case.
func k3dOwnedHostPorts(clusterName string) map[int]bool {
	out, err := exec.Command("docker", "port", "k3d-"+clusterName+"-serverlb").Output()
	if err != nil {
		return map[int]bool{}
	}

	owned := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)

		idx := strings.LastIndex(line, ":")
		if idx == -1 {
			continue
		}

		if port, err := strconv.Atoi(strings.TrimSpace(line[idx+1:])); err == nil {
			owned[port] = true
		}
	}

	return owned
}

func pickAvailableHostPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()

	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port == 0 {
		return 0, fmt.Errorf("unexpected listener address %q", ln.Addr().String())
	}
	return addr.Port, nil
}

func insertK3dPortMapping(k3dConfig, block string) string {
	if strings.Contains(k3dConfig, "options:\n") {
		return strings.Replace(k3dConfig, "options:\n", block+"options:\n", 1)
	}
	if strings.Contains(k3dConfig, "ports:\n") {
		return k3dConfig + block
	}
	return k3dConfig + "\nports:\n" + block
}

// ensureK3dPortsAvailable re-reads the k3d config file, strips any port
// mappings that have become conflicting since the config was written, and
// persists the result. This handles the case where port state changed between
// 'obol stack init' and 'obol stack up'.
func ensureK3dPortsAvailable(configPath string, u *ui.UI) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return
	}

	original := string(data)
	// force=false: this runs from Up() right before a fresh k3d cluster create,
	// which only happens when IsRunning() is false — any prior instance is gone.
	updated := stripConflictingPorts(original, u, false, "")

	if updated != original {
		if err := os.WriteFile(configPath, []byte(updated), 0o600); err != nil {
			u.Warnf("Could not update k3d config at %s: %v", configPath, err)
		}
	}
}
