package hermes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ObolNetwork/obol-stack/internal/agentruntime"
	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/fsutil"
	"github.com/ObolNetwork/obol-stack/internal/kubectl"
)

// Host-managed Hermes agents reach LiteLLM with their own token, not the
// master key (LiteLLM custom_auth hook, base/files/obol_auth.py in the
// embedded infrastructure). The token lives in <deployment>/.litellm-token
// (0600, like .signer-token) and is registered in ConfigMap
// llm/litellm-clients under hermes-<id>.json with every model allowed; the
// hook still keeps it off LiteLLM's admin and model-management routes.
const (
	litellmTokenFileName    = ".litellm-token"
	litellmNamespace        = "llm"
	litellmClientsConfigMap = "litellm-clients"
)

func litellmTokenPath(deploymentDir string) string {
	return filepath.Join(deploymentDir, litellmTokenFileName)
}

// ensureLiteLLMToken returns the deployment's LiteLLM token, minting it on
// first use.
func ensureLiteLLMToken(deploymentDir string) (string, error) {
	if data, err := os.ReadFile(litellmTokenPath(deploymentDir)); err == nil {
		if token := strings.TrimSpace(string(data)); token != "" {
			return token, nil
		}
	}
	token, err := generateGatewayToken()
	if err != nil {
		return "", err
	}
	if err := fsutil.WriteSecret(litellmTokenPath(deploymentDir), []byte(token+"\n")); err != nil {
		return "", fmt.Errorf("write LiteLLM token: %w", err)
	}
	return token, nil
}

// litellmClientKey is the instance's data key in llm/litellm-clients.
// Sub-agents use "agent-<namespace>.json" (serviceoffer-controller).
func litellmClientKey(id string) string {
	return agentruntime.Namespace(agentruntime.Hermes, id) + ".json"
}

func litellmClientEntry(id, token string) (string, error) {
	sum := sha256.Sum256([]byte(token))
	raw, err := json.Marshal(map[string]any{
		"alias":        agentruntime.Namespace(agentruntime.Hermes, id),
		"token_sha256": hex.EncodeToString(sum[:]),
		"models":       []string{}, // every model
	})
	return string(raw), err
}

var errNoLiteLLMClients = errors.New("ConfigMap llm/litellm-clients not found: the cluster runs an older stack, run 'obol stack up' first")

// registerLiteLLMClient registers the deployment's token in
// llm/litellm-clients, patching only its own data key. Idempotent.
var registerLiteLLMClient = func(cfg *config.Config, id, deploymentDir string) error {
	token, err := ensureLiteLLMToken(deploymentDir)
	if err != nil {
		return err
	}
	entry, err := litellmClientEntry(id, token)
	if err != nil {
		return err
	}
	return setLiteLLMClientEntry(cfg.ToolPath("kubectl"), filepath.Join(cfg.ConfigDir, "kubeconfig.yaml"), litellmClientKey(id), &entry)
}

// unregisterLiteLLMClient removes the instance's registration (best effort
// callers ignore a missing ConfigMap).
func unregisterLiteLLMClient(cfg *config.Config, id string) error {
	err := setLiteLLMClientEntry(cfg.ToolPath("kubectl"), filepath.Join(cfg.ConfigDir, "kubeconfig.yaml"), litellmClientKey(id), nil)
	if errors.Is(err, errNoLiteLLMClients) {
		return nil
	}
	return err
}

// setLiteLLMClientEntry writes (entry != nil) or removes (nil) one data key
// of llm/litellm-clients with a JSON merge patch under the obol field
// manager. Never "helm": under Helm 4's server-side apply that manager's
// fields not in the chart (which renders no data) would be pruned on the
// next base sync.
func setLiteLLMClientEntry(kubectlBinary, kubeconfigPath, key string, entry *string) error {
	raw, err := kubectl.Output(kubectlBinary, kubeconfigPath,
		"get", "configmap", litellmClientsConfigMap, "-n", litellmNamespace, "-o", "json", "--ignore-not-found")
	if err != nil {
		return fmt.Errorf("read llm/%s: %w", litellmClientsConfigMap, err)
	}
	if strings.TrimSpace(raw) == "" {
		return errNoLiteLLMClients
	}

	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &cm); err != nil {
		return fmt.Errorf("parse llm/%s: %w", litellmClientsConfigMap, err)
	}
	current, found := cm.Data[key]
	if (entry == nil && !found) || (entry != nil && found && current == *entry) {
		return nil
	}

	var value any
	if entry != nil {
		value = *entry
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]any{key: value}})
	if err != nil {
		return err
	}
	if err := kubectl.RunSilent(kubectlBinary, kubeconfigPath,
		"patch", "configmap", litellmClientsConfigMap, "-n", litellmNamespace,
		"--type=merge", "-p", string(patch), "--field-manager="+kubectl.FieldManagerObol); err != nil {
		return fmt.Errorf("update llm/%s: %w", litellmClientsConfigMap, err)
	}
	return nil
}
