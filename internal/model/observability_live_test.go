package model

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeKubectl serves config as the ConfigMap's config.yaml and records
// every patch call's arguments in the returned file.
func fakeKubectl(t *testing.T, config string) (bin, patches string) {
	t.Helper()

	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	patches = filepath.Join(dir, "patches")
	bin = filepath.Join(dir, "kubectl")
	script := "#!/bin/sh\ncase \"$1 $2\" in\n" +
		"'get deployment') echo \"${FAKE_LITELLM_VOLUMES-litellm-config-source litellm-auth litellm-clients}\" ;;\n" +
		"get*) cat '" + cfgFile + "' ;;\n" +
		"patch*) echo \"$@\" >> '" + patches + "' ;;\n" +
		"*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	return bin, patches
}

func TestEnsureStackSettingsInConfigMap_OldStackGainsSettings(t *testing.T) {
	// A v0.15 config: no callbacks, no metrics settings.
	bin, patches := fakeKubectl(t, `model_list:
  - model_name: qwen3:8b
    litellm_params:
      model: ollama_chat/qwen3:8b
general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY
litellm_settings:
  cache: false
  drop_params: true
`)

	changed, err := ensureStackSettingsInConfigMap(bin, "kubeconfig")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v, want a write", changed, err)
	}

	data, err := os.ReadFile(patches)
	if err != nil {
		t.Fatalf("no patch written: %v", err)
	}

	wants := []string{
		"require_auth_for_metrics_endpoint: false", "- prometheus", "qwen3:8b", "--field-manager=helm",
		"custom_auth: obol_auth.user_api_key_auth", "custom_auth_run_common_checks: true",
		"master_key: os.environ/LITELLM_MASTER_KEY",
	}
	for _, want := range wants {
		if !strings.Contains(string(data), want) {
			t.Errorf("patch missing %q:\n%s", want, data)
		}
	}
}

func TestEnsureStackSettingsInConfigMap_NoOpWhenPresent(t *testing.T) {
	bin, patches := fakeKubectl(t, "general_settings:\n  custom_auth: obol_auth.user_api_key_auth\n  custom_auth_run_common_checks: true\n"+
		"litellm_settings:\n  callbacks: [prometheus]\n  require_auth_for_metrics_endpoint: false\n"+
		"  prometheus_latency_buckets: [1]\n  prometheus_metrics_config: []\n")

	changed, err := ensureStackSettingsInConfigMap(bin, "kubeconfig")
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v, want no write", changed, err)
	}

	if _, err := os.Stat(patches); !os.IsNotExist(err) {
		t.Fatal("patched a config that already had the settings")
	}
}

func TestEnsureStackSettingsInConfigMap_EnforcesAuthOnly(t *testing.T) {
	// Metrics already configured, auth hook missing: the write adds only it.
	bin, patches := fakeKubectl(t, "general_settings:\n  master_key: os.environ/LITELLM_MASTER_KEY\n  custom_auth_run_common_checks: false\n"+
		"litellm_settings:\n  callbacks: [prometheus]\n  require_auth_for_metrics_endpoint: false\n"+
		"  prometheus_latency_buckets: [1]\n  prometheus_metrics_config: []\n")

	changed, err := ensureStackSettingsInConfigMap(bin, "kubeconfig")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v, want a write", changed, err)
	}

	data, err := os.ReadFile(patches)
	if err != nil {
		t.Fatalf("no patch written: %v", err)
	}

	for _, want := range []string{"custom_auth: obol_auth.user_api_key_auth", "custom_auth_run_common_checks: true", "prometheus_metrics_config: []"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("patch missing %q:\n%s", want, data)
		}
	}
}

// A litellm Deployment from an older chart (failed base sync, preserved
// hand-edited llm.yaml) has no hook: the auth settings must not be added.
func TestEnsureStackSettingsInConfigMap_NoAuthWithoutDeployedHook(t *testing.T) {
	t.Setenv("FAKE_LITELLM_VOLUMES", "litellm-config-source litellm-config-work")
	bin, patches := fakeKubectl(t, "general_settings:\n  master_key: os.environ/LITELLM_MASTER_KEY\n"+
		"litellm_settings:\n  callbacks: [prometheus]\n  require_auth_for_metrics_endpoint: false\n"+
		"  prometheus_latency_buckets: [1]\n  prometheus_metrics_config: []\n")

	changed, err := ensureStackSettingsInConfigMap(bin, "kubeconfig")
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v, want no write", changed, err)
	}
	if _, err := os.Stat(patches); !os.IsNotExist(err) {
		t.Fatal("added custom_auth for a litellm pod template without the hook")
	}
}
