package stack

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/agent"
	"github.com/ObolNetwork/obol-stack/internal/agentruntime"
	"github.com/ObolNetwork/obol-stack/internal/config"
	stackdefaults "github.com/ObolNetwork/obol-stack/internal/defaults"
	"github.com/ObolNetwork/obol-stack/internal/dns"
	"github.com/ObolNetwork/obol-stack/internal/fsutil"
	"github.com/ObolNetwork/obol-stack/internal/helmcmd"
	"github.com/ObolNetwork/obol-stack/internal/hermes"
	"github.com/ObolNetwork/obol-stack/internal/kubectl"
	"github.com/ObolNetwork/obol-stack/internal/model"
	"github.com/ObolNetwork/obol-stack/internal/stackbackup"
	"github.com/ObolNetwork/obol-stack/internal/stackversion"
	"github.com/ObolNetwork/obol-stack/internal/tunnel"
	"github.com/ObolNetwork/obol-stack/internal/ui"
	"github.com/ObolNetwork/obol-stack/internal/update"
	"github.com/ObolNetwork/obol-stack/internal/version"
	x402verifier "github.com/ObolNetwork/obol-stack/internal/x402"
	petname "github.com/dustinkirkland/golang-petname"
	"gopkg.in/yaml.v3"
)

const (
	kubeconfigFile = "kubeconfig.yaml"
	stackIDFile    = ".stack-id"
)

// InitOptions are the obol stack init settings.
type InitOptions struct {
	// Force overwrites an existing stack configuration (--force).
	Force bool
	// Backend is k3d (default) or k3s.
	Backend string
	// SkipConfirm answers yes to the backend-switch prompt (--yes).
	SkipConfirm bool
	// NodeMemory is the k3d --node-memory setting ("" = OBOL_NODE_MEMORY, then auto).
	NodeMemory string
	// BindAddress is the k3d --bind-address setting ("" = OBOL_BIND_ADDRESS, then the default).
	BindAddress string
}

// Init initializes the stack configuration. When --force switches backends
// the old cluster is destroyed, which always needs confirmation: a default-No
// prompt on a TTY, or SkipConfirm (--yes) in non-interactive shells.
func Init(cfg *config.Config, u *ui.UI, opts InitOptions) error {
	force, backendName, skipConfirm := opts.Force, opts.Backend, opts.SkipConfirm
	nodeMemory, bindAddr := opts.NodeMemory, opts.BindAddress
	// Check if any stack config already exists (legacy k3d.yaml included).
	stackIDPath := filepath.Join(cfg.ConfigDir, stackIDFile)
	hasExistingConfig := false
	for _, f := range []string{stackIDFile, stackBackendFile, k3dConfigFile} {
		if _, err := os.Stat(filepath.Join(cfg.ConfigDir, f)); err == nil {
			hasExistingConfig = true
			break
		}
	}

	if hasExistingConfig && !force {
		return fmt.Errorf("stack configuration already exists at %s\nUse --force to overwrite", cfg.ConfigDir)
	}

	if err := os.MkdirAll(cfg.ConfigDir, 0o755); err != nil {
		return fmt.Errorf("failed to create stack config dir: %w", err)
	}

	// Check if stack ID already exists (preserve on --force)
	var stackID string
	preservedID := false
	if existingID, err := os.ReadFile(stackIDPath); err == nil {
		stackID = strings.TrimSpace(string(existingID))
		preservedID = stackID != ""
		u.Warnf("Preserving existing stack ID: %s (use purge to reset)", stackID)
	} else {
		stackID = petname.Generate(2, "-")
	}

	// Default to k3d if no backend specified
	if backendName == "" {
		backendName = BackendK3d
	}

	// Validate the new backend BEFORE destroying anything. Previously the old
	// backend was torn down first and NewBackend/Prerequisites only checked
	// afterward — an invalid or unavailable target backend left the old
	// cluster destroyed with nothing running in its place (confirmed
	// Canary402 full-surface audit finding). Resolve and validate the new
	// backend first so a failure here aborts Init without having touched the
	// old cluster.
	backend, err := NewBackend(backendName)
	if err != nil {
		return err
	}

	switch kb := backend.(type) {
	case *K3dBackend:
		kb.NodeMemory = nodeMemory
		kb.BindAddress = bindAddr
	default:
		if nodeMemory != "" {
			u.Warnf("--node-memory applies to the k3d backend only; the %s backend runs on the host directly", backend.Name())
		}
		if bindAddr != "" {
			u.Warnf("--bind-address applies to the k3d backend only; restrict the %s backend's ports with a host firewall", backend.Name())
		}
	}

	u.Info("Initializing cluster configuration")
	u.Detail("Cluster ID", stackID)
	u.Detail("Backend", backend.Name())

	// Install any missing pinned tools (kubectl, helm, k3d, helmfile) into
	// the obol bin dir — package-manager installs (brew/deb/rpm) ship only
	// the obol binary.
	if err := ensureRequiredTools(cfg, u, backendName); err != nil {
		return err
	}

	// Check prerequisites
	if err := backend.Prerequisites(cfg); err != nil {
		return fmt.Errorf("prerequisites check failed: %w", err)
	}

	// If switching backends, destroy the old one first to prevent
	// orphaned clusters (e.g., k3d containers still running after
	// switching to k3s, or k3s process still alive after switching to k3d).
	// Gated on ConfirmClusterDestroy with always=true: destroying a cluster
	// never happens without an explicit yes, whether or not anything was
	// found running (or could be checked).
	if hasExistingConfig && force {
		if err := destroyOldBackendIfSwitching(cfg, u, backendName, stackID, skipConfirm); err != nil {
			// A declined safety prompt stops Init entirely (nothing switched,
			// old cluster left intact) and, like Down/Purge, exits cleanly.
			if errors.Is(err, errSafetyAborted) {
				return nil
			}
			return err
		}
	}

	// Generate backend-specific config
	if err := backend.Init(cfg, u, stackID, force); err != nil {
		return err
	}

	// A same-backend --force leaves a running cluster in place, and its
	// litellm-secrets and agent configs still carry the pre-v0.19 key: adopt
	// it rather than mint a new one under it. Anything else (fresh stack,
	// backend switch, cluster already down) gets a random key; an archive
	// restored later brings its own key along (stackbackup).
	keepLegacyKey := false
	if preservedID && stackdefaults.DetectedBackendName(cfg) == backendName {
		running, err := backend.IsRunning(cfg, stackID)
		keepLegacyKey = err == nil && running
	}
	if _, err := stackdefaults.EnsureLiteLLMMasterKeyFor(cfg, stackID, keepLegacyKey); err != nil {
		return err
	}

	// Copy embedded defaults (helmfile + charts for infrastructure). On
	// --force this overwrites the whole tree; hand-edited files are backed
	// up first and listed.
	copied, err := stackdefaults.RefreshInfrastructure(cfg, backendName, stackID,
		stackdefaults.RefreshOptions{Force: true, Reset: true})
	if err != nil {
		return fmt.Errorf("failed to copy defaults: %w", err)
	}
	if len(copied.BackedUp) > 0 {
		stackdefaults.ReportRefresh(u, copied, "")
	}

	// Store stack ID
	if err := os.WriteFile(stackIDPath, []byte(stackID), 0o600); err != nil { //nolint:gosec // G703: path from user's local config dir
		return fmt.Errorf("failed to write stack ID: %w", err)
	}

	// Save backend choice
	if err := SaveBackend(cfg, backendName); err != nil {
		return fmt.Errorf("failed to save backend choice: %w", err)
	}

	u.Success("Stack initialized")

	return nil
}

// destroyOldBackendIfSwitching checks if the backend is changing and tears down
// the old one to prevent orphaned clusters running side by side. The destroy
// always requires confirmation (ConfirmClusterDestroy, always=true); live
// services are listed and an unreachable cluster is reported as unchecked.
// A same-backend --force destroys nothing and is not prompted.
func destroyOldBackendIfSwitching(cfg *config.Config, u *ui.UI, newBackend, stackID string, skipConfirm bool) error {
	oldBackend, err := LoadBackend(cfg)
	if err != nil {
		return nil
	}

	if oldBackend.Name() == newBackend {
		return nil // same backend, nothing to clean up
	}

	proceed, err := ConfirmClusterDestroy(cfg, u, "stack init --force (backend switch)", skipConfirm, true)
	if err != nil {
		return err
	}
	if !proceed {
		// Signal the decline to Init, which stops the whole command before
		// touching anything (the old cluster is still serving traffic — it
		// must NOT be left undestroyed while the backend config switches).
		u.Info("Aborted.")
		return errSafetyAborted
	}

	u.Warnf("Switching backend from %s to %s — destroying old cluster", oldBackend.Name(), newBackend)

	// Destroy the old backend's cluster (best-effort, don't block init)
	if stackID != "" {
		if err := destroyBackendFn(oldBackend, cfg, u, stackID); err != nil {
			u.Warnf("Failed to destroy old %s cluster: %v", oldBackend.Name(), err)
		}
	}

	// Clean up stale config files from the old backend
	cleanupStaleBackendConfigs(cfg, oldBackend.Name())
	return nil
}

// destroyBackendFn is swappable in tests so they never run k3d/k3s.
var destroyBackendFn = func(b Backend, cfg *config.Config, u *ui.UI, stackID string) error {
	return b.Destroy(cfg, u, stackID)
}

// cleanupStaleBackendConfigs removes config files belonging to the old backend
// that would otherwise linger and confuse detection.
func cleanupStaleBackendConfigs(cfg *config.Config, oldBackend string) {
	var staleFiles []string

	switch oldBackend {
	case BackendK3d:
		staleFiles = []string{k3dConfigFile}
	case BackendK3s:
		staleFiles = []string{k3sConfigFile, k3sPidFile, k3sLogFile}
	}

	for _, f := range staleFiles {
		path := filepath.Join(cfg.ConfigDir, f)
		if _, err := os.Stat(path); err == nil {
			os.Remove(path)
		}
	}
}

// Up starts the cluster using the configured backend. resetDefaults
// (--reset-defaults) overwrites hand-edited files in the defaults tree with
// the shipped defaults, backing them up first.
func Up(cfg *config.Config, u *ui.UI, wildcardDNS, resetDefaults bool) error {
	stackID := getStackID(cfg)
	if stackID == "" {
		return errors.New("stack ID not found, run 'obol stack init' first")
	}

	backend, err := LoadBackend(cfg)
	if err != nil {
		return fmt.Errorf("failed to load backend: %w", err)
	}

	kubeconfigPath := filepath.Join(cfg.ConfigDir, kubeconfigFile)

	if err := ensureRequiredTools(cfg, u, backend.Name()); err != nil {
		return err
	}

	// Before the cluster starts: a build whose images were never published
	// must not start (or upgrade) anything.
	if err := stackdefaults.CheckPublishedImages(); err != nil {
		return err
	}

	u.Infof("Starting stack (id: %s, backend: %s)", stackID, backend.Name())

	kubeconfigData, err := backend.Up(cfg, u, stackID)
	if err != nil {
		return err
	}

	// Write kubeconfig
	if err := fsutil.WriteSecret(kubeconfigPath, kubeconfigData); err != nil {
		return fmt.Errorf("failed to write kubeconfig: %w", err)
	}

	// Stacks from before v0.19 still use the guessable sk-obol-<stackID>
	// master key. Agents now authenticate with their own LiteLLM tokens
	// (re-rendered later in this run), so it can be replaced; the refresh
	// below renders the new key into litellm-secrets.
	if rotated, err := stackdefaults.RotateLegacyLiteLLMMasterKey(cfg, stackID); err != nil {
		u.Warnf("Could not rotate the legacy LiteLLM master key: %v", err)
	} else if rotated {
		u.Info("Rotating the legacy LiteLLM master key (derivable from the stack ID) to a random one")
	}

	// Hand-edits to the defaults tree survive a refresh (the new default is
	// set aside and reported); --reset-defaults takes the shipped defaults,
	// backing edited files up first.
	refresh, err := stackdefaults.RefreshInfrastructure(cfg, backend.Name(), stackID,
		stackdefaults.RefreshOptions{Reset: resetDefaults})
	if err != nil {
		return fmt.Errorf("failed to refresh default infrastructure templates: %w", err)
	}
	stackdefaults.ReportRefresh(u, refresh, "obol stack up --reset-defaults")
	if !refresh.Refreshed {
		if pending := stackdefaults.PendingDefaults(cfg); len(pending) > 0 {
			u.Dim(fmt.Sprintf("%d hand-edited defaults file(s) have a newer default waiting in %s (take them with: obol stack up --reset-defaults)",
				len(pending), filepath.Dir(pending[0].New)))
		}
	}

	// Ensure the base host before syncing defaults. Include existing agent
	// hostnames so stack up never shrinks the managed /etc/hosts block to only
	// obol.stack when default setup is skipped.
	hostnames := append(agentruntime.CollectHostnames(cfg), tunnel.StorefrontPreviewHostname)
	if err := dns.EnsureHostsEntries(hostnames); err != nil {
		u.Warnf("Could not update /etc/hosts for obol.stack: %v", err)
	}

	// Sync defaults with backend-aware dataDir
	dataDir := backend.DataDir(cfg)
	if err := syncDefaults(cfg, u, kubeconfigPath, dataDir); err != nil {
		return err
	}

	// Wildcard *.obol.stack DNS is opt-in (--wildcard-dns) because it
	// modifies system DNS config (NetworkManager/resolv.conf on Linux,
	// /etc/resolver on macOS) which can break host DNS resolution.
	if wildcardDNS {
		if err := dns.EnsureRunning(); err != nil {
			u.Warnf("DNS resolver failed to start: %v", err)
		} else if err := dns.ConfigureSystemResolver(); err != nil {
			u.Warnf("Wildcard DNS configuration failed: %v", err)
		} else {
			u.Success("Wildcard DNS configured (*.obol.stack)")
		}
	}

	// OpenClaw was removed in v0.16: tell anyone still running instances
	// how to keep the wallet. Best effort, never fails up.
	warnLeftoverOpenClawNamespaces(cfg, u)

	stackversion.Record(cfg)

	return nil
}

// PrintReady prints the "stack is up" banner. Callers print it after any
// post-Up work (recorded-state replay) so it is the last thing the user sees.
func PrintReady(cfg *config.Config, u *ui.UI) {
	u.Blank()
	u.Bold("Stack started successfully.")
	ingressURL := LocalIngressURL(cfg)
	if ingressURL != "http://obol.stack" {
		u.Warnf("Default ingress ports are in use by another process — use %s instead", ingressURL)
	}
	u.Printf("Visit %s in your browser to get started.", DashboardURL(ingressURL, LinkRoot, "", ""))
	update.HintIfStale(cfg)
}

// Down stops the cluster and the DNS resolver container.
func Down(cfg *config.Config, u *ui.UI, skipConfirm bool) error {
	stackID := getStackID(cfg)
	if stackID == "" {
		return errors.New("stack ID not found, stack may not be initialized")
	}

	backend, err := LoadBackend(cfg)
	if err != nil {
		return fmt.Errorf("failed to load backend: %w", err)
	}

	// Refuse to tear down a stack that is currently serving paid traffic
	// without explicit operator confirmation. Failing closed here is the
	// safety bar that prevents a stray non-interactive invocation (the
	// 2026-05-22 inference.v1337.org outage was an `ssh host '<cmd>'`
	// against the wrong stack ID).
	proceed, err := ConfirmRunningServicesLoss(cfg, u, "obol stack down", skipConfirm)
	if err != nil {
		return err
	}
	if !proceed {
		u.Info("Aborted.")
		return nil
	}

	// Cluster delete invalidates any active quick tunnel URL. Warn first so
	// users with sellers registered against the URL aren't blindsided.
	currentURL, _ := tunnel.GetTunnelURL(cfg)
	if !tunnel.ConfirmQuickTunnelLoss(cfg, u, currentURL, "obol stack down") {
		u.Info("Aborted.")

		return nil
	}

	// Stop the DNS resolver container, unless another obol stack on this
	// machine still relies on it.
	if others := otherObolClustersFn(stackID); len(others) == 0 {
		dns.Stop()
	}

	return backend.Down(cfg, u, stackID)
}

// Purge deletes the cluster config and optionally data
func Purge(cfg *config.Config, u *ui.UI, force, skipConfirm bool) error {
	// Refuse to purge a stack that is currently serving paid traffic, or
	// whose cluster could not be checked (unreachable / listing failed),
	// without explicit operator confirmation. --force keeps its existing
	// meaning ("delete data dir even when root-owned") and does NOT imply
	// --yes — operator muscle memory for `obol stack purge --force` still
	// hits this gate. Without a stack ID no cluster is destroyed, so only
	// live host gateways are checked.
	stackID := getStackID(cfg)
	var (
		proceed bool
		err     error
	)
	if stackID != "" {
		proceed, err = ConfirmClusterDestroy(cfg, u, "obol stack purge", skipConfirm, false)
	} else {
		proceed, err = ConfirmRunningServicesLoss(cfg, u, "obol stack purge", skipConfirm)
	}
	if err != nil {
		return err
	}
	if !proceed {
		u.Info("Aborted.")
		return nil
	}

	// Offer a full stack export (agents, wallets, config) in both modes:
	// --force deletes the data dir, and even a plain purge deletes the config
	// dir holding the keystore passwords, stranding the kept keystores.
	stackbackup.PromptExportBeforePurge(cfg, u, force)

	backend, err := LoadBackend(cfg)
	if err != nil {
		return fmt.Errorf("failed to load backend: %w", err)
	}

	// Destroy cluster if we have a stack ID
	if stackID != "" {
		// Resolve k3d/kubectl first, as init/up do. Without this a missing or
		// version-incompatible k3d (e.g. after `just clean`) made Destroy fail,
		// and purge still removed the config — orphaning a running cluster
		// that no obol command could address any more.
		if err := ensureRequiredTools(cfg, u, backend.Name()); err != nil {
			return fmt.Errorf("cannot purge without the cluster tools (nothing was removed): %w", err)
		}
		u.Infof("Destroying cluster (id: %s)", stackID)

		if err := backend.Destroy(cfg, u, stackID); err != nil {
			u.Warnf("Failed to destroy cluster (may already be deleted): %v", err)
		}
	}

	// In dev mode, reclaim any leaked k3d-obol-stack-* networks. The
	// pull-through registry mirrors hold the network open after
	// `k3d cluster delete`, which would otherwise silently exhaust
	// Docker's predefined CIDR pool over repeated dev cycles.
	reclaimLeakedDevK3dNetworks(u)

	// Stop the DNS resolver and remove the system resolver config and the
	// /etc/hosts block. They are shared by every obol stack on this
	// machine (all of them answer obol.stack), so keep them while another
	// one is still there.
	if others := otherObolClustersFn(stackID); len(others) > 0 {
		u.Infof("Kept the obol.stack DNS resolver and /etc/hosts entries: still used by %s", strings.Join(others, ", "))
	} else {
		dns.Stop()
		dns.RemoveSystemResolver()
	}

	// Remove stack config directory
	if err := os.RemoveAll(cfg.ConfigDir); err != nil {
		return fmt.Errorf("failed to remove stack config: %w", err)
	}

	u.Success("Removed cluster config")

	// Remove data directory only if force flag is set.
	// Uses Exec instead of RunWithSpinner because sudo may prompt for a password,
	// which requires an interactive terminal (stdin connected).
	if force {
		rmCmd := exec.Command("sudo", "rm", "-rf", cfg.DataDir)

		rmCmd.Stdin = os.Stdin
		if err := u.Exec(ui.ExecConfig{
			Name:        "Removing data directory",
			Cmd:         rmCmd,
			Interactive: true,
		}); err != nil {
			return fmt.Errorf("failed to remove data directory: %w", err)
		}

		u.Blank()
		u.Bold("Cluster fully purged (binaries preserved)")
	} else {
		u.Success("Cluster purged (config removed, data preserved)")
		u.Printf("  To delete persistent data: sudo rm -rf %s", cfg.DataDir)
		u.Print("  Or use 'obol stack purge --force' to remove everything")
	}

	return nil
}

// getStackID reads the stored stack ID
func getStackID(cfg *config.Config) string {
	stackIDPath := filepath.Join(cfg.ConfigDir, stackIDFile)

	data, err := os.ReadFile(stackIDPath)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}

// syncDefaults deploys the default infrastructure using helmfile.
//
// On helmfile failure we deliberately leave the cluster running. Historically
// this code path called Down() to "clean up", which destroyed all running
// state (PVCs, agent wallets, registered services) any time helmfile sync
// failed for a transient reason — most painfully when a third-party helm
// repo that the user happens to have registered globally (e.g.
// kubernetes-dashboard, which started returning 404 in mid-2025) failed
// `helm repo update`. The cascading failure went:
//
//	helm repo update -> exit 1
//	helmfile sync    -> exit 1
//	obol stack up    -> k3d cluster delete  (oops)
//
// A failed helmfile sync should leave the cluster intact so the user can
// inspect, fix, and rerun without losing unrelated state. The tolerant
// repo-update preflight below (helmcmd.UpdateRepos with
// --fail-on-repo-update-fail=false, plus --skip-deps on the sync) also makes
// the dead-tertiary-repo case stop hurting users in the first place.
func syncDefaults(cfg *config.Config, u *ui.UI, kubeconfigPath string, dataDir string) error {
	defaultsHelmfilePath := filepath.Join(cfg.ConfigDir, "defaults")
	helmfilePath := filepath.Join(defaultsHelmfilePath, "helmfile.yaml")

	if wrote, err := x402verifier.BackfillRecordedPricing(cfg); err != nil {
		u.Warnf("Could not record existing x402 pricing: %v", err)
	} else if wrote {
		u.Infof("Recorded existing x402 pricing to %s", x402verifier.RecordedPricingPath(cfg))
	}

	previousLiteLLMConfig, err := preserveLiteLLMConfigForHelm(cfg, kubeconfigPath)
	if err != nil {
		u.Warnf("Failed to preserve LiteLLM config across Helm sync: %v", err)
	}

	// Compatibility migration (an obol rewrite, not a hand-edit: keep the
	// defaults manifest in step).
	helmfileBefore, _ := os.ReadFile(helmfilePath)
	if err := migrateDefaultsHTTPRouteHostnames(helmfilePath); err != nil {
		u.Warnf("Failed to migrate defaults helmfile hostnames: %v", err)
	} else if after, readErr := os.ReadFile(helmfilePath); readErr == nil && string(after) != string(helmfileBefore) {
		stackdefaults.RecordRewrite(cfg, helmfilePath, helmfileBefore, after)
	}

	helmBinary := cfg.ToolPath("helm")

	// Pre-update only the repos our helmfile depends on, tolerating per-repo
	// failures so an unrelated dead repo in the user's global helm config
	// (e.g. kubernetes-dashboard returning 404) can't abort our sync. Then
	// pass --skip-deps to helmfile so it doesn't run its own strict
	// `helm repo update` against every globally-registered repo.
	skipDeps := preflightHelmRepos(cfg, u, helmBinary, helmfilePath)

	helmfileArgs := []string{
		"--file", helmfilePath,
		"--kubeconfig", kubeconfigPath,
	}
	// Preserve a healthy quick tunnel across stack-up. The cloudflared chart
	// renders replicas: 0 in quick-tunnel mode; re-syncing it would terminate
	// the running pod and invalidate the *.trycloudflare.com URL anyone
	// bookmarked. The release has `condition: cloudflared.enabled` in
	// helmfile.yaml — flipping that to false skips the release entirely so
	// the pod and URL survive. Persistent (DNS) tunnels render replicas: 1,
	// so they sync cleanly and we don't skip them.
	if tunnel.IsQuickTunnelHealthy(cfg) {
		helmfileArgs = append(helmfileArgs, "--state-values-set", "cloudflared.enabled=false")
		u.Dim("Active quick tunnel detected — skipping cloudflared chart to preserve the URL")
	}
	helmfileArgs = append(helmfileArgs, "sync")
	if skipDeps {
		helmfileArgs = append(helmfileArgs, "--skip-deps")
	}
	helmfileArgs = append(helmfileArgs, helmcmd.SyncFlagsForVersion(helmBinary)...)
	helmfileCmd := helmcmd.Helmfile(cfg.ToolPath("helmfile"), cfg.ToolPath("helm"), helmfileArgs...)
	helmfileCmd.Env = append(os.Environ(),
		"KUBECONFIG="+kubeconfigPath,
		"STACK_DATA_DIR="+dataDir,
		"OBOL_STACK_VERSION="+version.Version,
		// stack up is authoritative for the frontend's secret env
		// (BETTER_AUTH_SECRET, OBOL_GOOGLE_CLIENT_SECRET): the base chart
		// renders Secret obol-frontend-secrets from the host env. Other
		// base syncs leave it unset and keep the live Secret.
		"OBOL_FRONTEND_SECRETS_FROM_ENV=true",
	)

	// In development mode, build and import local repo images that aren't on a
	// public registry yet. Third-party images use the k3d registry-mirror path
	// configured during cluster creation.
	if os.Getenv("OBOL_DEVELOPMENT") == "true" {
		buildAndImportLocalImages(cfg, u)
	}

	// StorageClass parameters are immutable: drop a local-path class that
	// predates allowUnsafePathPattern so the base release below recreates it.
	kubectl.PrepareLocalPathStorageClass(cfg, u)

	// Helm installs a chart's crds/ on first install only and never upgrades
	// them. Server-side apply every release's CRDs first (as `obol upgrade`
	// does), so a cluster created by an older obol gets the CRDs the new
	// charts expect: Traefik's, and the Gateway API CRDs that moved out of
	// the Traefik chart into ./gateway-api-crds.
	if err := update.ApplyChartCRDs(cfg, u, helmfilePath, kubeconfigPath, nil); err != nil {
		u.Warn("Updating CRDs failed — cluster left running so you can inspect and retry.")
		u.Dim("  Retry:    obol stack up")

		return fmt.Errorf("failed to update CRDs before the defaults sync: %w", err)
	}

	if err := u.Exec(ui.ExecConfig{
		Name: "Deploying default infrastructure",
		Cmd:  helmfileCmd,
	}); err != nil {
		// Do NOT stop the cluster here. A failed helmfile sync is almost
		// always recoverable in place (transient repo flake, single bad
		// release, etc.), and tearing down the cluster destroys unrelated
		// state the user cares about. Surface the error with a clear retry
		// hint instead.
		u.Warn("Helmfile sync failed — cluster left running so you can inspect and retry.")
		u.Dim("  Inspect:  obol kubectl get pods -A")
		u.Dim("  Retry:    obol stack up")
		u.Dim("  Tear down only if you really want to: obol stack down")

		if previousLiteLLMConfig != "" {
			if _, restoreErr := restoreLiteLLMConfig(cfg, kubeconfigPath, previousLiteLLMConfig); restoreErr != nil {
				u.Warnf("Failed to restore LiteLLM config after Helmfile error: %v", restoreErr)
			}
		}

		return fmt.Errorf("failed to apply defaults helmfile: %w", err)
	}

	u.Success("Default infrastructure deployed")

	// Publish the running CLI version (frontend footer) and the host-side
	// local ingress URL (serviceoffer-controller's local origin).
	if err := tunnel.SyncStackConfigVersion(cfg, LocalIngressURL(cfg)); err != nil {
		u.Warnf("Could not publish Obol version to frontend config: %v", err)
	}

	restoredLiteLLMConfig := false
	if previousLiteLLMConfig != "" {
		var err error
		restoredLiteLLMConfig, err = restoreLiteLLMConfig(cfg, kubeconfigPath, previousLiteLLMConfig)
		if err != nil {
			u.Warnf("Failed to restore LiteLLM config after base migration: %v", err)
		}
	}
	if !restoredLiteLLMConfig {
		// The restore above adds the Prometheus and per-caller key settings
		// when it runs; this covers a missing snapshot (and is a no-op when
		// they are present).
		if _, err := model.EnsureLiveLiteLLMSettings(cfg, u); err != nil {
			u.Warnf("Could not update the LiteLLM config (metrics, per-caller keys): %v", err)
			u.Dim("  Retry with: obol stack up")
		}
	}
	if restoredLiteLLMConfig {
		// Helmfile may have restarted the pod while the chart-default
		// ConfigMap was in place. Restart once after restoring user models so
		// LiteLLM's writable runtime copy is seeded from the restored source of
		// truth before autoConfigureLLM decides no further model change is
		// needed.
		if err := model.RestartLiteLLM(cfg, u, "restored LiteLLM config"); err != nil {
			u.Warnf("LiteLLM restart after config restore failed: %v", err)
			u.Dim("  The ConfigMap is restored; run `obol model setup` or `obol stack up` again if model routing looks stale.")
		}
	}

	// Populate the x402-verifier CA bundle from the host so TLS verification of
	// the facilitator works without needing to run `obol sell pricing` first.
	// Non-fatal: best-effort, the user can repopulate by running `obol sell pricing`.
	x402verifier.PopulateCABundle(cfg)

	// Auto-configure LiteLLM with Ollama models and any cloud providers
	// whose API keys are found in the environment. This ensures the
	// inference path works out of the box — no separate `obol model setup`
	// step required. Non-fatal: the user can always run `obol model setup` later.
	autoConfigureLLM(cfg, u)

	// Re-impose the operator's recorded model config (entries + order +
	// provider keys) over whatever auto-configuration just decided. Must run
	// AFTER autoConfigureLLM (recorded intent wins) and BEFORE the default
	// Hermes setup below (the agent's default model is the model_list head).
	// No-op when `obol model ...` was never used.
	model.MigratePlaintextAPIKeys(cfg, u)
	model.ReconcileRecorded(cfg, u)

	// Deploy default Hermes instance (non-fatal on failure).
	// Not wrapped in RunWithSpinner because SetupDefault/Onboard produce their
	// own UI output (Info, Detail, Print) and run sub-spinners via u.Exec.
	// An outer spinner would fight with that output and block any sudo password
	// prompt (e.g. EnsureHostsEntries writing /etc/hosts).
	u.Blank()
	u.Info("Setting up default Hermes instance")

	if err := hermes.SetupDefault(cfg, u); err != nil {
		u.Warnf("Failed to set up default Hermes: %v", err)
		u.Dim("  You can manually set up Hermes later with: obol agent new --runtime hermes")
	} else if walletAddr, walletErr := hermes.ResolveWalletAddress(cfg); walletErr == nil {
		u.Blank()
		u.Successf("Default agent wallet: %s", walletAddr)
		u.Dim("  Fund this wallet for x402 buying or direct on-chain registration.")
		u.Dim("  Retrieve later with: obol agent wallet list obol-agent")
	}

	// Apply agent capabilities (RBAC + heartbeat) to the default instance.
	// Non-fatal: the user can always run `obol agent init` later.
	u.Blank()
	u.Info("Applying agent capabilities")

	if err := agent.Init(cfg, u); err != nil {
		u.Warnf("Failed to apply agent capabilities: %v", err)
		u.Dim("  You can manually apply later with: obol agent init")
	}

	// Local-only storefront preview must exist even when the public tunnel is
	// dormant — the operator branding editor iframes storefront-preview.obol.stack.
	if err := tunnel.EnsureLocalStorefrontPreview(cfg); err != nil {
		u.Warnf("Could not publish local storefront preview: %v", err)
	}

	// Start the Cloudflare tunnel only if a persistent DNS tunnel is provisioned.
	// Quick tunnels are dormant by default and activate on first `obol sell`.
	u.Blank()

	if st, _ := tunnel.LoadTunnelState(cfg); st != nil && st.IsPersistent() && st.Hostname != "" {
		u.Info("Starting persistent Cloudflare tunnel")
		if err := tunnel.RestorePersistentResources(cfg, u); err != nil {
			u.Warnf("Tunnel resources could not be restored automatically: %v", err)

			if tunnel.ConnectorTokenRejected(cfg) {
				u.Warn(tunnel.TokenRejectedHint(st.Hostname))
			} else {
				u.Dim("  Fix and retry with: obol tunnel restart")
			}
		} else if tunnelURL, err := tunnel.EnsureRunning(cfg, u); err != nil {
			u.Warnf("Tunnel not started: %v", err)
			u.Dim("  Start manually with: obol tunnel restart")
		} else {
			u.Successf("Tunnel active: %s", tunnelURL)
		}
	} else {
		u.Dim("Tunnel dormant (activates on first 'obol sell http')")
		u.Dim("  Start manually with: obol tunnel restart")
		u.Dim("  For a persistent URL: obol tunnel setup --hostname stack.example.com")
	}

	claudeTipIfRelevant(u)

	return nil
}

// preflightHelmRepos ensures the helm repos our embedded helmfile depends on
// are registered, then runs a tolerant `helm repo update` against just those
// repos. Returns true when the preflight succeeded (and so the helmfile sync
// can safely pass --skip-deps), false on any failure (in which case helmfile
// runs its own — non-tolerant — repo update as a fallback).
//
// This is the core of the "tolerate a single dead repo" fix: helm aborts the
// whole `helm repo update` if any one repo errors, and the user's global helm
// config may contain unrelated repos (e.g. kubernetes-dashboard, which
// started serving 404 in 2025) that we have no control over. By updating
// only our managed repos with --fail-on-repo-update-fail=false, a transient
// failure in any single one of them no longer blocks stack up.
//
// Non-fatal: any failure here degrades to "let helmfile do its thing".
func preflightHelmRepos(cfg *config.Config, u *ui.UI, helmBinary, helmfilePath string) bool {
	repos, err := helmcmd.ParseHelmfileRepos(helmfilePath)
	if err != nil || len(repos) == 0 {
		return false
	}

	// `helm repo add --force-update` is idempotent and updates the URL if it
	// changed. Failures here are surfaced as a warning but don't block the
	// preflight — the subsequent update step is the one that matters.
	if err := helmcmd.EnsureRepos(helmBinary, repos); err != nil {
		u.Dim(fmt.Sprintf("helm repo add (best-effort): %v", err))
	}

	names := make([]string, 0, len(repos))
	for _, r := range repos {
		names = append(names, r.Name)
	}

	if out, err := helmcmd.UpdateRepos(helmBinary, names); err != nil {
		// helm aborted despite --fail-on-repo-update-fail=false (or the flag
		// wasn't supported). Surface the output for debuggability but DON'T
		// fail the whole sync — let helmfile try its own dependency
		// resolution. If the failure is real, helmfile will report it; if
		// it's a transient flake, the chart cache may already be warm.
		u.Dim(fmt.Sprintf("helm repo update for managed repos failed: %v", err))
		if len(out) > 0 {
			u.Dim(strings.TrimSpace(string(out)))
		}
		return false
	}

	return true
}

// claudeTipIfRelevant prints a hint when the user has Claude Code installed
// but the Obol skills plugin is not yet usable — or is out of date — in
// their setup. Best-effort and silent on any error — a missing or malformed
// Claude config (or an unreachable GitHub) must never block stack up.
//
// States the user can be in:
//   - marketplace not registered at all → suggest the marketplace add and install
//   - marketplace registered but plugin not installed → suggest the install step
//   - plugin installed, newer version released → suggest the update step
//   - plugin installed and current (or version unknowable) → silent
func claudeTipIfRelevant(u *ui.UI) {
	if _, err := exec.LookPath("claude"); err != nil {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	pluginsDir := filepath.Join(home, ".claude", "plugins")

	mpName, mpRegistered := obolMarketplaceName(pluginsDir)
	if !mpRegistered {
		u.Blank()
		u.Dim("Tip: let your Claude Code instance manage your Obol Stack for you.")
		u.Dim("  Add the Obol skills marketplace, then install the plugin:")
		u.Dim("    claude plugin marketplace add ObolNetwork/skills")
		u.Dim("    claude plugin install obol@obol")
		return
	}
	pluginKey, installedVersion, installed := obolInstalledPlugin(pluginsDir, mpName)
	if !installed {
		u.Blank()
		u.Dim("Tip: let your Claude Code instance manage your Obol Stack for you.")
		u.Dim("  The Obol marketplace is registered. Install the plugin to enable it:")
		u.Dim(fmt.Sprintf("    claude plugin install obol@%s", mpName))
		return
	}

	// Installed: nudge only when a newer release is visible. Both sides are
	// best-effort — an unknowable local version or an unreachable GitHub
	// stays silent rather than nagging on guesswork.
	latest := latestObolPluginVersion()
	if installedVersion == "" || latest == "" || !versionLess(installedVersion, latest) {
		return
	}
	u.Blank()
	u.Dim(fmt.Sprintf("Tip: Obol skills plugin %s is available (you have %s). Update with:", latest, installedVersion))
	u.Dim(fmt.Sprintf("    claude plugin marketplace update %s", mpName))
	u.Dim(fmt.Sprintf("    claude plugin update %s", pluginKey))
}

// obolMarketplaceName returns the local marketplace name that points at
// ObolNetwork/skills (typically "obol") and a bool indicating whether it was
// found in <pluginsDir>/known_marketplaces.json. The file is shaped as an
// object keyed by marketplace name, e.g.:
//
//	{
//	  "obol": {"source": {"source": "github", "repo": "ObolNetwork/skills"}, ...}
//	}
func obolMarketplaceName(pluginsDir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(pluginsDir, "known_marketplaces.json"))
	if err != nil {
		return "", false
	}
	var doc map[string]struct {
		Source struct {
			Repo string `json:"repo"`
			URL  string `json:"url"`
		} `json:"source"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", false
	}
	for name, entry := range doc {
		if strings.EqualFold(entry.Source.Repo, "ObolNetwork/skills") ||
			strings.Contains(strings.ToLower(entry.Source.URL), "obolnetwork/skills") {
			return name, true
		}
	}
	return "", false
}

// obolInstalledPlugin looks for a plugin from the given local marketplace in
// <pluginsDir>/installed_plugins.json and returns its full key
// ("<plugin>@<marketplace>"), its installed version ("" when unknowable),
// and whether it was found at all. Plugin keys are stored as
// "<plugin>@<marketplace>"; we match on the suffix so we don't have to
// hardcode every plugin the marketplace ever publishes.
//
// The v2 file maps each key to an ARRAY of install records (one per scope —
// user, project, ...), each carrying a "version" field that may be the
// literal "unknown". Older shapes mapped keys to a single object; both are
// tolerated, and any parse trouble degrades to "installed, version unknown"
// (presence of the key is enough for the install check).
func obolInstalledPlugin(pluginsDir, marketplaceName string) (key, version string, installed bool) {
	if marketplaceName == "" {
		return "", "", false
	}
	data, err := os.ReadFile(filepath.Join(pluginsDir, "installed_plugins.json"))
	if err != nil {
		return "", "", false
	}
	var doc struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", "", false
	}
	suffix := "@" + marketplaceName
	for k, raw := range doc.Plugins {
		if !strings.HasSuffix(k, suffix) {
			continue
		}
		return k, installedPluginVersion(raw), true
	}
	return "", "", false
}

// installedPluginVersion extracts the best (highest) version from one
// installed_plugins.json entry. "" when no usable version is recorded.
func installedPluginVersion(raw json.RawMessage) string {
	type record struct {
		Version string `json:"version"`
	}
	var records []record
	if err := json.Unmarshal(raw, &records); err != nil {
		// Pre-v2 shape: a single object.
		var one record
		if err := json.Unmarshal(raw, &one); err != nil {
			return ""
		}
		records = []record{one}
	}
	best := ""
	for _, r := range records {
		v := strings.TrimSpace(r.Version)
		if v == "" || strings.EqualFold(v, "unknown") {
			continue
		}
		if best == "" || versionLess(best, v) {
			best = v
		}
	}
	return best
}

// obolPluginManifestURL is the released plugin manifest on the marketplace
// repo's default branch — the source of truth for "what's the latest
// version". Package var so tests can point it at a local server.
var obolPluginManifestURL = "https://raw.githubusercontent.com/ObolNetwork/skills/main/.claude-plugin/plugin.json"

// latestObolPluginVersion fetches the released plugin version. Best-effort
// with a tight timeout: "" on any failure — stack up output must never hang
// or warn because GitHub is slow.
func latestObolPluginVersion() string {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(obolPluginManifestURL)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return ""
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return ""
	}
	return strings.TrimSpace(manifest.Version)
}

// versionLess reports whether version a is older than version b. Handles
// dotted numeric versions ("1.4.0", optionally "v"-prefixed); missing
// segments count as zero and non-numeric segments fall back to string
// comparison. Unparseable inputs compare as not-less (never nag on noise).
func versionLess(a, b string) bool {
	as := strings.Split(strings.TrimPrefix(strings.TrimSpace(a), "v"), ".")
	bs := strings.Split(strings.TrimPrefix(strings.TrimSpace(b), "v"), ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		av, bv := "0", "0"
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		an, aerr := strconv.Atoi(av)
		bn, berr := strconv.Atoi(bv)
		if aerr != nil || berr != nil {
			if av != bv {
				return av < bv
			}
			continue
		}
		if an != bn {
			return an < bn
		}
	}
	return false
}

// autoConfigureLLM detects host Ollama and imported cloud providers, then
// auto-configures LiteLLM so inference works out of the box.
// Patches all providers first, then does a single restart.
func autoConfigureLLM(cfg *config.Config, u *ui.UI) {
	var configured []string // provider names that were patched

	// --- Ollama ---
	ollamaModels, err := model.ListOllamaModels()
	switch {
	case err != nil:
		// Ollama unreachable. Not auto-configurable here; obolup.sh covers
		// install hints, and `obol model setup` covers the manual path.
	case len(ollamaModels) == 0:
		// Ollama is up but the user hasn't pulled anything yet — the agent
		// will boot with no local model to chat with. Warn loudly with a
		// concrete next step instead of silently moving on.
		u.Blank()
		u.Warn("Ollama is running but has no models pulled.")
		u.Dim("  The Obol Agent may not have a local model until one is pulled.")
		u.Dim("  Quick fix:  ollama pull " + model.PreferredDefaultOllamaModel)
		u.Dim("  Or pick interactively:  obol model pull")
	case !model.HasConfiguredModels(cfg):
		u.Blank()
		u.Infof("Ollama detected with %d model(s)", len(ollamaModels))

		names := model.AutoConfigOllamaModelNames(ollamaModels)
		if len(names) > 0 {
			if err := model.PatchLiteLLMProvider(cfg, u, "ollama", "", names); err != nil {
				u.Warnf("Auto-configure Ollama failed: %v", err)
			} else {
				configured = append(configured, "ollama")
				// Auto-pick lands on names[0] via Rank(); flag the case
				// where every model needs unconfigured credentials so the
				// operator isn't surprised by an unusable default. The
				// PreferredDefaultOllamaModel bump in AutoConfigOllamaModelNames
				// already handles the typical "many local models" case.
				if model.IsCredentialRequiringOllamaModel(names[0]) {
					u.Warnf("Auto-picked default %q is an Ollama cloud alias that needs an API key.", names[0])
					u.Dim("  Pull a local model to take over as default: ollama pull " + model.PreferredDefaultOllamaModel)
				}
			}
		}
	}

	configured = append(configured, autoDetectLocalProviders(cfg, u)...)

	// --- Single restart for all providers ---
	if len(configured) > 0 {
		label := strings.Join(configured, " + ")
		if err := model.RestartLiteLLM(cfg, u, label); err != nil {
			u.Warnf("LiteLLM restart failed: %v", err)
			u.Dim("  Run 'obol model setup' to configure manually.")
		}
	}

	// --- Post-check: warn loudly when no chat-capable model is reachable ---
	// All three detection branches (Ollama, local providers, cloud) may resolve
	// nothing — e.g. Ollama not installed, no local vLLM, no API key in env.
	// In that case Hermes boots with an empty model_list and 404s on every chat
	// call, and the operator finds out only when they try to use the agent.
	// Surface a clear, actionable message instead of a silent broken default.
	if len(configured) == 0 {
		chatModels, _ := model.ListChatCapableModels(cfg)
		warnIfNoChatModel(chatModels, u)
	}
}

// warnIfNoChatModel emits a loud, actionable prompt when chatModels is empty.
// It is a pure function of its inputs so it can be unit-tested without a live
// cluster or kubectl stub.
func warnIfNoChatModel(chatModels []string, u *ui.UI) {
	if len(chatModels) > 0 {
		return
	}
	u.Blank()
	u.Warn("No chat-capable model detected — Obol Agent will fail on chat calls until one is configured.")
	u.Dim("  Pick an option to setup a model:")
	u.Dim("    ollama pull qwen3.5:4b                                         # local, ~3 GB of RAM")
	u.Dim("    obol model setup													# Choose a cloud LLM provider")
	u.Dim("    obol model setup custom --endpoint <url> --model <id>          # Alternative vLLM / llama.cpp / remote box")
}

// autoDetectLocalProviders scans well-known local inference ports
// (vLLM, llama.cpp server, LM Studio, sglang, mlx-lm, ...) and registers
// each discovered server's models with LiteLLM without restarting. Ollama
// and LiteLLM itself are skipped (handled by the Ollama branch above and
// would be circular respectively). Returns the list of registered
// provider labels for inclusion in the single-restart summary line.
//
// Set OBOL_DISABLE_LOCAL_MODEL_DISCOVERY=true to skip this step entirely.
func autoDetectLocalProviders(cfg *config.Config, u *ui.UI) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	discovered, err := model.DiscoverLocalProviders(ctx)
	if err != nil {
		u.Dim(fmt.Sprintf("Local inference discovery skipped: %v", err))
		return nil
	}
	if len(discovered) == 0 {
		return nil
	}

	// Batch all discovered entries into a single ConfigMap PATCH so we
	// avoid N read-modify-write round-trips (and the TOCTOU window
	// between them) when more than one local server is detected.
	var (
		labels  []string
		entries []model.ModelEntry
	)
	for _, p := range discovered {
		u.Blank()
		u.Infof("Detected %s at %s with %d model(s)", p.ServerType, p.HostEndpoint, len(p.Entries))
		entries = append(entries, p.Entries...)
		labels = append(labels, p.Label)
	}

	if err := model.PatchLiteLLMEntries(cfg, u, entries); err != nil {
		u.Warnf("Auto-configure local providers failed: %v", err)
		return nil
	}
	return labels
}

// localImage describes a Docker image built from source in this repo.
type localImage struct {
	tag        string // e.g. "ghcr.io/obolnetwork/x402-verifier:latest"
	dockerfile string // relative to project root or absolute path
	contextDir string // relative to project root or absolute path (empty = project root)
	// buildArgs returns extra `--build-arg K=V` values, resolved at build
	// time (contextDir is the absolute build context). Optional.
	buildArgs func(contextDir string) []string
}

// localImages lists images that we build from source in this repo and import
// into k3d. Hermes is NOT here — it has no Obol-side customization, so it's
// pulled directly from `nousresearch/hermes-agent` like any other upstream
// image. Override the tag with OBOL_HERMES_IMAGE if needed.
var baseLocalImages = []localImage{
	{tag: "ghcr.io/obolnetwork/x402-verifier:latest", dockerfile: "Dockerfile.x402-verifier"},
	{tag: "ghcr.io/obolnetwork/serviceoffer-controller:latest", dockerfile: "Dockerfile.serviceoffer-controller"},
	{tag: "ghcr.io/obolnetwork/x402-buyer:latest", dockerfile: "Dockerfile.x402-buyer"},
	{tag: "ghcr.io/obolnetwork/job-broker:latest", dockerfile: "Dockerfile.job-broker"},
	{tag: "ghcr.io/obolnetwork/demo-server:latest", dockerfile: "Dockerfile.demo-server"},
	{tag: "ghcr.io/obolnetwork/obol-stack-public-storefront:latest", dockerfile: "Dockerfile.public-storefront"},
	// The operator dashboard (obol.stack). Own build context so its
	// .dockerignore applies and the Go tree isn't uploaded.
	{
		tag:        "ghcr.io/obolnetwork/obol-stack-front-end:latest",
		dockerfile: "web/frontend/Dockerfile",
		contextDir: "web/frontend",
		buildArgs:  frontendBuildArgs,
	},
}

// frontendBuildArgs bakes the WalletConnect project ID into the Next.js
// client bundle (it is public by design). Resolution matches
// web/frontend/scripts/build-frontend-image.sh: NEXT_PUBLIC_WALLET_CONNECT_PROJECT_ID,
// then WALLET_CONNECT_PROJECT_ID, then web/frontend/.env.local. Without one
// the image still builds with the wallet UI disabled.
func frontendBuildArgs(contextDir string) []string {
	id := strings.TrimSpace(os.Getenv("NEXT_PUBLIC_WALLET_CONNECT_PROJECT_ID"))
	if id == "" {
		id = strings.TrimSpace(os.Getenv("WALLET_CONNECT_PROJECT_ID"))
	}
	if id == "" {
		if data, err := os.ReadFile(filepath.Join(contextDir, ".env.local")); err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
				if ok && (key == "NEXT_PUBLIC_WALLET_CONNECT_PROJECT_ID" || key == "WALLET_CONNECT_PROJECT_ID") {
					id = strings.Trim(strings.TrimSpace(value), `"'`)
				}
			}
		}
	}
	if id == "" {
		return nil
	}
	return []string{"NEXT_PUBLIC_WALLET_CONNECT_PROJECT_ID=" + id}
}

func devPreloadImages() []string {
	var images []string
	if ref := hermes.ImageRef(); ref != "" {
		images = append(images, ref)
	}
	return images
}

// forceRebuildSet parses OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES and returns a
// predicate that reports whether a given image tag should be force-rebuilt.
//
//   - unset / "" / "false" / "0" → never force-rebuild (default reuse behaviour)
//   - "true" / "all"             → always force-rebuild every image
//   - "img1,img2,…"              → force-rebuild only the named images; match is
//     against the short name (last path component before the colon, e.g.
//     "x402-verifier" from "ghcr.io/obolnetwork/x402-verifier:latest").
//     "public-storefront" and "frontend" are accepted as aliases for the
//     published image names "obol-stack-public-storefront" and
//     "obol-stack-front-end".
func forceRebuildSet() func(tag string) bool {
	raw := strings.TrimSpace(os.Getenv("OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES"))
	switch strings.ToLower(raw) {
	case "", "false", "0":
		return func(string) bool { return false }
	case "true", "all":
		return func(string) bool { return true }
	}
	names := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		name := strings.TrimSpace(part)
		if idx := strings.Index(name, ":"); idx != -1 {
			name = name[:idx]
		}
		if name != "" {
			names[name] = true
		}
	}
	return func(tag string) bool {
		base := localImageShortName(tag)
		return names[base] || names[localImageRebuildAlias(base)]
	}
}

func localImageShortName(tag string) string {
	base := filepath.Base(tag)
	if idx := strings.Index(base, ":"); idx != -1 {
		base = base[:idx]
	}
	return base
}

func localImageRebuildAlias(name string) string {
	switch name {
	case "obol-stack-public-storefront":
		return "public-storefront"
	case "obol-stack-front-end":
		return "frontend"
	}
	return name
}

func dockerImageAvailableLocally(tag string) bool {
	inspectCmd := exec.Command("docker", "image", "inspect", tag)
	inspectCmd.Stdout = io.Discard
	inspectCmd.Stderr = io.Discard
	return inspectCmd.Run() == nil
}

// dockerImageDigest returns the local image's content ID (e.g.
// "sha256:abcd…") for use as a cache key. Empty string on any failure;
// callers must treat that as "do not cache".
func dockerImageDigest(tag string) string {
	out, err := exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", tag).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// k3dServerContainerID returns the docker container ID of the k3d cluster's
// server-0 node. Used as the second half of the import-cache key so that a
// destroy+recreate of the cluster (new container ID, fresh containerd state)
// invalidates cache entries from the previous incarnation. Empty string on
// any failure.
func k3dServerContainerID(clusterName string) string {
	out, err := exec.Command("docker", "inspect", "--format", "{{.Id}}", "k3d-"+clusterName+"-server-0").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

const importedImagesCacheFile = ".imported-images.json"

type importedImageEntry struct {
	Digest     string `json:"digest"`
	ClusterCID string `json:"cluster_cid"`
}

type importedImageCache struct {
	Entries map[string]importedImageEntry `json:"entries"`
}

func loadImportedImageCache(cfg *config.Config) importedImageCache {
	cache := importedImageCache{Entries: map[string]importedImageEntry{}}
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, importedImagesCacheFile))
	if err != nil {
		return cache
	}
	if err := json.Unmarshal(data, &cache); err != nil || cache.Entries == nil {
		return importedImageCache{Entries: map[string]importedImageEntry{}}
	}
	return cache
}

func saveImportedImageCache(cfg *config.Config, cache importedImageCache) {
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(cfg.ConfigDir, importedImagesCacheFile), data, 0o600)
}

func importedImageCacheKey(clusterName, tag string) string {
	return clusterName + "|" + tag
}

// importImageWithCache wraps `k3d image import` with a digest+cluster cache so
// repeated `obol stack up` runs skip the multi-second tarball round-trip when
// the same image was already loaded into the same cluster instance. Returns
// true if the image was actually imported (so the caller can count it for the
// summary), false if the cache hit short-circuited the import or the import
// failed.
func importImageWithCache(k3dBinary, clusterName, tag, serverCID string, cache *importedImageCache, u *ui.UI) bool {
	digest := dockerImageDigest(tag)
	key := importedImageCacheKey(clusterName, tag)
	if digest != "" && serverCID != "" {
		if entry, ok := cache.Entries[key]; ok && entry.Digest == digest && entry.ClusterCID == serverCID {
			return false
		}
	}

	if u != nil {
		u.Infof("Importing %s into cluster %s", tag, clusterName)
	}
	if err := importImageToCluster(k3dBinary, clusterName, tag); err != nil {
		if u != nil {
			u.Warnf("Failed to import %s into k3d: %v", tag, err)
		}
		return false
	}

	if digest != "" && serverCID != "" {
		cache.Entries[key] = importedImageEntry{Digest: digest, ClusterCID: serverCID}
	}
	return true
}

// buildAndImportLocalImages builds Docker images from source and imports them
// into the k3d cluster. This ensures images are available even when the GHCR
// publish workflow hasn't run. Non-fatal: logs warnings on failure.
//
// Output policy: stay quiet on the warm path. When every image is already
// built and already loaded into the running cluster (the common case after
// our reuse/cache fixes), we emit a single "  ✓ Local dev images ready"
// summary line so the surrounding spinner-flanked output stays clean. Only
// real work — actual `docker build`, runtime image preloads, and tarball
// imports — gets per-image lines, and those go through the UI for consistent
// styling.
func buildAndImportLocalImages(cfg *config.Config, u *ui.UI) {
	start := time.Now()

	stackID := getStackID(cfg)
	if stackID == "" {
		return
	}

	// Find the project root (where go.mod lives).
	projectRoot := findProjectRoot()
	if projectRoot == "" {
		if u != nil {
			u.Warn("Could not find project root, skipping local image build")
		}
		return
	}

	clusterName := "obol-stack-" + stackID
	k3dBinary := cfg.ToolPath("k3d")
	shouldForceRebuild := forceRebuildSet()
	serverCID := k3dServerContainerID(clusterName)
	cache := loadImportedImageCache(cfg)

	// Tag locally-built images with the per-commit dev tag the manifest
	// rewrite stamped (defaults.RefreshInfrastructure persisted it). This keeps a
	// branch/worktree's images on their own tag instead of a shared :latest,
	// so parallel dev stacks on one Docker daemon can't clobber each other's
	// images (the cross-worktree poisoning that masquerades as a stale build).
	devTag := stackdefaults.ReadDevImageTag(cfg)

	var built, pulled, imported, total int

	for _, img := range baseLocalImages {
		// img.tag carries the published `:latest` placeholder; swap it for the
		// dev tag the rendered manifests actually pin.
		imgTag := strings.TrimSuffix(img.tag, ":latest") + ":" + devTag

		contextDir := projectRoot
		if img.contextDir != "" {
			if filepath.IsAbs(img.contextDir) {
				contextDir = img.contextDir
			} else {
				contextDir = filepath.Join(projectRoot, img.contextDir)
			}
		}

		dockerfilePath := img.dockerfile
		if !filepath.IsAbs(dockerfilePath) {
			dockerfilePath = filepath.Join(projectRoot, img.dockerfile)
		}
		if _, err := os.Stat(dockerfilePath); os.IsNotExist(err) {
			continue // Dockerfile not present (production install without source)
		}

		total++

		if shouldForceRebuild(imgTag) || !dockerImageAvailableLocally(imgTag) {
			if u != nil {
				u.Infof("Building %s from %s", imgTag, img.dockerfile)
			}
			buildArgs := []string{"build", "-f", dockerfilePath, "-t", imgTag}
			if img.buildArgs != nil {
				for _, arg := range img.buildArgs(contextDir) {
					buildArgs = append(buildArgs, "--build-arg", arg)
				}
			}
			buildCmd := exec.Command("docker", append(buildArgs, contextDir)...)
			buildCmd.Stdout = os.Stdout
			buildCmd.Stderr = os.Stderr
			if err := buildCmd.Run(); err != nil {
				if u != nil {
					u.Warnf("Failed to build %s: %v", imgTag, err)
				}
				continue
			}
			built++
		}

		if importImageWithCache(k3dBinary, clusterName, imgTag, serverCID, &cache, u) {
			imported++
		}
	}

	for _, ref := range devPreloadImages() {
		total++

		if preloadRuntimeImageIntoCluster(clusterName, ref, u) {
			pulled++
		}
	}

	saveImportedImageCache(cfg, cache)

	if u != nil && total > 0 {
		cached := total - built - pulled
		elapsed := time.Since(start).Round(time.Second)
		switch {
		case built == 0 && pulled == 0 && imported == 0:
			u.Successf("Local dev images ready (%d cached) (%s)", total, elapsed)
		case built == 0 && pulled == 0:
			u.Successf("Local dev images ready (%d imported, %d cached) (%s)", imported, cached, elapsed)
		default:
			u.Successf("Local dev images ready (%d built, %d pulled, %d imported, %d cached) (%s)",
				built, pulled, imported, cached, elapsed)
		}
		// Surface the rebuild escape hatch on the warm path. When `built == 0`
		// the dev may be wondering whether their latest source change actually
		// landed in the running pods; the hint tells them how to force it.
		if built == 0 {
			u.Dim("  Re-run with OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES=true (all) or e.g. =x402-verifier,serviceoffer-controller to rebuild from source.")
		}
	}
}

func importImageToCluster(k3dBinary, clusterName, tag string) error {
	importCmd := exec.Command(k3dBinary, "image", "import", tag, "-c", clusterName)
	importCmd.Stdout = os.Stdout
	importCmd.Stderr = os.Stderr

	return importCmd.Run()
}

// preloadRuntimeImageIntoCluster pulls a public upstream runtime image into the
// k3s node's CRI store. These images are multi-arch OCI indexes; importing them
// through `k3d image import` can make Docker Desktop save an index whose sibling
// platform manifests are absent from the local content store, which then shows
// up as noisy `content digest ... not found` errors during node import.
func preloadRuntimeImageIntoCluster(clusterName, ref string, u *ui.UI) bool {
	if u != nil {
		u.Infof("Preloading %s into cluster %s", ref, clusterName)
	}
	if err := pullRuntimeImageWithCrictl(clusterName, ref, false); err == nil {
		return true
	} else {
		primaryErr := err
		if err := pullRuntimeImageWithCrictl(clusterName, ref, true); err == nil {
			return true
		} else if u != nil {
			u.Warnf("Failed to preload %s into k3d via crictl: %v; fallback failed: %v", ref, primaryErr, err)
		}
	}
	return false
}

func pullRuntimeImageWithCrictl(clusterName, ref string, useK3sCrictl bool) error {
	args := []string{"exec", "k3d-" + clusterName + "-server-0"}
	if useK3sCrictl {
		args = append(args, "k3s", "crictl", "pull", ref)
	} else {
		args = append(args, "crictl", "pull", ref)
	}
	pullCmd := exec.Command("docker", args...)
	pullCmd.Stdout = os.Stdout
	pullCmd.Stderr = os.Stderr

	return pullCmd.Run()
}

// findProjectRoot walks up from the current directory to find go.mod.
func findProjectRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}

		dir = parent
	}
}

// LocalIngressURL returns the best local HTTP base URL for the current stack.
// For k3d, it prefers the first host port mapped to container port 80 in the
// generated k3d config. For historical/default setups it falls back to
// http://obol.stack or http://obol.stack:8080.
func LocalIngressURL(cfg *config.Config) string {
	k3dConfigPath := filepath.Join(cfg.ConfigDir, k3dConfigFile)
	if data, err := os.ReadFile(k3dConfigPath); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "- port:") {
				continue
			}

			portSpec := strings.TrimSpace(strings.TrimPrefix(line, "- port:"))
			parts := strings.Split(portSpec, ":")
			if len(parts) != 2 || parts[1] != "80" {
				continue
			}

			if parts[0] == "80" {
				return "http://obol.stack"
			}
			return fmt.Sprintf("http://obol.stack:%s", parts[0])
		}
	}

	if checkPortsAvailable([]int{80}) == nil {
		return "http://obol.stack"
	}

	return "http://obol.stack:8080"
}

// checkPortsAvailable verifies that all required ports can be bound.
func checkPortsAvailable(ports []int) error {
	var blocked []int

	for _, port := range ports {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err == nil {
			ln.Close()
			continue
		}

		if strings.Contains(err.Error(), "permission denied") {
			// On Linux, binding privileged ports (< 1024) without root always
			// returns "permission denied" — even when the port is free. We
			// can't tell "free but needs root" from "occupied" via bind alone.
			// Fall back to /proc/net/tcp{,6} which is readable without root.
			if runtime.GOOS == "linux" && isPortOccupiedProc(port) {
				blocked = append(blocked, port)
			}
			continue
		}

		blocked = append(blocked, port)
	}

	if len(blocked) > 0 {
		return fmt.Errorf(
			"port(s) %s already in use — "+
				"Obol Stack needs these ports for HTTP/HTTPS access; "+
				"find what's using them with: sudo lsof -i :%d, "+
				"then stop the conflicting service and retry 'obol stack up'",
			formatPorts(blocked), blocked[0],
		)
	}

	return nil
}

// isPortOccupiedProc checks whether a TCP port has a listener by scanning
// /proc/net/tcp and /proc/net/tcp6. This works without root and is the only
// reliable way to detect occupancy of privileged ports on Linux where
// net.Listen returns "permission denied" regardless of whether the port is free.
func isPortOccupiedProc(port int) bool {
	hexPort := fmt.Sprintf("%04X", port)
	for _, path := range []string{"/proc/net/tcp6", "/proc/net/tcp"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}

		found := false
		scanner := bufio.NewScanner(f)
		scanner.Scan() // skip header line
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			// /proc/net/tcp fields: sl local_address rem_address st ...
			// state 0A = TCP_LISTEN; local_address = hexIP:hexPort
			if len(fields) < 4 || fields[3] != "0A" {
				continue
			}
			parts := strings.SplitN(fields[1], ":", 2)
			if len(parts) == 2 && strings.EqualFold(parts[1], hexPort) {
				found = true
				break
			}
		}
		f.Close()

		if found {
			return true
		}
	}
	return false
}

func formatPorts(ports []int) string {
	strs := make([]string, len(ports))
	for i, p := range ports {
		strs[i] = strconv.Itoa(p)
	}

	return strings.Join(strs, ", ")
}

func migrateDefaultsHTTPRouteHostnames(helmfilePath string) error {
	data, err := os.ReadFile(helmfilePath)
	if err != nil {
		return err
	}

	needle := "              hostnames:\n                - obol.stack\n"

	s := string(data)
	if !strings.Contains(s, needle) {
		return nil
	}

	updated := strings.ReplaceAll(s, needle, "")
	if updated == s {
		return nil
	}

	return os.WriteFile(helmfilePath, []byte(updated), 0o600) //nolint:gosec // G703: path from user's local config dir
}

// preserveLiteLLMConfigForHelm snapshots the LiteLLM config.yaml ConfigMap
// before helmfile sync re-templates it. The base chart only knows the
// `paid/*` catch-all route, so without this snapshot every `obol stack up`
// would wipe user-added cloud providers, Ollama models, and custom
// endpoints. The snapshot is merged back in by restoreLiteLLMConfig after
// helmfile sync completes.
func preserveLiteLLMConfigForHelm(cfg *config.Config, kubeconfigPath string) (string, error) {
	kubectlBinary := cfg.ToolPath("kubectl")

	raw, err := kubectl.Output(kubectlBinary, kubeconfigPath,
		"get", "configmap", "litellm-config", "-n", "llm", "-o", "jsonpath={.data.config\\.yaml}")
	if err != nil || strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return raw, nil
}

func restoreLiteLLMConfig(cfg *config.Config, kubeconfigPath, raw string) (bool, error) {
	if strings.TrimSpace(raw) == "" {
		return false, nil
	}

	kubectlBinary := cfg.ToolPath("kubectl")
	current := ""
	if currentRaw, err := kubectl.Output(kubectlBinary, kubeconfigPath,
		"get", "configmap", "litellm-config", "-n", "llm", "-o", "jsonpath={.data.config\\.yaml}"); err == nil && strings.TrimSpace(currentRaw) != "" {
		current = currentRaw
		// Also called from the helmfile-failure path: only add the auth
		// settings when the live litellm pod template ships the hook.
		withAuth := model.LiteLLMAuthHookDeployed(kubectlBinary, kubeconfigPath)
		merged, err := mergeLiteLLMConfig(current, raw, withAuth)
		if err != nil {
			return false, err
		}
		raw = merged
	}
	if litellmConfigSemanticallyEqual(current, raw) {
		return false, nil
	}

	manifest := configMapFieldOwnershipManifest("litellm-config", "llm", "config.yaml", raw)

	// Not "helm": under Helm 4 that is Helm's own SSA manager, and applying
	// this label-less manifest as it drops Helm's ownership labels/annotations.
	return true, kubectl.ApplyServerSideForceConflicts(kubectlBinary, kubeconfigPath, manifest, kubectl.FieldManagerObol)
}

func mergeLiteLLMConfig(currentRaw, previousRaw string, withAuth bool) (string, error) {
	var current model.LiteLLMConfig
	if err := yaml.Unmarshal([]byte(currentRaw), &current); err != nil {
		return "", fmt.Errorf("parse current LiteLLM config: %w", err)
	}

	var previous model.LiteLLMConfig
	if err := yaml.Unmarshal([]byte(previousRaw), &previous); err != nil {
		return "", fmt.Errorf("parse previous LiteLLM config: %w", err)
	}

	byName := make(map[string]int, len(current.ModelList))
	for i, entry := range current.ModelList {
		byName[entry.ModelName] = i
	}

	for _, entry := range previous.ModelList {
		if strings.TrimSpace(entry.ModelName) == "" {
			continue
		}
		if _, ok := byName[entry.ModelName]; ok {
			continue
		}
		byName[entry.ModelName] = len(current.ModelList)
		current.ModelList = append(current.ModelList, entry)
	}

	if len(current.GeneralSettings) == 0 && len(previous.GeneralSettings) > 0 {
		current.GeneralSettings = previous.GeneralSettings
	}
	if len(current.LiteLLMSettings) == 0 && len(previous.LiteLLMSettings) > 0 {
		current.LiteLLMSettings = previous.LiteLLMSettings
	}
	// Existing stacks keep their live config across upgrades (llm.yaml
	// renders it via lookup), so this is where they gain the Prometheus
	// and per-caller key settings (the latter only once the litellm pod
	// template ships the hook: withAuth). A change here makes syncDefaults
	// restart LiteLLM once.
	model.EnsureLiteLLMObservability(&current)
	if withAuth {
		model.EnsureLiteLLMAuth(&current)
	}

	merged, err := yaml.Marshal(&current)
	if err != nil {
		return "", fmt.Errorf("serialize merged LiteLLM config: %w", err)
	}

	return string(merged), nil
}

func litellmConfigSemanticallyEqual(aRaw, bRaw string) bool {
	var a, b model.LiteLLMConfig
	if err := yaml.Unmarshal([]byte(aRaw), &a); err != nil {
		return strings.TrimSpace(aRaw) == strings.TrimSpace(bRaw)
	}
	if err := yaml.Unmarshal([]byte(bRaw), &b); err != nil {
		return strings.TrimSpace(aRaw) == strings.TrimSpace(bRaw)
	}
	return reflect.DeepEqual(a, b)
}

func configMapFieldOwnershipManifest(name, namespace, key, value string) []byte {
	var b strings.Builder

	fmt.Fprintf(&b, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\ndata:\n  %s: |\n", name, namespace, key)
	for _, line := range strings.Split(value, "\n") {
		fmt.Fprintf(&b, "    %s\n", line)
	}

	return []byte(b.String())
}

// reclaimLeakedDevK3dNetworks force-disconnects pull-through registry-mirror
// containers from any orphaned `k3d-obol-stack-*` Docker networks and then
// removes the network. Only runs when OBOL_DEVELOPMENT=true, because the
// mirror containers (k3d-obol-{docker,ghcr,quay}-io.localhost) are only
// created in development mode and they're the reason `k3d cluster delete`
// can't free the network on a dev box.
//
// Each `k3d cluster create` reserves a /16 from Docker's predefined
// 172.16.0.0/12 pool (~16 networks). Without reclaiming these on purge,
// roughly sixteen dev cycles exhaust the pool and every subsequent
// cluster create fails with "all predefined address pools have been
// fully subnetted".
//
// Live clusters are detected by `*-server-N` or `*-serverlb` attachments
// and skipped, so this is safe to call alongside other running stacks.
// Mirror containers auto-rejoin the next cluster's network on the next
// `obol stack up`, so disconnecting them here is non-destructive for the
// cache.
func reclaimLeakedDevK3dNetworks(u *ui.UI) {
	if os.Getenv("OBOL_DEVELOPMENT") != "true" {
		return
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return
	}

	out, err := exec.Command("docker", "network", "ls",
		"--filter", "name=k3d-obol-stack-",
		"--format", "{{.Name}}").Output()
	if err != nil {
		return
	}

	networks := strings.Fields(strings.TrimSpace(string(out)))
	if len(networks) == 0 {
		return
	}

	// `docker network inspect` lists only running containers, so a stopped
	// cluster's network would look leaked. Keep the network of every k3d
	// cluster that still has containers, running or not (`docker ps -a`).
	clusters, err := exec.Command("docker", "ps", "-a", "--filter", "label=k3d.cluster",
		"--format", `{{.Label "k3d.cluster"}}`).Output()
	if err != nil {
		return // can't tell which clusters exist: reclaim nothing
	}
	existing := existingK3dClusters(string(clusters))

	reclaimed := 0
	for _, network := range networks {
		if existing[strings.TrimPrefix(network, "k3d-")] {
			continue
		}
		inspect, err := exec.Command("docker", "network", "inspect", network,
			"--format", `{{range .Containers}}{{.Name}}{{"\n"}}{{end}}`).Output()
		if err != nil {
			continue
		}
		attached := strings.Fields(strings.TrimSpace(string(inspect)))

		if hasLiveK3dCluster(attached) {
			continue
		}

		for _, container := range attached {
			_ = exec.Command("docker", "network", "disconnect", "-f", network, container).Run()
		}
		if err := exec.Command("docker", "network", "rm", network).Run(); err == nil {
			reclaimed++
		}
	}

	if reclaimed > 0 {
		u.Infof("Reclaimed %d leaked dev registry network(s)", reclaimed)
	}
}

// existingK3dClusters is the set of k3d cluster names with at least one
// container (running or stopped), from `docker ps -a` k3d.cluster labels.
func existingK3dClusters(labels string) map[string]bool {
	set := map[string]bool{}
	for name := range strings.FieldsSeq(labels) {
		set[name] = true
	}
	return set
}

// hasLiveK3dCluster returns true if any container name on the network
// looks like a k3d cluster node — `*-serverlb` or `*-server-<N>`.
func hasLiveK3dCluster(containers []string) bool {
	for _, c := range containers {
		if strings.HasSuffix(c, "-serverlb") {
			return true
		}
		if i := strings.LastIndex(c, "-server-"); i >= 0 {
			if _, err := strconv.Atoi(c[i+len("-server-"):]); err == nil {
				return true
			}
		}
	}
	return false
}

// otherObolClustersFn lists the obol k3d clusters on this machine other than
// stackID's (from the k3d.cluster container label). Swappable for tests.
var otherObolClustersFn = func(stackID string) []string {
	out, err := exec.Command("docker", "ps", "-a", "--filter", "label=k3d.cluster",
		"--format", `{{.Label "k3d.cluster"}}`).Output()
	if err != nil {
		return nil
	}
	return otherObolClusters(string(out), stackID)
}

func otherObolClusters(labels, stackID string) []string {
	self := "obol-stack-" + stackID
	seen := map[string]bool{}
	var others []string
	for name := range strings.FieldsSeq(labels) {
		if !strings.HasPrefix(name, "obol-stack-") || name == self || seen[name] {
			continue
		}
		seen[name] = true
		others = append(others, name)
	}
	return others
}
