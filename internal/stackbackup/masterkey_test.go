package stackbackup

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/ui"
)

func TestSyncRestoredMasterKey(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	keyFile := filepath.Join(cfg.ConfigDir, ".litellm-master-key")
	// The target stack minted its own random key at init.
	if err := os.WriteFile(keyFile, []byte("sk-obol-random\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	secret := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"litellm-secrets","namespace":"llm"},` +
		`"data":{"LITELLM_MASTER_KEY":"` + base64.StdEncoding.EncodeToString([]byte("sk-obol-happy-fox")) + `"}}`
	syncRestoredMasterKey(cfg, []byte(secret), ui.New(false))

	data, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != "sk-obol-happy-fox" {
		t.Fatalf("key file = %q, want the restored sk-obol-happy-fox", got)
	}

	// A secret without the key leaves the file alone.
	syncRestoredMasterKey(cfg, []byte(`{"data":{"OPENAI_API_KEY":"eA=="}}`), ui.New(false))
	if data, _ := os.ReadFile(keyFile); strings.TrimSpace(string(data)) != "sk-obol-happy-fox" {
		t.Fatalf("key file changed by a secret without LITELLM_MASTER_KEY: %q", data)
	}
}

// An archived litellm-config (possibly from before per-caller keys) gets the
// stack settings back right after it is applied, before litellm-secrets.
func TestApplyCluster_ReEnsuresLiteLLMSettingsAfterConfig(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "kubectl")
	log := filepath.Join(dir, "calls")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> '"+log+"'\ncat >/dev/null\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OBOL_KUBECTL", bin)

	src := t.TempDir()
	for name, body := range map[string]string{
		"litellm-config.json":  `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"litellm-config","namespace":"llm"},"data":{"config.yaml":"model_list: []\n"}}`,
		"litellm-secrets.json": `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"litellm-secrets","namespace":"llm"},"data":{}}`,
	} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	orig := ensureLiteLLMSettingsFn
	t.Cleanup(func() { ensureLiteLLMSettingsFn = orig })
	var calls []string
	ensureLiteLLMSettingsFn = func(*config.Config, *ui.UI) (bool, error) {
		applied, _ := os.ReadFile(log)
		calls = append(calls, strings.TrimSpace(string(applied)))
		return true, nil
	}

	applyCluster(&config.Config{ConfigDir: t.TempDir(), BinDir: dir}, src, ui.New(false))

	if len(calls) != 1 {
		t.Fatalf("settings ensured %d times, want once", len(calls))
	}
	// Exactly the config apply (plus its namespace ensure) ran before it.
	if n := strings.Count(calls[0], "apply"); n != 2 {
		t.Fatalf("calls before ensure = %q, want the config apply only", calls[0])
	}
}
