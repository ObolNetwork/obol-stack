package update

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ObolNetwork/obol-stack/internal/app"
	"github.com/ObolNetwork/obol-stack/internal/config"
	stackdefaults "github.com/ObolNetwork/obol-stack/internal/defaults"
	"github.com/ObolNetwork/obol-stack/internal/helmcmd"
	"github.com/ObolNetwork/obol-stack/internal/kubectl"
	"github.com/ObolNetwork/obol-stack/internal/model"
	"github.com/ObolNetwork/obol-stack/internal/network"
	"github.com/ObolNetwork/obol-stack/internal/tools"
	"github.com/ObolNetwork/obol-stack/internal/ui"
	"github.com/ObolNetwork/obol-stack/internal/version"
	x402verifier "github.com/ObolNetwork/obol-stack/internal/x402"
)

const (
	statusUpdateAvailable      = "Update available"
	statusMajorUpdateAvailable = "Major update available"
)

// UpdateResult holds the complete results of an update check
type UpdateResult struct {
	HelmRepoUpdated        bool
	ChartStatuses          []ChartStatus
	CLIRelease             *LatestRelease
	CLIUpdateAvail         bool
	ChartUpdatesAvail      bool
	ChartMajorUpdatesAvail bool
	IsDev                  bool
	HelmError              string
	CLIError               string
	// Tools is the status of each pinned host tool (kubectl, helm, ...).
	Tools []tools.Status
	// ToolUpdatesAvail is true when `obol upgrade` would install or upgrade
	// at least one obol-managed tool.
	ToolUpdatesAvail bool
	// InstallMethod is how this obol binary was installed (homebrew, system,
	// script, dev); it selects the CLI upgrade command.
	InstallMethod InstallMethod
}

// CheckForUpdates runs all update checks and returns a unified result.
// If clusterRunning is false, skips helm-related checks and only checks CLI version.
// If quiet is true, suppresses helm stdout (useful for JSON output mode).
func CheckForUpdates(cfg *config.Config, clusterRunning bool, quiet bool) (*UpdateResult, error) {
	result := &UpdateResult{InstallMethod: CurrentInstallMethod(cfg.BinDir)}

	result.Tools = tools.NewInstaller(cfg.BinDir).Status()
	for _, t := range result.Tools {
		if t.NeedsAction() {
			result.ToolUpdatesAvail = true
		}
	}

	// Check if this is a development build
	if version.Short() == "dev" {
		result.IsDev = true
	}

	// Helm checks (require running cluster)
	if clusterRunning {
		if err := UpdateHelmRepos(cfg, quiet); err != nil {
			result.HelmError = err.Error()
		} else {
			result.HelmRepoUpdated = true
		}

		statuses, err := CheckChartVersions(cfg)
		if err != nil {
			if result.HelmError == "" {
				result.HelmError = err.Error()
			}
		} else {
			result.ChartStatuses = statuses
			for _, s := range statuses {
				switch s.Status {
				case statusUpdateAvailable:
					result.ChartUpdatesAvail = true
				case statusMajorUpdateAvailable:
					result.ChartMajorUpdatesAvail = true
				}
			}
		}
	}

	// CLI version check (always runs)
	release, err := CheckLatestRelease()
	if err != nil {
		result.CLIError = err.Error()
	} else {
		result.CLIRelease = release
		if !result.IsDev {
			if CompareVersions(version.Short(), release.Version) < 0 {
				result.CLIUpdateAvail = true
			}
		}
	}

	return result, nil
}

// UpgradeOptions controls the behaviour of ApplyUpgrades.
type UpgradeOptions struct {
	DefaultsOnly bool   // Only upgrade default infrastructure, skip networks and apps
	Pinned       bool   // Deploy only the versions embedded in the binary
	Major        bool   // Allow upgrading across major version boundaries
	ChartFilter  string // If non-empty, only bump this chart (e.g. "obol/remote-signer")
	// ResetDefaults overwrites hand-edited defaults files (backed up first)
	// instead of keeping them.
	ResetDefaults bool
}

// ApplyUpgrades runs helmfile sync on defaults and all installed deployments.
func ApplyUpgrades(cfg *config.Config, u *ui.UI, opts UpgradeOptions) error {
	defaultsOnly := opts.DefaultsOnly
	pinned := opts.Pinned
	major := opts.Major
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")

	// 1. Helm repo update
	u.Info("Updating helm repositories...")

	if err := UpdateHelmRepos(cfg, false); err != nil {
		return fmt.Errorf("failed to update helm repos: %w", err)
	}

	u.Success("Helm repositories updated")

	// 2. Re-copy embedded defaults to pick up new chart versions from binary
	u.Blank()
	u.Info("Refreshing default infrastructure templates...")

	defaultsDir := filepath.Join(cfg.ConfigDir, "defaults")
	stackID := stackdefaults.StackID(cfg)
	if stackID == "" {
		return fmt.Errorf("stack ID not found, run 'obol stack init' first")
	}

	// Same preserve rules as `obol stack up`: hand-edited files are kept
	// (new default set aside and reported) unless --reset-defaults.
	refresh, err := stackdefaults.RefreshInfrastructure(cfg, stackdefaults.DetectedBackendName(cfg), stackID,
		stackdefaults.RefreshOptions{Force: true, Reset: opts.ResetDefaults})
	if err != nil {
		return fmt.Errorf("failed to refresh defaults: %w", err)
	}

	stackdefaults.ReportRefresh(u, refresh, "obol upgrade --reset-defaults")
	u.Success("Defaults updated from embedded assets")

	// 3. Bump chart version pins to latest (unless --pinned)
	if !pinned {
		u.Blank()

		if major {
			u.Info("Bumping chart versions to latest (including major versions)...")
		} else {
			u.Info("Bumping chart versions to latest (minor/patch only)...")
		}

		bumps, err := UpgradeHelmfileVersions(cfg, major, opts.ChartFilter)
		if err != nil {
			u.Warnf("Failed to bump versions: %v", err)
		} else if len(bumps) > 0 {
			for _, b := range bumps {
				u.Printf("  %s: %s → %s", b.Chart, b.From, b.To)
			}
		} else {
			u.Dim("  All chart versions already at latest.")
		}

		// Check if any major updates were skipped
		if !major {
			skipped := checkSkippedMajorUpdates(cfg)
			if len(skipped) > 0 {
				u.Blank()
				u.Warn("Major version updates available (skipped):")

				for _, s := range skipped {
					u.Printf("    %s: %s → %s", s.Chart, s.From, s.To)
				}

				u.Dim("  Use 'obol upgrade --major' to apply major version updates.")
			}
		}
	} else {
		u.Blank()
		u.Dim("Using pinned versions from embedded binary (--pinned).")
	}

	// 4. Helmfile sync on defaults
	u.Blank()

	helmfilePath := filepath.Join(defaultsDir, "helmfile.yaml")
	helmfileArgs := []string{
		"--file", helmfilePath,
		"--kubeconfig", kubeconfigPath,
	}

	// When a chart filter is set, resolve it to release name(s) and use --selector
	// so helmfile only syncs the targeted release instead of everything.
	var selectors []string

	if opts.ChartFilter != "" {
		releaseNames := ResolveReleaseNames(cfg, opts.ChartFilter)
		if len(releaseNames) == 0 {
			return fmt.Errorf("no release found matching %q in defaults helmfile", opts.ChartFilter)
		}

		for _, name := range releaseNames {
			selectors = append(selectors, "name="+name)
			helmfileArgs = append(helmfileArgs, "--selector", "name="+name)
		}
	}

	// StorageClass parameters are immutable: drop a local-path class that
	// predates allowUnsafePathPattern so the base release sync recreates it.
	// Only when base is part of this sync, or nothing would recreate it.
	if syncsBaseRelease(selectors) {
		kubectl.PrepareLocalPathStorageClass(cfg, u)
	}

	if syncsBaseRelease(selectors) {
		backfillPricingRecord(cfg, u)
	}

	// Helm never upgrades crds/, so bring CRDs up to the target chart
	// versions before syncing.
	if err := ApplyChartCRDs(cfg, u, helmfilePath, kubeconfigPath, selectors); err != nil {
		return fmt.Errorf("failed to update CRDs: %w", err)
	}

	helmfileArgs = append(helmfileArgs, "sync")
	helmfileArgs = append(helmfileArgs, helmcmd.SyncFlagsForVersion(cfg.ToolPath("helm"))...)
	helmfileCmd := helmcmd.Helmfile(cfg.ToolPath("helmfile"), cfg.ToolPath("helm"),
		helmfileArgs...,
	)

	// OBOL_STACK_VERSION must match what `obol stack up` renders, or the
	// obol-frontend podspec env flips to "" here and the deployment rolls for
	// no reason on every upgrade.
	helmfileCmd.Env = append(os.Environ(),
		"KUBECONFIG="+kubeconfigPath,
		"OBOL_STACK_VERSION="+version.Version,
	)

	label := "Upgrading default infrastructure"
	if opts.ChartFilter != "" {
		label = "Upgrading " + opts.ChartFilter
	}

	if err := u.Exec(ui.ExecConfig{Name: label, Cmd: helmfileCmd}); err != nil {
		return fmt.Errorf("failed to upgrade default infrastructure: %w", err)
	}

	// The base chart keeps the live LiteLLM config.yaml, so stacks older
	// than the Prometheus and per-caller key settings only gain them here
	// (as in `stack up`).
	if syncsBaseRelease(selectors) {
		if _, err := model.EnsureLiveLiteLLMSettings(cfg, u); err != nil {
			u.Warnf("Could not update the LiteLLM config (metrics, per-caller keys): %v", err)
			u.Dim("  Retry with: obol stack up")
		}
	}

	// Skip networks/apps when targeting a specific chart
	if !defaultsOnly && opts.ChartFilter == "" {
		// 5. Re-sync installed networks
		u.Blank()
		u.Info("Upgrading installed networks...")

		if err := upgradeNetworks(cfg, u); err != nil {
			u.Warnf("%v", err)
		}

		// 6. Re-sync installed apps
		u.Blank()
		u.Info("Upgrading installed apps...")

		if err := upgradeApps(cfg, u); err != nil {
			u.Warnf("%v", err)
		}
	}

	u.Blank()
	u.Success("All helm chart upgrades applied.")

	// 7. Check CLI version and hint if newer available
	release, err := CheckLatestRelease()
	if err == nil && version.Short() != "dev" {
		if CompareVersions(version.Short(), release.Version) < 0 {
			u.Blank()
			u.Infof("A newer version of the obol CLI is available (v%s → %s).", version.Short(), release.TagName)
			u.Print("To update the CLI binary, run:")
			u.Blank()
			u.Print("  " + CLIUpgradeCommand(CurrentInstallMethod(cfg.BinDir), release.TagName))
		}
	}

	return nil
}

// syncsBaseRelease reports whether a helmfile sync with these --selector
// values (empty = every release) includes the base release, which owns the
// local-path StorageClass.
func syncsBaseRelease(selectors []string) bool {
	if len(selectors) == 0 {
		return true
	}
	return slices.Contains(selectors, "name=base")
}

// checkSkippedMajorUpdates checks the on-disk helmfile for charts where a major
// version update is available but was not applied. Best-effort, returns nil on error.
func checkSkippedMajorUpdates(cfg *config.Config) []VersionBump {
	statuses, err := CheckChartVersions(cfg)
	if err != nil {
		return nil
	}

	var skipped []VersionBump

	for _, s := range statuses {
		if s.Status == statusMajorUpdateAvailable {
			skipped = append(skipped, VersionBump{
				Chart: s.Chart,
				From:  s.Pinned,
				To:    s.Latest,
			})
		}
	}

	return skipped
}

// upgradeNetworks iterates over installed network deployments and syncs each.
func upgradeNetworks(cfg *config.Config, u *ui.UI) error {
	networksDir := filepath.Join(cfg.ConfigDir, "networks")
	if _, err := os.Stat(networksDir); os.IsNotExist(err) {
		u.Dim("  No networks installed.")
		return nil
	}

	networkDirs, err := os.ReadDir(networksDir)
	if err != nil {
		return fmt.Errorf("failed to read networks directory: %w", err)
	}

	found := false

	for _, netDir := range networkDirs {
		if !netDir.IsDir() {
			continue
		}

		deployments, err := os.ReadDir(filepath.Join(networksDir, netDir.Name()))
		if err != nil {
			continue
		}

		for _, dep := range deployments {
			if !dep.IsDir() {
				continue
			}

			identifier := fmt.Sprintf("%s/%s", netDir.Name(), dep.Name())
			u.Printf("  Syncing %s...", identifier)

			if err := network.Sync(cfg, u, identifier); err != nil {
				u.Warnf("Failed to sync %s: %v", identifier, err)
			} else {
				u.Successf("%s upgraded", identifier)
			}

			found = true
		}
	}

	if !found {
		u.Dim("  No networks installed.")
	}

	return nil
}

// upgradeApps syncs each installed app. Agent runtimes (Hermes)
// share applications/ but aren't apps; stack up and agent sync own them.
func upgradeApps(cfg *config.Config, u *ui.UI) error {
	ids, err := app.ListInstanceIDs(cfg)
	if err != nil {
		return err
	}

	if len(ids) == 0 {
		u.Dim("  No apps installed.")
		return nil
	}

	for _, identifier := range ids {
		u.Printf("  Syncing %s...", identifier)

		if err := app.Sync(cfg, u, identifier); err != nil {
			u.Warnf("Failed to sync %s: %v", identifier, err)
		} else {
			u.Successf("%s upgraded", identifier)
		}
	}

	return nil
}

// PrintUpdateTable prints a formatted table of chart statuses.
func PrintUpdateTable(u *ui.UI, statuses []ChartStatus) {
	if len(statuses) == 0 {
		return
	}

	// Calculate column widths
	chartW, pinnedW, latestW := len("Chart"), len("Pinned"), len("Latest")
	for _, s := range statuses {
		if len(s.Chart) > chartW {
			chartW = len(s.Chart)
		}

		if len(s.Pinned) > pinnedW {
			pinnedW = len(s.Pinned)
		}

		if len(s.Latest) > latestW {
			latestW = len(s.Latest)
		}
	}

	// Print header
	u.Printf("  %-*s  %-*s  %-*s  %s", chartW, "Chart", pinnedW, "Pinned", latestW, "Latest", "Status")

	// Print rows
	for _, s := range statuses {
		u.Printf("  %-*s  %-*s  %-*s  %s", chartW, s.Chart, pinnedW, s.Pinned, latestW, s.Latest, s.Status)
	}
}

// PrintCLIStatus prints the CLI version status line.
// PrintToolTable prints the pinned host tool status table.
func PrintToolTable(u *ui.UI, statuses []tools.Status) {
	if len(statuses) == 0 {
		return
	}

	nameW, wantW, haveW, srcW := len("Tool"), len("Pinned"), len("Installed"), len("Source")
	for _, s := range statuses {
		nameW = max(nameW, len(s.Name))
		wantW = max(wantW, len(s.Wanted))
		haveW = max(haveW, len(installedLabel(s)))
		srcW = max(srcW, len(s.Source))
	}

	u.Printf("  %-*s  %-*s  %-*s  %-*s  %s", nameW, "Tool", wantW, "Pinned", haveW, "Installed", srcW, "Source", "Status")

	for _, s := range statuses {
		line := fmt.Sprintf("  %-*s  %-*s  %-*s  %-*s  %s", nameW, s.Name, wantW, s.Wanted, haveW, installedLabel(s), srcW, s.Source, toolStateLabel(s))
		if s.Path != "" && s.State != tools.StateMissing {
			line += "  (" + s.Path + ")"
		}

		if s.Note != "" {
			line += "  [" + s.Note + "]"
		}

		u.Print(line)
	}
}

func installedLabel(s tools.Status) string {
	if s.Installed == "" {
		return "-"
	}

	return s.Installed
}

func toolStateLabel(s tools.Status) string {
	switch s.State {
	case tools.StateOK:
		return "Up to date"
	case tools.StateNewer:
		return "Newer than pinned"
	case tools.StateOutdated:
		if s.Source == tools.SourceManaged {
			return statusUpdateAvailable
		}

		return "Older than pinned"
	case tools.StateMissing:
		if s.Required {
			return "Missing (required)"
		}

		return "Missing"
	default:
		return "Unknown version"
	}
}

func PrintCLIStatus(u *ui.UI, current string, release *LatestRelease, isDev bool) {
	if release == nil {
		return
	}

	if isDev {
		u.Printf("  Obol CLI  %-10s  %-10s  Development build (skipped)", "dev", release.TagName)
		return
	}

	currentDisplay := "v" + strings.TrimPrefix(current, "v")

	status := "Up to date"
	if CompareVersions(current, release.Version) < 0 {
		status = statusUpdateAvailable
	}

	u.Printf("  Obol CLI  %-10s  %-10s  %s", currentDisplay, release.TagName, status)
}

// PrintUpdateSummary prints the actionable summary at the end of `obol update`.
func PrintUpdateSummary(u *ui.UI, result *UpdateResult) {
	if !result.ChartUpdatesAvail && !result.ChartMajorUpdatesAvail && !result.CLIUpdateAvail && !result.ToolUpdatesAvail {
		u.Blank()
		u.Success("Everything is up to date.")

		return
	}

	u.Blank()
	u.Info("Summary:")

	if result.ChartUpdatesAvail {
		count := 0

		for _, s := range result.ChartStatuses {
			if s.Status == statusUpdateAvailable {
				count++
			}
		}

		u.Printf("  %d chart update(s) available. Run 'obol upgrade' to apply.", count)
	}

	if result.ChartMajorUpdatesAvail {
		count := 0

		for _, s := range result.ChartStatuses {
			if s.Status == statusMajorUpdateAvailable {
				count++
			}
		}

		u.Printf("  %d major chart update(s) available. Run 'obol upgrade --major' to apply.", count)
	}

	if result.ToolUpdatesAvail {
		count := 0

		for _, t := range result.Tools {
			if t.NeedsAction() {
				count++
			}
		}

		u.Printf("  %d tool(s) missing or outdated. Run 'obol upgrade --tools-only' to install.", count)
	}

	if result.CLIUpdateAvail && result.CLIRelease != nil {
		u.Printf("  CLI update available (v%s → %s). Run:", version.Short(), result.CLIRelease.TagName)
		u.Print("    " + CLIUpgradeCommand(result.InstallMethod, result.CLIRelease.TagName))
	}
}

// backfillPricingRecord saves pre-v0.15 x402 pricing (ConfigMap-only) to
// $CFG/x402/pricing.yaml before the base sync resets the ConfigMap, so the
// recorded-state replay can restore it.
func backfillPricingRecord(cfg *config.Config, u *ui.UI) {
	wrote, err := x402verifier.BackfillRecordedPricing(cfg)
	if err != nil {
		u.Warnf("Could not record existing x402 pricing (re-run 'obol sell pricing' after the upgrade if it was reset): %v", err)
	} else if wrote {
		u.Infof("Recorded existing x402 pricing to %s", x402verifier.RecordedPricingPath(cfg))
	}
}
