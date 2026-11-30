package model

import (
	"maps"
	"strings"

	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/kubectl"
	"github.com/ObolNetwork/obol-stack/internal/ui"
	"gopkg.in/yaml.v3"
)

// isPlaintextAPIKey reports whether a LiteLLM api_key holds a literal secret
// rather than a placeholder ("none"; "unused" on the chart's and the
// controller's paid/* routes) or an os.environ/<VAR> reference into
// litellm-secrets.
func isPlaintextAPIKey(key string) bool {
	k := strings.TrimSpace(key)
	return k != "" && k != "none" && k != "unused" && !strings.HasPrefix(k, "os.environ/")
}

// migratePlaintextEntries rewrites every literal api_key in entries to an
// os.environ/<VAR> reference and returns the VAR → key values to store in
// litellm-secrets. Entries are modified in place.
func migratePlaintextEntries(entries []ModelEntry) map[string]string {
	moved := map[string]string{}
	for i := range entries {
		p := &entries[i].LiteLLMParams
		// paid/* routes belong to the chart and the controller; rewriting
		// them would just be undone on the next sync.
		if strings.HasPrefix(entries[i].ModelName, "paid/") || !isPlaintextAPIKey(p.APIKey) {
			continue
		}
		envVar := customEndpointSecretEnvVar(entries[i].ModelName)
		moved[envVar] = p.APIKey
		p.APIKey = "os.environ/" + envVar
	}
	return moved
}

// MigratePlaintextAPIKeys moves API keys that releases before v0.19 wrote in
// plaintext into the litellm-config ConfigMap (custom endpoints) into
// Secret/litellm-secrets, in both the live config and the host-side model
// record (which would otherwise restore them on the next reconcile). Runs
// from `obol stack up` before ReconcileRecorded. Best-effort: it warns and
// leaves things as they were on any failure.
func MigratePlaintextAPIKeys(cfg *config.Config, u *ui.UI) {
	if err := kubectl.EnsureCluster(cfg); err != nil {
		return
	}
	kubectlBinary, kubeconfigPath := kubectl.Paths(cfg)

	secrets := map[string]string{}

	state, err := readRecordedModelState(cfg)
	if err != nil {
		u.Warnf("Could not check the model record for plaintext API keys: %v", err)
		state = nil
	}
	recordChanged := false
	if state != nil {
		for k, v := range migratePlaintextEntries(state.ModelList) {
			secrets[k] = v
			if state.Secrets == nil {
				state.Secrets = map[string]string{}
			}
			state.Secrets[k] = v
			recordChanged = true
		}
	}

	raw, err := kubectl.Output(kubectlBinary, kubeconfigPath,
		"get", "configmap", configMapName, "-n", namespace, "-o", "jsonpath={.data.config\\.yaml}")
	if err != nil {
		return
	}
	var live LiteLLMConfig
	if err := yaml.Unmarshal([]byte(raw), &live); err != nil {
		return
	}
	liveMoved := migratePlaintextEntries(live.ModelList)
	maps.Copy(secrets, liveMoved)
	if len(secrets) == 0 {
		return
	}

	// Secret first: a ConfigMap pointing at a variable that doesn't exist
	// yet would break those models on the next restart.
	if err := patchLiteLLMSecret(kubectlBinary, kubeconfigPath, secrets); err != nil {
		u.Warnf("Could not move plaintext API keys into litellm-secrets: %v", err)
		return
	}
	if len(liveMoved) > 0 {
		if err := writeLiteLLMConfig(kubectlBinary, kubeconfigPath, &live); err != nil {
			u.Warnf("Could not rewrite litellm-config without plaintext API keys: %v", err)
			return
		}
	}
	if recordChanged {
		if err := writeRecordedModelState(cfg, state); err != nil {
			u.Warnf("Could not update the model record: %v", err)
		}
	}

	u.Infof("Moved %d custom endpoint API key(s) from litellm-config into litellm-secrets", len(secrets))
	if len(liveMoved) > 0 {
		// The new os.environ/ references only resolve after a restart.
		if err := RestartLiteLLM(cfg, u, "API keys moved to litellm-secrets"); err != nil {
			u.Warnf("LiteLLM restart failed: %v", err)
		}
	}
}
