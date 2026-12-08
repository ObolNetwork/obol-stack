package hermes

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ObolNetwork/obol-stack/internal/agentruntime"
	"github.com/ObolNetwork/obol-stack/internal/agentskills"
	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/dns"
	"github.com/ObolNetwork/obol-stack/internal/fsutil"
	"github.com/ObolNetwork/obol-stack/internal/helmcmd"
	"github.com/ObolNetwork/obol-stack/internal/kubectl"
	"github.com/ObolNetwork/obol-stack/internal/model"
	"github.com/ObolNetwork/obol-stack/internal/tunnel"
	"github.com/ObolNetwork/obol-stack/internal/ui"
	"github.com/ObolNetwork/obol-stack/internal/validate"
	petname "github.com/dustinkirkland/golang-petname"
	"gopkg.in/yaml.v3"
)

const (
	valuesFileName       = "values-hermes.yaml"
	helmfileFileName     = "helmfile.yaml"
	gatewayTokenFileName = ".gateway-token"
	signerTokenFileName  = ".signer-token"
	signerAuthSecretName = "remote-signer-auth"
	obolSkillsDirName    = "obol-skills"

	// renovate: datasource=helm depName=raw registryUrl=https://bedag.github.io/helm-charts/
	rawChartVersion = "2.0.2"

	// renovate: datasource=docker depName=nousresearch/hermes-agent
	defaultImage = "nousresearch/hermes-agent:v0.23.4"
	// Use the upstream image venv instead of cloning Hermes into the PVC on
	// every cold start. The init container below validates the required extras
	// are present so image regressions fail before the gateway starts.
	hermesBinary = "/opt/hermes/.venv/bin/hermes"

	containerUID  = 1000
	containerGID  = 1000
	dashboardPort = 9119

	// DashboardPasswordLoginPath is the browser entry that works with Hermes
	// basic-auth. Hermes root "/" auto-redirects to
	// /auth/login?provider=basic, which raises
	// NotImplementedError: BasicAuthProvider is password-only (HTTP 500).
	// See docs/guides/hermes-dashboard-login.md.
	DashboardPasswordLoginPath = "/auth/password-login"

	// DashboardBasicAuthUsername is the fixed username Obol wires into
	// HERMES_DASHBOARD_BASIC_AUTH_USERNAME. The password is the agent API
	// token (same value as HERMES_DASHBOARD_BASIC_AUTH_PASSWORD / API_SERVER_KEY).
	DashboardBasicAuthUsername = "obol"
)

type OnboardOptions struct {
	ID        string
	Force     bool
	Sync      bool
	IsDefault bool
	AgentMode bool
}

type SetupOptions struct{}

type DashboardOptions struct {
	Port      int
	NoBrowser bool
}

func DeploymentPath(cfg *config.Config, id string) string {
	return agentruntime.DeploymentPath(cfg, agentruntime.Hermes, id)
}

func SetupDefault(cfg *config.Config, u *ui.UI) error {
	if _, _, err := configuredModels(cfg, u); err != nil {
		u.Warnf("Skipping default Hermes agent: %v", err)
		u.Print("  Run 'obol model setup' to configure LiteLLM, then 'obol agent init'.")
		return nil
	}

	return Onboard(cfg, OnboardOptions{
		ID:        agentruntime.DefaultInstanceID,
		Sync:      true,
		IsDefault: true,
		AgentMode: true,
	}, u)
}

func Onboard(cfg *config.Config, opts OnboardOptions, u *ui.UI) error {
	id := strings.TrimSpace(opts.ID)
	if opts.IsDefault {
		id = agentruntime.DefaultInstanceID
	}

	if id == "" {
		id = petname.Generate(2, "-")
		u.Infof("Generated deployment ID: %s", id)
	} else {
		u.Infof("Using deployment ID: %s", id)
	}

	// id becomes a DNS label (hostname, namespace) below, so it must be
	// restricted to a safe charset — an unsanitized id (e.g. containing a
	// newline) could otherwise inject arbitrary /etc/hosts entries.
	if err := validate.Name(id); err != nil {
		return fmt.Errorf("invalid agent id: %w", err)
	}
	// validate.Name alone allows ids up to 63 chars, but Onboard derives the
	// "hermes-<id>" namespace/hostname (and DashboardHostname's
	// "hermes-<id>-ui" label) below — bound id here so those stay ≤63
	// instead of failing later with an opaque Kubernetes error.
	if max := agentruntime.MaxIDLength(agentruntime.Hermes); len(id) > max {
		return fmt.Errorf("agent id %q is too long (%d chars): must be at most %d chars so hermes-<id> fits the 63-character DNS label limit", id, len(id), max)
	}

	deploymentDir := DeploymentPath(cfg, id)
	namespace := agentruntime.Namespace(agentruntime.Hermes, id)
	hostname := agentruntime.Hostname(agentruntime.Hermes, id)

	if _, err := os.Stat(deploymentDir); err == nil && !opts.Force && !opts.IsDefault {
		return fmt.Errorf("deployment already exists: hermes/%s\nDirectory: %s\nUse --force or -f to overwrite", id, deploymentDir)
	}

	if opts.IsDefault && !opts.Force {
		if _, err := os.Stat(deploymentDir); err == nil {
			u.Info("Default Hermes instance already configured.")
			if err := dns.EnsureHostsEntries(agentruntime.CollectHostnames(cfg, agentruntime.DeploymentRef{
				Runtime: agentruntime.Hermes,
				ID:      id,
			})); err != nil {
				u.Warnf("Could not update /etc/hosts for Hermes hostnames: %v", err)
			}
			// Always re-render: template/image-pin changes in a newer CLI must
			// reach an existing install. Only sync when the rendered files
			// changed or the release is missing, so a warm `stack up` stays fast.
			// Register the LiteLLM token before the re-render writes it into
			// the live config (see syncDeployment). Re-asserted on every
			// stack up: the registration can be gone while the files are not
			// (litellm-clients recreated, stack import).
			if opts.Sync {
				if err := registerLiteLLMClient(cfg, id, deploymentDir, u); err != nil {
					u.Warnf("Could not register the default Hermes agent's LiteLLM token: %v", err)
					u.Dim("  Retry with: obol stack up")
					return nil
				}
			}
			before := renderedFilesDigest(deploymentDir)
			renderErr := writeDeploymentFiles(cfg, id, deploymentDir, currentAgentBaseURL(deploymentDir), u)
			if !opts.Sync {
				return renderErr
			}
			installed, err := hermesDeploymentInstalledForOnboard(cfg, id)
			if renderErr != nil {
				// e.g. no LiteLLM models yet: keep the running deployment
				// rather than failing `stack up` over a refresh.
				if err == nil && installed {
					u.Warnf("Could not refresh the default Hermes deployment (keeping the installed one): %v", renderErr)
					return nil
				}
				return renderErr
			}
			switch {
			case err != nil:
				u.Warnf("Could not check existing Hermes deployment, re-syncing: %v", err)
			case !installed:
				u.Info("Default Hermes deployment not found, re-syncing...")
			case renderedFilesDigest(deploymentDir) == before:
				u.Success("Default Hermes instance already installed.")
				return nil
			default:
				u.Info("Default Hermes deployment files changed, re-syncing...")
			}
			return Sync(cfg, id, u)
		}
	}

	if _, err := os.Stat(deploymentDir); err == nil && opts.Force {
		u.Warnf("Overwriting existing deployment at %s", deploymentDir)
	}

	if err := os.MkdirAll(deploymentDir, 0o755); err != nil {
		return fmt.Errorf("failed to create deployment directory: %w", err)
	}

	if err := dns.EnsureHostsEntries(agentruntime.CollectHostnames(cfg, agentruntime.DeploymentRef{
		Runtime: agentruntime.Hermes,
		ID:      id,
	})); err != nil {
		u.Warnf("Could not update /etc/hosts for Hermes hostnames: %v", err)
	}

	u.Blank()
	u.Info("Generating Ethereum wallet...")
	wallet, err := GenerateWallet(cfg, id, u)
	if err != nil {
		_ = os.RemoveAll(deploymentDir)
		return fmt.Errorf("failed to generate wallet: %w", err)
	}

	rsValues := generateRemoteSignerValues(wallet)
	if err := fsutil.WriteSecret(filepath.Join(deploymentDir, "values-remote-signer.yaml"), []byte(rsValues)); err != nil {
		_ = os.RemoveAll(deploymentDir)
		return fmt.Errorf("failed to write remote-signer values: %w", err)
	}

	if err := WriteWalletMetadata(deploymentDir, wallet); err != nil {
		_ = os.RemoveAll(deploymentDir)
		return fmt.Errorf("failed to write wallet metadata: %w", err)
	}

	agentBaseURL := ""
	if opts.AgentMode {
		if st, _ := tunnel.LoadTunnelState(cfg); st != nil && st.IsPersistent() {
			agentBaseURL = "https://" + st.Hostname
		}
	}

	if err := writeDeploymentFiles(cfg, id, deploymentDir, agentBaseURL, u); err != nil {
		_ = os.RemoveAll(deploymentDir)
		return err
	}

	u.Blank()
	u.Success("Hermes instance configured!")
	u.Detail("Deployment", fmt.Sprintf("hermes/%s", id))
	u.Detail("Namespace", namespace)
	u.Detail("Hostname", hostname)
	u.Detail("Wallet", wallet.Address)
	u.Detail("Location", deploymentDir)
	u.Blank()
	u.Print("Files created:")
	u.Print("  - values-hermes.yaml         Hermes deployment manifest")
	u.Print("  - values-remote-signer.yaml  Remote-signer config")
	u.Print("  - wallet.json                Wallet metadata")
	u.Print("  - helmfile.yaml              Hermes + remote-signer deployment configuration")
	u.Blank()
	u.Print("  Back up your signing key:")
	u.Printf("    cp -r %s ~/obol-wallet-backup/", agentruntime.KeystoreVolumePath(cfg, agentruntime.Hermes, id))

	if opts.Sync {
		u.Blank()
		u.Info("Deploying to cluster...")
		u.Blank()
		return Sync(cfg, id, u)
	}

	u.Printf("\nTo deploy: obol agent sync %s", id)
	return nil
}

func Sync(cfg *config.Config, id string, u *ui.UI) error {
	if err := syncDeployment(cfg, id, u); err != nil {
		return err
	}

	u.Blank()
	u.Success("Hermes installed successfully!")
	u.Detail("Namespace", agentruntime.Namespace(agentruntime.Hermes, id))
	u.Detail("URL", "http://"+agentruntime.Hostname(agentruntime.Hermes, id))
	printDashboardAccessGuidance(u, id)
	u.Blank()
	u.Dim("[Optional] Port-forward fallback:")
	u.Printf("  obol kubectl -n %s port-forward svc/%s %d:%d",
		agentruntime.Namespace(agentruntime.Hermes, id),
		agentruntime.Describe(agentruntime.Hermes).ServiceName,
		agentruntime.Describe(agentruntime.Hermes).DefaultPort,
		agentruntime.Describe(agentruntime.Hermes).DefaultPort,
	)

	return nil
}

// RefreshIfChanged re-renders an installed instance's deployment files and
// syncs it only when they changed (e.g. a newer CLI's templates, or its own
// LiteLLM token replacing the master key); otherwise it just re-asserts the
// instance's LiteLLM token registration (always re-asserted first). Used by the stack-up replay for
// instances whose release is already deployed.
func RefreshIfChanged(cfg *config.Config, id string, u *ui.UI) error {
	deploymentDir := DeploymentPath(cfg, id)
	// Register before the re-render writes the token into the live config.
	if err := registerLiteLLMClient(cfg, id, deploymentDir, u); err != nil {
		return fmt.Errorf("register LiteLLM token: %w", err)
	}
	before := renderedFilesDigest(deploymentDir)
	if err := writeDeploymentFiles(cfg, id, deploymentDir, currentAgentBaseURL(deploymentDir), u); err != nil {
		return err
	}
	if renderedFilesDigest(deploymentDir) != before {
		u.Infof("hermes/%s deployment files changed, re-syncing...", id)
		return syncModels(cfg, id, u)
	}
	return nil
}

// syncModels re-syncs an existing deployment after a model change. It skips
// Sync's install banner: the agent is already installed and reachable.
func syncModels(cfg *config.Config, id string, u *ui.UI) error {
	if err := syncDeployment(cfg, id, u); err != nil {
		return err
	}

	u.Successf("Hermes agent hermes/%s updated", id)

	return nil
}

func syncDeployment(cfg *config.Config, id string, u *ui.UI) error {
	deploymentDir := DeploymentPath(cfg, id)
	if _, err := os.Stat(deploymentDir); os.IsNotExist(err) {
		return fmt.Errorf("deployment not found: hermes/%s\nDirectory: %s", id, deploymentDir)
	}

	if err := dns.EnsureHostsEntries(agentruntime.CollectHostnames(cfg, agentruntime.DeploymentRef{
		Runtime: agentruntime.Hermes,
		ID:      id,
	})); err != nil {
		u.Warnf("Could not update /etc/hosts for Hermes hostnames: %v", err)
	}

	// Register the agent's LiteLLM token before any file carrying it is
	// written: writeDeploymentFiles also updates the live config.yaml on
	// the agent's PVC, which Hermes re-reads. On an older cluster this
	// fails and the running agent keeps its current config.
	if _, err := os.Stat(filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")); os.IsNotExist(err) {
		return errors.New("cluster not running. Run 'obol stack up' first")
	}
	if err := registerLiteLLMClient(cfg, id, deploymentDir, u); err != nil {
		return fmt.Errorf("register LiteLLM token: %w", err)
	}

	if err := writeDeploymentFiles(cfg, id, deploymentDir, currentAgentBaseURL(deploymentDir), u); err != nil {
		return err
	}

	helmfilePath := filepath.Join(deploymentDir, helmfileFileName)
	if _, err := os.Stat(helmfilePath); os.IsNotExist(err) {
		return fmt.Errorf("helmfile.yaml not found in: %s", deploymentDir)
	}

	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")
	if _, err := os.Stat(kubeconfigPath); os.IsNotExist(err) {
		return errors.New("cluster not running. Run 'obol stack up' first")
	}

	if err := refreshHelmRepos(cfg); err != nil {
		return err
	}

	// Clear any stale strategy.rollingUpdate before helm runs. A hermes
	// deployment first created with the default RollingUpdate strategy keeps a
	// k8s-defaulted rollingUpdate that helm won't remove when the manifest flips
	// type to Recreate, so the upgrade is rejected and every obol model
	// setup/prefer/sync silently fails to reach the running agent.
	migrateDeploymentStrategy(cfg, agentruntime.Namespace(agentruntime.Hermes, id), u)

	helmfileBinary := cfg.ToolPath("helmfile")
	syncArgs := append([]string{"-f", helmfilePath, "sync"}, helmcmd.SyncFlagsForVersion(cfg.ToolPath("helm"))...)
	cmd := helmcmd.Helmfile(helmfileBinary, cfg.ToolPath("helm"), syncArgs...)
	cmd.Dir = deploymentDir
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)

	u.Infof("Syncing Hermes: hermes/%s", id)
	u.Detail("Deployment directory", deploymentDir)

	if err := u.Exec(ui.ExecConfig{
		Name: "Running helmfile sync",
		Cmd:  cmd,
	}); err != nil {
		return fmt.Errorf("helmfile sync failed: %w", err)
	}

	// Publish wallet-metadata ConfigMap for the frontend (namespace now exists)
	// and wire SIGNER__AUTH__TOKEN onto the remote-signer Deployment via SSA.
	applyWalletMetadataConfigMap(cfg, id, deploymentDir)
	if err := applyRemoteSignerAuthEnv(cfg, id); err != nil {
		// Hermes already sends the bearer token; without this patch the
		// signer just doesn't check it. Say so instead of failing the sync.
		u.Warnf("remote-signer auth not enabled (the signer accepts unauthenticated requests from its namespace): %v", err)
		u.Dim("  Retry with: obol agent sync")
	}

	return nil
}

func Setup(cfg *config.Config, id string, _ SetupOptions, u *ui.UI) error {
	u.Info("Re-rendering Hermes config from the current LiteLLM model inventory...")
	return Sync(cfg, id, u)
}

func Delete(cfg *config.Config, id string, force bool, u *ui.UI) error {
	namespace := agentruntime.Namespace(agentruntime.Hermes, id)
	deploymentDir := DeploymentPath(cfg, id)

	u.Infof("Deleting Hermes: hermes/%s", id)
	u.Detail("Namespace", namespace)

	configExists := false
	if _, err := os.Stat(deploymentDir); err == nil {
		configExists = true
	}

	namespaceExists := false
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")
	if _, err := os.Stat(kubeconfigPath); err == nil {
		kubectlBinary := cfg.ToolPath("kubectl")
		cmd := exec.Command(kubectlBinary, "get", "namespace", namespace)
		cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
		if err := cmd.Run(); err == nil {
			namespaceExists = true
		}
	}

	if !namespaceExists && !configExists {
		return fmt.Errorf("instance not found: %s", id)
	}

	u.Blank()
	u.Print("Resources to be deleted:")
	if namespaceExists {
		u.Printf("  [x] Kubernetes namespace: %s", namespace)
	} else {
		u.Printf("  [ ] Kubernetes namespace: %s (not found)", namespace)
	}
	if configExists {
		u.Printf("  [x] Configuration: %s", deploymentDir)
	}

	if !force {
		ok, err := u.ConfirmOrFlag("\nProceed with deletion?", "--force")
		if err != nil {
			return err
		}

		if !ok {
			u.Print("Deletion cancelled")
			return nil
		}
	}

	if namespaceExists {
		// Revoke the agent's LiteLLM token.
		if err := unregisterLiteLLMClient(cfg, id); err != nil {
			u.Warnf("Could not remove the agent's LiteLLM token registration: %v", err)
		}

		helmfilePath := filepath.Join(deploymentDir, helmfileFileName)
		helmfileBinary := cfg.ToolPath("helmfile")
		if _, err := os.Stat(helmfilePath); err == nil {
			if _, err := os.Stat(helmfileBinary); err == nil {
				destroyCmd := helmcmd.Helmfile(helmfileBinary, cfg.ToolPath("helm"), "-f", helmfilePath, "destroy")
				destroyCmd.Dir = deploymentDir
				destroyCmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
				if err := u.Exec(ui.ExecConfig{
					Name: "Removing Helm releases from " + namespace,
					Cmd:  destroyCmd,
				}); err != nil {
					u.Warnf("helmfile destroy failed (will force-delete namespace): %v", err)
				}
			}
		}

		kubectlBinary := cfg.ToolPath("kubectl")
		deleteCmd := exec.Command(kubectlBinary, "delete", "namespace", namespace, "--force", "--grace-period=0")
		deleteCmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
		if err := u.Exec(ui.ExecConfig{
			Name: "Deleting namespace " + namespace,
			Cmd:  deleteCmd,
		}); err != nil {
			u.Warnf("namespace deletion may still be in progress: %v", err)
		}
	}

	if configExists {
		u.Info("Deleting configuration...")
		if err := os.RemoveAll(deploymentDir); err != nil {
			return fmt.Errorf("failed to delete config directory: %w", err)
		}
		u.Success("Configuration deleted")
		parentDir := filepath.Join(cfg.ConfigDir, "applications", string(agentruntime.Hermes))
		if entries, err := os.ReadDir(parentDir); err == nil && len(entries) == 0 {
			_ = os.Remove(parentDir)
		}
	}

	u.Blank()
	u.Successf("Hermes %s deleted successfully!", id)
	return nil
}

func Token(cfg *config.Config, id string, u *ui.UI) error {
	token, err := getToken(cfg, id)
	if err != nil {
		return err
	}
	u.Print(token)
	return nil
}

func RegenerateToken(cfg *config.Config, id string, u *ui.UI) (string, error) {
	deploymentDir := DeploymentPath(cfg, id)
	if _, err := os.Stat(deploymentDir); os.IsNotExist(err) {
		return "", fmt.Errorf("deployment not found: hermes/%s", id)
	}

	newToken, err := generateGatewayToken()
	if err != nil {
		return "", err
	}
	if err := persistGatewayToken(deploymentDir, newToken); err != nil {
		return "", err
	}
	if err := writeDeploymentFiles(cfg, id, deploymentDir, currentAgentBaseURL(deploymentDir), u); err != nil {
		return "", err
	}

	namespace := agentruntime.Namespace(agentruntime.Hermes, id)
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")
	if _, err := os.Stat(kubeconfigPath); os.IsNotExist(err) {
		return "", errors.New("cluster not running. Run 'obol stack up' first")
	}

	kubectlBinary := cfg.ToolPath("kubectl")
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "hermes-api-server",
			"namespace": namespace,
			"labels": map[string]string{
				"app.kubernetes.io/name":       "hermes",
				"app.kubernetes.io/managed-by": "obol",
			},
		},
		"type": "Opaque",
		"stringData": map[string]string{
			"API_SERVER_KEY": newToken,
		},
	}
	raw, _ := json.Marshal(manifest) //nolint:errchkjson // controlled payload

	applyCmd := exec.Command(kubectlBinary, "apply", "-f", "-")
	applyCmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
	applyCmd.Stdin = bytes.NewReader(raw)
	if out, err := applyCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("failed to apply Hermes token secret: %w\n%s", err, string(out))
	}

	restartCmd := exec.Command(kubectlBinary, "rollout", "restart", "deployment/hermes", "-n", namespace)
	restartCmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
	if out, err := restartCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("failed to restart Hermes runtime: %w\n%s", err, string(out))
	}

	waitCmd := exec.Command(kubectlBinary, "rollout", "status", "deployment/hermes", "-n", namespace, "--timeout=120s")
	waitCmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
	if out, err := waitCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("rollout not confirmed: %w\n%s", err, string(out))
	}

	u.Success("Token regenerated successfully")
	return newToken, nil
}

// migrateDeploymentStrategy imperatively clears a stale
// spec.strategy.rollingUpdate on an existing hermes deployment so a subsequent
// helm upgrade to strategy.type=Recreate is accepted by the API server.
//
// A deployment that predates the Recreate template was created with the default
// RollingUpdate strategy, which the API auto-populates with a rollingUpdate
// block. Helm's three-way merge only patches strategy.type, leaving the stale
// rollingUpdate in place, and the API then rejects the update ("rollingUpdate
// may not be specified when strategy type is Recreate"). Emitting
// rollingUpdate: null in the manifest does not survive bedag/raw + helm's null
// handling, so a merge patch with an explicit null is the reliable fix.
//
// Best-effort: a missing deployment (fresh install) or already-Recreate
// strategy makes this a harmless no-op, so failures are warned, not fatal.
func migrateDeploymentStrategy(cfg *config.Config, namespace string, u *ui.UI) {
	kubectlBinary := cfg.ToolPath("kubectl")
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")

	cmd := exec.Command(kubectlBinary, strategyMigrationPatchArgs(namespace)...)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		// NotFound (fresh install) is expected and benign; helm creates the
		// deployment fresh with the Recreate strategy. Only surface other
		// failures as a warning so sync can still proceed.
		if !strings.Contains(string(out), "NotFound") && !strings.Contains(string(out), "not found") {
			u.Warnf("Could not pre-clear hermes deployment strategy (continuing): %v\n%s", err, string(out))
		}
	}
}

// strategyMigrationPatchArgs builds the kubectl args that clear a stale
// strategy.rollingUpdate while pinning strategy.type=Recreate on the hermes
// deployment. The explicit null in a strategic merge patch is what removes the
// field that blocks the RollingUpdate -> Recreate migration.
func strategyMigrationPatchArgs(namespace string) []string {
	return []string{
		"patch", "deployment/hermes",
		"-n", namespace,
		"--type=merge",
		"-p", `{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}`,
	}
}

func SyncDefaultModels(cfg *config.Config, u *ui.UI) error {
	deploymentDir := DeploymentPath(cfg, agentruntime.DefaultInstanceID)
	if _, err := os.Stat(deploymentDir); os.IsNotExist(err) {
		return setupDefaultForModelSync(cfg, u)
	}
	return syncDefaultForModelSync(cfg, agentruntime.DefaultInstanceID, u)
}

var (
	setupDefaultForModelSync = SetupDefault
	syncDefaultForModelSync  = syncModels
)

var hermesDeploymentInstalledForOnboard = hermesDeploymentInstalled

func hermesDeploymentInstalled(cfg *config.Config, id string) (bool, error) {
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")
	if _, err := os.Stat(kubeconfigPath); os.IsNotExist(err) {
		return false, nil
	}

	kubectlBinary := cfg.ToolPath("kubectl")
	cmd := exec.Command(kubectlBinary, "get", "deployment/hermes", "-n", agentruntime.Namespace(agentruntime.Hermes, id))
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func CLI(cfg *config.Config, id string, args []string) error {
	return cliViaKubectlExec(cfg, id, args)
}

func ResolveCLIInvocation(cfg *config.Config, args []string) (string, []string, error) {
	selectedID, hermesArgs, err := splitCLISelection(args, os.Getenv(AgentEnvVar))
	if err != nil {
		return "", nil, err
	}

	ids, err := agentruntime.ListInstanceIDs(cfg, agentruntime.Hermes)
	if err != nil {
		return "", nil, err
	}
	if len(ids) == 0 {
		return "", nil, errors.New("no Hermes instances found — run 'obol agent init' or 'obol agent new --runtime hermes' to create one")
	}

	if selectedID != "" {
		if containsID(ids, selectedID) {
			return selectedID, hermesArgs, nil
		}
		return "", nil, fmt.Errorf("Hermes instance %q not found; available: %s", selectedID, strings.Join(ids, ", "))
	}

	if containsID(ids, agentruntime.DefaultInstanceID) {
		return agentruntime.DefaultInstanceID, hermesArgs, nil
	}
	if len(ids) == 1 {
		return ids[0], hermesArgs, nil
	}

	return "", nil, fmt.Errorf("multiple Hermes instances found, specify one with a leading --agent <name> (or %s): %s", AgentEnvVar, strings.Join(ids, ", "))
}

// AgentEnvVar selects the Hermes instance for `obol hermes` when no leading
// --agent is given.
const AgentEnvVar = "OBOL_AGENT"

// splitCLISelection separates obol's instance selector from the Hermes argv.
// `--agent <id>` / `--agent=<id>` is recognised only as the very first
// argument(s); otherwise OBOL_AGENT (envAgent) is used. A single "--" right
// after the selector position ends obol's options (`obol hermes -- --help`,
// `obol hermes -- --agent x` for Hermes' own --agent). Everything else is
// passed to Hermes verbatim, including later --agent flags and "--".
func splitCLISelection(args []string, envAgent string) (selectedID string, hermesArgs []string, err error) {
	rest := args
	if len(rest) > 0 {
		if rest[0] == "--agent" {
			if len(rest) < 2 || strings.TrimSpace(rest[1]) == "" {
				return "", nil, errors.New("--agent requires an instance name")
			}
			selectedID, rest = strings.TrimSpace(rest[1]), rest[2:]
		} else if value, ok := strings.CutPrefix(rest[0], "--agent="); ok {
			if strings.TrimSpace(value) == "" {
				return "", nil, errors.New("--agent requires an instance name")
			}
			selectedID, rest = strings.TrimSpace(value), rest[1:]
		}
	}
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if selectedID == "" {
		selectedID = strings.TrimSpace(envAgent)
	}
	return selectedID, append([]string{}, rest...), nil
}

func containsID(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func cliViaKubectlExec(cfg *config.Config, id string, args []string) error {
	return agentruntime.ExecInPod(cfg, agentruntime.Hermes, id, append([]string{hermesBinary}, args...))
}

func getToken(cfg *config.Config, id string) (string, error) {
	namespace := agentruntime.Namespace(agentruntime.Hermes, id)
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")
	if _, err := os.Stat(kubeconfigPath); os.IsNotExist(err) {
		return "", errors.New("cluster not running. Run 'obol stack up' first")
	}

	kubectlBinary := cfg.ToolPath("kubectl")
	cmd := exec.Command(kubectlBinary, "get", "secret", "hermes-api-server", "-n", namespace, "-o", "json")
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath)

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("failed to get secret: %w", err)
	}

	var secret struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &secret); err != nil {
		return "", fmt.Errorf("failed to parse secret: %w", err)
	}

	encoded := secret.Data["API_SERVER_KEY"]
	if encoded == "" {
		return "", fmt.Errorf("API_SERVER_KEY not found in namespace %s secrets", namespace)
	}

	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("failed to decode token: %w", err)
	}
	return string(decoded), nil
}

func writeDeploymentFiles(cfg *config.Config, id, deploymentDir, agentBaseURL string, u *ui.UI) error {
	models, primary, err := configuredModels(cfg, u)
	if err != nil {
		return err
	}

	token, err := ensureGatewayToken(deploymentDir)
	if err != nil {
		return err
	}
	signerToken, err := ensureSignerToken(deploymentDir)
	if err != nil {
		return err
	}
	litellmToken, err := ensureLiteLLMToken(deploymentDir)
	if err != nil {
		return err
	}

	namespace := agentruntime.Namespace(agentruntime.Hermes, id)
	hostname := agentruntime.Hostname(agentruntime.Hermes, id)
	dashboardHost := dashboardHostname(id)
	configData, err := generateConfig(primary, litellmToken)
	if err != nil {
		return err
	}
	configData, err = mergePreservedHermesConfigKeys(cfg, id, configData)
	if err != nil {
		return err
	}

	if err := fsutil.WriteSecret(filepath.Join(deploymentDir, valuesFileName), []byte(generateValuesWithSignerAuth(namespace, hostname, dashboardHost, agentBaseURL, token, signerToken, primary, configData))); err != nil {
		return fmt.Errorf("failed to write %s: %w", valuesFileName, err)
	}
	if err := os.WriteFile(filepath.Join(deploymentDir, helmfileFileName), []byte(generateHelmfile(namespace)), 0o600); err != nil {
		return fmt.Errorf("failed to write %s: %w", helmfileFileName, err)
	}

	if err := syncRuntimeFiles(cfg, id, configData, u); err != nil {
		return err
	}

	u.Successf("Prepared Hermes runtime config (%d model(s), default: %s)", len(models), primary)
	return nil
}

func generateHelmfile(namespace string) string {
	return fmt.Sprintf(`# Managed by obol agent

repositories:
  - name: obol
    url: https://obolnetwork.github.io/helm-charts/
  - name: bedag
    url: https://bedag.github.io/helm-charts/

releases:
  - name: hermes
    namespace: %s
    createNamespace: true
    chart: bedag/raw
    version: %s
    values:
      - %s

  - name: remote-signer
    namespace: %s
    chart: obol/remote-signer
    version: %s
    values:
      - values-remote-signer.yaml
`, namespace, rawChartVersion, valuesFileName, namespace, agentruntime.RemoteSignerChartVersion)
}

func dashboardHostname(id string) string {
	return agentruntime.DashboardHostname(agentruntime.Hermes, id)
}

// dashboardURL is the pretty operator URL for the Hermes dashboard host.
// An HTTPRoute RequestRedirect on Exact "/" rewrites to the password form
// so operators never need to type /auth/password-login.
func dashboardURL(id string) string {
	return "http://" + dashboardHostname(id)
}

// dashboardAccessGuidance returns operator-facing lines that name the pretty
// dashboard URL and how credentials map to the agent API token.
// Pure for unit tests; printDashboardAccessGuidance is the Sync success path.
func dashboardAccessGuidance(id string) []string {
	return []string{
		"Dashboard: " + dashboardURL(id),
		"  Username: " + DashboardBasicAuthUsername,
		"  Password: agent API token from `obol agent auth " + id + "`",
		"  (root edge-redirects to " + DashboardPasswordLoginPath + ")",
	}
}

func printDashboardAccessGuidance(u *ui.UI, id string) {
	// Drive UI from the pure guidance lines so unit tests cover the shipped path.
	for i, line := range dashboardAccessGuidance(id) {
		if i == 0 {
			const prefix = "Dashboard: "
			if strings.HasPrefix(line, prefix) {
				u.Detail("Dashboard", strings.TrimPrefix(line, prefix))
				continue
			}
		}
		u.Dim(line)
	}
	u.Blank()
	u.Dim("[Optional] Retrieve the dashboard password (API token):")
	u.Printf("  obol agent auth %s", id)
}

func generateValues(namespace, hostname, dashboardHostname, agentBaseURL, token, primary string, configData []byte) string {
	return generateValuesWithSignerAuth(namespace, hostname, dashboardHostname, agentBaseURL, token, "", primary, configData)
}

func generateValuesWithSignerAuth(namespace, hostname, dashboardHostname, agentBaseURL, token, signerToken, primary string, configData []byte) string {
	desc := agentruntime.Describe(agentruntime.Hermes)
	configChecksum := sha256.Sum256(configData)

	var b strings.Builder
	fmt.Fprintf(&b, `resources:
  - apiVersion: v1
    kind: ServiceAccount
    metadata:
      name: %s
      namespace: %s
      labels:
        app.kubernetes.io/name: %s
        app.kubernetes.io/managed-by: obol
    automountServiceAccountToken: true

  - apiVersion: v1
    kind: Secret
    metadata:
      name: hermes-api-server
      namespace: %s
      labels:
        app.kubernetes.io/name: %s
        app.kubernetes.io/managed-by: obol
    type: Opaque
    stringData:
      API_SERVER_KEY: %s
`, desc.ServiceName, namespace, desc.ServiceName, namespace, desc.ServiceName, quoteYAML(token))

	if signerToken != "" {
		fmt.Fprintf(&b, `
  - apiVersion: v1
    kind: Secret
    metadata:
      name: %s
      namespace: %s
      labels:
        app.kubernetes.io/name: remote-signer
        app.kubernetes.io/managed-by: obol
    type: Opaque
    stringData:
      authToken: %s
`, signerAuthSecretName, namespace, quoteYAML(signerToken))
	}

	fmt.Fprintf(&b, `
  - apiVersion: v1
    kind: ConfigMap
    metadata:
      name: %s
      namespace: %s
      labels:
        app.kubernetes.io/name: %s
        app.kubernetes.io/managed-by: obol
    data:
      config.yaml: |
`, desc.ConfigMapName, namespace, desc.ServiceName)
	b.WriteString(indentBlock(string(configData), "        "))
	fmt.Fprintf(&b, `
  - apiVersion: v1
    kind: PersistentVolumeClaim
    metadata:
      name: %s
      namespace: %s
      labels:
        app.kubernetes.io/name: %s
        app.kubernetes.io/managed-by: obol
    spec:
      accessModes:
        - ReadWriteOnce
      resources:
        requests:
          storage: 5Gi

  - apiVersion: apps/v1
    kind: Deployment
    metadata:
      name: %s
      namespace: %s
      labels:
        app.kubernetes.io/name: %s
        app.kubernetes.io/managed-by: obol
    spec:
      replicas: 1
      strategy:
        # Hermes is a singleton backed by a ReadWriteOnce PVC. The default
        # RollingUpdate surges a second pod that cannot mount the in-use RWO
        # volume, deadlocking every redeploy/re-sync. Recreate terminates the
        # old pod before starting the new one so the volume is free.
        type: Recreate
        # NOTE: a deployment first created with the default RollingUpdate
        # strategy carries a k8s-populated strategy.rollingUpdate that helm's
        # upgrade does NOT clear when only type flips to Recreate, so the API
        # rejects the update (rollingUpdate may not be specified when strategy
        # type is Recreate) and obol model setup/prefer/sync then silently fail
        # to apply the new model to the running agent. Emitting rollingUpdate:
        # null here does not survive bedag/raw + helm's null handling, so the
        # stale field is cleared imperatively in migrateDeploymentStrategy
        # before each helmfile sync.
      selector:
        matchLabels:
          app.kubernetes.io/name: %s
      template:
        metadata:
          labels:
            app.kubernetes.io/name: %s
            app.kubernetes.io/managed-by: obol
          annotations:
            checksum/hermes-config: "%x"
        spec:
          serviceAccountName: %s
          automountServiceAccountToken: true
          securityContext:
            runAsNonRoot: true
            runAsUser: %d
            runAsGroup: %d
            fsGroup: %d
            fsGroupChangePolicy: Always
            seccompProfile:
              type: RuntimeDefault
          initContainers:
            - name: init-hermes-data
              image: %s
              imagePullPolicy: IfNotPresent
              securityContext:
                allowPrivilegeEscalation: false
                capabilities:
                  drop:
                    - ALL
              resources:
                requests:
                  memory: 32Mi
                limits:
                  memory: 256Mi
              command:
                - sh
                - -ec
                - |
                  mkdir -p /data/.hermes/home /data/.hermes/workspace /data/.hermes/logs
                  if [ ! -x /opt/hermes/.venv/bin/hermes ]; then
                    echo "Hermes binary missing from image: /opt/hermes/.venv/bin/hermes" >&2
                    exit 1
                  fi
                  if ! /opt/hermes/.venv/bin/python3 -c "import fastapi, uvicorn, telegram, mcp, ptyprocess, googleapiclient" >/dev/null 2>&1; then
                    echo "Hermes image is missing required extras: web,messaging,mcp,pty,cli,acp,google" >&2
                    exit 1
                  fi
                  if [ -f /data/.hermes/state.db ]; then
                    if ! /opt/hermes/.venv/bin/python3 - <<'PY'
                  import sqlite3
                  conn = sqlite3.connect('/data/.hermes/state.db')
                  row = conn.execute('PRAGMA quick_check').fetchone()
                  raise SystemExit(0 if row and row[0] == 'ok' else 1)
                  PY
                    then
                      ts="$(date -u +%%Y%%m%%dT%%H%%M%%SZ)"
                      backup_dir="/data/.hermes/backups/state-db-corrupt-$ts"
                      mkdir -p "$backup_dir"
                      cp -a /data/.hermes/state.db* "$backup_dir"/ 2>/dev/null || true
                      mv /data/.hermes/state.db "/data/.hermes/state.db.corrupt-$ts"
                      rm -f /data/.hermes/state.db-shm /data/.hermes/state.db-wal
                      echo "Backed up malformed Hermes state DB to $backup_dir"
                    fi
                  fi
              volumeMounts:
                - name: data
                  mountPath: /data
          containers:
            - name: %s
              image: %s
              imagePullPolicy: IfNotPresent
              securityContext:
                allowPrivilegeEscalation: false
                capabilities:
                  drop:
                    - ALL
              # Same as the controller's sub-agents (serviceoffercontroller/resources.go).
              resources:
                requests:
                  memory: 256Mi
                limits:
                  memory: 2Gi
              command:
                - %s
              args:
                - gateway
                - run
                - --replace
              ports:
                - name: http
                  containerPort: %d
              env:
                - name: HERMES_HOME
                  value: /data/.hermes
                # v2026.7.x images bake HERMES_WRITE_SAFE_ROOT=/opt/data (their
                # default HERMES_HOME). We relocate HERMES_HOME to the PVC, so
                # the safe root must follow or every file-tool write is denied
                # as a "protected system/credential file". /tmp allows scratch
                # scripts; the static credential denylist still applies inside.
                - name: HERMES_WRITE_SAFE_ROOT
                  value: /data/.hermes:/tmp
                - name: HOME
                  value: /data/.hermes/home
                # Up to v2026.9.x the image baked this; v0.2x images dropped it
                # and default security.allow_lazy_installs to true, so every boot
                # would fetch catalog "default" plugins (live remote catalog) and
                # their Python deps into the PVC. Keep the sealed image venv the
                # only code that runs.
                - name: HERMES_DISABLE_LAZY_INSTALLS
                  value: "1"
                - name: API_SERVER_ENABLED
                  value: "true"
                - name: API_SERVER_HOST
                  value: "0.0.0.0"
                - name: API_SERVER_PORT
                  value: "%d"
                - name: API_SERVER_KEY
                  valueFrom:
                    secretKeyRef:
                      name: hermes-api-server
                      key: API_SERVER_KEY
                - name: API_SERVER_MODEL_NAME
                  value: %s
                - name: REMOTE_SIGNER_URL
                  value: http://remote-signer:9000
                - name: AGENT_NAMESPACE
                  value: %s
                - name: OBOL_SKILLS_DIR
                  value: /data/.hermes/%s
                - name: REMOTE_SIGNER_TOKEN
                  valueFrom:
                    secretKeyRef:
                      name: %s
                      key: authToken
                      optional: true
	`, desc.DataPVCName, namespace, desc.ServiceName, desc.ServiceName, namespace, desc.ServiceName, desc.ServiceName, desc.ServiceName, configChecksum, desc.ServiceName, containerUID, containerGID, containerGID, quoteYAML(image()), desc.ServiceName, quoteYAML(image()), quoteYAML(hermesBinary), desc.DefaultPort, desc.DefaultPort, quoteYAML(primary), quoteYAML(namespace), obolSkillsDirName, signerAuthSecretName)

	if agentBaseURL != "" {
		fmt.Fprintf(&b, "                - name: AGENT_BASE_URL\n                  value: %s\n", quoteYAML(agentBaseURL))
	}

	fmt.Fprintf(&b, `              readinessProbe:
                httpGet:
                  path: /health
                  port: %d
                initialDelaySeconds: 5
                periodSeconds: 10
              livenessProbe:
                httpGet:
                  path: /health
                  port: %d
                initialDelaySeconds: 15
                periodSeconds: 20
              startupProbe:
                httpGet:
                  path: /health
                  port: %d
                periodSeconds: 5
                failureThreshold: 24
              volumeMounts:
                - name: data
                  mountPath: /data
            - name: hermes-dashboard
              image: %s
              imagePullPolicy: IfNotPresent
              securityContext:
                allowPrivilegeEscalation: false
                capabilities:
                  drop:
                    - ALL
              resources:
                requests:
                  memory: 64Mi
                limits:
                  memory: 512Mi
              command:
                - %s
              args:
                - dashboard
                - --host
                - 0.0.0.0
                - --port
                - "%d"
                - --no-open
                - --insecure
              ports:
                - name: dashboard
                  containerPort: %d
              env:
                - name: HERMES_HOME
                  value: /data/.hermes
                - name: HOME
                  value: /data/.hermes/home
                - name: HERMES_DISABLE_LAZY_INSTALLS
                  value: "1"
                - name: GATEWAY_HEALTH_URL
                  value: http://localhost:%d
                - name: GATEWAY_HEALTH_TIMEOUT
                  value: "3"
                # No messaging platforms (Telegram/Discord/etc.) are configured by obol;
                # the obol front end and CLI reach Hermes through the API server with a
                # bearer token, not the messaging gateway. Keep the gateway closed by
                # default: operators who connect a platform must set that platform's
                # allowlist.
                - name: GATEWAY_ALLOW_ALL_USERS
                  value: "false"
                # v2026.7.x hardening: a non-loopback (0.0.0.0) dashboard bind now
                # requires an auth provider; the legacy --insecure flag no longer
                # bypasses it (closes the hermes-0day unauthenticated-dashboard
                # hole). Register the bundled basic-auth provider using the agent's
                # existing API token as the password (already surfaced to the
                # operator). Probe path /api/status stays auth-exempt. The
                # password is read from the same Secret as API_SERVER_KEY so it
                # never appears as a literal in the Deployment spec.
                - name: HERMES_DASHBOARD_BASIC_AUTH_USERNAME
                  value: %s
                - name: HERMES_DASHBOARD_BASIC_AUTH_PASSWORD
                  valueFrom:
                    secretKeyRef:
                      name: hermes-api-server
                      key: API_SERVER_KEY
                # The dashboard's gateway probe sends this as a bearer token
                # to /health/detailed; without it the gateway logs a rejected
                # key every ~10 s.
                - name: API_SERVER_KEY
                  valueFrom:
                    secretKeyRef:
                      name: hermes-api-server
                      key: API_SERVER_KEY
              readinessProbe:
                httpGet:
                  path: /api/status
                  port: %d
                initialDelaySeconds: 5
                periodSeconds: 10
              livenessProbe:
                httpGet:
                  path: /api/status
                  port: %d
                initialDelaySeconds: 15
                periodSeconds: 20
              startupProbe:
                httpGet:
                  path: /api/status
                  port: %d
                periodSeconds: 5
                failureThreshold: 24
              volumeMounts:
                - name: data
                  mountPath: /data
          volumes:
            - name: data
              persistentVolumeClaim:
                claimName: %s

  - apiVersion: v1
    kind: Service
    metadata:
      name: %s
      namespace: %s
      labels:
        app.kubernetes.io/name: %s
        app.kubernetes.io/managed-by: obol
    spec:
      selector:
        app.kubernetes.io/name: %s
      ports:
        - name: http
          port: %d
          targetPort: http
        - name: dashboard
          port: %d
          targetPort: dashboard

  - apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
    metadata:
      name: %s
      namespace: %s
    spec:
      hostnames:
        - %s
      parentRefs:
        - name: traefik-gateway
          namespace: traefik
          sectionName: web
      rules:
        - backendRefs:
            - name: %s
              port: %d

  - apiVersion: gateway.networking.k8s.io/v1
    kind: HTTPRoute
    metadata:
      name: %s-dashboard
      namespace: %s
    spec:
      hostnames:
        - %s
      parentRefs:
        - name: traefik-gateway
          namespace: traefik
          sectionName: web
      rules:
        # Hermes root "/" auto-redirects to /auth/login?provider=basic which
        # 500s for password-only basic-auth. Edge-redirect Exact "/" to the
        # working password form so operators can open the pretty dashboard
        # host. Dashboard hostname only — agent API host is untouched.
        - matches:
            - path:
                type: Exact
                value: /
          filters:
            - type: RequestRedirect
              requestRedirect:
                path:
                  type: ReplaceFullPath
                  replaceFullPath: %s
                statusCode: 302
        - backendRefs:
            - name: %s
              port: %d

  - apiVersion: networking.k8s.io/v1
    kind: NetworkPolicy
    metadata:
      name: remote-signer-isolation
      namespace: %s
      labels:
        app.kubernetes.io/name: remote-signer
        app.kubernetes.io/managed-by: obol
    spec:
      podSelector:
        matchLabels:
          app.kubernetes.io/name: remote-signer
      policyTypes:
        - Ingress
      ingress:
        - from:
            - podSelector: {}
          ports:
            - port: 9000
              protocol: TCP

  - apiVersion: networking.k8s.io/v1
    kind: NetworkPolicy
    metadata:
      name: hermes-ingress
      namespace: %s
      labels:
        app.kubernetes.io/name: %s
        app.kubernetes.io/managed-by: obol
    spec:
      podSelector:
        matchLabels:
          app.kubernetes.io/name: %s
      policyTypes:
        - Ingress
      ingress:
        - from:
            - podSelector: {}
        - from:
            - namespaceSelector:
                matchLabels:
                  kubernetes.io/metadata.name: traefik
            - namespaceSelector:
                matchLabels:
                  kubernetes.io/metadata.name: obol-frontend
            - namespaceSelector:
                matchLabels:
                  kubernetes.io/metadata.name: monitoring
          ports:
            - port: %d
              protocol: TCP
            - port: %d
              protocol: TCP
`, desc.DefaultPort, desc.DefaultPort, desc.DefaultPort,
		quoteYAML(image()), quoteYAML(hermesBinary), dashboardPort, dashboardPort, desc.DefaultPort,
		quoteYAML(DashboardBasicAuthUsername),
		dashboardPort, dashboardPort, dashboardPort,
		desc.DataPVCName,
		desc.ServiceName, namespace, desc.ServiceName, desc.ServiceName, desc.DefaultPort, dashboardPort,
		desc.ServiceName, namespace, quoteYAML(hostname), desc.ServiceName, desc.DefaultPort,
		desc.ServiceName, namespace, quoteYAML(dashboardHostname),
		DashboardPasswordLoginPath, desc.ServiceName, dashboardPort,
		namespace, namespace, desc.ServiceName, desc.ServiceName, desc.DefaultPort, dashboardPort)

	return strings.ReplaceAll(b.String(), "\t", "")
}

func syncRuntimeFiles(cfg *config.Config, id string, configData []byte, u *ui.UI) error {
	targetDir := agentruntime.HomePath(cfg, agentruntime.Hermes, id)
	ensureVolumeWritableFn(cfg, targetDir, u)
	defer fixRuntimeVolumeOwnershipFn(cfg, targetDir, u)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("failed to create Hermes home %s: %w", targetDir, err)
	}
	if err := fsutil.WriteSecret(filepath.Join(targetDir, "config.yaml"), configData); err != nil {
		return fmt.Errorf("failed to write Hermes config: %w", err)
	}

	if err := syncObolSkills(cfg, id, u); err != nil {
		return err
	}
	if err := removeLegacyHeartbeat(targetDir); err != nil {
		return err
	}
	return nil
}

func removeLegacyHeartbeat(hermesHome string) error {
	heartbeatPath := filepath.Join(hermesHome, "workspace", "HEARTBEAT.md")
	if err := os.Remove(heartbeatPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove legacy heartbeat: %w", err)
	}
	return nil
}

// SyncSkills re-installs a Hermes instance's skills (built-in plus its
// opt-in skills) without re-rendering or restarting it; new conversations
// pick them up.
func SyncSkills(cfg *config.Config, id string, u *ui.UI) error {
	home := agentruntime.HomePath(cfg, agentruntime.Hermes, id)
	if _, err := os.Stat(home); err != nil {
		return fmt.Errorf("agent %s has no Hermes home at %s (run 'obol stack up' first)", id, home)
	}

	ensureVolumeWritableFn(cfg, home, u)
	defer fixRuntimeVolumeOwnershipFn(cfg, home, u)

	return syncObolSkills(cfg, id, u)
}

// syncObolSkills installs every built-in skill plus the agent's opt-in
// skills (`obol agent skills add`), and removes skills obol installed before
// that are no longer in the set (retired or removed). Hand-placed skill
// directories are left alone.
func syncObolSkills(cfg *config.Config, id string, u *ui.UI) error {
	targetDir := filepath.Join(agentruntime.HomePath(cfg, agentruntime.Hermes, id), obolSkillsDirName)

	names, err := agentskills.DefaultAgentSet(cfg, id)
	if err != nil {
		return fmt.Errorf("read agent skills: %w", err)
	}

	if err := agentskills.Sync(cfg, targetDir, names); err != nil {
		if partial, ok := errors.AsType[*agentskills.PartialError](err); ok {
			u.Warnf("Could not refresh opt-in skills: %v", partial)
			return nil
		}

		return fmt.Errorf("failed to sync Obol skills: %w", err)
	}

	return nil
}

// configuredModels returns the agent-facing model list and the primary model
// name. Both are returned as round-trippable LiteLLM `model_name` strings:
// the agent passes `primary` back as the `model` field on chat-completion
// calls, and LiteLLM matches by exact string against the entries in the
// returned slice. NO provider-prefix stripping happens on this path —
// LiteLLM `model_name` is the contract identifier end-to-end.
//
// See internal/model/model.go (AddCustomEndpoint, buildModelEntries) for
// where the bare-name convention is written into the LiteLLM ConfigMap.
func configuredModels(cfg *config.Config, u *ui.UI) ([]string, string, error) {
	models, err := model.GetConfiguredModels(cfg)
	if err == nil && len(models) > 0 {
		primary, _ := rankModels(models)
		return models, primary, nil
	}

	ollamaModels, ollamaErr := model.ListOllamaModels()
	if ollamaErr != nil || len(ollamaModels) == 0 {
		return nil, "", errors.New("no LiteLLM models configured")
	}

	names := model.AutoConfigOllamaModelNames(ollamaModels)
	if len(names) == 0 {
		return nil, "", errors.New("no LiteLLM models configured")
	}

	// Skip LiteLLM auto-config when the cluster isn't reachable — stack-up's
	// own auto-config step runs after deploy. Lets `obol hermes onboard
	// --no-sync` scaffold the deploy dir without a live cluster.
	if _, statErr := os.Stat(filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")); statErr == nil {
		if err := model.ConfigureLiteLLM(cfg, u, "ollama", "", names); err != nil {
			return nil, "", fmt.Errorf("failed to auto-configure LiteLLM for Ollama: %w", err)
		}
	}

	primary, _ := rankModels(names)
	return names, primary, nil
}

// generateConfig renders the Hermes config. litellmToken is the instance's
// own LiteLLM token (ensureLiteLLMToken), never the master key.
func generateConfig(primary, litellmToken string) ([]byte, error) {
	model := map[string]any{
		"default":  primary,
		"provider": "custom",
		"base_url": "http://litellm.llm.svc.cluster.local:4000/v1",
		"api_key":  litellmToken,
	}
	// Hermes cannot discover the real context window through LiteLLM (its
	// /models response strips max_model_len) and falls back to assuming
	// 65536 — then requests max_tokens=65536, which any backend with a
	// smaller window rejects. Hermes also refuses models it believes are
	// <64K, so context_length must be the endpoint's true value (>=65536).
	if n, err := strconv.Atoi(os.Getenv("OBOL_LLM_CONTEXT_LENGTH")); err == nil && n > 0 {
		model["context_length"] = n
	}
	if n, err := strconv.Atoi(os.Getenv("OBOL_LLM_MAX_TOKENS")); err == nil && n > 0 {
		model["max_tokens"] = n
	}
	payload := map[string]any{
		"model": model,
		"terminal": map[string]any{
			"backend": "local",
			"cwd":     "/data/.hermes/workspace",
			// pay-agent streams up to 1h; chat buys must not die at 180s.
			"timeout":                       3600,
			"lifetime_seconds":              3700,
			"docker_mount_cwd_to_workspace": false,
		},
		"skills": map[string]any{
			"external_dirs": []string{"/data/.hermes/" + obolSkillsDirName},
		},
	}
	return yaml.Marshal(payload)
}

// mergePreservedHermesConfigKeys carries operator-edited Hermes keys across
// obol agent sync. generateConfig only knows stack-managed defaults; security
// knobs like command_allowlist set via `hermes config` must survive re-render.
func mergePreservedHermesConfigKeys(cfg *config.Config, id string, generated []byte) ([]byte, error) {
	path := filepath.Join(agentruntime.HomePath(cfg, agentruntime.Hermes, id), "config.yaml")
	existingData, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return generated, nil
		}
		return nil, fmt.Errorf("read existing Hermes config %s: %w", path, err)
	}

	var gen map[string]any
	var exist map[string]any
	if err := yaml.Unmarshal(generated, &gen); err != nil {
		return nil, fmt.Errorf("parse generated Hermes config: %w", err)
	}
	if err := yaml.Unmarshal(existingData, &exist); err != nil {
		return generated, nil
	}

	merged := mergeCommandAllowlist(
		stringSliceFromConfig(gen["command_allowlist"]),
		dropRetiredAllowlistEntries(stringSliceFromConfig(exist["command_allowlist"])),
	)
	if len(merged) > 0 {
		gen["command_allowlist"] = merged
	}

	out, err := yaml.Marshal(gen)
	if err != nil {
		return nil, fmt.Errorf("marshal merged Hermes config: %w", err)
	}
	return out, nil
}

// retiredAllowlistEntries are command_allowlist entries obol itself used to
// render. "tirith:lookalike_tld" let pay-agent shell commands reach .dev
// seller URLs past the tirith scanner, which Hermes removed in v0.22.0
// (security.tirith_* migrated away, nothing reads tirith rules), so the entry
// is dead and is dropped on the next sync rather than carried forever.
var retiredAllowlistEntries = map[string]struct{}{"tirith:lookalike_tld": {}}

func dropRetiredAllowlistEntries(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if _, retired := retiredAllowlistEntries[e]; !retired {
			out = append(out, e)
		}
	}
	return out
}

func mergeCommandAllowlist(generated, existing []string) []string {
	// No capacity hints: the command_allowlist is an operator config list of a
	// handful of entries, so preallocation is noise — and summing the two
	// lengths trips CodeQL's allocation-size-overflow heuristic (a false
	// positive here, but not worth a standing dismissal). Grow on demand.
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, list := range [][]string{generated, existing} {
		for _, entry := range list {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			if _, ok := seen[entry]; ok {
				continue
			}
			seen[entry] = struct{}{}
			out = append(out, entry)
		}
	}
	return out
}

func stringSliceFromConfig(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return nil
		}
		return []string{s}
	default:
		return nil
	}
}

func currentAgentBaseURL(deploymentDir string) string {
	raw, err := os.ReadFile(filepath.Join(deploymentDir, valuesFileName))
	if err != nil {
		return ""
	}
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if strings.Contains(line, "name: AGENT_BASE_URL") {
			if i+1 < len(lines) && strings.Contains(lines[i+1], "value:") {
				return strings.Trim(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i+1]), "value:")), `"'`)
			}
		}
	}
	return ""
}

func gatewayTokenPath(deploymentDir string) string {
	return filepath.Join(deploymentDir, gatewayTokenFileName)
}

func ensureGatewayToken(deploymentDir string) (string, error) {
	if data, err := os.ReadFile(gatewayTokenPath(deploymentDir)); err == nil {
		token := strings.TrimSpace(string(data))
		if token != "" {
			return token, nil
		}
	}

	token, err := generateGatewayToken()
	if err != nil {
		return "", err
	}
	if err := persistGatewayToken(deploymentDir, token); err != nil {
		return "", err
	}
	return token, nil
}

func persistGatewayToken(deploymentDir, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("gateway token is empty")
	}
	return fsutil.WriteSecret(gatewayTokenPath(deploymentDir), []byte(token+"\n"))
}

func signerTokenPath(deploymentDir string) string {
	return filepath.Join(deploymentDir, signerTokenFileName)
}

func ensureSignerToken(deploymentDir string) (string, error) {
	if data, err := os.ReadFile(signerTokenPath(deploymentDir)); err == nil {
		if token := strings.TrimSpace(string(data)); token != "" {
			return token, nil
		}
	}
	token, err := generateGatewayToken()
	if err != nil {
		return "", err
	}
	if err := fsutil.WriteSecret(signerTokenPath(deploymentDir), []byte(token+"\n")); err != nil {
		return "", err
	}
	return token, nil
}

// applyRemoteSignerAuthEnv wires SIGNER__AUTH__TOKEN from Secret/remote-signer-auth
// onto the Helm-managed Deployment/remote-signer via server-side apply under a
// dedicated field manager so subsequent helmfile syncs preserve it.
func applyRemoteSignerAuthEnv(cfg *config.Config, id string) error {
	namespace := agentruntime.Namespace(agentruntime.Hermes, id)
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")
	kubectlBinary := cfg.ToolPath("kubectl")
	manifest := fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: remote-signer
  namespace: %s
spec:
  template:
    spec:
      containers:
        - name: remote-signer
          env:
            - name: SIGNER__AUTH__TOKEN
              valueFrom:
                secretKeyRef:
                  name: %s
                  key: authToken
                  optional: true
`, namespace, signerAuthSecretName)
	return kubectl.ApplyServerSideForceConflicts(kubectlBinary, kubeconfigPath, []byte(manifest), "obol-signer-auth")
}

func generateGatewayToken() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate gateway token: %w", err)
	}

	out := make([]byte, 32)
	for i, b := range buf {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out), nil
}

func image() string {
	if override := strings.TrimSpace(os.Getenv("OBOL_HERMES_IMAGE")); override != "" {
		return override
	}
	return defaultImage
}

// ImageRef returns the upstream Hermes container image ref. Used by
// stack.devPreloadImages so `obol stack up` preloads the image through the
// k3s node's CRI before the first Hermes pod starts — otherwise the first pod
// stalls waiting for the registry mirror to serve a cold pull, which has
// caused flow-14 step 32 timeouts in the past.
func ImageRef() string {
	return image()
}

func quoteYAML(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return `"` + value + `"`
}

func indentBlock(value, prefix string) string {
	if value == "" {
		return prefix + "\n"
	}

	lines := strings.Split(strings.TrimRight(value, "\n"), "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n") + "\n"
}

func refreshHelmRepos(cfg *config.Config) error {
	helmBinary := cfg.ToolPath("helm")
	kubeconfigPath := filepath.Join(cfg.ConfigDir, "kubeconfig.yaml")
	env := append(os.Environ(), "KUBECONFIG="+kubeconfigPath)

	addObolCmd := exec.Command(helmBinary, "repo", "add", "obol", "https://obolnetwork.github.io/helm-charts/")
	addObolCmd.Env = env
	addObolOut, addObolErr := addObolCmd.CombinedOutput()
	if addObolErr != nil && !strings.Contains(string(addObolOut), `"obol" already exists`) {
		return fmt.Errorf("helm repo add obol failed: %w\n%s", addObolErr, string(addObolOut))
	}

	addBedagCmd := exec.Command(helmBinary, "repo", "add", "bedag", "https://bedag.github.io/helm-charts/")
	addBedagCmd.Env = env
	addBedagOut, addBedagErr := addBedagCmd.CombinedOutput()
	if addBedagErr != nil && !strings.Contains(string(addBedagOut), `"bedag" already exists`) {
		return fmt.Errorf("helm repo add bedag failed: %w\n%s", addBedagErr, string(addBedagOut))
	}

	updateCmd := exec.Command(helmBinary, "repo", "update", "obol", "bedag")
	updateCmd.Env = env
	updateOut, updateErr := updateCmd.CombinedOutput()
	if updateErr != nil {
		return fmt.Errorf("helm repo update failed: %w\n%s", updateErr, string(updateOut))
	}

	return nil
}

// rankModels delegates to model.Rank, which preserves configured LiteLLM model
// order and keeps known embedding-only models behind chat-capable models. Kept
// as a thin wrapper so call sites don't need to import internal/model directly.
//
// IMPORTANT: do NOT strip provider prefixes here. model.Rank returns the
// original strings so the agent can round-trip them back to LiteLLM. Stripping
// at this layer would break that round-trip — that's exactly the double-strip
// bug that ca820c9 worked around for custom endpoints.
func rankModels(models []string) (primary string, fallbacks []string) {
	return model.Rank(models)
}

func k3dNodeExec(cfg *config.Config, hostPath, shellCmd string) error {
	_, err := k3dNodeExecOutput(cfg, hostPath, shellCmd)
	return err
}

func k3dNodeExecOutput(cfg *config.Config, hostPath, shellCmd string) ([]byte, error) {
	stackID := ""
	if data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, ".stack-id")); err == nil {
		stackID = strings.TrimSpace(string(data))
	}
	if stackID == "" {
		return nil, fmt.Errorf("stack ID not found")
	}

	container := fmt.Sprintf("k3d-obol-stack-%s-server-0", stackID)
	relPath, err := filepath.Rel(cfg.DataDir, hostPath)
	if err != nil {
		return nil, fmt.Errorf("cannot compute relative path from %s to %s: %w", cfg.DataDir, hostPath, err)
	}
	if strings.HasPrefix(relPath, "..") {
		return nil, fmt.Errorf("path %s is not under DataDir %s", hostPath, cfg.DataDir)
	}

	nodePath := filepath.Join("/data", relPath)
	quoted := "'" + strings.ReplaceAll(nodePath, "'", "'\"'\"'") + "'"
	expanded := strings.ReplaceAll(shellCmd, "{}", quoted)

	cmd := exec.Command("docker", "exec", container, "sh", "-c", expanded)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker exec %s: %w: %s", container, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func ensureVolumeWritable(cfg *config.Config, hostPath string, u *ui.UI) {
	backendName := "k3d"
	if data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, ".stack-backend")); err == nil {
		backendName = strings.TrimSpace(string(data))
	}

	if backendName != "k3d" {
		return
	}

	uid := os.Getuid()
	gid := os.Getgid()
	shellCmd := fmt.Sprintf("mkdir -p {} && chown -R %d:%d {}", uid, gid)

	if err := k3dNodeExec(cfg, hostPath, shellCmd); err != nil && u != nil {
		u.Warnf("Could not pre-create volume directory %s: %v", hostPath, err)
	}
}

func fixRuntimeVolumeOwnership(cfg *config.Config, hostPath string, u *ui.UI) {
	backendName := "k3d"
	if data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, ".stack-backend")); err == nil {
		backendName = strings.TrimSpace(string(data))
	}

	owner := fmt.Sprintf("%d:%d", containerUID, containerGID)
	switch backendName {
	case "k3d":
		if err := k3dNodeExec(cfg, hostPath, "chown -R "+owner+" {}"); err != nil && u != nil {
			u.Warnf("Failed to fix volume ownership for %s: %v", hostPath, err)
		}
	default:
		_ = os.Chown(hostPath, containerUID, containerGID)
	}
}

// renderedFilesDigest hashes the files writeDeploymentFiles renders, so callers
// can tell whether a re-render changed anything. Missing files hash as empty.
func renderedFilesDigest(deploymentDir string) string {
	h := sha256.New()
	for _, name := range []string{valuesFileName, helmfileFileName} {
		data, _ := os.ReadFile(filepath.Join(deploymentDir, name))
		h.Write([]byte(name))
		h.Write([]byte{0})
		h.Write(data)
		h.Write([]byte{0})
	}

	return hex.EncodeToString(h.Sum(nil))
}
